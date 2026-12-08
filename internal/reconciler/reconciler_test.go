package reconciler

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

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
