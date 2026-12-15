package reconciler

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/downloader"
	"github.com/modelsphere/model-store/internal/scanner"
	"github.com/modelsphere/model-store/pkg/labelkey"
)

func (r *Reconciler) nodeTasks(ctx context.Context) ([]*v1alpha1.ModelTask, error) {
	if r.dynClient == nil {
		return nil, nil
	}
	list, err := r.dynClient.Resource(v1alpha1.ModelTaskGVR).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list ModelTasks: %w", err)
	}
	var tasks []*v1alpha1.ModelTask
	for i := range list.Items {
		item := &list.Items[i]
		name, _, _ := unstructured.NestedString(item.Object, "spec", "nodeName")
		if name != r.nodeName {
			continue
		}
		task, err := v1alpha1.ModelTaskFromUnstructured(item)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	sort.Slice(tasks, func(i, j int) bool {
		a, b := tasks[i], tasks[j]
		if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.Name < b.Name
		}
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	})
	return tasks, nil
}

func (r *Reconciler) storeTaskStatus(ctx context.Context, t *v1alpha1.ModelTask, next v1alpha1.ModelTaskStatus) error {
	if reflect.DeepEqual(t.Status, next) {
		return nil
	}
	now := metav1.Now()
	if next.StartedAt == nil && next.State != v1alpha1.TaskPending && next.State != v1alpha1.TaskCancelled {
		next.StartedAt = &now
	}
	if next.Terminal() {
		next.FinishedAt = &now
	}
	t.Status = next
	u, err := t.ToUnstructured()
	if err != nil {
		return err
	}
	if _, err = r.dynClient.Resource(v1alpha1.ModelTaskGVR).UpdateStatus(ctx, u, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update ModelTask %s: %w", t.Name, err)
	}
	return nil
}

func physicalPath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func (r *Reconciler) processTasks(ctx, bg context.Context, node *corev1.Node, disk *scanner.Snapshot, tasks []*v1alpha1.ModelTask) error {
	if len(tasks) == 0 {
		return nil
	}
	var jobs map[string]downloader.JobSnapshot
	if r.downloads != nil {
		jobs = r.downloads.Snapshot()
	}
	deleting := make(map[string]bool)
	keyOwner := make(map[string]string)
	pathOwner := make(map[string]string)
	for _, t := range tasks {
		if t.Status.Terminal() {
			if job, ok := jobs[t.Spec.ModelKey]; ok && job.TaskName == t.Name {
				r.downloads.ForgetTask(t.Spec.ModelKey, t.Name)
				delete(jobs, t.Spec.ModelKey)
			}
			continue
		}
		if t.Spec.Type == v1alpha1.TaskDelete && !t.Spec.CancelRequested {
			deleting[t.Spec.ModelKey] = true
		}
		if t.Status.State == v1alpha1.TaskRunning || t.Status.State == v1alpha1.TaskVerifying {
			keyOwner[t.Spec.ModelKey] = t.Name
			pathOwner[physicalPath(t.Spec.Path)] = t.Name
		}
	}
	for key, job := range jobs {
		if job.TaskName == "" && job.State == v1alpha1.StateFailed {
			continue
		}
		keyOwner[key] = job.TaskName
		if job.FullPath != "" {
			pathOwner[physicalPath(job.FullPath)] = job.TaskName
		}
	}
	for _, t := range tasks {
		if t.Status.Terminal() {
			continue
		}
		spec := t.Spec
		key := spec.ModelKey
		path := physicalPath(spec.Path)
		job, hasJob := jobs[key]
		ownsJob := hasJob && job.TaskName == t.Name
		next := t.Status
		next.State = v1alpha1.TaskPending
		next.Message = ""
		byKey, keyBusy := keyOwner[key]
		byPath, pathBusy := pathOwner[path]
		switch {
		case spec.CancelRequested || (deleting[key] && spec.Type != v1alpha1.TaskDelete):
			if ownsJob {
				r.downloads.Cancel(key)
			}
			next.State = v1alpha1.TaskCancelled
		case (keyBusy && byKey != t.Name) || (pathBusy && byPath != t.Name):
			next.Message = "waiting for the model or directory to be released"
		case !filepath.IsAbs(spec.Path) || filepath.Clean(spec.Path) != spec.Path || spec.Path == "/":
			next.State, next.Message = v1alpha1.TaskFailed, "invalid task path"
		default:
			if hasJob && job.TaskName == "" && job.State == v1alpha1.StateFailed {
				r.downloads.ClearFailed(key)
			}
			keyOwner[key], pathOwner[path] = t.Name, t.Name
			switch spec.Type {
			case v1alpha1.TaskVerify:
				if t.Status.State != v1alpha1.TaskRunning {
					next.State = v1alpha1.TaskRunning
					break
				}
				dm, found := disk.Models[key]
				if !found || dm.FullPath != spec.Path {
					dm = r.scanner.InspectRegistration(spec.Path, key, filepath.Base(spec.Path))
				}
				next.Message = dm.Message
				switch {
				case dm.State == v1alpha1.StateReady:
					next.State = v1alpha1.TaskSucceeded
					next.Progress = 100
				case strings.HasPrefix(dm.Message, "files modified within stability window"):
					next.State = v1alpha1.TaskRunning
				default:
					next.State = v1alpha1.TaskFailed
				}
			case v1alpha1.TaskDownload:
				switch {
				case r.downloads == nil || !r.cfg.DownloaderEnabled():
					next.State, next.Message = v1alpha1.TaskFailed, "downloader disabled"
				case !ownsJob:
					r.downloads.StartTaskDownload(bg, t)
				default:
					next.DownloadedBytes, next.ExpectedBytes = job.DownloadedBytes, job.ExpectedBytes
					next.FileCount = job.FileCount
					next.CurrentFile = job.CurrentFile
					if len(job.Files) > 0 {
						next.Files = append([]v1alpha1.TaskFileProgress(nil), job.Files...)
					} else if job.FileCount == 0 {
						next.Files = nil
					}
					if job.ExpectedBytes > 0 {
						next.Progress = min(99, int(float64(job.DownloadedBytes)*100/float64(job.ExpectedBytes)))
					}
					next.Message = job.Message
					switch {
					case job.State == v1alpha1.StateReady:
						next.State, next.Progress = v1alpha1.TaskSucceeded, 100
						next.CurrentFile = ""
						for i := range next.Files {
							next.Files[i].InProgress = false
						}
						disk.Models[key] = r.scanner.InspectRegistration(spec.Path, key, filepath.Base(spec.Path))
					case job.State == v1alpha1.StateFailed:
						next.State = v1alpha1.TaskFailed
					case job.Verifying:
						next.State = v1alpha1.TaskVerifying
					case job.State == v1alpha1.StateDownloading:
						next.State = v1alpha1.TaskRunning
					}
				}
			case v1alpha1.TaskDelete:
				switch {
				case r.downloads == nil:
					next.State, next.Message = v1alpha1.TaskFailed, "file manager unavailable"
				case node.Labels[labelkey.FullKey(r.cfg.LabelPrefix, key)] == "ready":
					next.Message = "withdrawing scheduling label"
				case t.Status.State != v1alpha1.TaskRunning:
					next.State = v1alpha1.TaskRunning
				default:
					if err := r.downloads.DeleteTaskPath(key, spec.Path); err != nil {
						next.State, next.Message = v1alpha1.TaskFailed, err.Error()
					} else {
						next.State, next.Progress = v1alpha1.TaskSucceeded, 100
					}
					disk.Models[key] = r.scanner.InspectRegistration(spec.Path, key, filepath.Base(spec.Path))
				}
			default:
				next.State, next.Message = v1alpha1.TaskFailed, "unknown task type"
			}
		}
		if err := r.storeTaskStatus(ctx, t, next); err != nil {
			return err
		}
		if next.Terminal() && ownsJob {
			r.downloads.ForgetTask(key, t.Name)
		}
	}
	return nil
}

func (r *Reconciler) WatchResources(ctx context.Context, resource schema.GroupVersionResource, trigger func()) {
	opts := metav1.ListOptions{}
	if resource == v1alpha1.NodeModelGVR {
		opts.FieldSelector = fields.OneTermEqualSelector("metadata.name", r.nodeName).String()
	}
	for ctx.Err() == nil {
		w, err := r.dynClient.Resource(resource).Watch(ctx, opts)
		if err == nil {
			trigger()
			for event := range w.ResultChan() {
				if event.Type == watch.Error {
					break
				}
				obj, ok := event.Object.(*unstructured.Unstructured)
				if !ok {
					continue
				}
				name := obj.GetName()
				if resource == v1alpha1.ModelTaskGVR {
					name, _, _ = unstructured.NestedString(obj.Object, "spec", "nodeName")
				}
				if name == r.nodeName {
					trigger()
				}
			}
			w.Stop()
		} else {
			r.logger.Warn("watch model resource", "resource", resource.Resource, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}
