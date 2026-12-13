package scanner

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/pkg/labelkey"
)

func writeFileWithAge(t *testing.T, path string, data []byte, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	ts := time.Now().Add(-age)
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

func TestScannerCompletenessAndStagingIgnored(t *testing.T) {
	root := t.TempDir()
	age := 1 * time.Minute

	// 1. Complete sharded safetensors model: /qwen32
	writeFileWithAge(t, filepath.Join(root, "qwen32", "config.json"), []byte(`{"architectures":["Qwen2ForCausalLM"]}`), age)
	writeFileWithAge(t, filepath.Join(root, "qwen32", "model.safetensors.index.json"), []byte(`{"weight_map":{"a":"model-00001-of-00002.safetensors","b":"model-00002-of-00002.safetensors"}}`), age)
	writeFileWithAge(t, filepath.Join(root, "qwen32", "model-00001-of-00002.safetensors"), []byte("shard1"), age)
	writeFileWithAge(t, filepath.Join(root, "qwen32", "model-00002-of-00002.safetensors"), []byte("shard2"), age)

	// 2. Incomplete sharded safetensors model (missing shard 2): /ds-flash
	writeFileWithAge(t, filepath.Join(root, "ds-flash", "config.json"), []byte(`{}`), age)
	writeFileWithAge(t, filepath.Join(root, "ds-flash", "model.safetensors.index.json"), []byte(`{"weight_map":{"a":"s1.safetensors","b":"s2.safetensors"}}`), age)
	writeFileWithAge(t, filepath.Join(root, "ds-flash", "s1.safetensors"), []byte("shard1"), age)

	// 3. Nested org/model GGUF: /Qwen/Qwen2.5-1.5B-GGUF
	writeFileWithAge(t, filepath.Join(root, "Qwen", "Qwen2.5-1.5B-GGUF", "qwen.gguf"), []byte("ggufdata"), age)

	// 4. Temp file present -> incomplete: /copying-model
	writeFileWithAge(t, filepath.Join(root, "copying-model", "config.json"), []byte(`{}`), age)
	writeFileWithAge(t, filepath.Join(root, "copying-model", "model.safetensors"), []byte("weights"), age)
	writeFileWithAge(t, filepath.Join(root, "copying-model", "model.safetensors.part"), []byte("partial"), age)

	// 5. Recent write within stability window -> incomplete: /fresh-model
	writeFileWithAge(t, filepath.Join(root, "fresh-model", "config.json"), []byte(`{}`), 0)
	writeFileWithAge(t, filepath.Join(root, "fresh-model", "model.safetensors"), []byte("writing"), 0)

	// 6. Hidden .staging directory MUST be ignored completely!
	writeFileWithAge(t, filepath.Join(root, ".staging", "qwen-staging", "config.json"), []byte(`{}`), age)
	writeFileWithAge(t, filepath.Join(root, ".staging", "qwen-staging", "model.safetensors"), []byte("staging"), age)

	// 7. Explicit .model-ready marker -> ready
	writeFileWithAge(t, filepath.Join(root, "custom-video", "weights.custom"), []byte("abc"), age)
	writeFileWithAge(t, filepath.Join(root, "custom-video", ".model-ready"), []byte("ok"), age)

	cfg := config.Default()
	cfg.ModelDirs = []string{root}
	cfg.Completeness.RequireStableWindow = config.Duration{Duration: 10 * time.Second}

	sc := New(cfg, nil)
	snap := sc.Scan()

	if len(snap.Disks) != 1 || snap.Disks[0].TotalBytes <= 0 {
		t.Fatalf("expected disk stats for root, got %+v", snap.Disks)
	}

	assertState := func(rel string, want v1alpha1.ModelState) {
		t.Helper()
		k := labelkey.Encode(rel)
		m, ok := snap.Models[k]
		if !ok {
			t.Fatalf("model %q (key %q) not found in snapshot; keys=%v", rel, k, snap.SortedKeys())
		}
		if m.State != want {
			t.Fatalf("model %q state = %q, want %q (msg=%q)", rel, m.State, want, m.Message)
		}
	}

	assertState("qwen32", v1alpha1.StateReady)
	assertState("ds-flash", v1alpha1.StateIncomplete)
	assertState("Qwen/Qwen2.5-1.5B-GGUF", v1alpha1.StateReady)
	assertState("copying-model", v1alpha1.StateIncomplete)
	assertState("fresh-model", v1alpha1.StateIncomplete)
	assertState("custom-video", v1alpha1.StateReady)

	if _, found := snap.Models["qwen-staging"]; found {
		t.Fatalf(".staging directory should have been ignored")
	}
}

func TestScannerDiffusersAndDirectoryAliases(t *testing.T) {
	root := t.TempDir()
	writeDiffusersFixture(t, filepath.Join(root, "MiniMax-H3"))
	writeFileWithAge(t, filepath.Join(root, "lora", "turbo.safetensors"), []byte("weights"), time.Minute)
	if err := os.Mkdir(filepath.Join(root, "MiniMaxAI"), 0755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"MiniMaxAI/MiniMax-H3": "../MiniMax-H3",
		"org-alias":            "MiniMaxAI",
		"MiniMaxAI/cycle":      "..",
		"outside":              t.TempDir(),
		"broken":               "missing",
		"self":                 "self",
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.ModelDirs = []string{root}
	cfg.MaxDepth = 10
	snap := New(cfg, nil).Scan()
	if len(snap.Models) != 4 {
		t.Fatalf("expected only pipeline roots, aliases and checkpoint; got %+v", snap.Models)
	}
	for _, name := range []string{"MiniMax-H3", "MiniMaxAI/MiniMax-H3", "org-alias/MiniMax-H3", "lora"} {
		model, ok := snap.Models[labelkey.Encode(name)]
		if !ok || model.State != v1alpha1.StateReady || model.FileCount == 0 {
			t.Fatalf("missing or incomplete model %q: %+v", name, model)
		}
		if name != "lora" && model.Format != "diffusers" {
			t.Fatalf("pipeline %q: %+v", name, model)
		}
	}
	direct := snap.Models[labelkey.Encode("MiniMax-H3")]
	alias := snap.Models[labelkey.Encode("MiniMaxAI/MiniMax-H3")]
	if direct.SizeBytes != alias.SizeBytes || direct.FileCount != alias.FileCount || !direct.LastModified.Equal(alias.LastModified) {
		t.Fatalf("alias metadata differs: direct=%+v alias=%+v", direct, alias)
	}
}

func TestScanExternalPathDirectAndUnavailable(t *testing.T) {
	cfg := config.Default()
	cfg.HostRootPath = t.TempDir()
	cfg.Completeness.RequireStableWindow = config.Duration{Duration: time.Minute}
	direct := filepath.Join(t.TempDir(), "direct-model")
	writeFileWithAge(t, filepath.Join(direct, "model.gguf"), []byte("weights"), 0)
	// A conflicting host-root location must not replace an accessible direct path.
	writeFileWithAge(t, filepath.Join(cfg.HostRootPath, direct, "partial.part"), []byte("partial"), 0)
	sc := New(cfg, nil)
	sc.nowFn = func() time.Time { return time.Now().Add(2 * time.Minute) }
	got, ok := sc.ScanExternalPath(direct, "registered-key", "display-name")
	if !ok || got.State != v1alpha1.StateReady || got.Format != "gguf" || got.SizeBytes != 7 || got.FileCount != 1 || got.LastModified.IsZero() {
		t.Fatalf("expected direct directory completeness with scanner clock, got %+v, accessible=%v", got, ok)
	}
	if got.Key != "registered-key" || got.Name != "display-name" || got.RelPath != "display-name" || got.FullPath != direct || got.RootDir != filepath.Dir(direct) {
		t.Fatalf("unexpected registered identity: %+v", got)
	}
	for _, unavailable := range []string{filepath.Join(t.TempDir(), "missing"), filepath.Join(direct, "model.gguf")} {
		if got, ok := sc.ScanExternalPath(unavailable, "key", "name"); ok {
			t.Fatalf("expected unavailable/non-directory to be rejected: %s, %+v", unavailable, got)
		}
	}
}

func TestInspectRegistrationStatesAndHostIdentity(t *testing.T) {
	root, hostRoot := t.TempDir(), t.TempDir()
	cfg := config.Default()
	cfg.ModelDirs = []string{root}
	cfg.Completeness.RequireStableWindow = config.Duration{Duration: 0}
	sc := New(cfg, nil)
	ready := filepath.Join(root, "ready")
	writeFileWithAge(t, filepath.Join(ready, "model.gguf"), []byte("weights"), time.Minute)
	empty := filepath.Join(root, "empty")
	if err := os.Mkdir(empty, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(ready, "model.gguf")
	for _, tc := range []struct {
		path  string
		state v1alpha1.ModelState
	}{
		{ready, v1alpha1.StateReady},
		{empty, v1alpha1.StateIncomplete},
		{file, v1alpha1.StateIncomplete},
		{filepath.Join(root, "missing"), "absent"},
		{filepath.Join(t.TempDir(), "unmounted"), "unknown"},
	} {
		got := sc.InspectRegistration(tc.path, "registered-key", "display-name")
		if got.State != tc.state || got.FullPath != tc.path || got.Key != "registered-key" || got.Name != "display-name" {
			t.Fatalf("InspectRegistration(%s): %+v, want %s", tc.path, got, tc.state)
		}
	}
	// Same-path extra mounts are inspected even without HostRootPath.
	external := filepath.Join(t.TempDir(), "external")
	writeFileWithAge(t, filepath.Join(external, "model.gguf"), []byte("weights"), time.Minute)
	if got := sc.InspectRegistration(external, "key", "model"); got.State != v1alpha1.StateReady {
		t.Fatalf("direct extra mount: %+v", got)
	}
	cfg.HostRootPath = hostRoot
	hostPath := filepath.Join(t.TempDir(), "host-only")
	writeFileWithAge(t, filepath.Join(hostRoot, hostPath, "model.gguf"), []byte("weights"), time.Minute)
	got := sc.InspectRegistration(hostPath, "key", "model")
	if got.State != v1alpha1.StateReady || got.FullPath != hostPath || got.RootDir != filepath.Dir(hostPath) {
		t.Fatalf("host-root mount changed host identity: %+v", got)
	}
	if got := sc.InspectRegistration(hostPath+"-missing", "key", "model"); got.State != "absent" {
		t.Fatalf("host-root confirmed missing path: %+v", got)
	}
	cfg.HostRootPath = filepath.Join(t.TempDir(), "unmounted-root")
	if got := sc.InspectRegistration(hostPath, "key", "model"); got.State != "unknown" {
		t.Fatalf("unmounted host root must not report absent: %+v", got)
	}
}

func TestInspectRegistrationReadErrorsAreUnknown(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.ModelDirs = []string{root}
	cfg.Completeness.RequireStableWindow = config.Duration{Duration: 0}
	sc := New(cfg, nil)
	// A symlink loop provides a real filesystem read error even when tests run as root.
	loop := filepath.Join(root, "loop")
	if err := os.Symlink("loop", loop); err != nil {
		t.Fatal(err)
	}
	if got := sc.InspectRegistration(loop, "key", "model"); got.State != "unknown" || got.Message == "" {
		t.Fatalf("stat failure: %+v", got)
	}
	model := filepath.Join(root, "model")
	writeFileWithAge(t, filepath.Join(model, "config.json"), []byte(`{}`), time.Minute)
	index := "model.safetensors.index.json"
	if err := os.Symlink(index, filepath.Join(model, index)); err != nil {
		t.Fatal(err)
	}
	if got := sc.InspectRegistration(model, "key", "model"); got.State != "unknown" || got.Message == "" {
		t.Fatalf("index read failure: %+v", got)
	}
	// Invalid JSON is a confirmed incomplete model, not an inaccessible filesystem.
	if err := os.Remove(filepath.Join(model, index)); err != nil {
		t.Fatal(err)
	}
	writeFileWithAge(t, filepath.Join(model, index), []byte(`{`), time.Minute)
	if got := sc.InspectRegistration(model, "key", "model"); got.State != v1alpha1.StateIncomplete {
		t.Fatalf("malformed index: %+v", got)
	}
}
