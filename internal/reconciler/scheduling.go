package reconciler

import (
	corev1 "k8s.io/api/core/v1"
	"time"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/pkg/labelkey"
)

func (r *Reconciler) applyScheduling(node *corev1.Node, nm *v1alpha1.NodeModel, tasks []*v1alpha1.ModelTask, merged *MergedState, now time.Time) {
	previous := make(map[string]v1alpha1.SchedulingStatus)
	for _, old := range nm.Status.Models {
		previous[old.Key] = old.Scheduling
	}
	blocked := make(map[string]bool)
	for _, t := range tasks {
		spec := t.Spec
		switch spec.Type {
		case v1alpha1.TaskDelete:
			if t.Status.State != v1alpha1.TaskCancelled {
				blocked[spec.ModelKey] = t.Status.State != v1alpha1.TaskSucceeded
			}
		case v1alpha1.TaskDownload:
			if !t.Status.Terminal() {
				merged.Status.DownloadingCount++
			}
		}
		if t.Status.State == v1alpha1.TaskSucceeded && (spec.Type == v1alpha1.TaskDownload || spec.Type == v1alpha1.TaskVerify) {
			delete(blocked, spec.ModelKey)
		}
	}
	for i := range merged.Status.Models {
		entry := &merged.Status.Models[i]
		key := entry.Key
		label := labelkey.FullKey(r.cfg.LabelPrefix, key)
		if entry.State != v1alpha1.StateReady {
			// Retain in-flight legacy instructions until their original worker finishes.
			switch entry.State {
			case v1alpha1.StateDownloading, v1alpha1.StatePending, v1alpha1.StateDeleting, v1alpha1.StateFailed:
			default:
				delete(merged.DesiredLabels, label)
			}
			continue
		}
		demand := nm.Spec.Demands[key]
		if demand.Evict || blocked[key] {
			delete(merged.DesiredLabels, label)
			continue
		}
		eligible := demand.ServiceReferences > 0 || demand.DeploymentPlanned || demand.PrewarmRequested || demand.WakeOnDemand
		if !eligible && previous[key].Eligible && r.cfg.LabelGracePeriod.Duration > 0 && node.Labels[label] == "ready" {
			until := previous[key].GraceUntil
			if until == nil {
				until = v1alpha1.MetaTimePtr(now.Add(r.cfg.LabelGracePeriod.Duration))
			}
			if now.Before(until.Time) {
				eligible = true
				entry.Scheduling.GraceUntil = until
			}
		}
		entry.Scheduling.Eligible = eligible
		if !eligible {
			delete(merged.DesiredLabels, label)
		}
	}
}
