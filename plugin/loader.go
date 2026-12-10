// Package plugin provides dynamic plugin loading using Yaegi.
package plugin

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethpandaops/spamoor/plugin/symbols"
	"github.com/ethpandaops/spamoor/scenario"
	"github.com/sirupsen/logrus"
	"github.com/traefik/yaegi/interp"
	"github.com/traefik/yaegi/stdlib"
)

const (
	// DefaultPluginModulePrefix is the fallback Go module prefix when a plugin
	// does not declare a module path in plugin.yaml or go.mod.
	DefaultPluginModulePrefix = "github.com/ethpandaops/spamoor/plugins"

	// PluginBasePath is the base path where plugins are mounted in the virtual GOPATH.
	PluginBasePath = "src/" + DefaultPluginModulePrefix

	defaultHTTPTimeout = 30 * time.Second
)

// PluginLoader handles loading plugins from various sources at runtime.
type PluginLoader struct {
	logger           *logrus.Entry
	pluginRegistry   *PluginRegistry
	scenarioRegistry *scenario.Registry
	httpClient       *http.Client
	mu               sync.Mutex
	cleanupFn        func(*LoadedPlugin) // callback for cleanup notifications
}

// NewPluginLoader creates a new plugin loader with the given registries.
func NewPluginLoader(
	logger logrus.FieldLogger,
	pluginRegistry *PluginRegistry,
	scenarioRegistry *scenario.Registry,
) *PluginLoader {
	return &PluginLoader{
		logger:           logger.WithField("component", "plugin-loader"),
		pluginRegistry:   pluginRegistry,
		scenarioRegistry: scenarioRegistry,
		httpClient: &http.Client{
			Timeout: defaultHTTPTimeout,
		},
	}
}

// SetCleanupCallback sets a callback function to be called when a plugin
// may be ready for cleanup (e.g., when a scenario is replaced or unregistered).
func (l *PluginLoader) SetCleanupCallback(fn func(*LoadedPlugin)) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.cleanupFn = fn
}

// LoadFromBytes loads a plugin from tar(.gz) bytes.
// The plugin name is determined from plugin.yaml inside the archive.
// If compressed is true, the data is treated as gzip-compressed.
func (l *PluginLoader) LoadFromBytes(data []byte, compressed bool) (*LoadedPlugin, error) {
	return l.LoadFromReader(bytes.NewReader(data), compressed)
}

// LoadFromFile loads a plugin from a tar(.gz) file path.
// The plugin name is determined from plugin.yaml inside the archive.
// Compression is auto-detected based on the .gz extension.
func (l *PluginLoader) LoadFromFile(filePath string) (*LoadedPlugin, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open plugin file: %w", err)
	}
	defer file.Close()

	// Determine compression from filename
	baseName := filepath.Base(filePath)
	compressed := strings.HasSuffix(baseName, ".gz")

	// Plugin name will be determined from plugin.yaml
	loaded, err := l.LoadFromReader(file, compressed)
	if err != nil {
		return nil, err
	}

	loaded.SourceType = PluginSourceFile

	return loaded, nil
}

// LoadFromReader loads a plugin from a tar(.gz) stream.
// It first extracts and parses plugin.yaml (and optional go.mod) to determine
// the plugin name and Go module path, then extracts the full archive to the
// appropriate directory structure. Archives wrapped in a single top-level
// directory (such as GitHub release/branch tarballs) are unwrapped automatically.
// If compressed is true, the stream is treated as gzip-compressed.
func (l *PluginLoader) LoadFromReader(data io.Reader, compressed bool) (*LoadedPlugin, error) {
	// Read all data into memory so we can inspect headers and metadata first
	allData, err := io.ReadAll(data)
	if err != nil {
		return nil, fmt.Errorf("failed to read plugin data: %w", err)
	}

	// Detect optional single common top-level directory prefix (e.g., GitHub archives)
	stripPrefix, err := detectTarStripPrefix(allData, compressed)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect plugin archive: %w", err)
	}

	// Extract and parse plugin.yaml (and optional go.mod) from the archive
	metadata, goModData, err := l.extractMetadataFromTar(allData, compressed, stripPrefix)
	if err != nil {
		return nil, fmt.Errorf("failed to read plugin metadata: %w", err)
	}

	// Use name from metadata instead of filename
	actualPluginName := metadata.Name

	modulePath, err := resolveModulePath(actualPluginName, metadata, goModData)
	if err != nil {
		return nil, fmt.Errorf("invalid plugin module path: %w", err)
	}

	l.logger.Debugf("loading plugin '%s' (module: %s, build: %s, version: %s)",
		metadata.Name, modulePath, metadata.BuildTime, metadata.GitVersion)

	// Now extract the full archive
	var tarReader io.Reader = bytes.NewReader(allData)

	if compressed {
		gzReader, err := gzip.NewReader(bytes.NewReader(allData))
		if err != nil {
			return nil, fmt.Errorf("failed to create gzip reader: %w", err)
		}
		defer gzReader.Close()

		tarReader = gzReader
	}

	// Create temp directory for this plugin using the resolved module path
	tempDir, pluginPath, err := l.createTempDir(actualPluginName, modulePath)
	if err != nil {
		return nil, fmt.Errorf("failed to create temp directory: %w", err)
	}

	// Extract tar to the plugin path
	err = l.extractTar(tarReader, pluginPath, stripPrefix)
	if err != nil {
		os.RemoveAll(tempDir)
		return nil, fmt.Errorf("failed to extract plugin: %w", err)
	}

	// Load from the temp directory filesystem
	filesys := NewSymlinkFS(tempDir)
	desc, err := l.loadFromFS(actualPluginName, modulePath, filesys)
	if err != nil {
		os.RemoveAll(tempDir)
		return nil, err
	}

	loaded := NewLoadedPlugin(desc, metadata, tempDir, pluginPath, PluginSourceBytes)

	return loaded, nil
}

// cleanTarEntryPath normalizes a tar entry name using forward slashes, strips
// leading "./" or "/", and rejects path traversal segments.
func cleanTarEntryPath(name string) (string, error) {
	clean := path.Clean(strings.ReplaceAll(name, "\\", "/"))
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.TrimPrefix(clean, "/")

	if clean == "" || clean == "." {
		return "", nil
	}

	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("invalid tar path: %s", name)
	}

	return clean, nil
}

// stripTarPrefix removes a detected single top-level directory prefix from a
// cleaned tar entry path. Returns ok=false for the wrapper directory itself.
func stripTarPrefix(cleanPath, stripPrefix string) (string, bool) {
	if stripPrefix == "" {
		return cleanPath, true
	}

	if cleanPath == stripPrefix {
		return "", false
	}

	if rest, ok := strings.CutPrefix(cleanPath, stripPrefix+"/"); ok {
		return rest, true
	}

	return cleanPath, true
}

// detectTarStripPrefix checks whether all files and directories in a tar archive
// sit under a single common top-level directory (such as GitHub's "<repo>-<ref>/"
// archive prefix). Returns the prefix without trailing slash, or empty string if
// files exist at archive root or across multiple top-level directories.
func detectTarStripPrefix(data []byte, compressed bool) (string, error) {
	var tarReader io.Reader = bytes.NewReader(data)

	if compressed {
		gzReader, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return "", fmt.Errorf("failed to create gzip reader: %w", err)
		}
		defer gzReader.Close()

		tarReader = gzReader
	}

	tr := tar.NewReader(tarReader)

	var candidate string
	hasCommonPrefix := true
	hasNestedEntry := false

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}

		if err != nil {
			return "", fmt.Errorf("failed to read tar entry: %w", err)
		}

		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeDir {
			continue
		}

		cleanPath, err := cleanTarEntryPath(header.Name)
		if err != nil {
			return "", err
		}

		if cleanPath == "" {
			continue
		}

		top, _, hasSlash := strings.Cut(cleanPath, "/")
		if !hasSlash && header.Typeflag != tar.TypeDir {
			// A regular file sits directly at the archive root.
			hasCommonPrefix = false
			continue
		}

		if candidate == "" {
			candidate = top
		} else if candidate != top {
			hasCommonPrefix = false
		}

		if hasSlash {
			hasNestedEntry = true
		}
	}

	if hasCommonPrefix && candidate != "" && hasNestedEntry {
		return candidate, nil
	}

	return "", nil
}

// extractMetadataFromTar extracts and parses plugin.yaml (and optional go.mod)
// from a tar archive, stripping stripPrefix when non-empty.
func (l *PluginLoader) extractMetadataFromTar(data []byte, compressed bool, stripPrefix string) (*PluginMetadata, []byte, error) {
	var tarReader io.Reader = bytes.NewReader(data)

	if compressed {
		gzReader, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create gzip reader: %w", err)
		}
		defer gzReader.Close()

		tarReader = gzReader
	}

	tr := tar.NewReader(tarReader)

	var metadata *PluginMetadata
	var goModData []byte

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}

		if err != nil {
			return nil, nil, fmt.Errorf("failed to read tar entry: %w", err)
		}

		if header.Typeflag != tar.TypeReg {
			continue
		}

		cleanPath, err := cleanTarEntryPath(header.Name)
		if err != nil {
			return nil, nil, err
		}

		cleanPath, ok := stripTarPrefix(cleanPath, stripPrefix)
		if !ok || cleanPath == "" {
			continue
		}

		switch cleanPath {
		case PluginMetadataFile:
			content, err := io.ReadAll(tr)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to read %s: %w", PluginMetadataFile, err)
			}

			parsed, err := ParsePluginMetadata(content)
			if err != nil {
				return nil, nil, err
			}

			metadata = parsed
		case "go.mod":
			content, err := io.ReadAll(tr)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to read go.mod: %w", err)
			}

			goModData = content
		}
	}

	if metadata == nil {
		return nil, nil, fmt.Errorf("%s not found in plugin archive (required for tar.gz plugins)", PluginMetadataFile)
	}

	return metadata, goModData, nil
}

// parseGoModModule extracts the module path from a go.mod file's contents.
func parseGoModModule(data []byte) string {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}

		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}

		if rest, ok := strings.CutPrefix(line, "module"); ok && len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
			mod := strings.TrimSpace(rest)
			if unquoted, err := strconv.Unquote(mod); err == nil {
				mod = unquoted
			}

			return strings.TrimSpace(mod)
		}
	}

	return ""
}

// validateModulePath ensures a Go module path is safe to mount under a virtual GOPATH.
func validateModulePath(modulePath string) error {
	if modulePath == "" {
		return fmt.Errorf("module path is empty")
	}

	if strings.ContainsAny(modulePath, "\\ \t\r\n") {
		return fmt.Errorf("module path %q contains invalid characters", modulePath)
	}

	if strings.HasPrefix(modulePath, "/") || strings.HasSuffix(modulePath, "/") {
		return fmt.Errorf("module path %q must not start or end with '/'", modulePath)
	}

	if path.Clean(modulePath) != modulePath {
		return fmt.Errorf("module path %q is not clean", modulePath)
	}

	for _, seg := range strings.Split(modulePath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("module path %q contains invalid segment %q", modulePath, seg)
		}
	}

	return nil
}

// resolveModulePath determines the Go import path to mount a plugin under in Yaegi's
// virtual GOPATH. Precedence: plugin.yaml module field, go.mod module directive, then
// the default github.com/ethpandaops/spamoor/plugins/<pluginName> path.
func resolveModulePath(pluginName string, metadata *PluginMetadata, goModData []byte) (string, error) {
	var modulePath string

	if metadata != nil && strings.TrimSpace(metadata.Module) != "" {
		modulePath = strings.TrimSpace(metadata.Module)
	} else if len(goModData) > 0 {
		modulePath = parseGoModModule(goModData)
	}

	if modulePath == "" {
		modulePath = fmt.Sprintf("%s/%s", DefaultPluginModulePrefix, pluginName)
	}

	if err := validateModulePath(modulePath); err != nil {
		return "", err
	}

	return modulePath, nil
}

// DownloadURL downloads raw plugin archive bytes from a remote URL using the
// loader's timeout-protected HTTP client.
func (l *PluginLoader) DownloadURL(url string) ([]byte, error) {
	httpClient := l.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}

	resp, err := httpClient.Get(url)
	if err != nil {
		return nil, fmt.Errorf("failed to download plugin: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to download plugin: HTTP %d", resp.StatusCode)
	}

	archiveData, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read plugin data: %w", err)
	}

	return archiveData, nil
}

// LoadFromURL loads a plugin from a remote URL (tar.gz).
// The plugin name is determined from plugin.yaml inside the archive.
func (l *PluginLoader) LoadFromURL(url string) (*LoadedPlugin, error) {
	l.logger.Infof("downloading plugin from URL: %s", url)

	archiveData, err := l.DownloadURL(url)
	if err != nil {
		return nil, err
	}

	// Plugin name will be determined from plugin.yaml
	loaded, err := l.LoadFromBytes(archiveData, true)
	if err != nil {
		return nil, err
	}

	loaded.SourceType = PluginSourceURL

	return loaded, nil
}

// LoadFromLocalPath loads a plugin from a local directory path.
// This creates a symlink in the temp directory to the local path.
// Local path plugins use plugin.yaml if present, otherwise the directory name
// and spamoor's build info for version metadata (no plugin.yaml required).
func (l *PluginLoader) LoadFromLocalPath(localPath string) (*LoadedPlugin, error) {
	// Resolve to absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}

	// Check if path exists and is a directory
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to stat path: %w", err)
	}

	if !info.IsDir() {
		return nil, fmt.Errorf("path is not a directory: %s", absPath)
	}

	// Derive plugin name from directory name and default metadata from spamoor build info
	pluginName := filepath.Base(absPath)
	metadata := NewLocalPluginMetadata(pluginName)

	// Load optional plugin.yaml if present in the local directory
	if metaBytes, err := os.ReadFile(filepath.Join(absPath, PluginMetadataFile)); err == nil {
		parsed, parseErr := ParsePluginMetadata(metaBytes)
		if parseErr != nil {
			return nil, fmt.Errorf("failed to read local %s: %w", PluginMetadataFile, parseErr)
		}

		pluginName = parsed.Name
		metadata.Name = parsed.Name
		metadata.Module = parsed.Module
		if parsed.BuildTime != "" {
			metadata.BuildTime = parsed.BuildTime
		}
		if parsed.GitVersion != "" {
			metadata.GitVersion = parsed.GitVersion
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("failed to read local %s: %w", PluginMetadataFile, err)
	}

	// Load optional go.mod to discover the plugin's Go module path
	var goModData []byte
	if data, err := os.ReadFile(filepath.Join(absPath, "go.mod")); err == nil {
		goModData = data
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("failed to read local go.mod: %w", err)
	}

	modulePath, err := resolveModulePath(pluginName, metadata, goModData)
	if err != nil {
		return nil, fmt.Errorf("invalid plugin module path: %w", err)
	}

	l.logger.Debugf("loading local plugin '%s' (module: %s, build: %s, version: %s)",
		metadata.Name, modulePath, metadata.BuildTime, metadata.GitVersion)

	// Create temp directory
	tempDir, pluginPath, err := l.createTempDir(pluginName, modulePath)
	if err != nil {
		return nil, fmt.Errorf("failed to create temp directory: %w", err)
	}

	// Create symlink from pluginPath to absPath
	err = os.Symlink(absPath, pluginPath)
	if err != nil {
		os.RemoveAll(tempDir)
		return nil, fmt.Errorf("failed to create symlink: %w", err)
	}

	// Load using SymlinkFS which follows symlinks
	filesys := NewSymlinkFS(tempDir)
	desc, err := l.loadFromFS(pluginName, modulePath, filesys)
	if err != nil {
		os.RemoveAll(tempDir)
		return nil, err
	}

	loaded := NewLoadedPlugin(desc, metadata, tempDir, pluginPath, PluginSourceLocal)

	return loaded, nil
}

// createTempDir creates the temp directory structure for a plugin.
// Returns the base temp dir and the plugin path within it.
func (l *PluginLoader) createTempDir(pluginName, modulePath string) (tempDir, pluginPath string, err error) {
	// Create base temp directory
	tempDir, err = os.MkdirTemp("", fmt.Sprintf("spamoor-plugin-%s-", pluginName))
	if err != nil {
		return "", "", fmt.Errorf("failed to create temp directory: %w", err)
	}

	// Create the GOPATH structure: src/<modulePath>
	srcDir := filepath.Clean(filepath.Join(tempDir, "src"))
	pluginPath = filepath.Clean(filepath.Join(srcDir, filepath.FromSlash(modulePath)))

	if !strings.HasPrefix(pluginPath, srcDir+string(os.PathSeparator)) {
		os.RemoveAll(tempDir)
		return "", "", fmt.Errorf("invalid plugin module path: %s", modulePath)
	}

	// Create parent directories (but not the pluginPath itself - it will be created/symlinked)
	parentPath := filepath.Dir(pluginPath)
	err = os.MkdirAll(parentPath, 0755)
	if err != nil {
		os.RemoveAll(tempDir)
		return "", "", fmt.Errorf("failed to create plugin directory structure: %w", err)
	}

	return tempDir, pluginPath, nil
}

// resolveWithinDir joins relPath onto destDir and enforces that the resulting
// path stays within destDir, preventing path traversal and sibling-prefix zip-slip.
func resolveWithinDir(destDir, relPath string) (string, error) {
	cleanDestDir := filepath.Clean(destDir)
	destPrefix := cleanDestDir
	if !strings.HasSuffix(destPrefix, string(os.PathSeparator)) {
		destPrefix += string(os.PathSeparator)
	}

	targetPath := filepath.Clean(filepath.Join(cleanDestDir, filepath.FromSlash(relPath)))
	if targetPath != cleanDestDir && !strings.HasPrefix(targetPath, destPrefix) {
		return "", fmt.Errorf("path escapes destination directory: %s", relPath)
	}

	return targetPath, nil
}

// extractTar extracts a tar archive to the given destination directory,
// optionally stripping a single top-level directory prefix.
func (l *PluginLoader) extractTar(tarReader io.Reader, destDir, stripPrefix string) error {
	cleanDestDir := filepath.Clean(destDir)

	// Create destination directory
	err := os.MkdirAll(cleanDestDir, 0755)
	if err != nil {
		return fmt.Errorf("failed to create destination directory: %w", err)
	}

	tr := tar.NewReader(tarReader)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}

		if err != nil {
			return fmt.Errorf("failed to read tar entry: %w", err)
		}

		cleanPath, err := cleanTarEntryPath(header.Name)
		if err != nil {
			return err
		}

		if cleanPath == "" {
			continue
		}

		cleanPath, ok := stripTarPrefix(cleanPath, stripPrefix)
		if !ok || cleanPath == "" {
			continue
		}

		// Ensure the target path is within cleanDestDir (prevent path traversal / zip-slip)
		targetPath, err := resolveWithinDir(cleanDestDir, cleanPath)
		if err != nil {
			return fmt.Errorf("invalid tar path: %s", header.Name)
		}

		switch header.Typeflag {
		case tar.TypeDir:
			dirMode := header.FileInfo().Mode().Perm()
			if dirMode&0700 != 0700 {
				dirMode |= 0700
			}

			err = os.MkdirAll(targetPath, dirMode)
			if err != nil {
				return fmt.Errorf("failed to create directory %s: %w", targetPath, err)
			}
		case tar.TypeReg:
			// Create parent directories
			err = os.MkdirAll(filepath.Dir(targetPath), 0755)
			if err != nil {
				return fmt.Errorf("failed to create parent directory: %w", err)
			}

			// Create file
			outFile, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, header.FileInfo().Mode().Perm())
			if err != nil {
				return fmt.Errorf("failed to create file %s: %w", targetPath, err)
			}

			_, err = io.Copy(outFile, tr)
			outFile.Close()
			if err != nil {
				return fmt.Errorf("failed to write file %s: %w", targetPath, err)
			}
		}
	}

	return nil
}

// loadFromFS interprets a plugin from a filesystem using its Go module import path.
func (l *PluginLoader) loadFromFS(pluginName, modulePath string, filesys fs.FS) (*scenario.PluginDescriptor, error) {
	// Create interpreter with the filesystem as GOPATH source
	i := l.newInterpreter(filesys)

	// First, import the package (using safeEval to catch panics)
	_, err := l.safeEval(i, fmt.Sprintf(`import plugin %q`, modulePath))
	if err != nil {
		return nil, l.wrapEvalError(pluginName, err)
	}

	// Then evaluate the PluginDescriptor (using safeEval to catch panics)
	v, err := l.safeEval(i, "plugin.PluginDescriptor")
	if err != nil {
		return nil, l.wrapEvalError(pluginName, err)
	}

	// Extract the descriptor
	desc, ok := extractPluginDescriptor(v)
	if !ok {
		return nil, fmt.Errorf("PluginDescriptor in %s is not of type plugin.Descriptor (got %T)", pluginName, v.Interface())
	}

	l.logger.Infof("loaded plugin: %s with %d scenarios", desc.Name, len(desc.GetAllScenarios()))

	return desc, nil
}

// RegisterPluginScenarios registers all scenarios from a loaded plugin.
func (l *PluginLoader) RegisterPluginScenarios(loaded *LoadedPlugin) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Register plugin in the plugin registry
	oldPlugin := l.pluginRegistry.Register(loaded)

	// Register each scenario from plugin categories
	for _, scenarioDesc := range loaded.Descriptor.GetAllScenarios() {
		entry := &scenario.ScenarioEntry{
			Descriptor: scenarioDesc,
			Source:     scenario.ScenarioSourcePlugin,
			Plugin:     loaded,
		}

		oldEntry, err := l.scenarioRegistry.Register(entry)
		if err != nil {
			return fmt.Errorf("failed to register scenario %s: %w", scenarioDesc.Name, err)
		}

		// Track scenario in the loaded plugin
		loaded.AddScenario(scenarioDesc.Name)

		// If we replaced a scenario from a different plugin, update that plugin's tracking
		if oldEntry != nil && oldEntry.Plugin != nil {
			if oldPlugin, ok := oldEntry.Plugin.(*LoadedPlugin); ok && oldPlugin != loaded {
				oldPlugin.RemoveScenario(scenarioDesc.Name)
				l.maybeCleanup(oldPlugin)
			}
		}

		l.logger.Infof("registered scenario from plugin: %s", scenarioDesc.Name)
	}

	// If we replaced an old plugin entirely, check if it can be cleaned up
	if oldPlugin != nil && oldPlugin != loaded {
		l.maybeCleanup(oldPlugin)
	}

	return nil
}

// UnregisterPluginScenarios removes all scenarios from a plugin.
func (l *PluginLoader) UnregisterPluginScenarios(pluginName string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	plugin := l.pluginRegistry.Get(pluginName)
	if plugin == nil {
		return fmt.Errorf("plugin not found: %s", pluginName)
	}

	// Remove each scenario from the registry
	for _, scenarioDesc := range plugin.Descriptor.GetAllScenarios() {
		_, err := l.scenarioRegistry.Remove(scenarioDesc.Name)
		if err != nil {
			l.logger.Warnf("failed to remove scenario %s: %v", scenarioDesc.Name, err)
		}

		plugin.RemoveScenario(scenarioDesc.Name)
	}

	// Remove plugin from registry
	l.pluginRegistry.Remove(pluginName)

	// Check if plugin can be cleaned up
	l.maybeCleanup(plugin)

	return nil
}

// maybeCleanup checks if a plugin can be cleaned up and triggers cleanup if so.
// Must be called with l.mu held.
func (l *PluginLoader) maybeCleanup(plugin *LoadedPlugin) {
	if plugin == nil || plugin.IsCleanedUp() {
		return
	}

	if plugin.CanCleanup() {
		if l.cleanupFn != nil {
			// Call cleanup callback asynchronously to avoid deadlock
			go l.cleanupFn(plugin)
		} else {
			// Default cleanup: remove temp directory
			go l.CleanupPlugin(plugin)
		}
	}
}

// CleanupPlugin removes the temp directory for a plugin and removes it from the deprecated list.
func (l *PluginLoader) CleanupPlugin(plugin *LoadedPlugin) error {
	if plugin.IsCleanedUp() {
		return nil
	}

	plugin.MarkCleanedUp()

	// Remove from deprecated list if present
	l.pluginRegistry.RemoveDeprecated(plugin)

	if plugin.TempDir != "" {
		l.logger.Infof("cleaning up plugin temp directory: %s", plugin.TempDir)

		err := os.RemoveAll(plugin.TempDir)
		if err != nil {
			return fmt.Errorf("failed to remove temp directory: %w", err)
		}
	}

	return nil
}

// Shutdown cleans up all loaded plugins.
func (l *PluginLoader) Shutdown() {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, plugin := range l.pluginRegistry.GetAll() {
		if err := l.CleanupPlugin(plugin); err != nil {
			l.logger.Warnf("failed to cleanup plugin %s: %v", plugin.Descriptor.Name, err)
		}
	}
}

// GetPluginRegistry returns the plugin registry.
func (l *PluginLoader) GetPluginRegistry() *PluginRegistry {
	return l.pluginRegistry
}

// GetScenarioRegistry returns the scenario registry.
func (l *PluginLoader) GetScenarioRegistry() *scenario.Registry {
	return l.scenarioRegistry
}

// filteredStdlibSymbols returns stdlib symbols with the reflect package removed.
// This prevents plugin code from using reflect to access unexported fields
// or extract private keys from closures.
func filteredStdlibSymbols() interp.Exports {
	filtered := make(interp.Exports, len(stdlib.Symbols))
	for pkg, syms := range stdlib.Symbols {
		if pkg == "reflect/reflect" {
			continue
		}
		filtered[pkg] = syms
	}
	return filtered
}

// newInterpreter creates a new Yaegi interpreter with filesystem support.
func (l *PluginLoader) newInterpreter(filesys fs.FS) *interp.Interpreter {
	i := interp.New(interp.Options{
		GoPath:               ".",
		SourcecodeFilesystem: filesys,
	})

	// Load standard library symbols (with reflect package filtered out
	// to prevent plugins from accessing unexported fields via reflection)
	if err := i.Use(filteredStdlibSymbols()); err != nil {
		l.logger.Warnf("failed to load stdlib symbols: %v", err)
	}

	// Load spamoor package symbols (generated by yaegi extract)
	if err := i.Use(symbols.Symbols); err != nil {
		l.logger.Warnf("failed to load spamoor symbols: %v", err)
	}

	return i
}

// safeEval wraps interpreter Eval calls with panic recovery.
// Yaegi may panic on invalid plugins; this converts panics to errors.
func (l *PluginLoader) safeEval(i *interp.Interpreter, src string) (v reflect.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("interpreter panic: %v", r)
		}
	}()

	return i.Eval(src)
}

// wrapEvalError wraps Yaegi evaluation errors with helpful hints.
func (l *PluginLoader) wrapEvalError(pluginName string, err error) error {
	errStr := err.Error()

	// Try to detect missing symbols and suggest yaegi extract
	if strings.Contains(errStr, "undefined:") {
		// Parse error like: undefined: "github.com/some/package".Function
		re := regexp.MustCompile(`undefined: "([^"]+)"\.(\w+)`)
		matches := re.FindStringSubmatch(errStr)
		if len(matches) == 3 {
			pkg := matches[1]
			symbol := matches[2]
			return fmt.Errorf("failed to evaluate plugin %s: missing symbol %s.%s\n"+
				"Hint: The package %q may not have extracted symbols.\n"+
				"Run: yaegi extract %s",
				pluginName, pkg, symbol, pkg, pkg)
		}

		// Simpler undefined pattern
		simpleRe := regexp.MustCompile(`undefined: (\w+)`)
		simpleMatches := simpleRe.FindStringSubmatch(errStr)
		if len(simpleMatches) == 2 {
			return fmt.Errorf("failed to evaluate plugin %s: %w (hint: symbol %q is undefined, check imports and ensure all required packages have extracted symbols)",
				pluginName, err, simpleMatches[1])
		}
	}

	// Detect CFG/panic errors (Yaegi internal issues)
	if strings.Contains(errStr, "CFG") || strings.Contains(errStr, "panic") {
		return fmt.Errorf("failed to evaluate plugin %s: %w\n"+
			"Hint: This may be a Yaegi interpreter limitation.\n"+
			"Common causes:\n"+
			"  - Channel sends to custom type aliases in closures (use raw channel type)\n"+
			"  - Complex type assertions\n"+
			"  - Unsupported language features",
			pluginName, err)
	}

	// Detect type-related errors
	if strings.Contains(errStr, "type") && (strings.Contains(errStr, "cannot") || strings.Contains(errStr, "mismatch")) {
		return fmt.Errorf("failed to evaluate plugin %s: %w (hint: type mismatch detected, ensure types match the extracted symbols exactly)",
			pluginName, err)
	}

	// Detect import errors
	if strings.Contains(errStr, "import") || strings.Contains(errStr, "could not import") {
		return fmt.Errorf("failed to evaluate plugin %s: %w (hint: import failed, check that all imported packages have been extracted with 'yaegi extract')",
			pluginName, err)
	}

	// Generic error
	return fmt.Errorf("failed to evaluate plugin %s: %w", pluginName, err)
}

// extractPluginDescriptor attempts to extract a plugin.Descriptor from a reflect.Value.
func extractPluginDescriptor(v reflect.Value) (*scenario.PluginDescriptor, bool) {
	if !v.IsValid() {
		return nil, false
	}

	// Handle pointer types
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}

	// Try direct type assertion on the interface
	iface := v.Interface()

	// Check if it's already a *Descriptor
	if desc, ok := iface.(*scenario.PluginDescriptor); ok {
		return desc, true
	}

	// Check if it's a Descriptor value
	if desc, ok := iface.(scenario.PluginDescriptor); ok {
		return &desc, true
	}

	// Try to manually extract fields if type names differ but structure matches
	if v.Kind() == reflect.Struct {
		desc := &scenario.PluginDescriptor{}

		nameField := v.FieldByName("Name")
		if nameField.IsValid() && nameField.Kind() == reflect.String {
			desc.Name = nameField.String()
		}

		descField := v.FieldByName("Description")
		if descField.IsValid() && descField.Kind() == reflect.String {
			desc.Description = descField.String()
		}

		// Try to extract Categories (new format)
		categoriesField := v.FieldByName("Categories")
		if categoriesField.IsValid() && categoriesField.Kind() == reflect.Slice {
			for i := 0; i < categoriesField.Len(); i++ {
				elem := categoriesField.Index(i)
				if cat, ok := extractCategory(elem); ok {
					desc.Categories = append(desc.Categories, cat)
				}
			}
		}

		if desc.Name != "" {
			return desc, true
		}
	}

	return nil, false
}

// extractCategory attempts to extract a scenario.Category from a reflect.Value.
func extractCategory(v reflect.Value) (*scenario.Category, bool) {
	if !v.IsValid() {
		return nil, false
	}

	// Handle pointer types
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}

	iface := v.Interface()

	// Check if it's already the correct type
	if cat, ok := iface.(*scenario.Category); ok {
		return cat, true
	}

	if cat, ok := iface.(scenario.Category); ok {
		return &cat, true
	}

	// Try to manually extract fields
	if v.Kind() == reflect.Struct {
		cat := &scenario.Category{}

		nameField := v.FieldByName("Name")
		if nameField.IsValid() && nameField.Kind() == reflect.String {
			cat.Name = nameField.String()
		}

		descField := v.FieldByName("Description")
		if descField.IsValid() && descField.Kind() == reflect.String {
			cat.Description = descField.String()
		}

		// Extract descriptors
		descriptorsField := v.FieldByName("Descriptors")
		if descriptorsField.IsValid() && descriptorsField.Kind() == reflect.Slice {
			for i := 0; i < descriptorsField.Len(); i++ {
				elem := descriptorsField.Index(i)
				if desc, ok := extractScenarioDescriptor(elem); ok {
					cat.Descriptors = append(cat.Descriptors, desc)
				}
			}
		}

		// Extract children recursively
		childrenField := v.FieldByName("Children")
		if childrenField.IsValid() && childrenField.Kind() == reflect.Slice {
			for i := 0; i < childrenField.Len(); i++ {
				elem := childrenField.Index(i)
				if child, ok := extractCategory(elem); ok {
					cat.Children = append(cat.Children, child)
				}
			}
		}

		if cat.Name != "" {
			return cat, true
		}
	}

	return nil, false
}

// extractScenarioDescriptor attempts to extract a scenario.Descriptor from a reflect.Value.
func extractScenarioDescriptor(v reflect.Value) (*scenario.Descriptor, bool) {
	if !v.IsValid() {
		return nil, false
	}

	// Handle pointer types
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}

	iface := v.Interface()

	// Check if it's already the correct type
	if desc, ok := iface.(*scenario.Descriptor); ok {
		return desc, true
	}

	if desc, ok := iface.(scenario.Descriptor); ok {
		return &desc, true
	}

	return nil, false
}
