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
			v1alpha1.NodeModelGVR:   "NodeModelList",
			v1alpha1.ModelSourceGVR: "ModelSourceList",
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
	if updatedNode.Labels["model.modelsphere.dev/xing4.1-preview"] != "pending" {
		t.Fatalf("expected node label pending, got %v", updatedNode.Labels)
	}

	// 4. DELETE with deleteDisk=true -> sets label to deleting
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/model-files/rg-member/xing4.1-preview?deleteDisk=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /model-files = %d: %s", rec.Code, rec.Body.String())
	}
	updatedNode, _ = kubeClient.CoreV1().Nodes().Get(t.Context(), "rg-member", metav1.GetOptions{})
	if updatedNode.Labels["model.modelsphere.dev/xing4.1-preview"] != "deleting" {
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
		{"DELETE requests disk removal", http.MethodDelete, "/api/v1/model-files", true, http.StatusOK, "deleting"},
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
					if action.GetVerb() != "get" {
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
			spec := map[string]any{"labelKey": existingKey, "uri": "hf://old/model", "revision": "old", "sizeBytes": int64(10)}
			for field, value := range settings {
				spec[field] = value
			}
			existing := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": v1alpha1.SchemeGroupVersion.String(), "kind": v1alpha1.ModelSourceGVK.Kind,
				"metadata": map[string]any{"name": "model-a"}, "spec": spec,
			}}
			dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), existing)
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
					if action.GetVerb() != "get" {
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
				spec := map[string]any{"labelKey": legacyKey, "uri": "hf://old/model"}
				for field, value := range settings {
					spec[field] = value
				}
				legacy := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": v1alpha1.SchemeGroupVersion.String(), "kind": v1alpha1.ModelSourceGVK.Kind,
					"metadata": map[string]any{"name": tc.legacyName}, "spec": spec,
				}}
				dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.ModelSourceGVR: "ModelSourceList"}, legacy)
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
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.NodeModelGVR: "NodeModelList", v1alpha1.ModelSourceGVR: "ModelSourceList"}, nm, ms)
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
