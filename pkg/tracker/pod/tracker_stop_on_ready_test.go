package pod

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/werf/kubedog/pkg/tracker"
)

func readinessPod(containerName string, withReadinessProbe bool) *corev1.Pod {
	spec := corev1.PodSpec{}
	if withReadinessProbe {
		spec.Containers = []corev1.Container{{
			Name:  containerName,
			Image: "busybox:1",
			ReadinessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/readyz", Port: intstr.FromInt(8080)}},
			},
		}}
	} else {
		spec.Containers = []corev1.Container{{Name: containerName, Image: "busybox:1"}}
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "test"},
		Spec:       spec,
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:    containerName,
				State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
				Ready:   true,
				Started: ptrBool(true),
			}},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

func ptrBool(v bool) *bool { return &v }

func newStopOnReadyTracker(withProbe bool) (*Tracker, *httptest.Server) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Streams forever until cancelled; used to verify the stream is interrupted.
		fl, ok := w.(http.Flusher)
		if ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	kubeClient, _ := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	return &Tracker{
		Tracker: tracker.Tracker{
			Kube:             kubeClient,
			Namespace:        "test",
			ResourceName:     "demo",
			FullResourceName: "po/demo",
		},
		ignoreLogs:                   false,
		stopLogsOnReady:              true,
		ContainerLogChunk:            make(chan *ContainerLogChunk, 1000),
		ContainerTrackerStateChanges: make(map[string]chan tracker.TrackerState),
	}, srv
}

// Review point 1 / design question 9: a container WITH a readiness probe that is
// already Ready at first sight is stopped immediately (Ready == startup finished),
// so no follow is started.
func TestHandleContainersState_StopsReadyProbeContainerWithoutStreaming(t *testing.T) {
	trk, srv := newStopOnReadyTracker(true)
	defer srv.Close()

	trk.ContainerTrackerStates = map[string]tracker.TrackerState{"c": tracker.Initial}
	trk.ContainerTrackerStateChanges["c"] = make(chan tracker.TrackerState, 1)

	// No stream is started for an already-Ready probe container, so no cancel func
	// should be registered.
	err := trk.handleContainersState(readinessPod("c", true), true)
	require.NoError(t, err)

	require.Equal(t, tracker.ContainerTrackerDone, trk.ContainerTrackerStates["c"])
	_, started := trk.containerLogFollowCancel.Load("c")
	require.False(t, started, "no stream should be started for an already-Ready probe container")
}

// Review point 1 / design question 9: a container WITHOUT a readiness probe must
// never be stopped on Ready — for it Ready is reached as soon as it starts Running.
func TestHandleContainersState_DoesNotStopContainerWithoutProbe(t *testing.T) {
	trk, srv := newStopOnReadyTracker(false)
	defer srv.Close()

	trk.ContainerTrackerStates = map[string]tracker.TrackerState{"c": tracker.Initial}
	trk.ContainerTrackerStateChanges["c"] = make(chan tracker.TrackerState, 1)

	err := trk.handleContainersState(readinessPod("c", false), true)
	require.NoError(t, err)

	require.Equal(t, tracker.FollowingContainerLogs, trk.ContainerTrackerStates["c"])
}

// Review point 2: the stop is terminal — once the container is done (pod became
// Ready), a later NotReady must not flip it back to Following, so the 1-slot state
// channel can never fill up and block the Start loop.
func TestHandleContainersState_StopOnReadyIsTerminal(t *testing.T) {
	trk, srv := newStopOnReadyTracker(true)
	defer srv.Close()

	trk.ContainerTrackerStates = map[string]tracker.TrackerState{"c": tracker.FollowingContainerLogs}
	stateCh := make(chan tracker.TrackerState, 1)
	trk.ContainerTrackerStateChanges["c"] = stateCh

	// First: pod becomes Ready -> container done.
	err := trk.handleContainersState(readinessPod("c", true), true)
	require.NoError(t, err)
	require.Equal(t, tracker.ContainerTrackerDone, trk.ContainerTrackerStates["c"])
	select {
	case s := <-stateCh:
		require.Equal(t, tracker.ContainerTrackerDone, s)
	default:
		t.Fatal("expected a Done transition on Ready")
	}

	// Then: pod loses readiness. The container must stay done (terminal), so the
	// state channel must NOT receive a Following that would never be read.
	err = trk.handleContainersState(readinessPod("c", true), false)
	require.NoError(t, err)
	require.Equal(t, tracker.ContainerTrackerDone, trk.ContainerTrackerStates["c"])
	select {
	case s := <-stateCh:
		t.Fatalf("expected no state change after Ready (terminal stop), got %v", s)
	default:
	}
}

// Review point 3: the cancel func is published before the stream starts, so a Ready
// processed after the container started following interrupts the in-flight stream.
func TestTrackContainer_ReadyCancelsInFlightStream(t *testing.T) {
	trk, srv := newStopOnReadyTracker(true)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stateCh := make(chan tracker.TrackerState, 1)
	done := make(chan error, 1)
	go func() { done <- trk.trackContainer(ctx, "c", stateCh) }()

	// Container starts following.
	stateCh <- tracker.FollowingContainerLogs

	// Wait until the stream is registered so we know Ready will find it.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			if _, ok := trk.containerLogFollowCancel.Load("c"); ok {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	wg.Wait()

	// Pod becomes Ready -> handleContainersState marks the container done and cancels
	// the in-flight stream.
	trk.ContainerTrackerStates = map[string]tracker.TrackerState{"c": tracker.FollowingContainerLogs}
	trk.ContainerTrackerStateChanges["c"] = stateCh
	err := trk.handleContainersState(readinessPod("c", true), true)
	require.NoError(t, err)

	// The stream must be interrupted: trackContainer returns.
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight stream was not interrupted after the pod became Ready")
	}
}
