package apiserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/pkg/labelkey"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
)

type taskConflict struct{ message string }

func (e taskConflict) Error() string { return e.message }
func taskHTTPStatus(err error) int {
	if _, ok := err.(taskConflict); ok {
		return http.StatusConflict
	}
	return http.StatusBadGateway
}

func (s *Server) listTasks(ctx context.Context) ([]v1alpha1.ModelTask, error) {
	if s.dynClient == nil {
		return nil, fmt.Errorf("ModelTask Kubernetes client is unavailable")
	}
	list, err := s.dynClient.Resource(v1alpha1.ModelTaskGVR).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return []v1alpha1.ModelTask{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list ModelTasks: %w", err)
	}
	tasks := make([]v1alpha1.ModelTask, 0, len(list.Items))
	for i := range list.Items {
		task, err := v1alpha1.ModelTaskFromUnstructured(&list.Items[i])
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, *task)
	}
	sort.Slice(tasks, func(i, j int) bool {
		if !tasks[i].CreationTimestamp.Equal(&tasks[j].CreationTimestamp) {
			return tasks[i].CreationTimestamp.Before(&tasks[j].CreationTimestamp)
		}
		return tasks[i].Name < tasks[j].Name
	})
	return tasks, nil
}

func (s *Server) enqueueTask(ctx context.Context, node, key, kind, modelPath, sourceRef, retryOf string) (*v1alpha1.ModelTask, error) {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	if _, err := s.kubeClient.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{}); err != nil {
		return nil, err
	}
	tasks, err := s.listTasks(ctx)
	if err != nil {
		return nil, err
	}
	spec := v1alpha1.ModelTaskSpec{NodeName: node, ModelKey: key, Type: kind, Path: filepath.Clean(modelPath), SourceRef: sourceRef, RetryOf: retryOf}
	for i := range tasks {
		task := &tasks[i]
		if task.Spec.NodeName != node || task.Status.Terminal() {
			continue
		}
		if task.Spec.ModelKey != key && task.Spec.Path != spec.Path {
			continue
		}
		if reflect.DeepEqual(task.Spec, spec) && !task.Spec.CancelRequested {
			return task, nil
		}
		if kind != "delete" {
			return nil, taskConflict{fmt.Sprintf("active task %s conflicts with %s/%s", task.Name, node, key)}
		}
	}
	// Preserve active history and ask its executor to stop before queued deletion.
	for i := range tasks {
		task := &tasks[i]
		if kind == "delete" && task.Spec.NodeName == node && !task.Status.Terminal() && (task.Spec.ModelKey == key || task.Spec.Path == spec.Path) {
			if _, err := s.cancelTask(ctx, task.Name); err != nil {
				return nil, err
			}
		}
	}
	task := &v1alpha1.ModelTask{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("task-%d-%s", time.Now().UnixNano(), uuid.NewUUID()), CreationTimestamp: metav1.Now()}, Spec: spec}
	u, err := task.ToUnstructured()
	if err != nil {
		return nil, err
	}
	created, err := s.dynClient.Resource(v1alpha1.ModelTaskGVR).Create(ctx, u, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	// Unverified work must not inherit a scheduling label from older inventory.
	if err := s.removeNodeLabel(ctx, node, labelkey.FullKey(s.cfg.LabelPrefix, key)); err != nil {
		return nil, err
	}
	return v1alpha1.ModelTaskFromUnstructured(created)
}

// Check before saving inventory so rejected operations leave no new registration.
func (s *Server) checkTaskPath(ctx context.Context, node, key, kind, modelPath string) error {
	tasks, err := s.listTasks(ctx)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		sp := task.Spec
		if sp.NodeName != node || task.Status.Terminal() || (sp.ModelKey != key && sp.Path != modelPath) {
			continue
		}
		if sp.ModelKey == key && sp.Path == modelPath && sp.Type == kind && !sp.CancelRequested {
			continue
		}
		return taskConflict{fmt.Sprintf("active task %s conflicts with %s/%s", task.Name, node, key)}
	}
	return nil
}

func (s *Server) cancelTask(ctx context.Context, name string) (*v1alpha1.ModelTask, error) {
	u, err := s.dynClient.Resource(v1alpha1.ModelTaskGVR).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	task, err := v1alpha1.ModelTaskFromUnstructured(u)
	if err != nil || task.Status.Terminal() {
		return task, err
	}
	u, err = s.dynClient.Resource(v1alpha1.ModelTaskGVR).Patch(ctx, name, types.MergePatchType, []byte(`{"spec":{"cancelRequested":true}}`), metav1.PatchOptions{})
	if err != nil {
		return nil, err
	}
	return v1alpha1.ModelTaskFromUnstructured(u)
}

func (s *Server) retryTask(ctx context.Context, task *v1alpha1.ModelTask) (*v1alpha1.ModelTask, error) {
	if !task.Status.Terminal() {
		return nil, taskConflict{"only terminal tasks can be retried"}
	}
	sp := task.Spec
	return s.enqueueTask(ctx, sp.NodeName, sp.ModelKey, sp.Type, sp.Path, sp.SourceRef, task.Name)
}

func (s *Server) retryLatestTask(ctx context.Context, node, key string) (*v1alpha1.ModelTask, error) {
	tasks, err := s.listTasks(ctx)
	if err != nil {
		return nil, err
	}
	for i := len(tasks) - 1; i >= 0; i-- {
		if tasks[i].Spec.NodeName == node && tasks[i].Spec.ModelKey == key {
			return s.retryTask(ctx, &tasks[i])
		}
	}
	return nil, taskConflict{"no prior task exists for this model"}
}

func (s *Server) handleListModelTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.listTasks(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	out := make([]v1alpha1.ModelTask, 0, len(tasks))
	for _, t := range tasks {
		if q := r.URL.Query().Get("node"); q != "" && t.Spec.NodeName != q {
			continue
		}
		if q := r.URL.Query().Get("key"); q != "" && t.Spec.ModelKey != q {
			continue
		}
		out = append(out, t)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}
func (s *Server) handleCancelModelTask(w http.ResponseWriter, r *http.Request) {
	task, err := s.cancelTask(r.Context(), r.PathValue("name"))
	if err != nil {
		writeError(w, taskHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}
func (s *Server) handleRetryModelTask(w http.ResponseWriter, r *http.Request) {
	u, err := s.dynClient.Resource(v1alpha1.ModelTaskGVR).Get(r.Context(), r.PathValue("name"), metav1.GetOptions{})
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	task, err := v1alpha1.ModelTaskFromUnstructured(u)
	if err == nil {
		task, err = s.retryTask(r.Context(), task)
	}
	if err != nil {
		writeError(w, taskHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task": task})
}

func (s *Server) projectTasks(ctx context.Context, items []ModelFileItem, nodeFilter string, registeredCreated map[string]bool) ([]ModelFileItem, error) {
	tasks, err := s.listTasks(ctx)
	if err != nil {
		return nil, err
	}
	indexes := make(map[string]int, len(items))
	latest := make(map[string]string, len(tasks))
	earliestTaskTime := make(map[string]time.Time, len(tasks))
	for _, task := range tasks {
		id := task.Spec.NodeName + "/" + task.Spec.ModelKey
		latest[id] = task.Name
		if !task.CreationTimestamp.IsZero() {
			if prev, exists := earliestTaskTime[id]; !exists || task.CreationTimestamp.Time.Before(prev) {
				earliestTaskTime[id] = task.CreationTimestamp.Time
			}
		}
	}
	for i := range items {
		item := &items[i]
		indexes[item.ID] = i
		if !registeredCreated[item.ID] {
			if ts, ok := earliestTaskTime[item.ID]; ok {
				item.CreatedAt = ts.UTC().Format(time.RFC3339)
			}
		}
		if item.File.State == "" {
			item.File.State = "unknown"
		}
		if item.File.State == "ready" {
			item.State = v1alpha1.StateReady
		} else {
			item.Eligible = false
			if item.State == v1alpha1.StateReady {
				item.State = v1alpha1.StateIncomplete
			}
		}
	}
	for i := range tasks {
		task := &tasks[i]
		if task.Annotations["model.modelsphere.dev/unregistered"] == "true" {
			continue
		}
		if nodeFilter != "" && task.Spec.NodeName != nodeFilter {
			continue
		}
		id := task.Spec.NodeName + "/" + task.Spec.ModelKey
		idx, ok := indexes[id]
		if !ok {
			if latest[id] != task.Name {
				continue
			}
			if task.Spec.CancelRequested {
				continue
			}
			if task.Status.Terminal() && !(task.Spec.Type == "download" && task.Status.State == "failed") {
				continue
			}
			idx = len(items)
			indexes[id] = idx
			createdAt := ""
			if ts, exists := earliestTaskTime[id]; exists {
				createdAt = ts.UTC().Format(time.RFC3339)
			}
			items = append(items, ModelFileItem{ID: id, Node: task.Spec.NodeName, Key: task.Spec.ModelKey, Name: task.Spec.ModelKey, FullPath: task.Spec.Path, RootDir: filepath.Dir(task.Spec.Path), RelPath: filepath.Base(task.Spec.Path), State: v1alpha1.StateIncomplete, File: v1alpha1.FileStatus{State: "unknown"}, CreatedAt: createdAt})
		}
		item := &items[idx]
		if task.Spec.Type == "delete" && !task.Status.Terminal() {
			item.Eligible = false
		}
		if item.FullPath != task.Spec.Path {
			continue
		}
		item.Task = task
		if !task.Status.Terminal() {
			item.State = v1alpha1.StatePending
			if task.Spec.Type == "delete" {
				item.State = v1alpha1.StateDeleting
			} else if task.Status.State == "running" || task.Status.State == "verifying" {
				item.State = v1alpha1.StateDownloading
			}
		} else if task.Status.State == "failed" && item.File.State != "ready" {
			item.State = v1alpha1.StateFailed
		}
		// Current observations win over historical errors and progress.
		if !task.Status.Terminal() || (task.Status.State == "failed" && item.File.State != "ready") {
			if task.Spec.Type == "download" {
				item.DownloadedBytes = task.Status.DownloadedBytes
				if task.Status.ExpectedBytes > 0 {
					item.ExpectedBytes = task.Status.ExpectedBytes
				}
				if task.Status.FileCount > 0 {
					item.FileCount = task.Status.FileCount
				}
			}
			if task.Status.Message != "" {
				item.Message = task.Status.Message
			}
		}
		if item.UpdatedAt == "" {
			switch {
			case task.Status.FinishedAt != nil && !task.Status.FinishedAt.IsZero():
				item.UpdatedAt = task.Status.FinishedAt.UTC().Format(time.RFC3339)
			case task.Status.StartedAt != nil && !task.Status.StartedAt.IsZero():
				item.UpdatedAt = task.Status.StartedAt.UTC().Format(time.RFC3339)
			case !task.CreationTimestamp.IsZero():
				item.UpdatedAt = task.CreationTimestamp.UTC().Format(time.RFC3339)
			}
		}
	}
	return items, nil
}

func (s *Server) setPrewarm(ctx context.Context, node, key string) error {
	return s.updatePrewarm(ctx, node, key, true)
}

func (s *Server) updatePrewarm(ctx context.Context, node, key string, requested bool) error {
	res := s.dynClient.Resource(v1alpha1.NodeModelGVR)
	u, err := res.Get(ctx, node, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		n, lookupErr := s.kubeClient.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
		if lookupErr != nil {
			return lookupErr
		}
		inventory := &unstructured.Unstructured{Object: map[string]any{"apiVersion": v1alpha1.SchemeGroupVersion.String(), "kind": "NodeModel", "metadata": map[string]any{"name": node}}}
		inventory.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: node, UID: n.UID}})
		u, err = res.Create(ctx, inventory, metav1.CreateOptions{})
	}
	if err != nil {
		return err
	}
	// Merge only this demand, preserving service and policy fields.
	payload, err := json.Marshal(map[string]any{"spec": map[string]any{"demands": map[string]any{key: map[string]any{"prewarmRequested": requested}}}})
	if err != nil {
		return err
	}
	_, err = res.Patch(ctx, u.GetName(), types.MergePatchType, payload, metav1.PatchOptions{})
	return err
}

func (s *Server) handleModelOperation(w http.ResponseWriter, r *http.Request) {
	node, key := strings.TrimSpace(r.PathValue("node")), strings.TrimSpace(r.PathValue("key"))
	if strings.HasSuffix(r.URL.Path, "/prewarm") {
		requested := r.Method != http.MethodDelete
		if err := s.updatePrewarm(r.Context(), node, key, requested); err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"node": node, "key": key, "prewarm": requested})
		return
	}
	nm := s.listNodeModels(r.Context())[node]
	modelPath := ""
	if nm != nil {
		for _, rp := range nm.Spec.RegisteredPaths {
			if rp.Key == key {
				modelPath = rp.Path
			}
		}
		if modelPath == "" {
			for _, e := range nm.Status.Models {
				if e.Key == key {
					modelPath = e.FullPath
				}
			}
		}
	}
	if modelPath == "" {
		writeError(w, http.StatusConflict, "model path is unknown")
		return
	}
	task, err := s.enqueueTask(r.Context(), node, key, "verify", modelPath, "", "")
	if err != nil {
		writeError(w, taskHTTPStatus(err), err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task": task})
}
