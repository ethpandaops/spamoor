package plugin

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
)

// createTestRegistries creates plugin and scenario registries for testing.
func createTestRegistries() (*PluginRegistry, *scenario.Registry) {
	pluginRegistry := NewPluginRegistry()
	scenarioRegistry := scenario.NewRegistry(nil)

	return pluginRegistry, scenarioRegistry
}

// buildTarGz creates a gzip-compressed tar archive from a map of relative path -> file contents.
func buildTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		content := []byte(files[name])
		hdr := &tar.Header{
			Name:     name,
			Mode:     0644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if strings.HasSuffix(name, "/") {
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = 0755
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("failed to write tar header %s: %v", name, err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write(content); err != nil {
				t.Fatalf("failed to write tar content %s: %v", name, err)
			}
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatalf("failed to close tar writer: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("failed to close gzip writer: %v", err)
	}

	return buf.Bytes()
}

func minimalPluginSource(pkgName, pluginName, scenarioName string) string {
	return fmt.Sprintf(`package %s

import (
	"context"

	"github.com/ethpandaops/spamoor/scenario"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
)

type testScenario struct {
	flagVal string
}

func (s *testScenario) Flags(flags *pflag.FlagSet) error {
	flags.StringVar(&s.flagVal, "test-flag", "default", "test flag")
	return nil
}

func (s *testScenario) Init(options *scenario.Options) error {
	return nil
}

func (s *testScenario) Run(ctx context.Context) error {
	return nil
}

var scenarioDesc = scenario.Descriptor{
	Name:        %q,
	Description: "Test scenario",
	NewScenario: func(logger logrus.FieldLogger) scenario.Scenario {
		return &testScenario{}
	},
}

var PluginDescriptor = scenario.PluginDescriptor{
	Name:        %q,
	Description: "Test plugin",
	Categories: []*scenario.Category{
		{
			Name:        "Test",
			Description: "Test category",
			Descriptors: []*scenario.Descriptor{&scenarioDesc},
		},
	},
}
`, pkgName, scenarioName, pluginName)
}

func TestNewPluginLoader(t *testing.T) {
	logger := logrus.New()
	pluginRegistry, scenarioRegistry := createTestRegistries()
	loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

	if loader == nil {
		t.Fatal("NewPluginLoader returned nil")
	}
	if loader.httpClient == nil || loader.httpClient.Timeout <= 0 {
		t.Fatal("NewPluginLoader should initialize httpClient with a non-zero timeout")
	}
}

func TestLoadFromLocalPath(t *testing.T) {
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "local-test-plugin")
	if err := os.MkdirAll(pluginDir, 0755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	src := minimalPluginSource("localtestplugin", "local-test-plugin", "local-test-scenario")
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.go"), []byte(src), 0644); err != nil {
		t.Fatalf("write plugin.go failed: %v", err)
	}

	logger := logrus.New()
	pluginRegistry, scenarioRegistry := createTestRegistries()
	loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

	loaded, err := loader.LoadFromLocalPath(pluginDir)
	if err != nil {
		t.Fatalf("LoadFromLocalPath failed: %v", err)
	}
	defer loader.CleanupPlugin(loaded)

	if loaded.SourceType != PluginSourceLocal {
		t.Errorf("SourceType = %v, want %v", loaded.SourceType, PluginSourceLocal)
	}
	if loaded.Descriptor.Name != "local-test-plugin" {
		t.Errorf("Descriptor.Name = %q, want %q", loaded.Descriptor.Name, "local-test-plugin")
	}

	allScenarios := loaded.Descriptor.GetAllScenarios()
	if len(allScenarios) != 1 || allScenarios[0].Name != "local-test-scenario" {
		t.Fatalf("unexpected scenarios: %+v", allScenarios)
	}

	inst := allScenarios[0].NewScenario(logger)
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	if err := inst.Flags(fs); err != nil {
		t.Fatalf("Flags() failed: %v", err)
	}
	if fs.Lookup("test-flag") == nil {
		t.Error("expected --test-flag to be registered")
	}
}

func TestLoadFromFileBytesAndReader(t *testing.T) {
	archive := buildTarGz(t, map[string]string{
		"plugin.yaml": "name: test-plugin\nbuild_time: \"2025-01-01T00:00:00Z\"\ngit_version: \"abc123\"\n",
		"plugin.go":   minimalPluginSource("testplugin", "test-plugin", "archive-scenario"),
	})

	archivePath := filepath.Join(t.TempDir(), "test-plugin.tar.gz")
	if err := os.WriteFile(archivePath, archive, 0644); err != nil {
		t.Fatalf("write archive failed: %v", err)
	}

	logger := logrus.New()

	t.Run("LoadFromFile", func(t *testing.T) {
		pluginRegistry, scenarioRegistry := createTestRegistries()
		loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

		loaded, err := loader.LoadFromFile(archivePath)
		if err != nil {
			t.Fatalf("LoadFromFile failed: %v", err)
		}
		defer loader.CleanupPlugin(loaded)

		if loaded.SourceType != PluginSourceFile {
			t.Errorf("SourceType = %v, want %v", loaded.SourceType, PluginSourceFile)
		}
		if loaded.Descriptor.Name != "test-plugin" {
			t.Errorf("Descriptor.Name = %q, want %q", loaded.Descriptor.Name, "test-plugin")
		}
		if loaded.Metadata.GitVersion != "abc123" {
			t.Errorf("Metadata.GitVersion = %q, want %q", loaded.Metadata.GitVersion, "abc123")
		}
	})

	t.Run("LoadFromBytes", func(t *testing.T) {
		pluginRegistry, scenarioRegistry := createTestRegistries()
		loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

		loaded, err := loader.LoadFromBytes(archive, true)
		if err != nil {
			t.Fatalf("LoadFromBytes failed: %v", err)
		}
		defer loader.CleanupPlugin(loaded)

		if loaded.SourceType != PluginSourceBytes {
			t.Errorf("SourceType = %v, want %v", loaded.SourceType, PluginSourceBytes)
		}
		if loaded.Descriptor.Name != "test-plugin" {
			t.Errorf("Descriptor.Name = %q, want %q", loaded.Descriptor.Name, "test-plugin")
		}
	})

	t.Run("LoadFromReader", func(t *testing.T) {
		pluginRegistry, scenarioRegistry := createTestRegistries()
		loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

		loaded, err := loader.LoadFromReader(bytes.NewReader(archive), true)
		if err != nil {
			t.Fatalf("LoadFromReader failed: %v", err)
		}
		defer loader.CleanupPlugin(loaded)

		if loaded.Descriptor.Name != "test-plugin" {
			t.Errorf("Descriptor.Name = %q, want %q", loaded.Descriptor.Name, "test-plugin")
		}
	})
}

func TestLoadFromPrefixedArchiveAndURL(t *testing.T) {
	// Mimic a GitHub archive URL tarball where all files sit under "<repo>-<ref>/".
	archive := buildTarGz(t, map[string]string{
		"my-repo-main/":               "",
		"my-repo-main/plugin.yaml":    "name: github-plugin\nbuild_time: \"2025-01-01T00:00:00Z\"\ngit_version: \"main\"\n",
		"my-repo-main/plugin.go":      minimalPluginSource("githubplugin", "github-plugin", "github-scenario"),
		"my-repo-main/assets/msg.txt": "hello from archive\n",
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archive)
	}))
	defer srv.Close()

	logger := logrus.New()
	pluginRegistry, scenarioRegistry := createTestRegistries()
	loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

	loaded, err := loader.LoadFromURL(srv.URL + "/my-repo-main.tar.gz")
	if err != nil {
		t.Fatalf("LoadFromURL failed for prefixed archive: %v", err)
	}
	defer loader.CleanupPlugin(loaded)

	if loaded.SourceType != PluginSourceURL {
		t.Errorf("SourceType = %v, want %v", loaded.SourceType, PluginSourceURL)
	}
	if loaded.Descriptor.Name != "github-plugin" {
		t.Errorf("Descriptor.Name = %q, want %q", loaded.Descriptor.Name, "github-plugin")
	}

	// Verify the wrapper directory was stripped when extracting assets.
	assetBytes, err := os.ReadFile(filepath.Join(loaded.PluginPath, "assets", "msg.txt"))
	if err != nil {
		t.Fatalf("expected stripped asset at PluginPath/assets/msg.txt: %v", err)
	}
	if string(assetBytes) != "hello from archive\n" {
		t.Errorf("asset contents = %q, want %q", string(assetBytes), "hello from archive\n")
	}
}

func TestLoadPluginWithGoModModule(t *testing.T) {
	const customModule = "github.com/example/custom-standalone-plugin"

	subPkgSrc := `package helper

func ScenarioName() string {
	return "standalone-scenario"
}
`
	rootPkgSrc := fmt.Sprintf(`package standalone

import (
	"context"

	"%s/helper"
	"github.com/ethpandaops/spamoor/scenario"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
)

type noopScenario struct{}

func (s *noopScenario) Flags(flags *pflag.FlagSet) error { return nil }
func (s *noopScenario) Init(options *scenario.Options) error { return nil }
func (s *noopScenario) Run(ctx context.Context) error { return nil }

var PluginDescriptor = scenario.PluginDescriptor{
	Name:        "custom-standalone",
	Description: "Standalone module plugin",
	Categories: []*scenario.Category{
		{
			Name: "Custom",
			Descriptors: []*scenario.Descriptor{
				{
					Name:        helper.ScenarioName(),
					Description: "Scenario from standalone go.mod module",
					NewScenario: func(logger logrus.FieldLogger) scenario.Scenario {
						return &noopScenario{}
					},
				},
			},
		},
	},
}
`, customModule)

	goModSrc := "module " + customModule + "\n\ngo 1.24\n"

	logger := logrus.New()

	t.Run("archive with go.mod and GitHub prefix", func(t *testing.T) {
		archive := buildTarGz(t, map[string]string{
			"custom-repo-v1/":                 "",
			"custom-repo-v1/plugin.yaml":      "name: custom-standalone\n",
			"custom-repo-v1/go.mod":           goModSrc,
			"custom-repo-v1/plugin.go":        rootPkgSrc,
			"custom-repo-v1/helper/helper.go": subPkgSrc,
		})

		pluginRegistry, scenarioRegistry := createTestRegistries()
		loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

		loaded, err := loader.LoadFromBytes(archive, true)
		if err != nil {
			t.Fatalf("LoadFromBytes with go.mod failed: %v", err)
		}
		defer loader.CleanupPlugin(loaded)

		if !strings.HasSuffix(filepath.ToSlash(loaded.PluginPath), "/src/"+customModule) {
			t.Errorf("PluginPath = %q, want suffix /src/%s", loaded.PluginPath, customModule)
		}

		scenarios := loaded.Descriptor.GetAllScenarios()
		if len(scenarios) != 1 || scenarios[0].Name != "standalone-scenario" {
			t.Fatalf("unexpected scenarios: %+v", scenarios)
		}
	})

	t.Run("local directory with go.mod", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "custom-standalone")
		if err := os.MkdirAll(filepath.Join(dir, "helper"), 0755); err != nil {
			t.Fatalf("mkdir failed: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goModSrc), 0644); err != nil {
			t.Fatalf("write go.mod failed: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "plugin.go"), []byte(rootPkgSrc), 0644); err != nil {
			t.Fatalf("write plugin.go failed: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "helper", "helper.go"), []byte(subPkgSrc), 0644); err != nil {
			t.Fatalf("write helper.go failed: %v", err)
		}

		pluginRegistry, scenarioRegistry := createTestRegistries()
		loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

		loaded, err := loader.LoadFromLocalPath(dir)
		if err != nil {
			t.Fatalf("LoadFromLocalPath with go.mod failed: %v", err)
		}
		defer loader.CleanupPlugin(loaded)

		if !strings.HasSuffix(filepath.ToSlash(loaded.PluginPath), "/src/"+customModule) {
			t.Errorf("PluginPath = %q, want suffix /src/%s", loaded.PluginPath, customModule)
		}
	})

	t.Run("plugin.yaml module override", func(t *testing.T) {
		archive := buildTarGz(t, map[string]string{
			"plugin.yaml":      "name: custom-standalone\nmodule: " + customModule + "\n",
			"plugin.go":        rootPkgSrc,
			"helper/helper.go": subPkgSrc,
		})

		pluginRegistry, scenarioRegistry := createTestRegistries()
		loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

		loaded, err := loader.LoadFromBytes(archive, true)
		if err != nil {
			t.Fatalf("LoadFromBytes with plugin.yaml module failed: %v", err)
		}
		defer loader.CleanupPlugin(loaded)

		if !strings.HasSuffix(filepath.ToSlash(loaded.PluginPath), "/src/"+customModule) {
			t.Errorf("PluginPath = %q, want suffix /src/%s", loaded.PluginPath, customModule)
		}
	})
}

func TestPluginUsesGeasAndRPCErrorCode(t *testing.T) {
	pluginSrc := `package helpersplugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethpandaops/spamoor/scenario"
	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/utils"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
)

type helpersScenario struct {
	pluginPath string
}

func (s *helpersScenario) Flags(flags *pflag.FlagSet) error { return nil }

func (s *helpersScenario) Init(options *scenario.Options) error {
	s.pluginPath = options.PluginPath

	raw, err := os.ReadFile(filepath.Join(s.pluginPath, "contract.geas"))
	if err != nil {
		return err
	}

	code, err := utils.CompileGeas(string(raw))
	if err != nil {
		return err
	}

	if !bytes.Equal(code, []byte{0x5f, 0x00}) {
		return fmt.Errorf("unexpected bytecode: %x", code)
	}

	if code, ok := spamoor.RPCErrorCode(errors.New("plain")); ok || code != 0 {
		return fmt.Errorf("expected non-RPC error to return (0, false), got (%d, %v)", code, ok)
	}

	// Verify rpc package symbol availability.
	var _ rpc.BlockNumber = rpc.LatestBlockNumber

	return nil
}

func (s *helpersScenario) Run(ctx context.Context) error { return nil }

var PluginDescriptor = scenario.PluginDescriptor{
	Name:        "helpers-plugin",
	Description: "Exercises utils.CompileGeas, spamoor.RPCErrorCode, and rpc symbols",
	Categories: []*scenario.Category{
		{
			Name: "Test",
			Descriptors: []*scenario.Descriptor{
				{
					Name:        "helpers-scenario",
					Description: "Helpers verification scenario",
					NewScenario: func(logger logrus.FieldLogger) scenario.Scenario {
						return &helpersScenario{}
					},
				},
			},
		},
	},
}
`

	archive := buildTarGz(t, map[string]string{
		"plugin.yaml":   "name: helpers-plugin\n",
		"plugin.go":     pluginSrc,
		"contract.geas": "push0\nstop\n",
	})

	logger := logrus.New()
	pluginRegistry, scenarioRegistry := createTestRegistries()
	loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

	loaded, err := loader.LoadFromBytes(archive, true)
	if err != nil {
		t.Fatalf("failed to load helpers plugin: %v", err)
	}
	defer loader.CleanupPlugin(loaded)

	scenarios := loaded.Descriptor.GetAllScenarios()
	if len(scenarios) != 1 {
		t.Fatalf("expected 1 scenario, got %d", len(scenarios))
	}

	inst := scenarios[0].NewScenario(logger)
	if err := inst.Init(&scenario.Options{PluginPath: loaded.PluginPath}); err != nil {
		t.Fatalf("helpers scenario Init failed: %v", err)
	}
	if err := inst.Run(context.Background()); err != nil {
		t.Fatalf("helpers scenario Run failed: %v", err)
	}
}

func TestExtractTarZipSlip(t *testing.T) {
	logger := logrus.New()
	pluginRegistry, scenarioRegistry := createTestRegistries()
	loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

	parentDir := t.TempDir()
	destDir := filepath.Join(parentDir, "plugin")

	cases := []struct {
		name      string
		entryPath string
	}{
		{name: "parent escape", entryPath: "../../evil.txt"},
		{name: "sibling prefix collision", entryPath: "../plugin-evil/pwned.txt"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			body := []byte("evil")
			if err := tw.WriteHeader(&tar.Header{
				Name:     tc.entryPath,
				Mode:     0644,
				Size:     int64(len(body)),
				Typeflag: tar.TypeReg,
			}); err != nil {
				t.Fatalf("WriteHeader failed: %v", err)
			}
			if _, err := tw.Write(body); err != nil {
				t.Fatalf("Write failed: %v", err)
			}
			if err := tw.Close(); err != nil {
				t.Fatalf("Close failed: %v", err)
			}

			err := loader.extractTar(&buf, destDir, "")
			if err == nil {
				t.Fatalf("extractTar accepted malicious path %q", tc.entryPath)
			}
			if _, statErr := os.Stat(filepath.Join(parentDir, "plugin-evil", "pwned.txt")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("malicious file was created outside destDir")
			}
		})
	}
}

func TestResolveWithinDirZipSlip(t *testing.T) {
	parentDir := t.TempDir()
	destDir := filepath.Join(parentDir, "plugin")

	rejected := []struct {
		name    string
		relPath string
	}{
		{name: "parent directory", relPath: ".."},
		{name: "parent escape", relPath: "../../evil.txt"},
		{name: "sibling prefix collision", relPath: "../plugin-evil/pwned.txt"},
		{name: "nested escape to sibling prefix", relPath: "sub/../../plugin-evil/pwned.txt"},
	}

	for _, tc := range rejected {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			if got, err := resolveWithinDir(destDir, tc.relPath); err == nil {
				t.Fatalf("resolveWithinDir(%q, %q) = %q, want error", destDir, tc.relPath, got)
			}
		})
	}

	accepted := []struct {
		name    string
		relPath string
		want    string
	}{
		{name: "dest root", relPath: ".", want: filepath.Clean(destDir)},
		{name: "root file", relPath: "plugin.go", want: filepath.Join(destDir, "plugin.go")},
		{name: "nested file", relPath: "sub/scenario.go", want: filepath.Join(destDir, "sub", "scenario.go")},
		{name: "subdir sharing sibling prefix name", relPath: "plugin-evil/ok.go", want: filepath.Join(destDir, "plugin-evil", "ok.go")},
	}

	for _, tc := range accepted {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			got, err := resolveWithinDir(destDir, tc.relPath)
			if err != nil {
				t.Fatalf("resolveWithinDir(%q, %q) failed: %v", destDir, tc.relPath, err)
			}
			if got != tc.want {
				t.Fatalf("resolveWithinDir(%q, %q) = %q, want %q", destDir, tc.relPath, got, tc.want)
			}
		})
	}
}

func TestMissingPluginYAML(t *testing.T) {
	archive := buildTarGz(t, map[string]string{
		"plugin.go": "package testplugin\nvar Test = 1\n",
	})

	logger := logrus.New()
	logger.SetLevel(logrus.WarnLevel)
	pluginRegistry, scenarioRegistry := createTestRegistries()
	loader := NewPluginLoader(logger, pluginRegistry, scenarioRegistry)

	_, err := loader.LoadFromBytes(archive, true)
	if err == nil {
		t.Fatal("Expected error when plugin.yaml is missing")
	}

	if !strings.Contains(err.Error(), "plugin.yaml") {
		t.Errorf("Error should mention plugin.yaml, got: %v", err)
	}
}

func TestPluginRegistry(t *testing.T) {
	registry := NewPluginRegistry()

	desc := &scenario.PluginDescriptor{
		Name:        "test-plugin",
		Description: "Test plugin",
	}
	meta := &PluginMetadata{
		Name:       "test-plugin",
		BuildTime:  "2024-01-01T00:00:00Z",
		GitVersion: "abc123",
	}
	plugin := NewLoadedPlugin(desc, meta, "/tmp/test", "/tmp/test/path", PluginSourceFile)

	old := registry.Register(plugin)
	if old != nil {
		t.Error("Expected nil for first registration")
	}

	retrieved := registry.Get("test-plugin")
	if retrieved != plugin {
		t.Error("Get returned wrong plugin")
	}

	all := registry.GetAll()
	if len(all) != 1 {
		t.Errorf("Expected 1 plugin, got %d", len(all))
	}

	removed := registry.Remove("test-plugin")
	if removed != plugin {
		t.Error("Remove returned wrong plugin")
	}

	if registry.Get("test-plugin") != nil {
		t.Error("Plugin should be removed")
	}
}

func TestScenarioRegistry(t *testing.T) {
	registry := scenario.NewRegistry(nil)

	if registry.Get("nonexistent") != nil {
		t.Error("Expected nil for nonexistent scenario")
	}

	if registry.IsNative("foo") {
		t.Error("Empty registry should have no native scenarios")
	}
}

func TestLoadedPluginRefCounting(t *testing.T) {
	desc := &scenario.PluginDescriptor{
		Name: "test",
	}
	meta := &PluginMetadata{
		Name:       "test",
		BuildTime:  "2024-01-01T00:00:00Z",
		GitVersion: "abc123",
	}
	plugin := NewLoadedPlugin(desc, meta, "/tmp/test", "/tmp/test/path", PluginSourceFile)

	if !plugin.CanCleanup() {
		t.Error("Empty plugin should be cleanable")
	}

	plugin.AddScenario("scenario1")
	if plugin.CanCleanup() {
		t.Error("Plugin with scenario should not be cleanable")
	}
	if plugin.GetScenarioCount() != 1 {
		t.Errorf("Expected 1 scenario, got %d", plugin.GetScenarioCount())
	}

	plugin.AddRunning()
	if plugin.GetRunningCount() != 1 {
		t.Errorf("Expected 1 running, got %d", plugin.GetRunningCount())
	}

	plugin.RemoveScenario("scenario1")
	if plugin.CanCleanup() {
		t.Error("Plugin with running spammer should not be cleanable")
	}

	plugin.RemoveRunning()
	if !plugin.CanCleanup() {
		t.Error("Plugin with no scenarios and no running should be cleanable")
	}
}
