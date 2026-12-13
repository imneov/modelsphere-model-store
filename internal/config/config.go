package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/modelsphere/model-store/api/v1alpha1"
)

// Config holds the runtime configuration for model-store-agent, typically
// mounted from a Kubernetes ConfigMap.
type Config struct {
	// ModelDirs lists one or more host model root directories mounted into the
	// agent container (e.g. ["/data/model"]).
	ModelDirs []string `yaml:"modelDirs"`
	// ModelDir is a convenience single-directory alias for ModelDirs (matches
	// simple ConfigMaps with `modelDir: /data/model`).
	ModelDir string `yaml:"modelDir,omitempty"`

	// HostRootPath optionally exposes the host filesystem for inspecting registered paths.
	// Reported model paths remain host paths, without this container mount prefix.
	HostRootPath string `yaml:"hostRootPath,omitempty"`

	// LabelPrefix is the prefix for node labels (default: "model.modelsphere.dev").
	LabelPrefix string `yaml:"labelPrefix,omitempty"`

	// ScanInterval controls periodic full reconciliation (default: 60s).
	ScanInterval Duration `yaml:"scanInterval,omitempty"`

	// LabelGracePeriod retains scheduling eligibility after active demand ends.
	LabelGracePeriod Duration `yaml:"labelGracePeriod,omitempty"`

	// DebounceInterval batches bursts of fsnotify events (default: 3s).
	DebounceInterval Duration `yaml:"debounceInterval,omitempty"`

	// MaxDepth limits nested model directory scanning under each modelDir
	// (1 = /data/model/<name>, 2 = also /data/model/<org>/<name>; default: 2).
	MaxDepth int `yaml:"maxDepth,omitempty"`

	// IgnoreDirs lists directory basenames skipped during scanning
	// (default always includes ".staging" and "lost+found", plus dot-prefixed dirs).
	IgnoreDirs []string `yaml:"ignoreDirs,omitempty"`

	// Completeness tunes local model completeness checks.
	Completeness CompletenessConfig `yaml:"completeness,omitempty"`

	// Catalogs lists optional ModelSphere model-catalog endpoints or local files
	// used to resolve download sources when a node label is set to "pending".
	Catalogs []CatalogRef `yaml:"catalogs,omitempty"`

	// DefaultCatalogScheme selects "hf" or "ms" when a catalog entry only carries
	// an org/repo identifier (default: "hf").
	DefaultCatalogScheme string `yaml:"defaultCatalogScheme,omitempty"`

	// Sources allows static model source mappings right inside the ConfigMap.
	Sources []StaticSource `yaml:"sources,omitempty"`

	// Downloader configures Phase 2 label-triggered downloads.
	Downloader DownloaderConfig `yaml:"downloader,omitempty"`
}

type CompletenessConfig struct {
	// IgnoreTempSuffixes marks a directory incomplete if any file carries one of
	// these suffixes (default: .part, .tmp, .downloading, .aria2, .incomplete).
	IgnoreTempSuffixes []string `yaml:"ignoreTempSuffixes,omitempty"`

	// RequireStableWindow treats a model directory as incomplete if any weight
	// file was modified within this duration (default: 5s). Set 0 to disable.
	RequireStableWindow Duration `yaml:"requireStableWindow,omitempty"`

	// ReadyMarkerFile is an optional marker filename that marks a directory ready
	// even if it does not follow safetensors/bin/gguf conventions (default: .model-ready).
	ReadyMarkerFile string `yaml:"readyMarkerFile,omitempty"`

	// ReportEmptyDirs reports empty subdirectories as incomplete instead of skipping them.
	ReportEmptyDirs bool `yaml:"reportEmptyDirs,omitempty"`
}

type CatalogRef struct {
	Name string `yaml:"name,omitempty"`
	URL  string `yaml:"url"`
}

type StaticSource struct {
	Key            string   `yaml:"key,omitempty"`
	URI            string   `yaml:"uri"`
	Revision       string   `yaml:"revision,omitempty"`
	TargetDir      string   `yaml:"targetDir,omitempty"`
	TargetSubdir   string   `yaml:"targetSubdir,omitempty"`
	SizeBytes      int64    `yaml:"sizeBytes,omitempty"`
	AllowPatterns  []string `yaml:"allowPatterns,omitempty"`
	IgnorePatterns []string `yaml:"ignorePatterns,omitempty"`
}

type DownloaderConfig struct {
	// Enabled enables Phase 2 label-triggered downloading and explicit deleting (default: true).
	Enabled *bool `yaml:"enabled,omitempty"`

	// MaxConcurrent limits simultaneous downloads on this node (default: 1).
	MaxConcurrent int `yaml:"maxConcurrent,omitempty"`

	// StagingDirName is the hidden directory name created INSIDE each user-configured
	// modelDir (default: ".staging"). Keeping staging inside modelDir guarantees
	// shared mount capacity and atomic same-filesystem os.Rename.
	StagingDirName string `yaml:"stagingDirName,omitempty"`

	// MinFreeBytes is the minimum free disk space required on the target modelDir
	// before starting a download (default: 10 GiB).
	MinFreeBytes int64 `yaml:"minFreeBytes,omitempty"`

	// ProgressInterval controls how often active download bytes are polled (default: 5s).
	ProgressInterval Duration `yaml:"progressInterval,omitempty"`

	// Timeout bounds a single download attempt (default: 12h).
	Timeout Duration `yaml:"timeout,omitempty"`

	// CLIs overrides executable names/paths for external fetchers.
	ModelScopeCLI  string `yaml:"modelscopeCLI,omitempty"`
	HuggingFaceCLI string `yaml:"huggingfaceCLI,omitempty"`
	S3CLI          string `yaml:"s3CLI,omitempty"`
}

// Duration wraps time.Duration for clean YAML unmarshaling (e.g. "60s", "5m").
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a string scalar")
	}
	if strings.TrimSpace(value.Value) == "" {
		d.Duration = 0
		return nil
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(value.Value))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value.Value, err)
	}
	d.Duration = parsed
	return nil
}

func (d Duration) MarshalYAML() (any, error) {
	return d.Duration.String(), nil
}

// Default returns a Config populated with sensible production defaults.
func Default() *Config {
	enabled := true
	return &Config{
		ModelDirs:            []string{"/data/model"},
		LabelPrefix:          v1alpha1.DefaultLabelPrefix,
		ScanInterval:         Duration{60 * time.Second},
		DebounceInterval:     Duration{3 * time.Second},
		MaxDepth:             2,
		DefaultCatalogScheme: "hf",
		Completeness: CompletenessConfig{
			IgnoreTempSuffixes:  []string{".part", ".tmp", ".downloading", ".aria2", ".incomplete"},
			RequireStableWindow: Duration{5 * time.Second},
			ReadyMarkerFile:     ".model-ready",
		},
		Downloader: DownloaderConfig{
			Enabled:          &enabled,
			MaxConcurrent:    1,
			StagingDirName:   ".staging",
			MinFreeBytes:     10 * 1024 * 1024 * 1024, // 10 GiB
			ProgressInterval: Duration{5 * time.Second},
			Timeout:          Duration{12 * time.Hour},
			ModelScopeCLI:    "modelscope",
			HuggingFaceCLI:   "huggingface-cli",
			S3CLI:            "aws",
		},
	}
}

// LoadFile reads YAML configuration from path and applies defaults + validation.
func LoadFile(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	return Parse(raw)
}

// Parse parses YAML bytes into a validated Config with defaults filled in.
func Parse(raw []byte) (*Config, error) {
	// Seed zero-disableable settings before decoding so omitted YAML keys retain
	// defaults while explicit zero values remain meaningful.
	defaults := Default()
	cfg := &Config{
		Completeness: CompletenessConfig{RequireStableWindow: defaults.Completeness.RequireStableWindow},
		Downloader:   DownloaderConfig{MinFreeBytes: defaults.Downloader.MinFreeBytes},
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config yaml: %w", err)
		}
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ApplyDefaults fills any unset fields with defaults.
func (c *Config) ApplyDefaults() {
	def := Default()

	if c.ModelDir != "" {
		c.ModelDirs = append([]string{c.ModelDir}, c.ModelDirs...)
		c.ModelDir = ""
	}
	if len(c.ModelDirs) == 0 {
		c.ModelDirs = def.ModelDirs
	}
	// Clean and deduplicate ModelDirs while preserving order.
	seen := make(map[string]struct{}, len(c.ModelDirs))
	cleaned := make([]string, 0, len(c.ModelDirs))
	for _, d := range c.ModelDirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		d = filepath.Clean(d)
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		cleaned = append(cleaned, d)
	}
	c.ModelDirs = cleaned

	if strings.TrimSpace(c.LabelPrefix) == "" {
		c.LabelPrefix = def.LabelPrefix
	}
	c.LabelPrefix = strings.TrimRight(strings.TrimSpace(c.LabelPrefix), "/")

	if c.ScanInterval.Duration <= 0 {
		c.ScanInterval = def.ScanInterval
	}
	if c.DebounceInterval.Duration <= 0 {
		c.DebounceInterval = def.DebounceInterval
	}
	if c.MaxDepth <= 0 {
		c.MaxDepth = def.MaxDepth
	}
	if strings.TrimSpace(c.DefaultCatalogScheme) == "" {
		c.DefaultCatalogScheme = def.DefaultCatalogScheme
	}

	if len(c.Completeness.IgnoreTempSuffixes) == 0 {
		c.Completeness.IgnoreTempSuffixes = def.Completeness.IgnoreTempSuffixes
	}
	if c.Completeness.ReadyMarkerFile == "" {
		c.Completeness.ReadyMarkerFile = def.Completeness.ReadyMarkerFile
	}

	if c.Downloader.Enabled == nil {
		c.Downloader.Enabled = def.Downloader.Enabled
	}
	if c.Downloader.MaxConcurrent <= 0 {
		c.Downloader.MaxConcurrent = def.Downloader.MaxConcurrent
	}
	if strings.TrimSpace(c.Downloader.StagingDirName) == "" {
		c.Downloader.StagingDirName = def.Downloader.StagingDirName
	}
	if c.Downloader.MinFreeBytes < 0 {
		c.Downloader.MinFreeBytes = 0
	}
	if c.Downloader.ProgressInterval.Duration <= 0 {
		c.Downloader.ProgressInterval = def.Downloader.ProgressInterval
	}
	if c.Downloader.Timeout.Duration <= 0 {
		c.Downloader.Timeout = def.Downloader.Timeout
	}
	if c.Downloader.ModelScopeCLI == "" {
		c.Downloader.ModelScopeCLI = def.Downloader.ModelScopeCLI
	}
	if c.Downloader.HuggingFaceCLI == "" {
		c.Downloader.HuggingFaceCLI = def.Downloader.HuggingFaceCLI
	}
	if c.Downloader.S3CLI == "" {
		c.Downloader.S3CLI = def.Downloader.S3CLI
	}
}

// Validate checks invariants that would cause unsafe paths or invalid K8s labels.
func (c *Config) Validate() error {
	if c.LabelGracePeriod.Duration < 0 {
		return fmt.Errorf("labelGracePeriod must be non-negative")
	}
	if len(c.ModelDirs) == 0 {
		return fmt.Errorf("at least one modelDir must be configured")
	}
	for _, dir := range c.ModelDirs {
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("modelDir %q must be an absolute path", dir)
		}
		if dir == "/" {
			return fmt.Errorf("modelDir cannot be filesystem root /")
		}
	}
	if strings.Contains(c.LabelPrefix, "/") {
		return fmt.Errorf("labelPrefix %q must not contain '/'", c.LabelPrefix)
	}
	if c.MaxDepth < 1 || c.MaxDepth > 5 {
		return fmt.Errorf("maxDepth %d must be between 1 and 5", c.MaxDepth)
	}
	// StagingDirName must be a single relative segment (no path traversal or absolute path)
	// so staging is guaranteed to stay inside the user-configured modelDir.
	staging := c.Downloader.StagingDirName
	if filepath.IsAbs(staging) || strings.Contains(staging, "/") || strings.Contains(staging, "\\") || staging == "." || staging == ".." {
		return fmt.Errorf("downloader.stagingDirName %q must be a single subdirectory name inside modelDir", staging)
	}
	switch strings.ToLower(c.DefaultCatalogScheme) {
	case "hf", "ms":
	default:
		return fmt.Errorf("defaultCatalogScheme %q must be 'hf' or 'ms'", c.DefaultCatalogScheme)
	}
	return nil
}

// DownloaderEnabled reports whether Phase 2 downloading is enabled.
func (c *Config) DownloaderEnabled() bool {
	return c.Downloader.Enabled == nil || *c.Downloader.Enabled
}

// IsConfiguredModelDir checks if dir matches one of the configured modelDirs.
func (c *Config) IsConfiguredModelDir(dir string) bool {
	clean := filepath.Clean(dir)
	for _, d := range c.ModelDirs {
		if d == clean {
			return true
		}
	}
	return false
}
