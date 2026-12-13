package reconciler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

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
			ResourceVersion: "1",
			Name:            "gpu-node-02",
			UID:             types.UID("node-uid-999"),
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
			v1alpha1.ModelTaskGVR:   "ModelTaskList",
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

// Fake clients do not assign resource versions or return API Status errors for
// failed JSON Patch tests, so the reactor models those server behaviors.
func TestReconcilerRecomputesAfterConcurrentNodeIntent(t *testing.T) {
	for _, intent := range []string{"pending", "deleting"} {
		t.Run(intent, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			modelDir := t.TempDir()
			cfg := config.Default()
			cfg.ModelDirs = []string{modelDir}
			cfg.Downloader.MinFreeBytes = 0
			cfg.Completeness.RequireStableWindow = config.Duration{Duration: 0}
			cfg.Sources = []config.StaticSource{{Key: "model", URI: "ms://org/model", TargetSubdir: "model"}}
			modelPath := filepath.Join(modelDir, "model")
			if intent == "deleting" {
				if err := os.MkdirAll(modelPath, 0o755); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"config.json", "model.safetensors"} {
					if err := os.WriteFile(filepath.Join(modelPath, name), []byte("{}"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "node", ResourceVersion: "1", Labels: map[string]string{"model.modelsphere.dev/stale": "ready", "foreign": "keep"},
			}}
			kube := kubefake.NewSimpleClientset(node)
			patchCalls := 0
			kube.PrependReactor("patch", "nodes", func(action ktesting.Action) (bool, runtime.Object, error) {
				patchCalls++
				var ops []jsonPatchOp
				if err := json.Unmarshal(action.(ktesting.PatchAction).GetPatch(), &ops); err != nil {
					t.Fatal(err)
				}
				wantVersion := "2"
				if patchCalls == 1 {
					wantVersion = "1"
				}
				if len(ops) < 2 || ops[0].Op != "test" || ops[0].Path != "/metadata/resourceVersion" || ops[0].Value != wantVersion {
					t.Fatalf("patch lacks observed resourceVersion precondition: %+v", ops)
				}
				if patchCalls != 1 {
					return false, nil, nil
				}
				concurrent := node.DeepCopy()
				concurrent.ResourceVersion = "2"
				concurrent.Labels["model.modelsphere.dev/model"] = intent
				if err := kube.Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"), concurrent, ""); err != nil {
					t.Fatal(err)
				}
				return true, nil, apierrors.NewInvalid(schema.GroupKind{Kind: "Node"}, node.Name,
					field.ErrorList{field.Invalid(field.NewPath("metadata", "resourceVersion"), "1", "test failed: current version is 2")})
			})
			bf := &blockingFetcher{started: make(chan string, 1), cancelled: make(chan string, 1), allowDone: make(chan struct{})}
			dl := downloader.NewManager(cfg, resolver.NewChainResolver(cfg, nil, kube, "default"), bf, nil, nil)
			rec := New(node.Name, cfg, kube, nil, scanner.New(cfg, nil), dl, nil)
			if err := rec.ReconcileOnce(ctx, ctx); err != nil {
				t.Fatal(err)
			}
			if patchCalls != 2 {
				t.Fatalf("expected retry from fresh Node, got %d patches", patchCalls)
			}
			got, err := kube.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got.Labels["foreign"] != "keep" {
				t.Fatalf("foreign label changed: %v", got.Labels)
			}
			if intent == "pending" {
				select {
				case <-bf.started:
				case <-time.After(3 * time.Second):
					t.Fatal("concurrent pending intent was lost")
				}
				if got.Labels["model.modelsphere.dev/model"] != "downloading" && got.Labels["model.modelsphere.dev/model"] != "pending" {
					t.Fatalf("download intent overwritten: %v", got.Labels)
				}
				dl.Cancel("model")
			} else {
				if _, err := os.Stat(modelPath); !os.IsNotExist(err) {
					t.Fatalf("concurrent deleting intent was lost: %v", err)
				}
				if _, exists := got.Labels["model.modelsphere.dev/model"]; exists {
					t.Fatalf("deleted model label remains: %v", got.Labels)
				}
			}
		})
	}
}

func TestReconcilerPreservesFailedDeletion(t *testing.T) {
	for _, diskState := range []v1alpha1.ModelState{v1alpha1.StateReady, v1alpha1.StateIncomplete} {
		t.Run(string(diskState), func(t *testing.T) {
			ctx := context.Background()
			cfg := config.Default()
			cfg.ModelDirs = []string{t.TempDir()}
			cfg.Completeness.RequireStableWindow = config.Duration{Duration: 0}
			modelPath := filepath.Join(cfg.ModelDirs[0], "model")
			if err := os.MkdirAll(modelPath, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(modelPath, "config.json"), []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}
			if diskState == v1alpha1.StateReady {
				if err := os.WriteFile(filepath.Join(modelPath, "model.safetensors"), []byte("weights"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// Exercise DeleteModel's real refusal to delete outside its configured roots.
			downloaderCfg := *cfg
			downloaderCfg.ModelDirs = []string{t.TempDir()}
			dl := downloader.NewManager(&downloaderCfg, nil, nil, nil, nil)
			kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "node", ResourceVersion: "1", Labels: map[string]string{"model.modelsphere.dev/model": "deleting"},
			}})
			rec := New("node", cfg, kube, nil, scanner.New(cfg, nil), dl, nil)
			for pass := 0; pass < 2; pass++ {
				if err := rec.ReconcileOnce(ctx, ctx); err != nil {
					t.Fatal(err)
				}
				got, err := kube.CoreV1().Nodes().Get(ctx, "node", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if got.Labels["model.modelsphere.dev/model"] != "deleting" {
					t.Fatalf("failed deletion overwritten: %v", got.Labels)
				}
				status := rec.LastState().Status
				if len(status.Models) != 1 || status.Models[0].State != v1alpha1.StateDeleting || status.Models[0].Message == "" || status.ReadyCount != 0 {
					t.Fatalf("missing deletion failure status: %+v", status)
				}
				if _, err := os.Stat(modelPath); err != nil {
					t.Fatal(fmt.Errorf("failed deletion must leave model intact: %w", err))
				}
			}
		})
	}
}

func TestDownloadDeadlinePublishesFailureWithoutRestart(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{t.TempDir()}
	cfg.Downloader.MinFreeBytes = 0
	cfg.Downloader.Timeout = config.Duration{Duration: 100 * time.Millisecond}
	cfg.Sources = []config.StaticSource{{Key: "model", URI: "hf://org/model", TargetSubdir: "model"}}
	kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node", ResourceVersion: "1", Labels: map[string]string{"model.modelsphere.dev/model": "downloading"},
	}})
	fetcher := &blockingFetcher{started: make(chan string, 2), cancelled: make(chan string, 2), allowDone: make(chan struct{})}
	dl := downloader.NewManager(cfg, resolver.NewChainResolver(cfg, nil, nil, ""), fetcher, nil, nil)
	rec := New("node", cfg, kube, nil, scanner.New(cfg, nil), dl, nil)
	ctx := context.Background()
	if err := rec.ReconcileOnce(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fetcher.started:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}
	deadline := time.After(3 * time.Second)
	for dl.Snapshot()["model"].State != v1alpha1.StateFailed {
		select {
		case <-deadline:
			t.Fatal("deadline did not retain failure")
		case <-time.After(time.Millisecond):
		}
	}
	for pass := 0; pass < 3; pass++ {
		if err := rec.ReconcileOnce(ctx, ctx); err != nil {
			t.Fatal(err)
		}
		node, err := kube.CoreV1().Nodes().Get(ctx, "node", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if node.Labels["model.modelsphere.dev/model"] != "failed" || dl.Snapshot()["model"].State != v1alpha1.StateFailed {
			t.Fatalf("timeout failure lost: labels=%v jobs=%v", node.Labels, dl.Snapshot())
		}
	}
	select {
	case <-fetcher.started:
		t.Fatal("timed out download restarted automatically")
	default:
	}
	// A user resetting the published failed label to pending still retries.
	node, err := kube.CoreV1().Nodes().Get(ctx, "node", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node.Labels["model.modelsphere.dev/model"] = "pending"
	if _, err := kube.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := rec.ReconcileOnce(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	defer dl.Cancel("model")
	select {
	case <-fetcher.started:
	case <-time.After(3 * time.Second):
		t.Fatal("explicit retry did not start")
	}
}
