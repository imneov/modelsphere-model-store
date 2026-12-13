package reconciler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/internal/downloader"
	"github.com/modelsphere/model-store/internal/resolver"
	"github.com/modelsphere/model-store/internal/scanner"
)

func TestReconcilerEndToEndPhase1AndPhase2(t *testing.T) {
	modelDir := t.TempDir()
	sharedSrc := filepath.Join(t.TempDir(), "ds-flash-src")

	// Pre-existing local model on disk (Phase 1): qwen32
	qwenDir := filepath.Join(modelDir, "qwen32")
	if err := os.MkdirAll(qwenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(qwenDir, "config.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(qwenDir, "model.safetensors"), []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Shared storage source for Phase 2 label-triggered download: ds-flash
	if err := os.MkdirAll(sharedSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedSrc, "config.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedSrc, "model.safetensors"), []byte("ds-weights"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.ModelDirs = []string{modelDir}
	cfg.Completeness.RequireStableWindow = config.Duration{Duration: 0}
	cfg.Downloader.MinFreeBytes = 0
	cfg.Downloader.ProgressInterval = config.Duration{Duration: 50 * time.Millisecond}
	cfg.Sources = []config.StaticSource{
		{
			Key:          "ds-flash",
			URI:          "stage://" + sharedSrc,
			TargetSubdir: "ds-flash",
		},
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			ResourceVersion: "1",
			Name:            "gpu-node-01",
			UID:             types.UID("node-uid-12345"),
			Labels: map[string]string{
				"nvidia.com/gpu.product":         "NVIDIA-H100-80GB-HBM3",
				"model.modelsphere.dev/stale-m1": "ready", // Should be removed because not on disk
			},
		},
	}

	kubeClient := kubefake.NewSimpleClientset(node)
	scheme := runtime.NewScheme()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			v1alpha1.ModelTaskGVR:   "ModelTaskList",
			v1alpha1.NodeModelGVR:   "NodeModelList",
			v1alpha1.ModelSourceGVR: "ModelSourceList",
		},
	)

	sc := scanner.New(cfg, nil)
	res := resolver.NewChainResolver(cfg, dynClient, kubeClient, "modelsphere-system")
	notifyCh := make(chan struct{}, 20)
	dl := downloader.NewManager(cfg, res, nil, func() {
		select {
		case notifyCh <- struct{}{}:
		default:
		}
	}, nil)

	rec := New("gpu-node-01", cfg, kubeClient, dynClient, sc, dl, nil)
	ctx := context.Background()

	// --- Phase 1: Disk scan -> Node label + NodeModel CR with OwnerReference -> Node ---
	nmSeed := &v1alpha1.NodeModel{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node-01"},
		Spec: v1alpha1.NodeModelSpec{Demands: map[string]v1alpha1.SchedulingDemand{
			"qwen32": {PrewarmRequested: true}, "ds-flash": {DeploymentPlanned: true},
		}}}
	seed, err := nmSeed.ToUnstructured()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dynClient.Resource(v1alpha1.NodeModelGVR).Create(ctx, seed, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := rec.ReconcileOnce(ctx, ctx); err != nil {
		t.Fatalf("Phase 1 ReconcileOnce failed: %v", err)
	}

	gotNode, err := kubeClient.CoreV1().Nodes().Get(ctx, "gpu-node-01", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if gotNode.Labels["model.modelsphere.dev/qwen32"] != "ready" {
		t.Fatalf("expected qwen32=ready, got labels=%v", gotNode.Labels)
	}
	if _, exists := gotNode.Labels["model.modelsphere.dev/stale-m1"]; exists {
		t.Fatalf("expected stale-m1 label to be cleaned up")
	}
	if gotNode.Labels["nvidia.com/gpu.product"] != "NVIDIA-H100-80GB-HBM3" {
		t.Fatalf("foreign node label was modified: %v", gotNode.Labels)
	}

	// Verify NodeModel CR has OwnerReference -> Node and zero finalizers.
	nmU, err := dynClient.Resource(v1alpha1.NodeModelGVR).Get(ctx, "gpu-node-01", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected NodeModel CR to be created: %v", err)
	}
	nm, err := v1alpha1.NodeModelFromUnstructured(nmU)
	if err != nil {
		t.Fatal(err)
	}
	if len(nm.OwnerReferences) != 1 || nm.OwnerReferences[0].UID != node.UID || nm.OwnerReferences[0].Kind != "Node" {
		t.Fatalf("unexpected OwnerReferences: %+v", nm.OwnerReferences)
	}
	if len(nm.Finalizers) != 0 {
		t.Fatalf("NodeModel should not have finalizers, got %v", nm.Finalizers)
	}
	if nm.Status.ReadyCount != 1 {
		t.Fatalf("expected ReadyCount=1, got %+v", nm.Status)
	}

	// --- Phase 2: Trigger download by setting node label model.modelsphere.dev/ds-flash=pending ---
	gotNode.Labels["model.modelsphere.dev/ds-flash"] = "pending"
	if _, err := kubeClient.CoreV1().Nodes().Update(ctx, gotNode, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := rec.ReconcileOnce(ctx, ctx); err != nil {
		t.Fatalf("Phase 2 trigger ReconcileOnce failed: %v", err)
	}

	// Wait for download to promote and reconcile to ready.
	deadline := time.After(5 * time.Second)
	for {
		if err := rec.ReconcileOnce(ctx, ctx); err != nil {
			t.Fatal(err)
		}
		n, err := kubeClient.CoreV1().Nodes().Get(ctx, "gpu-node-01", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if n.Labels["model.modelsphere.dev/ds-flash"] == "ready" {
			break
		}
		select {
		case <-notifyCh:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatalf("timed out waiting for ds-flash to become ready; labels=%v", n.Labels)
		}
	}

	// --- Safety check: manual rm -rf on disk removes label and CR entry ---
	if err := os.RemoveAll(qwenDir); err != nil {
		t.Fatal(err)
	}
	if err := rec.ReconcileOnce(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	gotNode, _ = kubeClient.CoreV1().Nodes().Get(ctx, "gpu-node-01", metav1.GetOptions{})
	if _, exists := gotNode.Labels["model.modelsphere.dev/qwen32"]; exists {
		t.Fatalf("expected qwen32 label to be removed after disk deletion")
	}

	// --- Explicit delete via label=deleting removes ds-flash from disk and removes label ---
	gotNode.Labels["model.modelsphere.dev/ds-flash"] = "deleting"
	if _, err := kubeClient.CoreV1().Nodes().Update(ctx, gotNode, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := rec.ReconcileOnce(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	gotNode, _ = kubeClient.CoreV1().Nodes().Get(ctx, "gpu-node-01", metav1.GetOptions{})
	if _, exists := gotNode.Labels["model.modelsphere.dev/ds-flash"]; exists {
		t.Fatalf("expected ds-flash label to be removed after explicit delete")
	}
	if _, err := os.Stat(filepath.Join(modelDir, "ds-flash")); !os.IsNotExist(err) {
		t.Fatalf("expected ds-flash directory to be deleted from disk")
	}
}

func TestReconcilerRegisteredExternalPaths(t *testing.T) {
	for _, scenario := range []string{"unmounted", "host-root", "existing-scan"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			cfg := config.Default()
			cfg.ModelDirs = []string{t.TempDir()}
			cfg.Completeness.RequireStableWindow = config.Duration{Duration: 0}
			addedAt := metav1.NewTime(time.Date(2026, 12, 1, 1, 2, 3, 0, time.UTC))
			registered := v1alpha1.RegisteredLocalPath{
				Key: "external-model", Path: filepath.Join(t.TempDir(), "host", "external-model"), AddedAt: &addedAt,
			}
			var inspectedPath string
			switch scenario {
			case "host-root":
				cfg.HostRootPath = t.TempDir()
				registered.Name = "custom-model-name"
				inspectedPath = filepath.Join(cfg.HostRootPath, registered.Path)
			case "existing-scan":
				inspectedPath = filepath.Join(cfg.ModelDirs[0], registered.Key)
			}
			if inspectedPath != "" {
				if err := os.MkdirAll(inspectedPath, 0o755); err != nil {
					t.Fatal(err)
				}
				for name, data := range map[string]string{"config.json": "{}", "model.safetensors": "weights"} {
					if err := os.WriteFile(filepath.Join(inspectedPath, name), []byte(data), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", ResourceVersion: "1", UID: "new-node-uid"}}
			nm := &v1alpha1.NodeModel{
				ObjectMeta: metav1.ObjectMeta{
					Name:            node.Name,
					OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: node.Name, UID: "old-node-uid"}},
				},
				Spec: v1alpha1.NodeModelSpec{RegisteredPaths: []v1alpha1.RegisteredLocalPath{registered},
					Demands: map[string]v1alpha1.SchedulingDemand{registered.Key: {PrewarmRequested: true}}},
			}
			u, err := nm.ToUnstructured()
			if err != nil {
				t.Fatal(err)
			}
			kubeClient := kubefake.NewSimpleClientset(node)
			dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.ModelTaskGVR: "ModelTaskList"}, u)
			rec := New(node.Name, cfg, kubeClient, dynClient, scanner.New(cfg, nil), nil, nil)
			if err := rec.ReconcileOnce(ctx, ctx); err != nil {
				t.Fatal(err)
			}
			gotU, err := dynClient.Resource(v1alpha1.NodeModelGVR).Get(ctx, node.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := v1alpha1.NodeModelFromUnstructured(gotU)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotU.Object["spec"], u.Object["spec"]) {
				t.Fatalf("owner/status sync changed registration spec: got %+v, want %+v", got.Spec, nm.Spec)
			}
			if len(got.OwnerReferences) != 1 || got.OwnerReferences[0].UID != node.UID {
				t.Fatalf("owner was not refreshed: %+v", got.OwnerReferences)
			}
			if len(got.Status.Models) != 1 {
				t.Fatalf("expected one registered model, got %+v", got.Status)
			}
			entry := got.Status.Models[0]
			if scenario == "unmounted" || scenario == "existing-scan" {
				if entry.File.State != "unknown" || entry.FullPath != registered.Path || got.Status.ReadyCount != 0 || entry.Scheduling.Eligible {
					t.Fatalf("unverified registration or wrong-path alias reported ready: %+v", entry)
				}
				gotNode, err := kubeClient.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if _, exists := gotNode.Labels[cfg.LabelPrefix+"/"+registered.Key]; exists {
					t.Fatal("unverified path advertised")
				}
				return
			}
			if got.Status.ReadyCount != 1 || entry.Source != "local" || entry.Format != "safetensors" || entry.FileCount != 2 || entry.SizeBytes != 9 {
				t.Fatalf("real disk completeness was not reported: %+v", entry)
			}
			wantPath, wantName := registered.Path, registered.Name
			if wantName == "" {
				wantName = filepath.Base(registered.Path)
			}
			if entry.FullPath != wantPath || entry.RootDir != filepath.Dir(wantPath) || entry.Name != wantName || entry.RelPath != wantName {
				t.Fatalf("wrong model identity or path: %+v", entry)
			}
			gotNode, err := kubeClient.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if gotNode.Labels[cfg.LabelPrefix+"/"+registered.Key] != "ready" {
				t.Fatalf("registration not retained in node labels: %+v", gotNode.Labels)
			}

			if scenario == "host-root" {
				// A missing shard must be reported as incomplete, rather than
				// retaining the registration's initially ready state.
				if err := os.WriteFile(filepath.Join(inspectedPath, "model.safetensors.index.json"), []byte(`{"weight_map":{"layer":"missing.safetensors"}}`), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := rec.ReconcileOnce(ctx, ctx); err != nil {
					t.Fatal(err)
				}
				entry = rec.LastState().Status.Models[0]
				if entry.State != v1alpha1.StateIncomplete || !strings.Contains(entry.Message, "missing 1/1 shards") || entry.FullPath != registered.Path {
					t.Fatalf("expected real incomplete model at original host path: %+v", entry)
				}
			}
		})
	}
}

func TestReconcilerRegisteredPathsReadFailure(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.ModelDirs = []string{t.TempDir()}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", ResourceVersion: "1", Labels: map[string]string{"model.modelsphere.dev/external-model": "ready"}}}
	kubeClient := kubefake.NewSimpleClientset(node)
	dynClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	forbidden := apierrors.NewForbidden(v1alpha1.NodeModelGVR.GroupResource(), node.Name, errors.New("access denied"))
	dynClient.PrependReactor("get", "nodemodels", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden
	})
	rec := New(node.Name, cfg, kubeClient, dynClient, scanner.New(cfg, nil), nil, nil)
	if err := rec.ReconcileOnce(ctx, ctx); !apierrors.IsForbidden(err) {
		t.Fatalf("expected NodeModel read failure, got %v", err)
	}
	for _, action := range kubeClient.Actions() {
		if action.GetVerb() == "patch" {
			t.Fatalf("node labels were patched despite unreadable registrations: %+v", action)
		}
	}
}
