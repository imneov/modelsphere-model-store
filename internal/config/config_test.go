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
