package reconciler

import (
	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/config"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
	"time"
)

func TestDemandPublicationAndWithdrawal(t *testing.T) {
	cfg := config.Default()
	cfg.LabelGracePeriod.Duration = time.Minute
	rec := &Reconciler{cfg: cfg}
	key := "m"
	fullKey := cfg.LabelPrefix + "/" + key
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}}}
	inventory := &v1alpha1.NodeModel{Spec: v1alpha1.NodeModelSpec{Demands: map[string]v1alpha1.SchedulingDemand{}}}
	start := time.Now().Truncate(time.Second)
	check := func(at time.Duration, state v1alpha1.ModelState, want bool, tasks ...*v1alpha1.ModelTask) {
		t.Helper()
		merged := MergedState{
			Status:        v1alpha1.NodeModelStatus{Models: []v1alpha1.NodeModelEntry{{Key: key, State: state}}},
			DesiredLabels: map[string]string{fullKey: string(state)},
		}
		rec.applyScheduling(node, inventory, tasks, &merged, start.Add(at))
		if (merged.DesiredLabels[fullKey] == "ready") != want || merged.Status.Models[0].Scheduling.Eligible != want {
			t.Fatalf("state %s demand %+v labels %v, want eligible %v", state, inventory.Spec.Demands, merged.DesiredLabels, want)
		}
		node.Labels = merged.DesiredLabels
		inventory.Status = merged.Status
	}
	check(0, v1alpha1.StateReady, false)
	for _, demand := range []v1alpha1.SchedulingDemand{{ServiceReferences: 2}, {DeploymentPlanned: true}, {WakeOnDemand: true}, {PrewarmRequested: true}} {
		inventory.Spec.Demands[key] = demand
		check(0, v1alpha1.StateReady, true)
	}
	delete(inventory.Spec.Demands, key)
	check(0, v1alpha1.StateReady, true)
	check(30*time.Second, v1alpha1.StateReady, true)
	check(time.Minute, v1alpha1.StateReady, false)
	inventory.Spec.Demands[key] = v1alpha1.SchedulingDemand{PrewarmRequested: true}
	check(time.Minute, v1alpha1.StateReady, true)
	check(time.Minute, v1alpha1.StateIncomplete, false)
	check(time.Minute, v1alpha1.StateReady, true)
	del := &v1alpha1.ModelTask{Spec: v1alpha1.ModelTaskSpec{ModelKey: key, Type: v1alpha1.TaskDelete}}
	check(time.Minute, v1alpha1.StateReady, false, del)
	del.Status.State = v1alpha1.TaskFailed
	check(time.Minute, v1alpha1.StateReady, false, del)
	verified := &v1alpha1.ModelTask{Spec: v1alpha1.ModelTaskSpec{ModelKey: key, Type: v1alpha1.TaskVerify}, Status: v1alpha1.ModelTaskStatus{State: v1alpha1.TaskSucceeded}}
	check(time.Minute, v1alpha1.StateReady, true, del, verified)
	inventory.Spec.Demands[key] = v1alpha1.SchedulingDemand{WakeOnDemand: true, Evict: true}
	check(time.Minute, v1alpha1.StateReady, false)
}
