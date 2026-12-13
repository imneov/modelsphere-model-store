package reconciler

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/internal/downloader"
	"github.com/modelsphere/model-store/internal/resolver"
	"github.com/modelsphere/model-store/internal/scanner"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

type modelTaskFixture struct {
	reconciler *Reconciler
	dyn        *dynamicfake.FakeDynamicClient
	kube       *kubefake.Clientset
	cfg        *config.Config
	ctx        context.Context
}

type gatedStageFetcher struct {
	next    downloader.Fetcher
	started chan struct{}
	release chan struct{}
}

func (f *gatedStageFetcher) Fetch(ctx context.Context, req downloader.FetchRequest) error {
	close(f.started)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.release:
		return f.next.Fetch(ctx, req)
	}
}

func newModelTaskFixture(t *testing.T, fetcher downloader.Fetcher) *modelTaskFixture {
	t.Helper()
	cfg := config.Default()
	cfg.ModelDirs = []string{t.TempDir()}
	cfg.Completeness.RequireStableWindow = config.Duration{Duration: 0}
	cfg.Downloader.MinFreeBytes = 0
	cfg.Downloader.ProgressInterval = config.Duration{Duration: 10 * time.Millisecond}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.NodeModelGVR: "NodeModelList", v1alpha1.ModelSourceGVR: "ModelSourceList", v1alpha1.ModelTaskGVR: "ModelTaskList"})
	kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "task-node", UID: "task-node-uid", ResourceVersion: "1", Labels: map[string]string{"test-node": "true"}}})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	res := resolver.NewChainResolver(cfg, dyn, kube, "modelsphere-system")
	dl := downloader.NewManager(cfg, res, fetcher, func() {}, nil)
	f := &modelTaskFixture{reconciler: New("task-node", cfg, kube, dyn, scanner.New(cfg, nil), dl, nil), dyn: dyn, kube: kube, cfg: cfg, ctx: ctx}
	return f
}

func (f *modelTaskFixture) createTask(t *testing.T, task *v1alpha1.ModelTask) {
	t.Helper()
	task.Spec.NodeName = "task-node"
	if task.Spec.Path == "" {
		task.Spec.Path = filepath.Join(f.cfg.ModelDirs[0], task.Spec.ModelKey)
	}
	u, err := task.ToUnstructured()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.dyn.Resource(v1alpha1.ModelTaskGVR).Create(f.ctx, u, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func writeTaskModel(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"config.json": "{}", "model.safetensors": "weights"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *modelTaskFixture) demand(t *testing.T, keys ...string) {
	t.Helper()
	nm := &v1alpha1.NodeModel{ObjectMeta: metav1.ObjectMeta{Name: "task-node"}, Spec: v1alpha1.NodeModelSpec{Demands: map[string]v1alpha1.SchedulingDemand{}}}
	for _, key := range keys {
		nm.Spec.Demands[key] = v1alpha1.SchedulingDemand{PrewarmRequested: true}
	}
	u, err := nm.ToUnstructured()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.dyn.Resource(v1alpha1.NodeModelGVR).Create(f.ctx, u, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (f *modelTaskFixture) waitTasks(t *testing.T, names ...string) map[string]*v1alpha1.ModelTask {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := f.reconciler.ReconcileOnce(f.ctx, f.ctx); err != nil {
			t.Fatal(err)
		}
		all := map[string]*v1alpha1.ModelTask{}
		complete := true
		for _, name := range names {
			u, err := f.dyn.Resource(v1alpha1.ModelTaskGVR).Get(f.ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			task, err := v1alpha1.ModelTaskFromUnstructured(u)
			if err != nil {
				t.Fatal(err)
			}
			all[name] = task
			if !task.Status.Terminal() {
				complete = false
			}
		}
		if complete {
			return all
		}
		if time.Now().After(deadline) {
			t.Fatalf("tasks did not complete: %+v", all)
		}
		select {
		case <-f.ctx.Done():
			t.Fatal(f.ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

func TestModelTasksDownloadAndVerifyIndependently(t *testing.T) {
	gate := &gatedStageFetcher{started: make(chan struct{}), release: make(chan struct{})}
	f := newModelTaskFixture(t, gate)
	gate.next = downloader.NewMultiFetcher(f.cfg.Downloader)
	localPath := filepath.Join(f.cfg.ModelDirs[0], "local")
	writeTaskModel(t, localPath)
	sourceDir := filepath.Join(t.TempDir(), "source")
	writeTaskModel(t, sourceDir)
	source := &v1alpha1.ModelSource{ObjectMeta: metav1.ObjectMeta{Name: "download-source"}, Spec: v1alpha1.ModelSourceSpec{LabelKey: "download", URI: "stage://" + sourceDir, TargetDir: f.cfg.ModelDirs[0], TargetSubdir: "download"}}
	// ModelSource uses the real staging downloader and exact resource reference.
	sourceData := map[string]any{"apiVersion": v1alpha1.SchemeGroupVersion.String(), "kind": "ModelSource", "metadata": map[string]any{"name": source.Name}, "spec": map[string]any{"labelKey": source.Spec.LabelKey, "uri": source.Spec.URI, "targetDir": source.Spec.TargetDir, "targetSubdir": source.Spec.TargetSubdir}}
	if _, err := f.dyn.Resource(v1alpha1.ModelSourceGVR).Create(f.ctx, &unstructured.Unstructured{Object: sourceData}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.demand(t, "download", "local")
	for _, task := range []*v1alpha1.ModelTask{
		{ObjectMeta: metav1.ObjectMeta{Name: "task-download", CreationTimestamp: metav1.Now()}, Spec: v1alpha1.ModelTaskSpec{ModelKey: "download", Type: "download", SourceRef: "download-source"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "task-verify", CreationTimestamp: metav1.Now()}, Spec: v1alpha1.ModelTaskSpec{ModelKey: "local", Type: "verify", Path: localPath}},
	} {
		f.createTask(t, task)
	}
	if err := f.reconciler.ReconcileOnce(f.ctx, f.ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.started:
	case <-time.After(5 * time.Second):
		t.Fatal("stage download was not started")
	}
	if err := f.reconciler.ReconcileOnce(f.ctx, f.ctx); err != nil {
		t.Fatal(err)
	}
	// The real stage transfer is held at its entry boundary. Local verification
	// must finish while that independent download remains running.
	for name, want := range map[string]string{"task-download": "running", "task-verify": "succeeded"} {
		u, err := f.dyn.Resource(v1alpha1.ModelTaskGVR).Get(f.ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		task, err := v1alpha1.ModelTaskFromUnstructured(u)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status.State != want {
			t.Fatalf("%s state while stage is gated = %s, want %s", name, task.Status.State, want)
		}
	}
	close(gate.release)
	got := f.waitTasks(t, "task-download", "task-verify")
	for name, task := range got {
		if task.Status.State != "succeeded" || task.Status.StartedAt == nil || task.Status.FinishedAt == nil {
			t.Fatalf("%s lifecycle: %+v", name, task.Status)
		}
	}
	// Both tasks must have independently reached running before their terminal writes.
	running := map[string]bool{}
	for _, action := range f.dyn.Actions() {
		if action.GetResource() == v1alpha1.ModelTaskGVR && action.GetVerb() == "update" {
			update := action.(clienttesting.UpdateAction)
			data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(update.GetObject())
			if err != nil {
				t.Fatal(err)
			}
			if status, ok := data["status"].(map[string]any); ok && status["state"] == "running" {
				meta := data["metadata"].(map[string]any)
				running[meta["name"].(string)] = true
			}
		}
	}
	if !running["task-download"] || !running["task-verify"] {
		t.Fatalf("independent running transitions: %v", running)
	}
	if err := f.reconciler.ReconcileOnce(f.ctx, f.ctx); err != nil {
		t.Fatal(err)
	}
	u, err := f.dyn.Resource(v1alpha1.NodeModelGVR).Get(f.ctx, "task-node", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	nm, err := v1alpha1.NodeModelFromUnstructured(u)
	if err != nil {
		t.Fatal(err)
	}
	ready := map[string]bool{}
	for _, entry := range nm.Status.Models {
		ready[entry.Key] = entry.File.State == "ready" && entry.Scheduling.Eligible
	}
	if !ready["download"] || !ready["local"] {
		t.Fatalf("observed files: %+v", nm.Status.Models)
	}
	node, _ := f.kube.CoreV1().Nodes().Get(f.ctx, "task-node", metav1.GetOptions{})
	for _, key := range []string{"download", "local"} {
		if node.Labels[f.cfg.LabelPrefix+"/"+key] != "ready" {
			t.Fatalf("labels: %v", node.Labels)
		}
	}
}

func TestModelTaskDeleteCancelsEarlierWork(t *testing.T) {
	f := newModelTaskFixture(t, nil)
	modelPath := filepath.Join(f.cfg.ModelDirs[0], "model")
	writeTaskModel(t, modelPath)
	f.demand(t, "model")
	node, _ := f.kube.CoreV1().Nodes().Get(f.ctx, "task-node", metav1.GetOptions{})
	node.Labels[f.cfg.LabelPrefix+"/model"] = "ready"
	if _, err := f.kube.CoreV1().Nodes().Update(f.ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	oldTime := metav1.NewTime(time.Now().Add(-time.Minute))
	f.createTask(t, &v1alpha1.ModelTask{ObjectMeta: metav1.ObjectMeta{Name: "task-old-download", CreationTimestamp: oldTime}, Spec: v1alpha1.ModelTaskSpec{ModelKey: "model", Type: "download", Path: modelPath, CancelRequested: true}, Status: v1alpha1.ModelTaskStatus{State: "running", StartedAt: &oldTime}})
	f.createTask(t, &v1alpha1.ModelTask{ObjectMeta: metav1.ObjectMeta{Name: "task-delete", CreationTimestamp: metav1.Now()}, Spec: v1alpha1.ModelTaskSpec{ModelKey: "model", Type: "delete", Path: modelPath}})
	got := f.waitTasks(t, "task-old-download", "task-delete")
	if got["task-old-download"].Status.State != "cancelled" || got["task-delete"].Status.State != "succeeded" {
		t.Fatalf("delete ordering: old=%+v delete=%+v", got["task-old-download"].Status, got["task-delete"].Status)
	}
	if _, err := os.Stat(modelPath); !os.IsNotExist(err) {
		t.Fatalf("deleted directory still exists: %v", err)
	}
	for range 3 {
		if err := f.reconciler.ReconcileOnce(f.ctx, f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	node, _ = f.kube.CoreV1().Nodes().Get(f.ctx, "task-node", metav1.GetOptions{})
	if _, ok := node.Labels[f.cfg.LabelPrefix+"/model"]; ok {
		t.Fatalf("deleted file republished: %v", node.Labels)
	}
	if _, err := os.Stat(modelPath); !os.IsNotExist(err) {
		t.Fatalf("cancelled download recreated the directory: %v", err)
	}
}

func TestModelTaskRetryKeepsFailedHistory(t *testing.T) {
	f := newModelTaskFixture(t, nil)
	modelPath := filepath.Join(f.cfg.ModelDirs[0], "model")
	writeTaskModel(t, modelPath)
	finished := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	failed := &v1alpha1.ModelTask{ObjectMeta: metav1.ObjectMeta{Name: "task-failed", CreationTimestamp: finished}, Spec: v1alpha1.ModelTaskSpec{ModelKey: "model", Type: "verify", Path: modelPath}, Status: v1alpha1.ModelTaskStatus{State: "failed", Message: "prior incomplete files", StartedAt: &finished, FinishedAt: &finished}}
	f.createTask(t, failed)
	f.createTask(t, &v1alpha1.ModelTask{ObjectMeta: metav1.ObjectMeta{Name: "task-retry", CreationTimestamp: metav1.Now()}, Spec: v1alpha1.ModelTaskSpec{ModelKey: "model", Type: "verify", Path: modelPath, RetryOf: failed.Name}})
	got := f.waitTasks(t, "task-failed", "task-retry")
	if got["task-failed"].Status.State != "failed" || got["task-failed"].Status.Message != "prior incomplete files" || !got["task-failed"].Status.FinishedAt.Equal(&finished) {
		t.Fatalf("prior failure changed: %+v", got["task-failed"])
	}
	if got["task-retry"].Status.State != "succeeded" || got["task-retry"].Spec.RetryOf != failed.Name {
		t.Fatalf("retry result: %+v", got["task-retry"])
	}
}
