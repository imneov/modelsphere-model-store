package scanner

import (
	"os"
	"path/filepath"
	"strings"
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

func TestDiffusersCompleteness(t *testing.T) {
	for _, tc := range []struct {
		name, index, remove, message string
	}{
		{name: "ready"},
		{name: "missing component", remove: "vae", message: "vae"},
		{name: "empty component", remove: "vae/config.json", message: "empty"},
		{name: "missing safetensors shard", remove: "FL2VA/s2.safetensors", message: "missing 1/2 shards"},
		{name: "missing pytorch shard", remove: "transformer/s1.bin", message: "missing 1/1 shards"},
		{name: "traversal", index: `{"vae":["diffusers","VAE",{"subfolder":"../outside"}]}`, message: "outside model dir"},
		{name: "absolute path", index: `{"vae":["diffusers","VAE",{"subfolder":"/tmp"}]}`, message: "outside model dir"},
		{name: "invalid JSON", index: "{", message: "JSON object"},
		{name: "null JSON", index: "null", message: "JSON object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeDiffusersFixture(t, dir)
			if tc.index != "" {
				writeFileWithAge(t, filepath.Join(dir, "model_index.json"), []byte(tc.index), time.Minute)
			}
			if tc.remove != "" {
				if err := os.RemoveAll(filepath.Join(dir, tc.remove)); err != nil {
					t.Fatal(err)
				}
			}
			got := CheckCompleteness(dir, config.Default().Completeness, time.Now())
			want := v1alpha1.StateReady
			if tc.message != "" {
				want = v1alpha1.StateIncomplete
			}
			if got.State != want || got.Format != "diffusers" || !strings.Contains(got.Message, tc.message) {
				t.Fatalf("got %+v, want %s with %q", got, want, tc.message)
			}
		})
	}
}

func writeDiffusersFixture(t *testing.T, dir string) {
	t.Helper()
	for name, data := range map[string]string{
		"model_index.json":                         `{"_class_name":"MiniMaxPipeline","encoder":["diffusers","Encoder",{"subfolder":"FL2VA"}],"vae":["diffusers","VAE"],"transformer":["diffusers","Transformer"]}`,
		"FL2VA/model.safetensors.index.json":       `{"weight_map":{"a":"s1.safetensors","b":"s2.safetensors"}}`,
		"FL2VA/s1.safetensors":                     "one",
		"FL2VA/s2.safetensors":                     "two",
		"vae/config.json":                          "{}",
		"transformer/pytorch_model.bin.index.json": `{"weight_map":{"a":"s1.bin"}}`,
		"transformer/s1.bin":                       "weights",
		"assets/image.txt":                         "asset",
		"docs/README.md":                           "documentation",
	} {
		writeFileWithAge(t, filepath.Join(dir, name), []byte(data), time.Minute)
	}
}

func TestDiffusersRequiresWeights(t *testing.T) {
	for _, weight := range []string{"absent", ".cache/model.safetensors", "empty.safetensors", "model.safetensors", "model.bin", "model.gguf", "model.pt", "model.pth"} {
		t.Run(weight, func(t *testing.T) {
			dir := t.TempDir()
			writeFileWithAge(t, filepath.Join(dir, "model_index.json"), []byte(`{"vae":["diffusers","VAE"]}`), time.Minute)
			writeFileWithAge(t, filepath.Join(dir, "vae/config.json"), []byte("{}"), time.Minute)
			if weight != "absent" {
				data := []byte("weights")
				if weight == "empty.safetensors" {
					data = nil
				}
				writeFileWithAge(t, filepath.Join(dir, weight), data, time.Minute)
			}
			got := CheckCompleteness(dir, config.Default().Completeness, time.Now())
			want := v1alpha1.StateReady
			if weight == "absent" || strings.HasPrefix(weight, ".") || weight == "empty.safetensors" {
				want = v1alpha1.StateIncomplete
			}
			if got.State != want {
				t.Fatalf("got %+v, want %s", got, want)
			}
		})
	}
}

func TestHiddenModelDirectoriesIgnored(t *testing.T) {
	dir := t.TempDir()
	writeFileWithAge(t, filepath.Join(dir, "checkpoint.safetensors"), []byte("weights"), time.Minute)
	cfg := config.Default().Completeness
	cfg.RequireStableWindow.Duration = 10 * time.Second
	before := CheckCompleteness(dir, cfg, time.Now())
	for _, hidden := range []string{"._____temp", ".cache"} {
		writeFileWithAge(t, filepath.Join(dir, hidden, "nested", "model.part"), []byte("unfinished"), 0)
	}
	after := CheckCompleteness(dir, cfg, time.Now())
	if before != after || after.State != v1alpha1.StateReady {
		t.Fatalf("hidden files changed completeness: before=%+v after=%+v", before, after)
	}
}

func TestStandaloneSafetensors(t *testing.T) {
	for _, kind := range []string{"ready", "empty", "recent", "temporary", "indexed"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			data, age := []byte("weights"), time.Minute
			if kind == "empty" {
				data = nil
			}
			if kind == "recent" {
				age = 0
			}
			writeFileWithAge(t, filepath.Join(dir, "lora.safetensors"), data, age)
			if kind == "temporary" {
				writeFileWithAge(t, filepath.Join(dir, "lora.part"), data, age)
			}
			if kind == "indexed" {
				writeFileWithAge(t, filepath.Join(dir, "pytorch_model.bin.index.json"), []byte(`{"weight_map":{"a":"missing.bin"}}`), age)
			}
			cfg := config.Default().Completeness
			cfg.RequireStableWindow.Duration = 10 * time.Second
			got := CheckCompleteness(dir, cfg, time.Now())
			want := v1alpha1.StateIncomplete
			if kind == "ready" {
				want = v1alpha1.StateReady
				if got.Format != "safetensors" {
					t.Fatalf("unexpected format: %+v", got)
				}
			}
			if got.State != want {
				t.Fatalf("got %+v, want %s", got, want)
			}
		})
	}
}
