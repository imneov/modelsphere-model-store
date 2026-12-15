package apiserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
)

func TestAPIServerCRUDAndNodeLabeling(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/data/model"}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "rg-member",
			Labels: map[string]string{
				"nvidia.com/gpu.product": "NVIDIA-H100-80GB-HBM3",
			},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			},
		},
	}

	nm := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "model.modelsphere.dev/v1alpha1",
			"kind":       "NodeModel",
			"metadata":   map[string]any{"name": "rg-member"},
			"status": map[string]any{
				"nodeName":   "rg-member",
				"readyCount": int64(1),
				"totalCount": int64(1),
				"disks": []any{
					map[string]any{
						"path":           "/data/model",
						"totalBytes":     int64(2_000_000_000_000),
						"availableBytes": int64(1_200_000_000_000),
					},
				},
				"models": []any{
					map[string]any{
						"key":       "qwen2.5-1.5b-instruct",
						"name":      "qwen2.5-1.5b-instruct",
						"relPath":   "qwen2.5-1.5b-instruct",
						"rootDir":   "/data/model",
						"fullPath":  "/data/model/qwen2.5-1.5b-instruct",
						"state":     "ready",
						"source":    "ms://Qwen/Qwen2.5-1.5B-Instruct",
						"sizeBytes": int64(1_116_691_496),
					},
				},
			},
		},
	}

	kubeClient := kubefake.NewSimpleClientset(node)
	scheme := runtime.NewScheme()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{
			v1alpha1.NodeModelGVR: "NodeModelList",
			v1alpha1.ModelTaskGVR: "ModelTaskList", v1alpha1.ModelSourceGVR: "ModelSourceList",
		},
		nm,
	)

	srv := New(cfg, kubeClient, dynClient, nil, nil)
	h := srv.Handler()

	// 1. GET /api/v1/nodes
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /nodes = %d: %s", rec.Code, rec.Body.String())
	}

	// 2. GET /api/v1/model-files
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/model-files?node=rg-member", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /model-files = %d: %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Items []ModelFileItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].Source != "ModelScope/Qwen/Qwen2.5-1.5B-Instruct" {
		t.Fatalf("unexpected model files: %+v", listResp.Items)
	}

	// 3. POST /api/v1/model-files -> upserts ModelSource CR and sets node label = pending
	body, _ := json.Marshal(CreateModelFileRequest{
		Source:       "modelscope",
		Repo:         "XingChen-AGI/Xing4.1-Preview",
		Nodes:        []string{"rg-member"},
		TargetDir:    "/data/model",
		TargetSubdir: "xing4.1-preview",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/model-files", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /model-files = %d: %s", rec.Code, rec.Body.String())
	}

	updatedNode, err := kubeClient.CoreV1().Nodes().Get(t.Context(), "rg-member", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if updatedNode.Labels["model.modelsphere.dev/xing4.1-preview"] != "" {
		t.Fatalf("expected node label pending, got %v", updatedNode.Labels)
	}

	// 4. DELETE with deleteDisk=true -> sets label to deleting
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/model-files/rg-member/xing4.1-preview?deleteDisk=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /model-files = %d: %s", rec.Code, rec.Body.String())
	}
	updatedNode, _ = kubeClient.CoreV1().Nodes().Get(t.Context(), "rg-member", metav1.GetOptions{})
	if updatedNode.Labels["model.modelsphere.dev/xing4.1-preview"] != "" {
		t.Fatalf("expected node label deleting, got %v", updatedNode.Labels)
	}
}

func TestBatchDeleteRoute(t *testing.T) {
	for _, tc := range []struct {
		name, method, route string
		deleteDisk          bool
		wantStatus          int
		wantState           string
	}{
		{"old POST cannot delete", http.MethodPost, "/api/v1/model-files/batch-delete", true, http.StatusNotFound, "ready"},
		{"DELETE removes label", http.MethodDelete, "/api/v1/model-files", false, http.StatusOK, ""},
		{"DELETE requests disk removal", http.MethodDelete, "/api/v1/model-files", true, http.StatusBadGateway, "ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const fullKey = "model.modelsphere.dev/model-a"
			kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{fullKey: "ready"}}})
			srv := New(config.Default(), kube, nil, nil, nil)
			body, err := json.Marshal(BatchDeleteRequest{Items: []DeleteTarget{{Node: "node-a", Key: "model-a"}}, DeleteDisk: tc.deleteDisk})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.route, bytes.NewReader(body)))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			node, err := kube.CoreV1().Nodes().Get(t.Context(), "node-a", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if node.Labels[fullKey] != tc.wantState {
				t.Fatalf("label = %q, want %q", node.Labels[fullKey], tc.wantState)
			}
			if tc.wantState == "" {
				if _, found := node.Labels[fullKey]; found {
					t.Fatal("label was not removed")
				}
			}
			if tc.method == http.MethodPost {
				for _, action := range kube.Actions() {
					if action.GetVerb() != "get" && action.GetVerb() != "list" {
						t.Fatalf("old POST mutated Kubernetes: %v", action)
					}
				}
			}
		})
	}
}

func TestToCRName(t *testing.T) {
	seen := map[string]string{}
	for _, key := range []string{"qwen", "Qwen", "qwen_32b", "qwen-32b", "qwen.32b", "qwen..32b", "qwen.-32b", "___", strings.Repeat("a", 63), strings.Repeat("a", 64), strings.Repeat("a", 63) + "b"} {
		name := toCRName(key)
		if errs := validation.IsDNS1123Subdomain(name); len(errs) != 0 {
			t.Fatalf("%q -> invalid name %q: %v", key, name, errs)
		}
		if len(name) > 63 {
			t.Fatalf("name too long: %q", name)
		}
		if previous, exists := seen[name]; exists {
			t.Fatalf("%q and %q collide as %q", previous, key, name)
		}
		seen[name] = key
		if len(key) <= 63 && len(validation.IsDNS1123Subdomain(key)) == 0 {
			if name != key {
				t.Fatalf("valid name %q changed to %q", key, name)
			}
		} else {
			digest := sha256.Sum256([]byte(key))
			suffix := fmt.Sprintf("-%x", digest[:4])
			if !strings.HasSuffix(name, suffix) {
				t.Fatalf("%q missing digest suffix %q", name, suffix)
			}
		}
		if toCRName(key) != name {
			t.Fatalf("name is not deterministic for %q", key)
		}
	}
}

func TestUpsertModelSourceDistinctKeys(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	srv := New(config.Default(), nil, dyn, nil, nil)
	for _, key := range []string{"Qwen", "qwen", "qwen_32b", "qwen-32b"} {
		uri := "hf://org/" + key
		if err := srv.upsertModelSource(t.Context(), key, uri, "", "/data/model", key, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"Qwen", "qwen", "qwen_32b", "qwen-32b"} {
		obj, err := dyn.Resource(v1alpha1.ModelSourceGVR).Get(t.Context(), toCRName(key), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		actualKey, _, _ := unstructured.NestedString(obj.Object, "spec", "labelKey")
		uri, _, _ := unstructured.NestedString(obj.Object, "spec", "uri")
		if actualKey != key || uri != "hf://org/"+key {
			t.Fatalf("source overwritten: %v", obj.Object)
		}
	}
}

func TestUpsertModelSourcePreservesSettingsAndRejectsDifferentKey(t *testing.T) {
	for _, existingKey := range []string{"model-a", "other-model", ""} {
		t.Run("existing-key="+existingKey, func(t *testing.T) {
			settings := map[string]any{
				"authSecretRef":  map[string]any{"name": "private-hub", "namespace": "models", "tokenKey": "token"},
				"allowPatterns":  []any{"*.safetensors", "config.json"},
				"ignorePatterns": []any{"*.bin"},
			}
			spec := map[string]any{"labelKey": existingKey, "uri": "hf://new/model", "revision": "new", "sizeBytes": int64(10), "targetDir": config.Default().ModelDirs[0], "targetSubdir": "model-a"}
			for field, value := range settings {
				spec[field] = value
			}
			existing := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": v1alpha1.SchemeGroupVersion.String(), "kind": v1alpha1.ModelSourceGVK.Kind,
				"metadata": map[string]any{"name": "model-a"}, "spec": spec,
			}}
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.ModelSourceGVR: "ModelSourceList", v1alpha1.ModelTaskGVR: "ModelTaskList"}, existing)
			kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})
			srv := New(config.Default(), kube, dyn, nil, nil)
			body, err := json.Marshal(CreateModelFileRequest{Source: "huggingface", Repo: "new/model", Node: "node-a", TargetSubdir: "model-a", Revision: "new", SizeBytes: 20})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/model-files", bytes.NewReader(body)))
			obj, err := dyn.Resource(v1alpha1.ModelSourceGVR).Get(t.Context(), "model-a", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if existingKey != "model-a" {
				if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "labelKey") {
					t.Fatalf("mismatch status = %d: %s", rec.Code, rec.Body.String())
				}
				if !reflect.DeepEqual(obj.Object, existing.Object) {
					t.Fatalf("mismatched source changed: %v", obj.Object)
				}
				if len(kube.Actions()) != 0 {
					t.Fatalf("mismatched source triggered node actions: %v", kube.Actions())
				}
				for _, action := range dyn.Actions() {
					if action.GetVerb() != "get" && action.GetVerb() != "list" {
						t.Fatalf("mismatched source mutated: %v", action)
					}
				}
				return
			}
			if rec.Code != http.StatusCreated {
				t.Fatalf("update status = %d: %s", rec.Code, rec.Body.String())
			}
			for field, want := range settings {
				got, found, err := unstructured.NestedFieldCopy(obj.Object, "spec", field)
				if err != nil || !found || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s = %v, want %v (found %v, err %v)", field, got, want, found, err)
				}
			}
			for field, want := range map[string]any{"labelKey": "model-a", "uri": "hf://new/model", "revision": "new", "sizeBytes": int64(20), "targetDir": config.Default().ModelDirs[0], "targetSubdir": "model-a"} {
				got, _, err := unstructured.NestedFieldCopy(obj.Object, "spec", field)
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s = %v, want %v (err %v)", field, got, want, err)
				}
			}
		})
	}
}

func TestUpsertModelSourceLegacyNames(t *testing.T) {
	for _, tc := range []struct{ key, legacyName string }{
		{"Qwen", "qwen"},
		{"qwen_32b", "qwen-32b"},
	} {
		key := tc.key
		for _, legacyKey := range []string{key, "other-model"} {
			t.Run(key+"/legacy-key="+legacyKey, func(t *testing.T) {
				settings := map[string]any{
					"authSecretRef":  map[string]any{"name": "private-hub", "namespace": "models", "tokenKey": "token"},
					"allowPatterns":  []any{"*.safetensors"},
					"ignorePatterns": []any{"*.bin"},
				}
				spec := map[string]any{"labelKey": legacyKey, "uri": "hf://new/model", "revision": "new", "targetDir": "/data/model", "targetSubdir": key}
				for field, value := range settings {
					spec[field] = value
				}
				legacy := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": v1alpha1.SchemeGroupVersion.String(), "kind": v1alpha1.ModelSourceGVK.Kind,
					"metadata": map[string]any{"name": tc.legacyName}, "spec": spec,
				}}
				dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.ModelTaskGVR: "ModelTaskList", v1alpha1.ModelSourceGVR: "ModelSourceList"}, legacy)
				srv := New(config.Default(), nil, dyn, nil, nil)
				if err := srv.upsertModelSource(t.Context(), key, "hf://new/model", "new", "/data/model", key, 20); err != nil {
					t.Fatal(err)
				}
				objects, err := dyn.Resource(v1alpha1.ModelSourceGVR).List(t.Context(), metav1.ListOptions{})
				if err != nil {
					t.Fatal(err)
				}
				wantCount := 1
				updatedName := tc.legacyName
				if legacyKey != key {
					wantCount = 2
					updatedName = toCRName(key)
					unchanged, err := dyn.Resource(v1alpha1.ModelSourceGVR).Get(t.Context(), tc.legacyName, metav1.GetOptions{})
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(unchanged.Object, legacy.Object) {
						t.Fatalf("other key's legacy source changed: %v", unchanged.Object)
					}
				}
				if len(objects.Items) != wantCount {
					t.Fatalf("source count = %d, want %d: %v", len(objects.Items), wantCount, objects.Items)
				}
				updated, err := dyn.Resource(v1alpha1.ModelSourceGVR).Get(t.Context(), updatedName, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				for field, want := range map[string]any{"labelKey": key, "uri": "hf://new/model", "revision": "new", "targetDir": "/data/model", "targetSubdir": key, "sizeBytes": int64(20)} {
					got, _, err := unstructured.NestedFieldCopy(updated.Object, "spec", field)
					if err != nil || !reflect.DeepEqual(got, want) {
						t.Fatalf("%s = %v, want %v (err %v)", field, got, want, err)
					}
				}
				for field, want := range settings {
					got, found, err := unstructured.NestedFieldCopy(updated.Object, "spec", field)
					if legacyKey == key {
						if err != nil || !found || !reflect.DeepEqual(got, want) {
							t.Fatalf("legacy %s = %v, want %v (found %v, err %v)", field, got, want, found, err)
						}
					} else if err != nil || found {
						t.Fatalf("other key's %s copied to new source: %v (found %v, err %v)", field, got, found, err)
					}
				}
			})
		}
	}
}

func TestModelFileRecipeMatching(t *testing.T) {
	var hits atomic.Int64
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/index-v2.json" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"models":[{"name":"recipe-a","displayName":"Recipe A","source":{"hf":"Org/Model-A","ms":"Other/Model-A"}},{"name":"empty-source"}]}`)
	}))
	defer index.Close()
	cfg := config.Default()
	cfg.Catalogs = []config.CatalogRef{{Name: "catalog-a", URL: index.URL}}
	models := []any{}
	matches := map[string]bool{"recipe-a": true, "label-source": true}
	cases := []struct {
		key, rel, name, source string
		match                  bool
	}{
		{"rel", "MODEL-A", "unmatched", "", true},
		{"normalized-rel", " ./ORG/Model-A/ ", "unmatched", "", true},
		{"normalized-source", "unmatched", "unmatched", "hf://./Org/Model-A/", true},
		{"name", "unmatched", "RECIPE-A", "", true},
		{"hf", "unmatched", "unmatched", "HF://ORG/MODEL-A", true},
		{"ms", "unmatched", "unmatched", "ms://other/model-a", true},
		{"miss", "model", "other", "hf://Org/Model-A-extra", false},
	}
	for _, tc := range cases {
		matches[tc.key] = tc.match
		models = append(models, map[string]any{"key": tc.key, "relPath": tc.rel, "name": tc.name, "source": tc.source, "state": "ready"})
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{cfg.LabelPrefix + "/recipe-a": "pending", cfg.LabelPrefix + "/label-source": "pending"}}}
	nm := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "model.modelsphere.dev/v1alpha1", "kind": "NodeModel", "metadata": map[string]any{"name": "node-a"}, "status": map[string]any{"nodeName": "node-a", "models": models}}}
	ms := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "model.modelsphere.dev/v1alpha1", "kind": "ModelSource", "metadata": map[string]any{"name": "label-source"}, "spec": map[string]any{"uri": "hf://Org/Model-A"}}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.NodeModelGVR: "NodeModelList", v1alpha1.ModelTaskGVR: "ModelTaskList", v1alpha1.ModelSourceGVR: "ModelSourceList"}, nm, ms)
	srv := New(cfg, kubefake.NewSimpleClientset(node), dyn, nil, nil)
	for range 2 {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/model-files", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
		}
		var body struct {
			Items []ModelFileItem `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Items) != len(cases)+2 {
			t.Fatalf("unexpected rows: %+v", body.Items)
		}
		for _, item := range body.Items {
			want := matches[item.Key]
			if (item.MatchedRecipe != nil) != want {
				t.Errorf("row %s match = %+v", item.Key, item.MatchedRecipe)
			}
			if want && item.MatchedRecipe != nil && *item.MatchedRecipe != (RecipeRef{Catalog: "catalog-a", Model: "recipe-a", DisplayName: "Recipe A"}) {
				t.Errorf("unexpected ref: %+v", item.MatchedRecipe)
			}
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("cache fetched %d times", hits.Load())
	}
	// Concurrent readers must reuse the same cached index without data races.
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { srv.loadRecipeCatalogs(t.Context()) })
	}
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("concurrent cache fetched %d times", hits.Load())
	}
	// Expired successful data remains available while the catalog is offline.
	index.Close()
	cached := srv.catalogCache[index.URL]
	cached.checkedAt = time.Now().Add(-6 * time.Minute)
	srv.catalogCache[index.URL] = cached
	if got := srv.loadRecipeCatalogs(t.Context()); len(got) != 2 {
		t.Fatalf("offline stale recipes: %+v", got)
	}
	if got := matchRecipe(srv.loadRecipeCatalogs(t.Context()), "", "hf://", "ms://"); got != nil {
		t.Fatalf("empty source matched: %+v", got)
	}
	// A cold server with no cached index still lists every local row and omits
	// recipe metadata when the remote catalog cannot be reached.
	cold := New(cfg, kubefake.NewSimpleClientset(node), dyn, nil, nil)
	rec := httptest.NewRecorder()
	cold.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/model-files", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("cold offline list = %d: %s", rec.Code, rec.Body.String())
	}
	var offline struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &offline); err != nil {
		t.Fatal(err)
	}
	if len(offline.Items) != len(cases)+2 {
		t.Fatalf("cold offline rows = %d", len(offline.Items))
	}
	for _, item := range offline.Items {
		if _, ok := item["matchedRecipe"]; ok {
			t.Fatalf("cold offline emitted matchedRecipe: %s", rec.Body.String())
		}
	}
}

func TestRecipeCatalogFallbackAndLocalFiles(t *testing.T) {
	const doc = `{"models":[{"name":"recipe","source":{"hf":"org/model"}}]}`
	var hits atomic.Int64
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/index-v2.json" {
			fmt.Fprint(w, "invalid JSON")
			return
		}
		if r.URL.Path != "/index.json" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, doc)
	}))
	defer index.Close()
	dir := t.TempDir()
	file := filepath.Join(dir, "index.json")
	if err := os.WriteFile(file, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{index.URL, index.URL + "/index.json", dir, "file://" + file} {
		t.Run(url, func(t *testing.T) {
			cfg := config.Default()
			cfg.Catalogs = []config.CatalogRef{{Name: "test", URL: url}}
			srv := New(cfg, nil, nil, nil, nil)
			got := matchRecipe(srv.loadRecipeCatalogs(t.Context()), "MODEL")
			if got == nil || got.Model != "recipe" {
				t.Fatalf("recipe = %+v", got)
			}
		})
	}
	if hits.Load() != 3 {
		t.Fatalf("HTTP fallback/direct requests = %d", hits.Load())
	}
	cfg := config.Default()
	cfg.Catalogs = []config.CatalogRef{{Name: "missing", URL: filepath.Join(dir, "missing.json")}, {Name: "working", URL: file}}
	srv := New(cfg, nil, nil, nil, nil)
	if got := matchRecipe(srv.loadRecipeCatalogs(t.Context()), "model"); got == nil || got.Catalog != "working" {
		t.Fatalf("unavailable catalog hid working catalog: %+v", got)
	}
}

func TestLocalRegistrationLifecycle(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/models"}
	cfg.Catalogs = nil
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		v1alpha1.NodeModelGVR: "NodeModelList", v1alpha1.ModelTaskGVR: "ModelTaskList", v1alpha1.ModelSourceGVR: "ModelSourceList",
	})
	kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid"}})
	srv := New(cfg, kube, dyn, nil, nil)
	// Preloaded catalog proves the immediately visible registration matches its display name.
	cfg.Catalogs = []config.CatalogRef{{Name: "test", URL: "cached"}}
	srv.catalogCache = map[string]recipeCatalogCache{"cached": {checkedAt: time.Now(), models: []recipeCatalogModel{{Name: "recipe-a", DisplayName: "Recipe A"}}}}
	for _, localPath := range []string{"/models-other/recipe-a"} {
		body, _ := json.Marshal(CreateModelFileRequest{Source: "LoCaL", LocalPath: " " + localPath + "/ ", Name: "recipe-a", Node: "node-a", TargetDir: "/ignored"})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/model-files", bytes.NewReader(body)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
		}
		var created map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if created["fullPath"] != localPath || created["name"] != "recipe-a" || created["source"] != "local" || created["label"] != "" {
			t.Fatalf("unexpected response: %v", created)
		}
		nm, err := dyn.Resource(v1alpha1.NodeModelGVR).Get(t.Context(), "node-a", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		registrations, _, _ := unstructured.NestedSlice(nm.Object, "spec", "registeredPaths")
		if len(registrations) != 1 || registrations[0].(map[string]any)["path"] != localPath {
			t.Fatalf("registration not updated in place: %v", registrations)
		}
		if owners := nm.GetOwnerReferences(); len(owners) != 1 || owners[0].UID != "node-uid" || owners[0].Kind != "Node" {
			t.Fatalf("missing Node owner: %v", owners)
		}
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/model-files", nil))
		var list struct {
			Items []ModelFileItem `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != 1 {
			t.Fatalf("immediate items: %s", rec.Body.String())
		}
		item := list.Items[0]
		if item.SourceType != "local-registered" || item.Source != "Local (手动添加)" || item.FullPath != localPath || item.RelPath != "recipe-a" || item.RootDir != filepath.Dir(localPath) || item.State != v1alpha1.StatePending || item.Eligible || item.CreatedAt == "" || item.UpdatedAt == "" || item.MatchedRecipe == nil || item.MatchedRecipe.Model != "recipe-a" {
			t.Fatalf("unexpected immediate item: %+v", item)
		}
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/model-files/node-a/recipe-a?deleteDisk=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
	node, _ := kube.CoreV1().Nodes().Get(t.Context(), "node-a", metav1.GetOptions{})
	if _, found := node.Labels[cfg.LabelPrefix+"/recipe-a"]; found {
		t.Fatalf("external path left a deletion label: %v", node.Labels)
	}
	nm, _ := dyn.Resource(v1alpha1.NodeModelGVR).Get(t.Context(), "node-a", metav1.GetOptions{})
	registrations, _, _ := unstructured.NestedSlice(nm.Object, "spec", "registeredPaths")
	if len(registrations) != 0 {
		t.Fatalf("registration remains: %v", registrations)
	}
	for _, action := range dyn.Actions() {
		if action.GetResource() == v1alpha1.ModelSourceGVR && action.GetVerb() != "list" {
			t.Fatalf("local registration touched ModelSource: %v", action)
		}
	}
}

func TestLocalRegistrationValidationAndDefaults(t *testing.T) {
	for _, tc := range []struct {
		path, name, fallback, wantName string
		wantStatus                     int
	}{
		{path: "relative/path", wantStatus: 400},
		{path: "/", wantStatus: 400},
		{path: "/models/..", wantStatus: 400},
		{path: "/models/a/../b", wantStatus: 400},
		{path: "/mnt/model", name: ".", wantStatus: 400},
		{path: "/mnt/model", name: "/", wantStatus: 400},
		{path: "/models/org/model", wantName: "org/model", wantStatus: 201},
		{path: "/models-other/model", wantName: "model", wantStatus: 201},
		{fallback: "/mnt/model", wantName: "model", wantStatus: 201},
	} {
		t.Run(tc.path+tc.name+tc.fallback, func(t *testing.T) {
			cfg := config.Default()
			cfg.ModelDirs = []string{"/models"}
			kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})
			srv := New(cfg, kube, dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.NodeModelGVR: "NodeModelList", v1alpha1.ModelTaskGVR: "ModelTaskList"}), nil, nil)
			body, _ := json.Marshal(CreateModelFileRequest{Source: "local", LocalPath: tc.path, Repo: tc.fallback, Name: tc.name, Node: "node-a"})
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/model-files", bytes.NewReader(body)))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			if tc.wantName != "" {
				var result map[string]any
				json.Unmarshal(rec.Body.Bytes(), &result)
				if result["name"] != tc.wantName {
					t.Fatalf("name = %v", result)
				}
			}
		})
	}
	kube := kubefake.NewSimpleClientset()
	srv := New(config.Default(), kube, nil, nil, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/model-files", strings.NewReader(`{"source":"local","localPath":"/mnt/model","node":"missing"}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("missing node accepted: %d", rec.Code)
	}
}

func TestLocalRegistrationPreservesStatusAndOtherRegistrations(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/models"}
	cfg.Catalogs = nil
	nm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.SchemeGroupVersion.String(), "kind": "NodeModel", "metadata": map[string]any{"name": "node-a"},
		"spec": map[string]any{"registeredPaths": []any{
			map[string]any{"key": "other", "name": "other", "path": "/models/other"},
			map[string]any{"key": "model", "name": "model", "path": "/mnt/new"},
		}},
		"status": map[string]any{"nodeName": "node-a", "readyCount": int64(2), "models": []any{
			map[string]any{"key": "model", "name": "model", "fullPath": "/mnt/new", "state": "ready", "source": "local"},
			map[string]any{"key": "explicit", "name": "explicit", "fullPath": "/models/explicit", "state": "ready", "source": "local-registered"},
		}},
	}}
	status, _, _ := unstructured.NestedMap(nm.Object, "status")
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.NodeModelGVR: "NodeModelList", v1alpha1.ModelTaskGVR: "ModelTaskList", v1alpha1.ModelSourceGVR: "ModelSourceList"}, nm)
	kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})
	srv := New(cfg, kube, dyn, nil, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/model-files", strings.NewReader(`{"source":"local","localPath":"/mnt/new","name":"model","node":"node-a"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d: %s", rec.Code, rec.Body.String())
	}
	updated, _ := dyn.Resource(v1alpha1.NodeModelGVR).Get(t.Context(), "node-a", metav1.GetOptions{})
	gotStatus, _, _ := unstructured.NestedMap(updated.Object, "status")
	if !reflect.DeepEqual(status, gotStatus) {
		t.Fatalf("status changed: %v", gotStatus)
	}
	registrations, _, _ := unstructured.NestedSlice(updated.Object, "spec", "registeredPaths")
	if len(registrations) != 2 || registrations[0].(map[string]any)["key"] != "other" || registrations[1].(map[string]any)["path"] != "/mnt/new" {
		t.Fatalf("registrations changed incorrectly: %v", registrations)
	}
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/model-files", nil))
	var list struct {
		Items []ModelFileItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 3 {
		t.Fatalf("duplicate or missing rows: %+v", list.Items)
	}
	for _, item := range list.Items {
		if item.SourceType != "local-registered" {
			t.Fatalf("wrong status source: %+v", item)
		}
	}
	// The last reported external path also prevents repeated delete requests from scheduling disk deletion.
	for range 2 {
		if err := srv.applyDelete(t.Context(), "node-a", "model", true); err != nil {
			t.Fatal(err)
		}
		node, _ := kube.CoreV1().Nodes().Get(t.Context(), "node-a", metav1.GetOptions{})
		if _, found := node.Labels[cfg.LabelPrefix+"/model"]; found {
			t.Fatalf("external status scheduled deletion: %v", node.Labels)
		}
	}
	updated, _ = dyn.Resource(v1alpha1.NodeModelGVR).Get(t.Context(), "node-a", metav1.GetOptions{})
	registrations, _, _ = unstructured.NestedSlice(updated.Object, "spec", "registeredPaths")
	if len(registrations) != 1 || registrations[0].(map[string]any)["key"] != "other" {
		t.Fatalf("other registration removed: %v", registrations)
	}
}

func TestLocalRegistrationDeleteProtectsAliases(t *testing.T) {
	for _, tc := range []struct {
		name, key, wantState string
		lingeringStatus      bool
	}{
		{name: "alias without status", key: "alias"},
		{name: "alias with lingering status", key: "alias", lingeringStatus: true},
		{name: "matching key can delete", key: "actual", wantState: ""},
		{name: "matching status key can delete", key: "actual", wantState: "", lingeringStatus: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.ModelDirs = []string{"/models"}
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				v1alpha1.NodeModelGVR: "NodeModelList", v1alpha1.ModelTaskGVR: "ModelTaskList", v1alpha1.ModelSourceGVR: "ModelSourceList",
			})
			kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})
			srv := New(cfg, kube, dyn, nil, nil)
			body, err := json.Marshal(CreateModelFileRequest{Source: "local", LocalPath: "/models/actual", Name: tc.key, Node: "node-a"})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/model-files", bytes.NewReader(body)))
			if rec.Code != http.StatusCreated {
				t.Fatalf("register = %d: %s", rec.Code, rec.Body.String())
			}
			if tc.lingeringStatus {
				nm, err := dyn.Resource(v1alpha1.NodeModelGVR).Get(t.Context(), "node-a", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				nm.Object["status"] = map[string]any{"models": []any{map[string]any{"key": tc.key, "fullPath": "/models/actual", "state": "ready"}}}
				if _, err := dyn.Resource(v1alpha1.NodeModelGVR).UpdateStatus(t.Context(), nm, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			attempts := 1
			if tc.lingeringStatus {
				attempts = 2
			}
			for range attempts {
				rec = httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/model-files/node-a/"+tc.key+"?deleteDisk=true", nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
				}
				node, err := kube.CoreV1().Nodes().Get(t.Context(), "node-a", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				value, found := node.Labels[cfg.LabelPrefix+"/"+tc.key]
				if value != tc.wantState || (tc.wantState == "" && found) {
					t.Fatalf("deletion label = %q (found %v), want %q", value, found, tc.wantState)
				}
			}
			nm, err := dyn.Resource(v1alpha1.NodeModelGVR).Get(t.Context(), "node-a", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			model, err := v1alpha1.NodeModelFromUnstructured(nm)
			if err != nil {
				t.Fatal(err)
			}
			if len(model.Spec.RegisteredPaths) != 1 {
				t.Fatalf("managed registration not retained: %+v", model.Spec.RegisteredPaths)
			}
		})
	}
}

func TestFetchRepoSizeAndDownloadingProgress(t *testing.T) {
	msMux := http.NewServeMux()
	msMux.HandleFunc("/api/v1/models/Org/Demo/repo/files", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Data": map[string]any{
				"Files": []map[string]any{
					{"Type": "blob", "Size": 1000},
					{"Type": "tree", "Size": 99999},
					{"Type": "blob", "Size": 2500},
				},
			},
		})
	})
	msSrv := httptest.NewServer(msMux)
	defer msSrv.Close()

	hfMux := http.NewServeMux()
	hfMux.HandleFunc("/api/models/Org/DemoHF", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"siblings": []map[string]any{
				{"size": 500},
				{"size": 100, "lfs": map[string]any{"size": 4000}},
			},
		})
	})
	hfSrv := httptest.NewServer(hfMux)
	defer hfSrv.Close()

	hub := NewHubClient()
	hub.modelScopeEndpoint = msSrv.URL
	hub.hfEndpoint = hfSrv.URL

	msSize, err := hub.FetchRepoSize(t.Context(), "modelscope", "Org/Demo")
	if err != nil || msSize != 3500 {
		t.Fatalf("modelscope size = (%d, %v), want (3500, nil)", msSize, err)
	}
	hfSize, err := hub.FetchRepoSize(t.Context(), "huggingface", "Org/DemoHF")
	if err != nil || hfSize != 4500 {
		t.Fatalf("huggingface size = (%d, %v), want (4500, nil)", hfSize, err)
	}

	cfg := &config.Config{ModelDirs: []string{"/models"}, LabelPrefix: "model.modelsphere.dev"}
	scheme := runtime.NewScheme()
	nm := &v1alpha1.NodeModel{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-1"},
		Status: v1alpha1.NodeModelStatus{
			NodeName: "gpu-1",
			Models: []v1alpha1.NodeModelEntry{{
				Key:             "Demo",
				Name:            "Demo",
				RelPath:         "Demo",
				RootDir:         "/models",
				FullPath:        "/models/Demo",
				State:           v1alpha1.StateDownloading,
				Source:          "ms://Org/Demo",
				DownloadedBytes: 700,
				ExpectedBytes:   0,
			}},
		},
	}
	nmU, err := nm.ToUnstructured()
	if err != nil {
		t.Fatal(err)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		v1alpha1.NodeModelGVR: "NodeModelList",
		v1alpha1.ModelTaskGVR: "ModelTaskList", v1alpha1.ModelSourceGVR: "ModelSourceList",
	}, nmU)
	kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-1"}})
	srv := New(cfg, kube, dyn, hub, nil)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/model-files", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/model-files = %d: %s", rec.Code, rec.Body.String())
	}
	var res struct {
		Items []ModelFileItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 1 || res.Items[0].ExpectedBytes != 3500 {
		t.Fatalf("items = %+v, want expectedBytes=3500", res.Items)
	}
}

func TestListNodesAgentHealthAndCreateGuard(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/data/model"}

	nodeHealthy := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "h800-01",
			Labels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-H800"},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	nodeBrokenAgent := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "h800-36",
			Labels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-H800"},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	nodeMissingAgent := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "cpu-01"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}

	podHealthy := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "model-store-agent-ok",
			Namespace: "console-system",
			Labels:    map[string]string{"app.kubernetes.io/component": "agent"},
		},
		Spec: corev1.PodSpec{NodeName: "h800-01"},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	podImagePull := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "model-store-agent-bad",
			Namespace: "console-system",
			Labels:    map[string]string{"app.kubernetes.io/component": "agent"},
		},
		Spec: corev1.PodSpec{NodeName: "h800-36"},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "agent",
				State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "Back-off pulling image \"ghcr.io/modelsphere/model-store:0.2.1\"",
					},
				},
			}},
		},
	}

	kube := kubefake.NewSimpleClientset(nodeHealthy, nodeBrokenAgent, nodeMissingAgent, podHealthy, podImagePull)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			v1alpha1.NodeModelGVR:   "NodeModelList",
			v1alpha1.ModelTaskGVR:   "ModelTaskList",
			v1alpha1.ModelSourceGVR: "ModelSourceList",
		},
	)

	srv := New(cfg, kube, dyn, nil, nil)
	srv.SetAgentPodLookup("console-system", "app.kubernetes.io/component=agent")
	h := srv.Handler()

	// 1. GET /api/v1/nodes splits nodeReady and agentReady with exact diagnostics.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /nodes = %d: %s", rec.Code, rec.Body.String())
	}
	var nodeResp struct {
		Items []NodeSummary `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &nodeResp); err != nil {
		t.Fatal(err)
	}
	byName := map[string]NodeSummary{}
	for _, item := range nodeResp.Items {
		byName[item.Name] = item
	}
	if ok := byName["h800-01"]; !ok.NodeReady || ok.AgentReady == nil || !*ok.AgentReady || ok.AgentStatus != "Ready" {
		t.Fatalf("h800-01 = %+v, want nodeReady=true agentReady=true status=Ready", ok)
	}
	if bad := byName["h800-36"]; !bad.NodeReady || bad.AgentReady == nil || *bad.AgentReady || bad.AgentStatus != "ImagePullBackOff" || !strings.Contains(bad.AgentMessage, "Back-off pulling image") {
		t.Fatalf("h800-36 = %+v, want agentReady=false ImagePullBackOff", bad)
	}
	if miss := byName["cpu-01"]; !miss.NodeReady || miss.AgentReady == nil || *miss.AgentReady || miss.AgentStatus != "Missing" {
		t.Fatalf("cpu-01 = %+v, want agentReady=false Missing", miss)
	}

	// 2. POST /api/v1/model-files rejects nodes whose agent is unhealthy.
	badBody, _ := json.Marshal(CreateModelFileRequest{
		Source: "modelscope",
		Repo:   "Qwen/Qwen3.6-35B-A3B",
		Nodes:  []string{"h800-36"},
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/model-files", bytes.NewReader(badBody)))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "ImagePullBackOff") {
		t.Fatalf("POST to broken node = %d: %s, want 409 ImagePullBackOff", rec.Code, rec.Body.String())
	}

	// 3. POST /api/v1/model-files to healthy node succeeds and defaults subdir to <org>/<repo>.
	okBody, _ := json.Marshal(CreateModelFileRequest{
		Source: "modelscope",
		Repo:   "Qwen/Qwen3.6-35B-A3B",
		Nodes:  []string{"h800-01"},
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/model-files", bytes.NewReader(okBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST to healthy node = %d: %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created["targetSubdir"] != "Qwen/Qwen3.6-35B-A3B" {
		t.Fatalf("targetSubdir = %v, want Qwen/Qwen3.6-35B-A3B", created["targetSubdir"])
	}
}

func TestStableCreatedAtDoesNotDriftDuringDownload(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/models"}
	cfg.Catalogs = nil

	t0 := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	t1 := t0.Add(15 * time.Minute)
	t2 := t0.Add(30 * time.Minute)

	nm := &v1alpha1.NodeModel{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: v1alpha1.NodeModelStatus{
			NodeName: "node-a",
			Models: []v1alpha1.NodeModelEntry{
				{
					Key:          "qwen",
					Name:         "qwen",
					RelPath:      "qwen",
					RootDir:      "/models",
					FullPath:     "/models/qwen",
					State:        v1alpha1.StateDownloading,
					File:         v1alpha1.FileStatus{State: "incomplete"},
					LastModified: &metav1.Time{Time: t1},
					UpdatedAt:    &metav1.Time{Time: t1},
				},
			},
		},
	}
	nmU, _ := nm.ToUnstructured()
	task := &v1alpha1.ModelTask{
		ObjectMeta: metav1.ObjectMeta{Name: "task-1", CreationTimestamp: metav1.NewTime(t0)},
		Spec:       v1alpha1.ModelTaskSpec{NodeName: "node-a", ModelKey: "qwen", Type: v1alpha1.TaskDownload, Path: "/models/qwen"},
		Status:     v1alpha1.ModelTaskStatus{State: v1alpha1.TaskRunning, FileCount: 4, CurrentFile: "model.safetensors.part"},
	}
	taskU, _ := task.ToUnstructured()

	kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		v1alpha1.NodeModelGVR:   "NodeModelList",
		v1alpha1.ModelTaskGVR:   "ModelTaskList",
		v1alpha1.ModelSourceGVR: "ModelSourceList",
	}, nmU, taskU)
	srv := New(cfg, kube, dyn, nil, nil)

	readCreatedAt := func() ModelFileItem {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/model-files", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Items []ModelFileItem `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Items) != 1 {
			t.Fatalf("got %d items, want 1", len(resp.Items))
		}
		return resp.Items[0]
	}

	first := readCreatedAt()
	if first.CreatedAt != t0.Format(time.RFC3339) {
		t.Fatalf("first CreatedAt = %q, want %q", first.CreatedAt, t0.Format(time.RFC3339))
	}
	if first.FileCount != 4 {
		t.Fatalf("first FileCount = %d, want 4", first.FileCount)
	}

	// Simulate LastModified advancing on a later poll while downloading.
	nm.Status.Models[0].LastModified = &metav1.Time{Time: t2}
	nm.Status.Models[0].UpdatedAt = &metav1.Time{Time: t2}
	updatedU, _ := nm.ToUnstructured()
	if _, err := dyn.Resource(v1alpha1.NodeModelGVR).Update(t.Context(), updatedU, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	second := readCreatedAt()
	if second.CreatedAt != t0.Format(time.RFC3339) {
		t.Fatalf("second CreatedAt drifted to %q, want stable %q", second.CreatedAt, t0.Format(time.RFC3339))
	}
}

func TestDeleteGarbageCollectsOrphanModelSource(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/models"}
	cfg.Catalogs = nil

	nmA := &v1alpha1.NodeModel{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: v1alpha1.NodeModelStatus{
			NodeName: "node-a",
			Models:   []v1alpha1.NodeModelEntry{{Key: "qwen", FullPath: "/models/qwen", State: v1alpha1.StateReady, File: v1alpha1.FileStatus{State: "ready"}}},
		},
	}
	nmB := &v1alpha1.NodeModel{
		ObjectMeta: metav1.ObjectMeta{Name: "node-b"},
		Status: v1alpha1.NodeModelStatus{
			NodeName: "node-b",
			Models:   []v1alpha1.NodeModelEntry{{Key: "qwen", FullPath: "/models/qwen", State: v1alpha1.StateReady, File: v1alpha1.FileStatus{State: "ready"}}},
		},
	}
	nmAU, _ := nmA.ToUnstructured()
	nmBU, _ := nmB.ToUnstructured()
	ms := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": v1alpha1.SchemeGroupVersion.String(),
			"kind":       v1alpha1.ModelSourceGVK.Kind,
			"metadata":   map[string]any{"name": "qwen"},
			"spec":       map[string]any{"labelKey": "qwen", "uri": "ms://Qwen/qwen", "targetDir": "/models", "targetSubdir": "qwen"},
		},
	}

	kube := kubefake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{cfg.LabelPrefix + "/qwen": "ready"}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b", Labels: map[string]string{cfg.LabelPrefix + "/qwen": "ready"}}},
	)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		v1alpha1.NodeModelGVR:   "NodeModelList",
		v1alpha1.ModelTaskGVR:   "ModelTaskList",
		v1alpha1.ModelSourceGVR: "ModelSourceList",
	}, nmAU, nmBU, ms)
	srv := New(cfg, kube, dyn, nil, nil)

	// Deleting on node-a while node-b still holds qwen MUST retain ModelSource.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/model-files/node-a/qwen?deleteDisk=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete node-a = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := dyn.Resource(v1alpha1.ModelSourceGVR).Get(t.Context(), "qwen", metav1.GetOptions{}); err != nil {
		t.Fatalf("ModelSource was removed while node-b still references it: %v", err)
	}

	// Simulate node-a cleared after delete finishes, then delete node-b (last holder).
	nmA.Status.Models = nil
	nmAU, _ = nmA.ToUnstructured()
	_, _ = dyn.Resource(v1alpha1.NodeModelGVR).Update(t.Context(), nmAU, metav1.UpdateOptions{})

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/model-files/node-b/qwen?deleteDisk=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete node-b = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := dyn.Resource(v1alpha1.ModelSourceGVR).Get(t.Context(), "qwen", metav1.GetOptions{}); err == nil {
		t.Fatal("orphan ModelSource was not garbage collected after last node deleted")
	}
}

func TestPreDeleteReferenceCheckAndForceGuard(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/models"}
	cfg.Catalogs = nil

	nm := &v1alpha1.NodeModel{
		ObjectMeta: metav1.ObjectMeta{Name: "h800-01"},
		Status: v1alpha1.NodeModelStatus{
			NodeName: "h800-01",
			Models: []v1alpha1.NodeModelEntry{
				{
					Key:      "qwen36",
					RelPath:  "Qwen/Qwen3.6-35B-A3B",
					RootDir:  "/models",
					FullPath: "/models/Qwen/Qwen3.6-35B-A3B",
					State:    v1alpha1.StateReady,
					File:     v1alpha1.FileStatus{State: "ready"},
				},
			},
		},
	}
	nmU, _ := nm.ToUnstructured()

	// Inference pod mounting parent /models and passing relPath in args.
	vllmPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen36-worker-0", Namespace: "llm-prod"},
		Spec: corev1.PodSpec{
			NodeName: "h800-01",
			Volumes: []corev1.Volume{{
				Name:         "weights",
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/models"}},
			}},
			Containers: []corev1.Container{{
				Name: "vllm",
				Args: []string{"--model", "/models/Qwen/Qwen3.6-35B-A3B"},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	// Agent DaemonSet pod mounting /models MUST be ignored.
	agentPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "model-store-agent-xyz",
			Namespace: "console-system",
			Labels:    map[string]string{"app.kubernetes.io/name": "model-store", "app.kubernetes.io/component": "agent"},
		},
		Spec: corev1.PodSpec{
			NodeName: "h800-01",
			Volumes: []corev1.Volume{{
				Name:         "models",
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/models"}},
			}},
			Containers: []corev1.Container{{Name: "agent"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	// Completed pod MUST be ignored.
	donePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "old-job", Namespace: "llm-prod"},
		Spec: corev1.PodSpec{
			NodeName:     "h800-01",
			NodeSelector: map[string]string{cfg.LabelPrefix + "/qwen36": "ready"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
	}

	kube := kubefake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "h800-01"}},
		vllmPod,
		agentPod,
		donePod,
	)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		v1alpha1.NodeModelGVR:   "NodeModelList",
		v1alpha1.ModelTaskGVR:   "ModelTaskList",
		v1alpha1.ModelSourceGVR: "ModelSourceList",
	}, nmU)
	srv := New(cfg, kube, dyn, nil, nil)
	srv.SetAgentPodLookup("console-system", "app.kubernetes.io/component=agent")

	// 1. GET /references finds only llm-prod/qwen36-worker-0.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/model-files/h800-01/qwen36/references", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET references = %d: %s", rec.Code, rec.Body.String())
	}
	var report ModelReferenceReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if !report.InUse || report.ServiceReferences != 1 || len(report.Pods) != 1 || report.Pods[0].Name != "qwen36-worker-0" {
		t.Fatalf("unexpected reference report: %+v", report)
	}

	// 2. DELETE with deleteDisk=true and without force is blocked with 409.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/model-files/h800-01/qwen36?deleteDisk=true", nil))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "llm-prod/qwen36-worker-0") {
		t.Fatalf("DELETE in-use = %d: %s, want 409 mentioning pod", rec.Code, rec.Body.String())
	}

	// 3. DELETE with deleteDisk=true&force=true succeeds.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/model-files/h800-01/qwen36?deleteDisk=true&force=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("force DELETE = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestGetNodeAgentLogs(t *testing.T) {
	cfg := config.Default()
	cfg.Catalogs = nil

	agentPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "model-store-agent-a",
			Namespace: "console-system",
			Labels:    map[string]string{"app.kubernetes.io/component": "agent"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "h800-01",
			Containers: []corev1.Container{{Name: "agent"}},
		},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	kube := kubefake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "h800-01"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cpu-01"}},
		agentPod,
	)
	srv := New(cfg, kube, nil, nil, nil)
	srv.SetAgentPodLookup("console-system", "app.kubernetes.io/component=agent")

	// 1. Existing agent pod returns HTTP 200 with logs payload.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes/h800-01/agent-logs?tailLines=100", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET agent-logs = %d: %s", rec.Code, rec.Body.String())
	}
	var resp AgentLogsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Pod != "model-store-agent-a" || resp.Container != "agent" || resp.AgentStatus != "Ready" || resp.Error != "" {
		t.Fatalf("unexpected logs response: %+v", resp)
	}

	// 2. Node without agent pod returns HTTP 200 with Missing status and diagnostic error.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes/cpu-01/agent-logs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET missing agent-logs = %d: %s", rec.Code, rec.Body.String())
	}
	var missResp AgentLogsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &missResp); err != nil {
		t.Fatal(err)
	}
	if missResp.AgentStatus != "Missing" || missResp.Error == "" {
		t.Fatalf("unexpected missing agent response: %+v", missResp)
	}
}
