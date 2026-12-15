package webui

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"gopkg.in/yaml.v3"

	"github.com/ethpandaops/spamoor/webui/handlers/api"
	"github.com/ethpandaops/spamoor/webui/types"
)

var routeVarPattern = regexp.MustCompile(`\{([^{}:]+):(?:[^{}]|\{[^{}]*\})*\}`)

var openAPIMethods = []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}

func TestOpenAPIRouteCoverage(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "api", "openapi.yaml"))
	if err != nil {
		t.Fatalf("reading api/openapi.yaml: %v", err)
	}

	var spec struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(data, &spec); err != nil {
		t.Fatalf("parsing api/openapi.yaml: %v", err)
	}

	documented := map[string]bool{}
	operationIDs := map[string]string{}
	for _, path := range slices.Sorted(maps.Keys(spec.Paths)) {
		for _, method := range openAPIMethods {
			node, ok := spec.Paths[path][method]
			if !ok {
				continue
			}
			op := strings.ToUpper(method) + " " + path
			documented[op] = true

			var operation struct {
				OperationID string `yaml:"operationId"`
			}
			if err := node.Decode(&operation); err != nil {
				t.Errorf("%s: cannot decode the operation in api/openapi.yaml: %v", op, err)
				continue
			}
			if operation.OperationID == "" {
				t.Errorf("%s has no operationId; add one in api/openapi.yaml", op)
				continue
			}
			if other, dup := operationIDs[operation.OperationID]; dup {
				t.Errorf("%s and %s share the operationId %q; make it unique in api/openapi.yaml", other, op, operation.OperationID)
				continue
			}
			operationIDs[operation.OperationID] = op
		}
	}

	router := mux.NewRouter()
	registerAPIRoutes(router, api.NewAPIHandler(nil, nil), &types.FrontendConfig{})

	registered := map[string]bool{}
	err = router.Walk(func(route *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		if route.GetHandler() == nil {
			return nil
		}
		template, err := route.GetPathTemplate()
		if err != nil {
			return err
		}
		path := routeVarPattern.ReplaceAllString(template, "{$1}")
		methods, err := route.GetMethods()
		if err != nil {
			t.Errorf("route %s accepts any method; restrict it with Methods() and document it in api/openapi.yaml", path)
			return nil
		}
		for _, method := range methods {
			registered[strings.ToUpper(method)+" "+path] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the API routes: %v", err)
	}

	for _, route := range slices.Sorted(maps.Keys(registered)) {
		if !documented[route] {
			t.Errorf("route %s is registered but missing from api/openapi.yaml; document it there", route)
		}
	}
	for _, op := range slices.Sorted(maps.Keys(documented)) {
		if !registered[op] {
			t.Errorf("api/openapi.yaml documents %s, which is not a registered route; update api/openapi.yaml", op)
		}
	}
}
