package apiserver

import (
	"bytes"
	"encoding/json"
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
