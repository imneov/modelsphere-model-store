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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(time.Millisecond)
	}
}

func testManager(t *testing.T, fetcher Fetcher, rel string) (*Manager, string) {
	t.Helper()
	root := t.TempDir()
	cfg := config.Default()
	cfg.ModelDirs = []string{root}
	cfg.Downloader.MinFreeBytes = 0
	cfg.Completeness.RequireStableWindow = config.Duration{Duration: 0}
	res := staticResolver{sources: map[string]*resolver.ResolvedSource{"model": {Key: "model", URI: "stage:///unused", TargetDir: root, TargetSubdir: rel}}}
	return NewManager(cfg, res, fetcher, nil, nil), root
}

func TestEnsureStrictlyInsideRejectsSymlinkAncestors(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{root, filepath.Join(root, "..", "outside"), filepath.Join(root, "escape", "missing", "model"), filepath.Join(root, "alias", "missing")} {
		if err := ensureStrictlyInside(root, target); err == nil {
			t.Errorf("accepted unsafe path %s", target)
		}
	}
	if err := ensureStrictlyInside(root, filepath.Join(root, "new", "model")); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadRejectsSymlinkStagingAndPromotion(t *testing.T) {
	for _, phase := range []string{"staging", "promotion"} {
		t.Run(phase, func(t *testing.T) {
			outside := t.TempDir()
			victim := filepath.Join(outside, "model")
			if err := os.MkdirAll(victim, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(victim, "sentinel"), []byte("keep"), 0644); err != nil {
				t.Fatal(err)
			}
			var called atomic.Bool
			mgr, root := testManager(t, fetcherFunc(func(_ context.Context, req FetchRequest) error {
				called.Store(true)
				if err := os.WriteFile(filepath.Join(req.StagingDir, "config.json"), []byte(`{}`), 0644); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(req.StagingDir, "model.safetensors"), []byte("weights"), 0644); err != nil {
					return err
				}
				return os.Symlink(outside, filepath.Join(req.Source.TargetDir, "org"))
			}), "org/model")
			if phase == "staging" {
				if err := os.Symlink(outside, filepath.Join(root, ".staging")); err != nil {
					t.Fatal(err)
				}
			}
			mgr.StartDownload(context.Background(), "model")
			waitFor(t, func() bool { return mgr.Snapshot()["model"].State == v1alpha1.StateFailed })
			if phase == "staging" && called.Load() {
				t.Fatal("fetch ran through staging symlink")
			}
			if _, err := os.Stat(filepath.Join(victim, "sentinel")); err != nil {
				t.Fatalf("outside victim changed: %v", err)
			}
			if err := mgr.DeleteModel("model", root, "org/model"); err == nil {
				t.Fatal("delete accepted symlink path")
			}
			if _, err := os.Stat(filepath.Join(victim, "sentinel")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTimeoutRetainsFailedJobAndCancelRemovesIt(t *testing.T) {
	mgr, _ := testManager(t, fetcherFunc(func(ctx context.Context, _ FetchRequest) error { <-ctx.Done(); return ctx.Err() }), "model")
	mgr.cfg.Downloader.Timeout = config.Duration{Duration: 25 * time.Millisecond}
	mgr.StartDownload(context.Background(), "model")
	waitFor(t, func() bool { return mgr.Snapshot()["model"].State == v1alpha1.StateFailed })
	if !strings.Contains(mgr.Snapshot()["model"].Message, "timed out") {
		t.Fatal(mgr.Snapshot())
	}
	mgr.Cancel("model")
	if len(mgr.Snapshot()) != 0 {
		t.Fatal("explicit cancel retained job")
	}
}

func TestQueuedTimeoutRetainsFailure(t *testing.T) {
	mgr, _ := testManager(t, fetcherFunc(func(context.Context, FetchRequest) error { t.Error("queued fetch ran"); return nil }), "model")
	mgr.cfg.Downloader.Timeout = config.Duration{Duration: 20 * time.Millisecond}
	// Occupy all slots to exercise cancellation before source resolution.
	for i := 0; i < cap(mgr.sem); i++ {
		mgr.sem <- struct{}{}
	}
	mgr.StartDownload(context.Background(), "model")
	waitFor(t, func() bool { return mgr.Snapshot()["model"].State == v1alpha1.StateFailed })
}

func TestDeleteWaitsForDownloadAndUsesSourceWithStaleScan(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	mgr, root := testManager(t, fetcherFunc(func(_ context.Context, req FetchRequest) error {
		close(started)
		<-release // Emulate a fetch process still exiting after cancellation.
		if err := os.WriteFile(filepath.Join(req.StagingDir, "config.json"), []byte(`{}`), 0644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(req.StagingDir, "model.safetensors"), []byte("weights"), 0644)
	}), "org/model")
	mgr.StartDownload(context.Background(), "model")
	<-started
	deleted := make(chan error, 1)
	go func() { deleted <- mgr.DeleteModel("model", "", "") }()
	waitFor(t, func() bool { return mgr.Snapshot()["model"].State == v1alpha1.StateDeleting })
	mgr.StartDownload(context.Background(), "model") // Must not replace deletion.
	select {
	case err := <-deleted:
		t.Fatalf("delete returned before writer stopped: %v", err)
	default:
	}
	close(release)
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(root, "org/model"), filepath.Join(root, ".staging/org/model")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("model remains after delete: %s (%v)", path, err)
		}
	}
	if len(mgr.Snapshot()) != 0 {
		t.Fatal(mgr.Snapshot())
	}
}

func TestDeleteStaleScanFindsPromotedSourceAcrossRoots(t *testing.T) {
	mgr, root := testManager(t, fetcherFunc(func(context.Context, FetchRequest) error { return nil }), "org/model")
	other := t.TempDir()
	mgr.cfg.ModelDirs = append(mgr.cfg.ModelDirs, other)
	for _, dir := range []string{root, other} {
		if err := os.MkdirAll(filepath.Join(dir, "org/model"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	// A scan still says absent even though the source path is now on disk.
	if err := mgr.DeleteModel("model", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, other} {
		if _, err := os.Stat(filepath.Join(dir, "org/model")); !os.IsNotExist(err) {
			t.Fatalf("stale-scan model remains: %v", err)
		}
	}
}

func TestCancelWaitsForWriterAndBlocksReplacement(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	mgr, root := testManager(t, fetcherFunc(func(ctx context.Context, req FetchRequest) error {
		calls.Add(1)
		close(started)
		<-ctx.Done()
		<-release
		return ctx.Err()
	}), "model")
	mgr.StartDownload(context.Background(), "model")
	<-started
	cancelled := make(chan struct{})
	go func() { mgr.Cancel("model"); close(cancelled) }()
	waitFor(t, func() bool { return mgr.Snapshot()["model"].State == v1alpha1.StateDeleting })
	mgr.StartDownload(context.Background(), "model")
	close(release)
	<-cancelled
	if calls.Load() != 1 {
		t.Fatal("replacement started during cancellation")
	}
	if len(mgr.Snapshot()) != 0 {
		t.Fatal(mgr.Snapshot())
	}
	if _, err := os.Stat(filepath.Join(root, ".staging/model")); !os.IsNotExist(err) {
		t.Fatalf("staging survived explicit cancel: %v", err)
	}
}

func TestTaskDownloadRetainsResultAndVerifiesBeforePromotion(t *testing.T) {
	mgr, root := testManager(t, fetcherFunc(func(_ context.Context, req FetchRequest) error {
		if err := os.WriteFile(filepath.Join(req.StagingDir, "config.json"), []byte(`{}`), 0644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(req.StagingDir, "model.safetensors"), []byte("weights"), 0644)
	}), "model")
	var sawVerifying atomic.Bool
	mgr.onChange = func() {
		if mgr.Snapshot()["model"].Verifying {
			sawVerifying.Store(true)
		}
	}
	task := &v1alpha1.ModelTask{ObjectMeta: metav1.ObjectMeta{Name: "download-a"}, Spec: v1alpha1.ModelTaskSpec{ModelKey: "model", Path: filepath.Join(root, "model")}}
	mgr.StartTaskDownload(context.Background(), task)
	waitFor(t, func() bool { return mgr.Snapshot()["model"].State == v1alpha1.StateReady })
	snap := mgr.Snapshot()["model"]
	if snap.TaskName != task.Name || snap.FullPath != task.Spec.Path || snap.DownloadedBytes == 0 || snap.Verifying || !sawVerifying.Load() {
		t.Fatalf("unexpected task result: %+v, verifying observed=%v", snap, sawVerifying.Load())
	}
	mgr.ForgetTask("model", "other-task")
	if len(mgr.Snapshot()) != 1 {
		t.Fatal("wrong task name cleared retained result")
	}
	mgr.StartTaskDownload(context.Background(), task)
	if mgr.Snapshot()["model"].State != v1alpha1.StateReady {
		t.Fatal("duplicate task replaced unacknowledged result")
	}
	mgr.ForgetTask("model", task.Name)
	if len(mgr.Snapshot()) != 0 {
		t.Fatal("terminal task was not forgotten")
	}
	// An already complete model also produces a durable success snapshot.
	mgr.StartTaskDownload(context.Background(), task)
	waitFor(t, func() bool { return mgr.Snapshot()["model"].State == v1alpha1.StateReady })
}

func TestTaskDownloadRejectsDifferentTargetAndUnsupportedSourceRef(t *testing.T) {
	for _, scenario := range []string{"different-path", "source-ref"} {
		t.Run(scenario, func(t *testing.T) {
			mgr, root := testManager(t, fetcherFunc(func(context.Context, FetchRequest) error {
				t.Error("fetch must not run for invalid task target/source")
				return nil
			}), "model")
			task := &v1alpha1.ModelTask{ObjectMeta: metav1.ObjectMeta{Name: "download-a"}, Spec: v1alpha1.ModelTaskSpec{ModelKey: "model", Path: filepath.Join(root, "model")}}
			if scenario == "different-path" {
				task.Spec.Path = filepath.Join(root, "different")
			} else {
				task.Spec.SourceRef = "explicit-source"
			}
			mgr.StartTaskDownload(context.Background(), task)
			waitFor(t, func() bool { return mgr.Snapshot()["model"].State == v1alpha1.StateFailed })
			mgr.ClearFailed("model")
			if mgr.Snapshot()["model"].TaskName != task.Name {
				t.Fatal("legacy failure clearing removed task result")
			}
			mgr.ForgetTask("model", task.Name)
			if len(mgr.Snapshot()) != 0 {
				t.Fatal("failed result was not forgotten")
			}
		})
	}
}

func TestDeleteTaskPathOnlyRemovesSpecifiedManagedRoot(t *testing.T) {
	mgr, root := testManager(t, nil, "model")
	other := t.TempDir()
	mgr.cfg.ModelDirs = append(mgr.cfg.ModelDirs, other)
	for _, dir := range []string{root, other} {
		for _, rel := range []string{"model", ".staging/model", "other-model"} {
			if err := os.MkdirAll(filepath.Join(dir, rel), 0755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := mgr.DeleteTaskPath("model", filepath.Join(root, "model")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"model", ".staging/model"} {
		if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			t.Fatalf("task target remains: %s (%v)", rel, err)
		}
		if _, err := os.Stat(filepath.Join(other, rel)); err != nil {
			t.Fatalf("other root was changed: %v", err)
		}
	}
	for _, path := range []string{root, t.TempDir(), filepath.Join(root, ".staging"), filepath.Join(root, "other-model")} {
		if err := mgr.DeleteTaskPath("model", path); err == nil {
			t.Errorf("accepted unmanaged/mismatched path %s", path)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "other-model")); err != nil {
		t.Fatal("invalid task removed another model")
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := mgr.DeleteTaskPath("model", filepath.Join(root, "alias/model")); err == nil {
		t.Fatal("accepted symlink task target")
	}
}

func TestInspectStagingDirTracksFileLevelProgress(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".locks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".locks", "m.lock"), []byte("lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"model_type":"qwen"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "model-00001.safetensors"), []byte("1234567890"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "model-00002.safetensors.part"), []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}

	prog := inspectStagingDir(dir)
	if prog.fileCount != 3 {
		t.Fatalf("fileCount = %d, want 3 (excluding .locks)", prog.fileCount)
	}
	if prog.currentFile != "model-00002.safetensors.part" {
		t.Fatalf("currentFile = %q, want model-00002.safetensors.part", prog.currentFile)
	}
	if len(prog.files) != 3 || !prog.files[0].InProgress || prog.files[0].Path != "model-00002.safetensors.part" {
		t.Fatalf("files = %+v, want .part file first with InProgress=true", prog.files)
	}
	if prog.totalBytes != int64(len(`{"model_type":"qwen"}`)+10+5) {
		t.Fatalf("totalBytes = %d, unexpected", prog.totalBytes)
	}

	settled := markFilesSettled(prog.files)
	for _, f := range settled {
		if f.InProgress {
			t.Fatalf("settled file still marked InProgress: %+v", f)
		}
	}
}
