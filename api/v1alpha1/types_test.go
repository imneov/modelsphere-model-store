package v1alpha1

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestModelTaskRoundTrip(t *testing.T) {
	started := metav1.NewTime(time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC))
	finished := metav1.NewTime(started.Add(time.Minute))
	task := &ModelTask{
		ObjectMeta: metav1.ObjectMeta{Name: "download-model", OwnerReferences: []metav1.OwnerReference{{APIVersion: SchemeGroupVersion.String(), Kind: "NodeModel", Name: "node-a", UID: "owner-uid"}}},
		Spec:       ModelTaskSpec{NodeName: "node-a", ModelKey: "model", Type: TaskDownload, Path: "/data/model/model", SourceRef: "source", RetryOf: "previous-task", CancelRequested: true},
		Status:     ModelTaskStatus{State: TaskSucceeded, Progress: 100, DownloadedBytes: 2048, ExpectedBytes: 2048, Message: "complete", StartedAt: &started, FinishedAt: &finished},
	}
	u, err := task.ToUnstructured()
	if err != nil {
		t.Fatal(err)
	}
	if u.GroupVersionKind() != ModelTaskGVK || task.Kind != "" || task.APIVersion != "" {
		t.Fatal("conversion must set resource identity without mutating the task")
	}
	got, err := ModelTaskFromUnstructured(u)
	if err != nil {
		t.Fatal(err)
	}
	task.TypeMeta = metav1.TypeMeta{APIVersion: SchemeGroupVersion.String(), Kind: ModelTaskGVK.Kind}
	if !equality.Semantic.DeepEqual(got, task) {
		t.Fatalf("task fields lost in conversion: got %+v, want %+v", got, task)
	}
	if _, err := ModelTaskFromUnstructured(nil); err == nil {
		t.Fatal("nil object must fail decoding")
	}
}

func TestModelTaskTerminal(t *testing.T) {
	for _, state := range []string{TaskSucceeded, TaskFailed, TaskCancelled} {
		if !(ModelTaskStatus{State: state}).Terminal() {
			t.Errorf("%q must be terminal", state)
		}
	}
	for _, state := range []string{"", TaskPending, TaskRunning, TaskVerifying, "unknown"} {
		if (ModelTaskStatus{State: state}).Terminal() {
			t.Errorf("%q must not be terminal", state)
		}
	}
}

func TestNodeModelLifecycleRoundTrip(t *testing.T) {
	grace := metav1.NewTime(time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC))
	nm := &NodeModel{
		Spec:   NodeModelSpec{Demands: map[string]SchedulingDemand{"model": {ServiceReferences: 2, DeploymentPlanned: true, PrewarmRequested: true, WakeOnDemand: true, Evict: true}}},
		Status: NodeModelStatus{NodeName: "node-a", Models: []NodeModelEntry{{Key: "model", Name: "model", RelPath: "model", File: FileStatus{State: "ready", Message: "verified"}, Scheduling: SchedulingStatus{Eligible: true, GraceUntil: &grace}}}},
	}
	cp := nm.DeepCopyObjectLike()
	cp.Spec.Demands["model"] = SchedulingDemand{}
	if nm.Spec.Demands["model"].ServiceReferences != 2 {
		t.Fatal("copy mutated original scheduling demand")
	}
	u, err := nm.ToUnstructured()
	if err != nil {
		t.Fatal(err)
	}
	got, err := NodeModelFromUnstructured(u)
	if err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(got.Spec, nm.Spec) || !equality.Semantic.DeepEqual(got.Status, nm.Status) {
		t.Fatalf("node lifecycle fields lost in conversion: %+v", got)
	}
}

func TestNodeModelRegisteredPathsCopyAndRoundTrip(t *testing.T) {
	added := metav1.NewTime(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
	nm := &NodeModel{Spec: NodeModelSpec{RegisteredPaths: []RegisteredLocalPath{
		{Key: "model", Name: "model", Path: "/external/model", AddedAt: &added},
		{Key: "other", Name: "other", Path: "/external/other"},
	}}}
	cp := nm.DeepCopyObjectLike()
	cp.Spec.RegisteredPaths[0].Path = "/changed"
	cp.Spec.RegisteredPaths[0].AddedAt.Time = added.Add(time.Hour)
	if nm.Spec.RegisteredPaths[0].Path != "/external/model" || !nm.Spec.RegisteredPaths[0].AddedAt.Time.Equal(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("copy mutated original registration")
	}
	u, err := nm.ToUnstructured()
	if err != nil {
		t.Fatal(err)
	}
	roundTrip, err := NodeModelFromUnstructured(u)
	if err != nil {
		t.Fatal(err)
	}
	if len(roundTrip.Spec.RegisteredPaths) != 2 || roundTrip.Spec.RegisteredPaths[0].Path != "/external/model" ||
		!roundTrip.Spec.RegisteredPaths[0].AddedAt.Equal(&added) || roundTrip.Spec.RegisteredPaths[1].AddedAt != nil {
		t.Fatalf("registration lost in round trip: %+v", roundTrip.Spec.RegisteredPaths)
	}
}
