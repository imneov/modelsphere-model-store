package v1alpha1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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
