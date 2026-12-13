package apiserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

func TestModelFileProjectionUsesCurrentInventoryAndBatchedReads(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/models"}
	cfg.Catalogs = nil
	nm := &v1alpha1.NodeModel{ObjectMeta: metav1.ObjectMeta{Name: "node"}, Spec: v1alpha1.NodeModelSpec{RegisteredPaths: []v1alpha1.RegisteredLocalPath{{Key: "moved", Name: "moved", Path: "/models/new"}}}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: map[string]string{}}}
	for _, key := range []string{"fixed", "deleting", "moved", "wrong-task"} {
		path := "/models/" + key
		if key == "moved" {
			path = "/models/old"
		}
		nm.Status.Models = append(nm.Status.Models, v1alpha1.NodeModelEntry{Key: key, FullPath: path, State: v1alpha1.StateReady, File: v1alpha1.FileStatus{State: "ready"}, Scheduling: v1alpha1.SchedulingStatus{Eligible: true}, Message: "current observation"})
		node.Labels[cfg.LabelPrefix+"/"+key] = "ready"
	}
	for i := range 1000 {
		key := fmt.Sprintf("weight-%d", i)
		nm.Status.Models = append(nm.Status.Models, v1alpha1.NodeModelEntry{Key: key, FullPath: "/models/" + key, File: v1alpha1.FileStatus{State: "ready"}})
	}
	u, err := nm.ToUnstructured()
	if err != nil {
		t.Fatal(err)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.ModelTaskGVR: "ModelTaskList", v1alpha1.NodeModelGVR: "NodeModelList", v1alpha1.ModelSourceGVR: "ModelSourceList"}, u)
	kube := kubefake.NewSimpleClientset(node)
	srv := New(cfg, kube, dyn, nil, nil)
	for _, task := range []v1alpha1.ModelTask{
		{ObjectMeta: metav1.ObjectMeta{Name: "failed-verify"}, Spec: v1alpha1.ModelTaskSpec{NodeName: "node", ModelKey: "fixed", Path: "/models/fixed", Type: "verify"}, Status: v1alpha1.ModelTaskStatus{State: "failed", Message: "historical failure"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pending-delete"}, Spec: v1alpha1.ModelTaskSpec{NodeName: "node", ModelKey: "deleting", Path: "/models/deleting", Type: "delete"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "wrong-path"}, Spec: v1alpha1.ModelTaskSpec{NodeName: "node", ModelKey: "wrong-task", Path: "/models/other", Type: "verify"}, Status: v1alpha1.ModelTaskStatus{State: "failed"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "failed-download"}, Spec: v1alpha1.ModelTaskSpec{NodeName: "node", ModelKey: "failed", Path: "/models/failed", Type: "download"}, Status: v1alpha1.ModelTaskStatus{State: "failed"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "active-download"}, Spec: v1alpha1.ModelTaskSpec{NodeName: "node", ModelKey: "active", Path: "/models/active", Type: "download"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "terminal-history"}, Spec: v1alpha1.ModelTaskSpec{NodeName: "node", ModelKey: "history", Path: "/models/history", Type: "verify"}, Status: v1alpha1.ModelTaskStatus{State: "succeeded"}},
	} {
		u, err := task.ToUnstructured()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dyn.Resource(v1alpha1.ModelTaskGVR).Create(t.Context(), u, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	dyn.ClearActions()
	kube.ClearActions()
	read := func() map[string]ModelFileItem {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/model-files", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rec.Code, rec.Body)
		}
		var result struct {
			Items []ModelFileItem `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		out := map[string]ModelFileItem{}
		for _, item := range result.Items {
			out[item.Key] = item
		}
		return out
	}
	got := read()
	if len(got) != 1006 {
		t.Fatalf("unexpected row count: %d", len(got))
	}
	if it := got["moved"]; it.FullPath != "/models/new" || it.File.State != "unknown" || it.Eligible || it.Task != nil {
		t.Fatalf("stale registered path: %+v", it)
	}
	if it := got["fixed"]; it.State != v1alpha1.StateReady || !it.Eligible || it.Message != "current observation" {
		t.Fatalf("historical failure overrides fixed files: %+v", it)
	}
	if it := got["deleting"]; it.Eligible || it.State != v1alpha1.StateDeleting {
		t.Fatalf("pending delete remains eligible: %+v", it)
	}
	if it := got["wrong-task"]; it.Task != nil || it.State != v1alpha1.StateReady {
		t.Fatalf("wrong-path task attached: %+v", it)
	}
	if it := got["failed"]; it.Task == nil || it.State != v1alpha1.StateFailed {
		t.Fatalf("failed download disappeared: %+v", it)
	}
	for _, action := range kube.Actions() {
		if action.GetVerb() != "list" {
			t.Fatalf("per-item Kubernetes read: %v", action)
		}
	}
	lists := map[schema.GroupVersionResource]int{}
	for _, action := range dyn.Actions() {
		if action.GetVerb() != "list" {
			t.Fatalf("unexpected list mutation: %v", action)
		}
		lists[action.GetResource()]++
	}
	for _, resource := range []schema.GroupVersionResource{v1alpha1.NodeModelGVR, v1alpha1.ModelSourceGVR, v1alpha1.ModelTaskGVR} {
		if lists[resource] != 1 {
			t.Fatalf("%s listed %d times", resource, lists[resource])
		}
	}
	if err := srv.applyDelete(t.Context(), "node", "failed", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := read()["failed"]; ok {
		t.Fatal("unregistered failure resurrected a row")
	}
	tasks, err := srv.listTasks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 6 {
		t.Fatal("unregister erased history")
	}
}

func TestIndependentTaskLifecycle(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/models"}
	cfg.Catalogs = nil
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.ModelTaskGVR: "ModelTaskList", v1alpha1.NodeModelGVR: "NodeModelList", v1alpha1.ModelSourceGVR: "ModelSourceList"})
	kube := kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: map[string]string{cfg.LabelPrefix + "/model": "ready"}}})
	srv := New(cfg, kube, dyn, nil, nil)
	request := func(method, route, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(method, route, strings.NewReader(body)))
		return rec
	}
	body := `{"source":"local","localPath":"/models/model","node":"node","prewarm":true}`
	for range 2 {
		if rec := request(http.MethodPost, "/api/v1/model-files", body); rec.Code != http.StatusCreated {
			t.Fatalf("register: %d %s", rec.Code, rec.Body)
		}
	}
	tasks, err := srv.listTasks(t.Context())
	if err != nil || len(tasks) != 1 || tasks[0].Spec.Type != "verify" {
		t.Fatalf("duplicate registration: %+v %v", tasks, err)
	}
	first := tasks[0]
	node, _ := kube.CoreV1().Nodes().Get(t.Context(), "node", metav1.GetOptions{})
	if _, ok := node.Labels[cfg.LabelPrefix+"/model"]; ok {
		t.Fatal("unverified registration retained ready label")
	}
	if rec := request(http.MethodPost, "/api/v1/model-files", `{"source":"local","localPath":"/models/different","name":"model","node":"node"}`); rec.Code != http.StatusConflict {
		t.Fatalf("path collision: %d %s", rec.Code, rec.Body)
	}
	if rec := request(http.MethodPost, "/api/v1/model-tasks/"+first.Name+"/retry", ""); rec.Code != http.StatusConflict {
		t.Fatalf("active retry: %d %s", rec.Code, rec.Body)
	}
	if rec := request(http.MethodDelete, "/api/v1/model-files/node/model?deleteDisk=true", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	tasks, err = srv.listTasks(t.Context())
	if err != nil || len(tasks) != 2 {
		t.Fatalf("delete history: %+v %v", tasks, err)
	}
	var deletion *v1alpha1.ModelTask
	for i := range tasks {
		if tasks[i].Spec.Type == "delete" {
			deletion = &tasks[i]
		} else if !tasks[i].Spec.CancelRequested {
			t.Fatal("superseded verifier was not cancelled")
		}
	}
	if deletion == nil || deletion.Spec.Path != "/models/model" {
		t.Fatalf("deletion path: %+v", deletion)
	}
	for range 2 {
		if rec := request(http.MethodDelete, "/api/v1/model-files/node/model?deleteDisk=true", ""); rec.Code != http.StatusOK {
			t.Fatalf("repeat delete: %d %s", rec.Code, rec.Body)
		}
	}
	tasks, _ = srv.listTasks(t.Context())
	if len(tasks) != 2 {
		t.Fatalf("repeat delete duplicated history: %+v", tasks)
	}
	// Complete both original tasks, then retry the failed deletion without erasing it.
	for _, task := range tasks {
		u, _ := dyn.Resource(v1alpha1.ModelTaskGVR).Get(t.Context(), task.Name, metav1.GetOptions{})
		u.Object["status"] = map[string]any{"state": "failed", "message": "disk busy"}
		if _, err := dyn.Resource(v1alpha1.ModelTaskGVR).UpdateStatus(t.Context(), u, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	rec := request(http.MethodPost, "/api/v1/model-tasks/"+deletion.Name+"/retry", "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("retry: %d %s", rec.Code, rec.Body)
	}
	var retried struct {
		Task v1alpha1.ModelTask `json:"task"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &retried); err != nil {
		t.Fatal(err)
	}
	if retried.Task.Name == deletion.Name || retried.Task.Spec.RetryOf != deletion.Name || retried.Task.Spec.CancelRequested {
		t.Fatalf("retry lineage: %+v", retried.Task)
	}
	rec = request(http.MethodPost, "/api/v1/model-tasks/"+retried.Task.Name+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	rec = request(http.MethodGet, "/api/v1/model-tasks?node=node", "")
	var history struct {
		Items []v1alpha1.ModelTask `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || len(history.Items) != 3 {
		t.Fatalf("history: %d %s", rec.Code, rec.Body)
	}
}

func TestExternalRegistrationOnlyUnregisters(t *testing.T) {
	cfg := config.Default()
	cfg.ModelDirs = []string{"/models"}
	cfg.Catalogs = nil
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{v1alpha1.ModelTaskGVR: "ModelTaskList", v1alpha1.NodeModelGVR: "NodeModelList", v1alpha1.ModelSourceGVR: "ModelSourceList"})
	srv := New(cfg, kubefake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}), dyn, nil, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/model-files", strings.NewReader(`{"source":"local","localPath":"/external/model","node":"node"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	if err := srv.applyDelete(t.Context(), "node", "model", true); err != nil {
		t.Fatal(err)
	}
	tasks, err := srv.listTasks(t.Context())
	if err != nil || len(tasks) != 1 || tasks[0].Spec.Type != "verify" || !tasks[0].Spec.CancelRequested {
		t.Fatalf("external unregister: %+v %v", tasks, err)
	}
	nm := srv.listNodeModels(t.Context())["node"]
	if len(nm.Spec.RegisteredPaths) != 0 {
		t.Fatalf("registration remains: %+v", nm.Spec)
	}
}
