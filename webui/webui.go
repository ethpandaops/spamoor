package webui

import (
	"context"
	"embed"
	"fmt"
	"net/http"
	"time"

	"github.com/ethpandaops/spamoor/daemon"
	"github.com/ethpandaops/spamoor/webui/handlers"
	"github.com/ethpandaops/spamoor/webui/handlers/api"
	"github.com/ethpandaops/spamoor/webui/handlers/auth"
	"github.com/ethpandaops/spamoor/webui/handlers/docs"
	"github.com/ethpandaops/spamoor/webui/server"
	"github.com/ethpandaops/spamoor/webui/types"
	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sirupsen/logrus"
	"github.com/urfave/negroni"

	_ "net/http/pprof"
)

var (
	//go:embed static/*
	staticEmbedFS embed.FS

	//go:embed templates/*
	templateEmbedFS embed.FS
)

func StartHttpServer(config *types.FrontendConfig, daemon *daemon.Daemon) {
	// Initialize metrics collector
	err := daemon.InitializeMetrics()
	if err != nil {
		logrus.Errorf("failed to initialize metrics: %v", err)
	}

	if !config.DisableTxMetrics {
		err = daemon.InitializeTxPoolMetrics()
		if err != nil {
			logrus.Errorf("failed to initialize tx pool metrics: %v", err)
		}
	}

	// init router
	router := mux.NewRouter()

	frontend, err := server.NewFrontend(config, staticEmbedFS, templateEmbedFS)
	if err != nil {
		logrus.Fatalf("error initializing frontend: %v", err)
	}

	// register frontend routes
	frontendHandler := handlers.NewFrontendHandler(daemon)
	router.HandleFunc("/", frontendHandler.Index).Methods("GET")
	router.HandleFunc("/clients", frontendHandler.Clients).Methods("GET")
	router.HandleFunc("/wallets", frontendHandler.Wallets).Methods("GET")
	if !config.DisablePluginAPI {
		router.HandleFunc("/plugins", frontendHandler.Plugins).Methods("GET")
	}
	if !config.DisableAuditLogs {
		router.HandleFunc("/audit", frontendHandler.Audit).Methods("GET")
	}
	if !config.DisableTxMetrics {
		router.HandleFunc("/graphs", frontendHandler.Graphs).Methods("GET")
	}

	// Auth handler. When AuthProviderURL is empty, the handler is in open
	// mode and every request is authorized. When set, incoming bearer
	// tokens are verified against the remote authenticatoor's JWKS.
	authHandler, err := auth.NewAuthHandler(context.Background(), config.AuthProviderURL)
	if err != nil {
		logrus.WithError(err).Fatal("failed to initialize auth handler")
	}
	if authHandler.IsOpen() {
		logrus.Warn("--auth-provider-url is empty: API endpoints are unauthenticated. Configure an authenticatoor URL to require auth.")
	}

	// API routes
	apiHandler := api.NewAPIHandler(daemon, authHandler)
	registerAPIRoutes(router, apiHandler, config)

	// metrics endpoint
	router.Handle("/metrics", promhttp.Handler()).Methods("GET")

	// swagger
	router.PathPrefix("/docs/").Handler(docs.GetSwaggerHandler(logrus.StandardLogger()))

	if config.Pprof {
		// pprof handler — net/http/pprof registers itself on http.DefaultServeMux
		// via the blank import above. Profiles need a login: a heap dump
		// contains the RPC credentials and private keys of this process.
		// Tools send the bearer token; a browser without the login cookie gets
		// the gate page, which sets it (see newPprofHandler). Every profile
		// download is audited, the index page is not.
		router.PathPrefix(pprofPathPrefix).Handler(newPprofHandler(
			authHandler,
			pprofAuditor(daemon),
			http.HandlerFunc(frontendHandler.PprofLogin),
			http.DefaultServeMux,
		))
	}

	router.PathPrefix("/").Handler(frontend)

	n := negroni.New()
	n.Use(negroni.NewRecovery())
	//n.Use(gzip.Gzip(gzip.DefaultCompression))
	n.UseHandler(router)

	if config.Host == "" {
		config.Host = "0.0.0.0"
	}
	if config.Port == 0 {
		config.Port = 8080
	}
	srv := &http.Server{
		Addr:         fmt.Sprintf("%s:%d", config.Host, config.Port),
		WriteTimeout: 0,
		ReadTimeout:  0,
		IdleTimeout:  120 * time.Second,
		Handler:      n,
	}

	logrus.Printf("http server listening on %v", srv.Addr)
	go func() {
		if err := srv.ListenAndServe(); err != nil {
			logrus.WithError(err).Fatal("Error serving frontend")
		}
	}()
}

func registerAPIRoutes(router *mux.Router, apiHandler *api.APIHandler, config *types.FrontendConfig) {
	apiRouter := router.PathPrefix("/api").Subrouter()
	apiRouter.HandleFunc("/spammers", apiHandler.GetSpammerList).Methods("GET")
	apiRouter.HandleFunc("/spammers/events", apiHandler.StreamSpammerEvents).Methods("GET")
	apiRouter.HandleFunc("/scenarios", apiHandler.GetScenarios).Methods("GET")
	apiRouter.HandleFunc("/scenarios/{name}/config", apiHandler.GetScenarioConfig).Methods("GET")
	apiRouter.HandleFunc("/version", apiHandler.GetVersion).Methods("GET")
	apiRouter.HandleFunc("/spammer", apiHandler.CreateSpammer).Methods("POST")
	apiRouter.HandleFunc("/spammer/{id}/start", apiHandler.StartSpammer).Methods("POST")
	apiRouter.HandleFunc("/spammer/{id}/pause", apiHandler.PauseSpammer).Methods("POST")
	apiRouter.HandleFunc("/spammer/{id}/reclaim", apiHandler.ReclaimFunds).Methods("POST")
	apiRouter.HandleFunc("/spammer/{id}", apiHandler.DeleteSpammer).Methods("DELETE")
	apiRouter.HandleFunc("/spammer/{id}/logs", apiHandler.GetSpammerLogs).Methods("GET")
	apiRouter.HandleFunc("/spammer/{id}", apiHandler.GetSpammerDetails).Methods("GET")
	apiRouter.HandleFunc("/spammer/{id}", apiHandler.UpdateSpammer).Methods("PUT")
	apiRouter.HandleFunc("/spammer/{id}/logs/stream", apiHandler.StreamSpammerLogs).Methods("GET")
	apiRouter.HandleFunc("/spammer/{id}/effective-config", apiHandler.GetEffectiveConfig).Methods("GET")
	apiRouter.HandleFunc("/spammer/{id}/group", apiHandler.SetSpammerGroup).Methods("PUT")
	apiRouter.HandleFunc("/spammer/{id}/group", apiHandler.RemoveSpammerGroup).Methods("DELETE")
	apiRouter.HandleFunc("/spammer-group", apiHandler.CreateSpammerGroup).Methods("POST")
	apiRouter.HandleFunc("/spammer-group/{id}", apiHandler.UpdateSpammerGroup).Methods("PUT")
	apiRouter.HandleFunc("/spammer-group/{id}/members/order", apiHandler.ReorderGroupMembers).Methods("PUT")
	apiRouter.HandleFunc("/spammers/export", apiHandler.ExportSpammers).Methods("POST")
	apiRouter.HandleFunc("/spammers/import", apiHandler.ImportSpammers).Methods("POST")
	apiRouter.HandleFunc("/spammers/library", apiHandler.GetSpammerLibraryIndex).Methods("GET")
	apiRouter.HandleFunc("/clients", apiHandler.GetClients).Methods("GET")
	apiRouter.HandleFunc("/client/{index}/group", apiHandler.UpdateClientGroup).Methods("PUT")
	apiRouter.HandleFunc("/client/{index}/enabled", apiHandler.UpdateClientEnabled).Methods("PUT")
	apiRouter.HandleFunc("/client/{index}/name", apiHandler.UpdateClientName).Methods("PUT")
	apiRouter.HandleFunc("/client/{index}/type", apiHandler.UpdateClientType).Methods("PUT")
	apiRouter.HandleFunc("/pending-transactions", apiHandler.GetPendingTransactions).Methods("GET")
	apiRouter.HandleFunc("/root-wallet/send-transaction", apiHandler.SendTransaction).Methods("POST")

	// Plugin routes
	if !config.DisablePluginAPI {
		apiRouter.HandleFunc("/plugins", apiHandler.GetPlugins).Methods("GET")
		apiRouter.HandleFunc("/plugins", apiHandler.RegisterPlugin).Methods("POST")
		apiRouter.HandleFunc("/plugins/{name}", apiHandler.GetPlugin).Methods("GET")
		apiRouter.HandleFunc("/plugins/{name}", apiHandler.DeletePlugin).Methods("DELETE")
		apiRouter.HandleFunc("/plugins/{name}/reload", apiHandler.ReloadPlugin).Methods("POST")
	}

	// Graphs routes (only if tx metrics are enabled)
	if !config.DisableTxMetrics {
		apiRouter.HandleFunc("/graphs/dashboard", apiHandler.GetGraphsDashboard).Methods("GET")
		apiRouter.HandleFunc("/graphs/spammer/{id}/timeseries", apiHandler.GetSpammerTimeSeries).Methods("GET")
		apiRouter.HandleFunc("/graphs/stream", apiHandler.StreamGraphs).Methods("GET")
	}

	// Audit log routes
	if !config.DisableAuditLogs {
		apiRouter.HandleFunc("/audit-logs", apiHandler.GetAuditLogs).Methods("GET")
		apiRouter.HandleFunc("/audit-logs/{id}", apiHandler.GetAuditLog).Methods("GET")
		apiRouter.HandleFunc("/audit-logs/stats", apiHandler.GetAuditLogStats).Methods("GET")
	}
}
