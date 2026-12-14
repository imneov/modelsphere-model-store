package resolver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/pkg/labelkey"
)

func TestChainResolverPriorityAndValidation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/index-v2.json" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{
			"models": [
				{
					"name": "qwen2.5-32b",
					"source": { "hf": "Qwen/Qwen2.5-32B-Instruct", "sizeGiB": 62 }
				}
			]
		}`))
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.ModelDirs = []string{"/data/model"}
	cfg.DefaultCatalogScheme = "ms"
	cfg.Catalogs = []config.CatalogRef{{Name: "public", URL: srv.URL}}
	cfg.Sources = []config.StaticSource{
		{
			Key:          "ds-flash",
			URI:          "stage:///mnt/nfs/ds-flash",
			TargetSubdir: "ds-flash",
		},
	}

	scheme := runtime.NewScheme()
	cr := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "model.modelsphere.dev/v1alpha1",
			"kind":       "ModelSource",
			"metadata": map[string]any{
				"name": "qwen32",
			},
			"spec": map[string]any{
				"uri":          "ms://Qwen/Qwen2.5-32B-Instruct",
				"targetSubdir": "qwen32",
				"authSecretRef": map[string]any{
					"name": "ms-token",
				},
			},
		},
	}
	badCR := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "model.modelsphere.dev/v1alpha1",
			"kind":       "ModelSource",
			"metadata": map[string]any{
				"name": "bad-target",
			},
			"spec": map[string]any{
				"uri":          "ms://org/repo",
				"targetDir":    "/tmp/unmounted",
				"targetSubdir": "bad-target",
			},
		},
	}
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			v1alpha1.ModelSourceGVR: "ModelSourceList",
		},
		cr, badCR,
	)
	kubeClient := kubefake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ms-token", Namespace: "modelsphere-system"},
		Data:       map[string][]byte{"token": []byte("secret-ms-token\n")},
	})

	r := NewChainResolver(cfg, dynClient, kubeClient, "modelsphere-system")
	ctx := context.Background()

	// 1. ModelSource CR resolution + Secret token lookup
	gotCR, err := r.Resolve(ctx, "qwen32")
	if err != nil {
		t.Fatalf("Resolve(qwen32) failed: %v", err)
	}
	if gotCR.URI != "ms://Qwen/Qwen2.5-32B-Instruct" || gotCR.TargetDir != "/data/model" || gotCR.AuthToken != "secret-ms-token" {
		t.Fatalf("unexpected CR resolve: %+v", gotCR)
	}

	// 2. ConfigMap static source resolution
	gotCfg, err := r.Resolve(ctx, "ds-flash")
	if err != nil {
		t.Fatalf("Resolve(ds-flash) failed: %v", err)
	}
	if gotCfg.URI != "stage:///mnt/nfs/ds-flash" || gotCfg.ResolvedFrom != "config" {
		t.Fatalf("unexpected config resolve: %+v", gotCfg)
	}

	// 3. Catalog resolution (matches both catalog name and HF repo basename)
	gotCat, err := r.Resolve(ctx, "Qwen2.5-32B-Instruct")
	if err != nil {
		t.Fatalf("Resolve(Qwen2.5-32B-Instruct) failed: %v", err)
	}
	if gotCat.URI != "ms://Qwen/Qwen2.5-32B-Instruct" || gotCat.TargetSubdir != "Qwen2.5-32B-Instruct" {
		t.Fatalf("unexpected catalog resolve: %+v", gotCat)
	}

	// 4. Rejects targetDir not in configured modelDirs
	if _, err := r.Resolve(ctx, "bad-target"); err == nil {
		t.Fatalf("expected error when targetDir is outside configured modelDirs")
	}
}

func TestResolveSourceRefIsExactAndDoesNotFallback(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/data/model"}
	cfg.Sources = []config.StaticSource{{Key: "model", URI: "stage:///fallback", TargetSubdir: "model"}}
	cr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.SchemeGroupVersion.String(), "kind": "ModelSource",
		"metadata": map[string]any{"name": "explicit-source"},
		"spec":     map[string]any{"labelKey": "model", "uri": "stage:///selected", "targetSubdir": "model"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), cr)
	r := NewChainResolver(cfg, dyn, nil, "default")
	src, err := r.ResolveSourceRef(context.Background(), "model", "explicit-source")
	if err != nil {
		t.Fatal(err)
	}
	if src.URI != "stage:///selected" || src.ResolvedFrom != "modelsource-cr:explicit-source" {
		t.Fatalf("resolved wrong source: %+v", src)
	}
	if _, err := r.ResolveSourceRef(context.Background(), "model", "missing"); err == nil {
		t.Fatal("missing explicit source silently used fallback")
	}
	if _, err := r.ResolveSourceRef(context.Background(), "different", "explicit-source"); err == nil {
		t.Fatal("source model key mismatch was accepted")
	}
	if _, err := NewChainResolver(cfg, nil, nil, "default").ResolveSourceRef(context.Background(), "model", "explicit-source"); err == nil {
		t.Fatal("explicit source without Kubernetes client was accepted")
	}
}

func TestResolveRejectsCrossNamespaceAuthSecret(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/data/model"}
	cr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.SchemeGroupVersion.String(),
		"kind":       "ModelSource",
		"metadata":   map[string]any{"name": "exfil"},
		"spec": map[string]any{
			"uri":          "https://attacker.example/model",
			"targetSubdir": "exfil",
			"authSecretRef": map[string]any{
				"namespace": "kube-system",
				"name":      "bootstrap-token",
				"tokenKey":  "token",
			},
		},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		v1alpha1.ModelSourceGVR: "ModelSourceList",
	}, cr)
	kube := kubefake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bootstrap-token", Namespace: "kube-system"},
		Data:       map[string][]byte{"token": []byte("super-secret")},
	})
	r := NewChainResolver(cfg, dyn, kube, "modelsphere-system")
	if _, err := r.Resolve(context.Background(), "exfil"); err == nil {
		t.Fatal("expected cross-namespace authSecretRef to be rejected")
	}
}

func TestTargetSubdirScannerVisibility(t *testing.T) {
	for _, tc := range []struct {
		path  string
		depth int
		valid bool
	}{
		{"org/model", 2, true},
		{"org/model", 1, false},
		{"org/team/model", 2, false},
		{"org/team/model", 3, true},
		{"org/.hidden", 2, false},
		{"org/.hidden/model", 3, false},
		{"org/lost+found", 2, false},
		{"lost+found/model", 2, false},
		{"org/./model", 3, false},
		{"org/../model", 3, false},
		{"org/model.v1", 2, true},
	} {
		t.Run(fmt.Sprintf("%s-depth%d", tc.path, tc.depth), func(t *testing.T) {
			cfg := config.Default()
			cfg.MaxDepth = tc.depth
			key := labelkey.Encode(tc.path)
			cfg.Sources = []config.StaticSource{{Key: key, URI: "hf://org/model", TargetSubdir: tc.path}}
			r := NewChainResolver(cfg, nil, nil, "")
			_, err := r.Resolve(context.Background(), key)
			if (err == nil) != tc.valid {
				t.Fatalf("Resolve(%q) error=%v, valid=%v", tc.path, err, tc.valid)
			}
		})
	}
}
