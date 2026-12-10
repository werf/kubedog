package deployment_test

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/werf/kubedog/pkg/tracker/deployment"
)

var gvrPods = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}

// Review point 8: the pod's ReplicaSet may arrive at the tracker after the pod
// itself (they come from separate informers). A pod whose ReplicaSet is not known
// yet must be treated as new, otherwise its logs would be silently suppressed for
// the whole tracking.
func TestTrack_TreatsPodWithUnknownReplicaSetAsNew(t *testing.T) {
	h := newHarness(t, harnessConfig{
		dynamicSeed: []runtime.Object{newNotReadyDeployment()},
	})

	if _, err := h.waitFor("Added", 10*time.Second, nil); err != nil {
		t.Fatalf("wait for Added: %v", err)
	}

	// Create a pod owned by a ReplicaSet that has not been created yet: the tracker
	// has no way to know that ReplicaSet, so it must classify the pod as new.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-new-1",
			Namespace: testNamespace,
			Labels:    map[string]string{"app": "demo"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "demo-999", UID: "rs-uid-unknown", Controller: ptrTo(true),
			}},
		},
	}
	h.createObject(t, gvrPods, pod)

	ev, err := h.waitFor("AddedPod", 10*time.Second, func(ev observation) bool {
		report, ok := ev.Data.(deployment.PodAddedReport)
		return ok && report.ReplicaSetPod.ReplicaSet.Name == "demo-999"
	})
	if err != nil {
		t.Fatalf("wait for AddedPod: %v", err)
	}

	report := ev.Data.(deployment.PodAddedReport)
	if !report.ReplicaSetPod.ReplicaSet.IsNew {
		t.Fatalf("pod with unknown ReplicaSet must be treated as new, got IsNew=%v", report.ReplicaSetPod.ReplicaSet.IsNew)
	}
}

// Review point 8, positive control: when the pod's ReplicaSet is already known and
// is NOT the deployment's new ReplicaSet, the pod must be treated as old (so the
// old-ReplicaSet log budget is not consumed).
func TestTrack_TreatsPodOfKnownOldReplicaSetAsOld(t *testing.T) {
	h := newHarness(t, harnessConfig{
		dynamicSeed: []runtime.Object{newNotReadyDeployment()},
	})

	if _, err := h.waitFor("Added", 10*time.Second, nil); err != nil {
		t.Fatalf("wait for Added: %v", err)
	}

	// The deployment template is the new ReplicaSet template, so a ReplicaSet with a
	// different template is an old one.
	oldRS := newReplicaSet("demo-old", "rs-uid-old")
	oldRS.Spec.Template.Spec.Containers[0].Image = "busybox:old"
	h.createObject(t, gvrReplicaSets, oldRS)
	if _, err := h.waitFor("AddedReplicaSet", 10*time.Second, func(ev observation) bool {
		report, ok := ev.Data.(deployment.ReplicaSetAddedReport)
		return ok && report.ReplicaSet.Name == "demo-old"
	}); err != nil {
		t.Fatalf("wait for AddedReplicaSet: %v", err)
	}

	// Now a pod owned by that old ReplicaSet must be classified as old.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "demo-old-1",
			Namespace: testNamespace,
			Labels:    map[string]string{"app": "demo"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "demo-old", UID: "rs-uid-old", Controller: ptrTo(true),
			}},
		},
	}
	h.createObject(t, gvrPods, pod)

	ev, err := h.waitFor("AddedPod", 10*time.Second, func(ev observation) bool {
		report, ok := ev.Data.(deployment.PodAddedReport)
		return ok && report.ReplicaSetPod.ReplicaSet.Name == "demo-old"
	})
	if err != nil {
		t.Fatalf("wait for AddedPod: %v", err)
	}

	report := ev.Data.(deployment.PodAddedReport)
	if report.ReplicaSetPod.ReplicaSet.IsNew {
		t.Fatalf("pod of a known old ReplicaSet must not be treated as new, got IsNew=true")
	}
}
