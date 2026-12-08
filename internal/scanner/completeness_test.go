package scanner

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
)

func TestWeightSymlinkCompleteness(t *testing.T) {
	for _, weight := range []string{"model.safetensors", "pytorch_model.bin", "model.gguf"} {
		for _, kind := range []string{"dangling", "directory", "empty", "regular"} {
			t.Run(weight+"/"+kind, func(t *testing.T) {
				dir := t.TempDir()
				writeFileWithAge(t, filepath.Join(dir, "config.json"), []byte("{}"), time.Minute)
				target := filepath.Join(t.TempDir(), "weight")
				switch kind {
				case "directory":
					if err := os.Mkdir(target, 0755); err != nil {
						t.Fatal(err)
					}
				case "empty":
					if err := os.WriteFile(target, nil, 0644); err != nil {
						t.Fatal(err)
					}
				case "regular":
					if err := os.WriteFile(target, []byte("weights"), 0644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(target, filepath.Join(dir, weight)); err != nil {
					t.Fatal(err)
				}
				cfg := config.Default().Completeness
				cfg.RequireStableWindow.Duration = 0
				got := CheckCompleteness(dir, cfg, time.Now())
				want := v1alpha1.StateIncomplete
				if kind == "regular" {
					want = v1alpha1.StateReady
				}
				if got.State != want {
					t.Fatalf("state=%s want=%s (%s)", got.State, want, got.Message)
				}
			})
		}
	}
}
