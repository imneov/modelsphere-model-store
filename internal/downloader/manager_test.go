package downloader

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/internal/resolver"
	"github.com/modelsphere/model-store/internal/scanner"
)

type staticResolver struct {
	sources map[string]*resolver.ResolvedSource
}

func (s staticResolver) Resolve(_ context.Context, key string) (*resolver.ResolvedSource, error) {
	src, ok := s.sources[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	cp := *src
	return &cp, nil
}

func TestManagerStageDownloadIntoUserModelDirAndPromote(t *testing.T) {
	modelDir := t.TempDir()
	sharedSrc := filepath.Join(t.TempDir(), "qwen32-src")
	if err := os.MkdirAll(sharedSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedSrc, "config.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedSrc, "model.safetensors"), []byte("weights-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.ModelDirs = []string{modelDir}
	cfg.Downloader.MinFreeBytes = 0
	cfg.Downloader.ProgressInterval = config.Duration{Duration: 50 * time.Millisecond}
	cfg.Completeness.RequireStableWindow = config.Duration{Duration: 0}

	res := staticResolver{
		sources: map[string]*resolver.ResolvedSource{
			"qwen32": {
				Key:          "qwen32",
				URI:          "stage://" + sharedSrc,
				TargetDir:    modelDir,
				TargetSubdir: "qwen32",
			},
		},
	}

	var stagedInsideModelDir atomic.Bool
	baseFetcher := NewMultiFetcher(cfg.Downloader)
	wrappedFetcher := fetcherFunc(func(ctx context.Context, req FetchRequest) error {
		expectedPrefix := filepath.Join(modelDir, ".staging") + string(filepath.Separator)
		if strings.HasPrefix(req.StagingDir, expectedPrefix) {
			stagedInsideModelDir.Store(true)
		}
		return baseFetcher.Fetch(ctx, req)
	})

	doneCh := make(chan struct{}, 10)
	mgr := NewManager(cfg, res, wrappedFetcher, func() {
		select {
		case doneCh <- struct{}{}:
		default:
		}
	}, nil)

	mgr.StartDownload(context.Background(), "qwen32")

	// Wait until promoted to modelDir/qwen32.
	deadline := time.After(5 * time.Second)
	for {
		finalPath := filepath.Join(modelDir, "qwen32")
		if comp := scanner.CheckCompleteness(finalPath, cfg.Completeness, time.Now()); comp.State == v1alpha1.StateReady {
			break
		}
		select {
		case <-doneCh:
		case <-deadline:
			t.Fatalf("timed out waiting for download promotion; jobs=%+v", mgr.Snapshot())
		}
	}

	if !stagedInsideModelDir.Load() {
		t.Fatalf("expected staging dir to be strictly inside %s/.staging", modelDir)
	}

	// Staging directory should have been atomically moved away.
	if _, err := os.Stat(filepath.Join(modelDir, ".staging", "qwen32")); !os.IsNotExist(err) {
		t.Fatalf("expected staging dir to be moved after promotion")
	}

	// Explicit delete removes the model from disk cleanly.
	if err := mgr.DeleteModel("qwen32", modelDir, "qwen32"); err != nil {
		t.Fatalf("DeleteModel failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(modelDir, "qwen32")); !os.IsNotExist(err) {
		t.Fatalf("expected model dir to be deleted")
	}
}

type fetcherFunc func(ctx context.Context, req FetchRequest) error

func (f fetcherFunc) Fetch(ctx context.Context, req FetchRequest) error {
	return f(ctx, req)
}
