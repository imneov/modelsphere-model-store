package config

import (
	"testing"
	"time"
)

func TestParseMinimalModelDir(t *testing.T) {
	cfg, err := Parse([]byte(`
modelDir: /data/model
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(cfg.ModelDirs) != 1 || cfg.ModelDirs[0] != "/data/model" {
		t.Fatalf("unexpected ModelDirs: %v", cfg.ModelDirs)
	}
	if cfg.LabelPrefix != "model.modelsphere.dev" {
		t.Fatalf("unexpected LabelPrefix: %q", cfg.LabelPrefix)
	}
	if cfg.ScanInterval.Duration != 60*time.Second {
		t.Fatalf("unexpected ScanInterval: %v", cfg.ScanInterval.Duration)
	}
	if cfg.Downloader.StagingDirName != ".staging" {
		t.Fatalf("unexpected StagingDirName: %q", cfg.Downloader.StagingDirName)
	}
}

func TestLabelGracePeriod(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want time.Duration
	}{
		{"", 0},
		{"labelGracePeriod: 0s", 0},
		{"labelGracePeriod: 2m", 2 * time.Minute},
	} {
		cfg, err := Parse([]byte(tc.yaml))
		if err != nil {
			t.Fatal(err)
		}
		cfg.ApplyDefaults()
		if cfg.LabelGracePeriod.Duration != tc.want {
			t.Fatalf("grace = %v, want %v", cfg.LabelGracePeriod.Duration, tc.want)
		}
	}
	if _, err := Parse([]byte("labelGracePeriod: -1s")); err == nil {
		t.Fatal("negative grace period was accepted")
	}
}

func TestValidateRejectsUnsafeStagingAndRelativeModelDir(t *testing.T) {
	if _, err := Parse([]byte(`modelDir: relative/path`)); err == nil {
		t.Fatalf("expected error for relative modelDir")
	}
	if _, err := Parse([]byte(`
modelDir: /data/model
downloader:
  stagingDirName: /tmp/staging
`)); err == nil {
		t.Fatalf("expected error for absolute stagingDirName outside modelDir")
	}
	if _, err := Parse([]byte(`
modelDir: /data/model
labelPrefix: modelsphere.dev/model
`)); err == nil {
		t.Fatalf("expected error for labelPrefix containing slash")
	}
}

func TestParseZeroDisableableDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		stable     time.Duration
		free       int64
	}{
		{"empty", "", 5 * time.Second, 10 << 30},
		{"omitted sections", "modelDir: /custom/models", 5 * time.Second, 10 << 30},
		{"other nested settings", "completeness:\n  readyMarkerFile: ready\ndownloader:\n  maxConcurrent: 2", 5 * time.Second, 10 << 30},
		{"explicit zero", "completeness:\n  requireStableWindow: 0\ndownloader:\n  minFreeBytes: 0", 0, 0},
		{"explicit values", "completeness:\n  requireStableWindow: 12s\ndownloader:\n  minFreeBytes: 123", 12 * time.Second, 123},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			cfg.ApplyDefaults() // Reapplying defaults must not erase explicit zero.
			if cfg.Completeness.RequireStableWindow.Duration != tc.stable || cfg.Downloader.MinFreeBytes != tc.free {
				t.Fatalf("stable=%v free=%d, want %v and %d", cfg.Completeness.RequireStableWindow.Duration, cfg.Downloader.MinFreeBytes, tc.stable, tc.free)
			}
			if tc.name == "omitted sections" && (len(cfg.ModelDirs) != 1 || cfg.ModelDirs[0] != "/custom/models") {
				t.Fatalf("unexpected roots: %v", cfg.ModelDirs)
			}
		})
	}
}
