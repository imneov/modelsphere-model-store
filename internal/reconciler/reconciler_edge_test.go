package reconciler

import (
	"context"
	"os"
	"path/filepath"
	"sync"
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

type blockingFetcher struct {
	started   chan string
	cancelled chan string
	mu        sync.Mutex
	allowDone chan struct{}
}

func (b *blockingFetcher) Fetch(ctx context.Context, req downloader.FetchRequest) error {
	select {
	case b.started <- req.StagingDir:
	default:
	}
	select {
	case <-ctx.Done():
		select {
		case b.cancelled <- req.Source.Key:
		default:
		}
		return ctx.Err()
	case <-b.allowDone:
		if err := os.MkdirAll(req.StagingDir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(req.StagingDir, "config.json"), []byte(`{}`), 0o644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(req.StagingDir, "model.safetensors"), []byte("ok"), 0o644)
	}
}

func TestReconcilerCancelOnLabelRemovalAndRestartRecovery(t *testing.T) {
	modelDir := t.TempDir()

	cfg := config.Default()
	cfg.ModelDirs = []string{modelDir}
	cfg.Completeness.RequireStableWindow = config.Duration{Duration: 0}
	cfg.Downloader.MinFreeBytes = 0
	cfg.Sources = []config.StaticSource{
		{
			Key:          "qwen72",
			URI:          "ms://Qwen/Qwen2.5-72B-Instruct",
			TargetSubdir: "qwen72",
		},
	}

	// Simulate an agent that restarted while the node still has a "downloading" label.
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gpu-node-02",
			UID:  types.UID("node-uid-999"),
			Labels: map[string]string{
				"model.modelsphere.dev/qwen72": "downloading",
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

	bf := &blockingFetcher{
		started:   make(chan string, 1),
		cancelled: make(chan string, 1),
		allowDone: make(chan struct{}),
	}

	sc := scanner.New(cfg, nil)
	res := resolver.NewChainResolver(cfg, dynClient, kubeClient, "modelsphere-system")
	dl := downloader.NewManager(cfg, res, bf, nil, nil)
	rec := New("gpu-node-02", cfg, kubeClient, dynClient, sc, dl, nil)
	ctx := context.Background()

	// 1. Restart recovery: ReconcileOnce sees "downloading" with no active job -> resumes download.
	if err := rec.ReconcileOnce(ctx, ctx); err != nil {
		t.Fatalf("ReconcileOnce recovery failed: %v", err)
	}
	var stagingDir string
	select {
	case stagingDir = <-bf.started:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected download to resume after agent restart")
	}
	if !filepath.IsAbs(stagingDir) || filepath.Dir(stagingDir) != filepath.Join(modelDir, ".staging") {
		t.Fatalf("stagingDir %q not inside user modelDir/.staging", stagingDir)
	}

	// 2. User removes the label while downloading -> cancels download and cleans stagingDir.
	curNode, err := kubeClient.CoreV1().Nodes().Get(ctx, "gpu-node-02", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	delete(curNode.Labels, "model.modelsphere.dev/qwen72")
	if _, err := kubeClient.CoreV1().Nodes().Update(ctx, curNode, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := rec.ReconcileOnce(ctx, ctx); err != nil {
		t.Fatalf("ReconcileOnce cancel failed: %v", err)
	}

	select {
	case key := <-bf.cancelled:
		if key != "qwen72" {
			t.Fatalf("unexpected cancelled key: %q", key)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("expected active download to be cancelled when label removed")
	}

	// Verify label stays absent and staging dir is removed.
	gotNode, _ := kubeClient.CoreV1().Nodes().Get(ctx, "gpu-node-02", metav1.GetOptions{})
	if _, exists := gotNode.Labels["model.modelsphere.dev/qwen72"]; exists {
		t.Fatalf("expected cancelled label to stay removed, got %v", gotNode.Labels)
	}
	if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
		t.Fatalf("expected stagingDir %s to be cleaned after cancel", stagingDir)
	}
}
