package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	"github.com/ethpandaops/spamoor/daemon/configs"
	"github.com/ethpandaops/spamoor/plugin"
	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/scenarios"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/utils"
)

// RunSpammer represents a spammer instance for the run command
type RunSpammer struct {
	config     configs.SpammerConfig
	ctx        context.Context
	scenario   scenario.Scenario
	walletPool *spamoor.WalletPool
	logger     *logrus.Entry
}

// RunCommand handles the run subcommand
func RunCommand(args []string) {
	cliArgs := CliArgs{}
	var selectedSpammers []int

	flags := pflag.NewFlagSet("run", pflag.ExitOnError)
	flags.BoolVarP(&cliArgs.verbose, "verbose", "v", false, "Run with verbose output")
	flags.BoolVar(&cliArgs.trace, "trace", false, "Run with tracing output")
	flags.StringArrayVarP(&cliArgs.rpchosts, "rpchost", "h", []string{}, "The RPC host to send transactions to.")
	flags.StringVar(&cliArgs.rpchostsFile, "rpchost-file", "", "File with a list of RPC hosts to send transactions to.")
	flags.StringVarP(&cliArgs.privkey, "privkey", "p", "", "The private key of the wallet to send funds from.")
	flags.IntSliceVarP(&selectedSpammers, "spammers", "s", []int{}, "Indexes of spammers to run (0-based). If not specified, runs all spammers.")
	flags.DurationVar(&cliArgs.slotDuration, "slot-duration", 12*time.Second, "Duration of a slot/block for rate limiting (e.g., '12s', '250ms'). Use sub-second values for L2 chains.")
	flags.StringArrayVar(&cliArgs.plugins, "plugin", []string{}, "Plugin tar.gz files to load (can be specified multiple times).")

	flags.Parse(args)

	if flags.NArg() < 1 {
		fmt.Fprintf(os.Stderr, "Error: missing YAML file path\n")
		fmt.Fprintf(os.Stderr, "Usage: spamoor run <yaml-file> [options]\n")
		os.Exit(1)
	}

	yamlFile := flags.Args()[0]

	// Set log level
	if cliArgs.trace {
		logrus.SetLevel(logrus.TraceLevel)
	} else if cliArgs.verbose {
		logrus.SetLevel(logrus.DebugLevel)
	}

	// Initialize logger
	logger := logrus.StandardLogger()
	logger.WithFields(logrus.Fields{
		"version":   utils.GetBuildVersion(),
		"buildtime": utils.BuildTime,
	}).Infof("starting spamoor run command")

	// Initialize registries
	pluginRegistry, scenarioRegistry := scenarios.InitRegistries()

	// Load plugins if specified
	if len(cliArgs.plugins) > 0 {
		pluginLoader := plugin.NewPluginLoader(logger, pluginRegistry, scenarioRegistry)
		defer pluginLoader.Shutdown()

		for _, pluginPath := range cliArgs.plugins {
			var loaded *plugin.LoadedPlugin
			var err error

			// Detect source type and load accordingly
			if isURL(pluginPath) {
				loaded, err = pluginLoader.LoadFromURL(pluginPath)
			} else if isDirectory(pluginPath) {
				loaded, err = pluginLoader.LoadFromLocalPath(pluginPath)
			} else {
				loaded, err = pluginLoader.LoadFromFile(pluginPath)
			}

			if err != nil {
				logger.WithError(err).Fatalf("failed to load plugin: %s", pluginPath)
			}

			// Register plugin scenarios
			err = pluginLoader.RegisterPluginScenarios(loaded)
			if err != nil {
				logger.WithError(err).Fatalf("failed to register plugin scenarios: %s", pluginPath)
			}
		}
	}

	// Create context
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt)
	go func() {
		<-sigChan
		logger.Info("Received interrupt signal, shutting down...")
		cancel()
	}()

	// Initialize client pool
	rpcHosts := []string{}
	for _, rpcHost := range cliArgs.rpchosts {
		if rpcHost != "" {
			rpcHosts = append(rpcHosts, rpcHost)
		}
	}

	if cliArgs.rpchostsFile != "" {
		fileLines, err := utils.ReadFileLinesTrimmed(cliArgs.rpchostsFile)
		if err != nil {
			logger.WithError(err).Fatal("Failed to read RPC hosts file")
		}
		rpcHosts = append(rpcHosts, fileLines...)
	}

	if len(rpcHosts) == 0 {
		logger.Fatal("No RPC hosts specified")
	}

	clientPool := spamoor.NewClientPool(ctx, logger.WithField("module", "clientpool"))

	clientOptions := []*spamoor.ClientOptions{}
	for _, rpcHost := range rpcHosts {
		clientOptions = append(clientOptions, &spamoor.ClientOptions{
			RpcHost: rpcHost,
		})
	}

	err := clientPool.InitClients(clientOptions)
	if err != nil {
		panic(fmt.Errorf("failed to init clients: %v", err))
	}

	err = clientPool.PrepareClients()
	if err != nil {
		logger.WithError(err).Fatal("Failed to prepare clients")
	}

	// Load and parse YAML file using scenario config logic
	spammerConfigs, err := configs.ResolveConfigImports(yamlFile, "", make(map[string]bool))
	if err != nil {
		logger.WithError(err).Fatal("Failed to load spammer configurations")
	}

	if len(spammerConfigs) == 0 {
		logger.Fatal("No spammer configurations found in YAML file")
	}

	// Validate configurations
	for i, config := range spammerConfigs {
		if config.Scenario == "" {
			logger.Fatalf("Spammer %d: missing scenario", i)
		}

		// Group rows use the reserved sentinel name and are not real scenarios.
		if config.Scenario != scenario.GroupScenarioName {
			sc := scenarios.GetScenario(config.Scenario)
			if sc == nil {
				logger.Fatalf("Spammer %d: unknown scenario '%s'", i, config.Scenario)
			}
		}

		if config.Name == "" {
			config.Name = fmt.Sprintf("Spammer %d", i+1)
			spammerConfigs[i] = config
		}
	}

	// Resolve spammer groups in-process: group entries are removed and each member's
	// config gets the group overlay plus (in shared mode) the weight-based throughput/
	// count split and derived max_wallets — matching the daemon's behaviour.
	resolvedConfigs, err := configs.ResolveRunConfigs(spammerConfigs, scenarios.GetScenario)
	if err != nil {
		logger.WithError(err).Fatal("Failed to resolve spammer configurations")
	}
	if len(resolvedConfigs) == 0 {
		logger.Fatal("No runnable spammer configurations found in YAML file")
	}

	// Filter spammers if specified (indexes refer to the runnable list after groups
	// have been expanded into their members).
	var configsToRun []configs.ResolvedRunConfig
	if len(selectedSpammers) > 0 {
		for _, idx := range selectedSpammers {
			if idx < 0 || idx >= len(resolvedConfigs) {
				logger.Fatalf("Invalid spammer index %d (valid range: 0-%d)", idx, len(resolvedConfigs)-1)
			}
			configsToRun = append(configsToRun, resolvedConfigs[idx])
		}
	} else {
		configsToRun = resolvedConfigs
	}

	logger.Infof("Preparing to run %d spammer(s)", len(configsToRun))

	// Initialize transaction pool
	txpool := spamoor.NewTxPool(&spamoor.TxPoolOptions{
		Context:      ctx,
		Logger:       logger.WithField("module", "txpool"),
		ClientPool:   clientPool,
		ChainId:      clientPool.GetChainId(),
		SlotDuration: cliArgs.slotDuration,
	})

	// Initialize root wallet
	rootWallet, err := spamoor.InitRootWallet(ctx, cliArgs.privkey, clientPool, txpool, logger)
	if err != nil {
		logger.WithError(err).Fatal("Failed to init root wallet")
	}
	defer rootWallet.Shutdown()

	// Create and initialize spammers
	spammers := make([]*RunSpammer, len(configsToRun))
	for i, rc := range configsToRun {
		spammer, err := createSpammer(ctx, rc.Config, rc.ConfigYAML, rootWallet, clientPool, txpool, logger, i)
		if err != nil {
			logger.WithError(err).Fatalf("Failed to create spammer %d (%s)", i, rc.Config.Name)
		}
		spammers[i] = spammer
	}

	// Prepare all wallet pools
	logger.Info("Preparing wallets for all spammers...")
	var wg sync.WaitGroup
	for i, spammer := range spammers {
		wg.Add(1)
		go func(idx int, s *RunSpammer) {
			defer wg.Done()
			err := s.walletPool.PrepareWallets()
			if err != nil {
				logger.WithError(err).Fatalf("Failed to prepare wallets for spammer %d (%s)", idx, s.config.Name)
			}
			logger.Infof("Wallets prepared for spammer %d (%s)", idx, s.config.Name)
		}(i, spammer)
	}
	wg.Wait()

	// Run all spammers concurrently
	logger.Info("Starting all spammers...")
	errChan := make(chan error, len(spammers))

	for i, spammer := range spammers {
		wg.Add(1)
		go func(idx int, s *RunSpammer) {
			defer wg.Done()
			logger.Infof("Starting spammer %d: %s (%s)", idx, s.config.Name, s.config.Scenario)
			err := s.scenario.Run(s.ctx)
			if err != nil {
				errChan <- fmt.Errorf("spammer %d (%s) failed: %w", idx, s.config.Name, err)
			}
		}(i, spammer)
	}

	// Wait for context cancellation or errors
	go func() {
		wg.Wait()
		close(errChan)
	}()

	// Monitor for errors
	for err := range errChan {
		if err != nil {
			logger.WithError(err).Error("Spammer error")
		}
	}

	logger.Info("All spammers completed")
}

// createSpammer creates and initializes a spammer instance. configYAML is the fully
// resolved config (defaults merged, plus group overlay/split for group members) and is
// used verbatim; the sparse config.Config is still passed through as the global config.
func createSpammer(ctx context.Context, config configs.SpammerConfig, configYAML string, rootWallet *spamoor.RootWallet,
	clientPool *spamoor.ClientPool, txpool *spamoor.TxPool, logger *logrus.Logger, index int) (*RunSpammer, error) {

	// Get scenario entry
	entry := scenarios.GetScenarioEntry(config.Scenario)
	if entry == nil {
		return nil, fmt.Errorf("unknown scenario: %s", config.Scenario)
	}
	descriptor := entry.Descriptor

	// Create logger for this spammer
	spammerLogger := logger.WithFields(logrus.Fields{
		"spammer":  index,
		"scenario": config.Scenario,
		"name":     config.Name,
	})

	// Create scenario instance
	scenarioInstance := descriptor.NewScenario(spammerLogger)
	if scenarioInstance == nil {
		return nil, fmt.Errorf("failed to create scenario instance")
	}

	// Create wallet pool for this spammer
	ctx = spamoor.WithWalletPoolScope(ctx)
	walletPool := spamoor.NewWalletPool(ctx, spammerLogger.WithField("module", "walletpool"),
		rootWallet, clientPool, txpool)

	// Initialize scenario
	if err := scenarioInstance.Init(&scenario.Options{
		WalletPool: walletPool,
		Config:     configYAML,
		GlobalCfg:  configs.NodeToMap(&config.Config),
		PluginPath: pluginPathForEntry(entry),
	}); err != nil {
		return nil, fmt.Errorf("failed to initialize scenario: %w", err)
	}

	// Load config to wallet pool
	if err := walletPool.LoadConfig(configYAML); err != nil {
		return nil, fmt.Errorf("failed to load wallet config: %w", err)
	}

	return &RunSpammer{
		ctx:        ctx,
		config:     config,
		scenario:   scenarioInstance,
		walletPool: walletPool,
		logger:     spammerLogger,
	}, nil
}

// pluginPathForEntry returns the extracted plugin directory for plugin-backed scenarios,
// or empty string for native scenarios.
func pluginPathForEntry(entry *scenario.ScenarioEntry) string {
	if entry == nil || entry.Plugin == nil {
		return ""
	}

	if loadedPlugin, ok := entry.Plugin.(*plugin.LoadedPlugin); ok && loadedPlugin != nil {
		return loadedPlugin.PluginPath
	}

	return ""
}

// isURL checks if the given path is a URL.
func isURL(path string) bool {
	return len(path) > 7 && (path[:7] == "http://" || path[:8] == "https://")
}

// isDirectory checks if the given path is an existing directory.
func isDirectory(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}

	return info.IsDir()
}
