package pod

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/werf/kubedog/pkg/tracker"
)

// fakeLogServer emulates the K8s /pods/{name}/log endpoint: it serves the configured
// responses in order and records every request's query params so tests can assert
// on sinceTime windows.
type fakeLogServer struct {
	t *testing.T

	// responses is a queue of bodies/statuses served in order. If it runs out, the
	// last entry is reused.
	responses []logResponse
	requests  []url.Values
	// count of permanent-error (non-2xx) responses served, used to stop retry loops.
	non2xxCount atomic.Int64
}

type logResponse struct {
	status  int
	body    string
	onQuery func(url.Values)
}

func newFakeLogServer(t *testing.T, responses ...logResponse) (*fakeLogServer, *httptest.Server) {
	t.Helper()
	f := &fakeLogServer{t: t, responses: responses}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/log") {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.requests = append(f.requests, r.URL.Query())
		resp := f.responses[0]
		if len(f.responses) > 1 {
			f.responses = f.responses[1:]
		}
		if resp.onQuery != nil {
			resp.onQuery(r.URL.Query())
		}
		if resp.status == 0 {
			resp.status = http.StatusOK
		}
		if resp.status < 200 || resp.status >= 300 {
			f.non2xxCount.Add(1)
		}
		w.WriteHeader(resp.status)
		_, _ = w.Write([]byte(resp.body))
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func newTestTracker(srv *httptest.Server) *Tracker {
	kubeClient, _ := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	return &Tracker{
		Tracker: tracker.Tracker{
			Kube:             kubeClient,
			Namespace:        "test",
			ResourceName:     "demo",
			FullResourceName: "po/demo",
		},
		LogsFromTime:      time.Time{},
		ContainerLogChunk: make(chan *ContainerLogChunk, 1000),
	}
}

func rfc3339(t time.Time) string { return t.Format(time.RFC3339Nano) }

func TestFollowContainerLogs_ResumesFromLastDeliveredTimestamp(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	line1 := rfc3339(base.Add(1*time.Second)) + " line-one"
	line2 := rfc3339(base.Add(2*time.Second)) + " line-two"

	f, srv := newFakeLogServer(t, logResponse{status: http.StatusOK, body: line1 + "\n" + line2 + "\n"})
	trk := newTestTracker(srv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	last, err := trk.followContainerLogs(ctx, "c", &metav1.Time{Time: base}, time.Time{})
	require.NoError(t, err)
	require.Equal(t, base.Add(2*time.Second), last, "last delivered line timestamp must be returned")
	require.Equal(t, 1, len(f.requests))
	require.Equal(t, "c", f.requests[0].Get("container"))
	require.Equal(t, "true", f.requests[0].Get("follow"))
	require.Equal(t, "true", f.requests[0].Get("timestamps"))
}

func TestFollowContainerLogs_SkipBeforeDropsRepeatedLines(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	// K8s truncates SinceTime to whole seconds, so a retry in the same second can
	// re-send a line already delivered. skipBefore must drop it.
	dup := rfc3339(base) + " already-seen"
	next := rfc3339(base.Add(1*time.Second)) + " new-line"

	f, srv := newFakeLogServer(t, logResponse{status: http.StatusOK, body: dup + "\n" + next + "\n"})
	trk := newTestTracker(srv)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	last, err := trk.followContainerLogs(ctx, "c", &metav1.Time{Time: base}, base)
	require.NoError(t, err)
	require.Equal(t, base.Add(1*time.Second), last)

	// Only the "new-line" must be delivered; the duplicate (ts == skipBefore) is dropped.
	chunk := <-trk.ContainerLogChunk
	require.Len(t, chunk.LogLines, 1)
	require.Equal(t, next, chunk.LogLines[0].Timestamp+" "+chunk.LogLines[0].Message)
	require.Equal(t, 1, len(f.requests))
}

func TestTrackContainer_KeepsOriginalWindowUntilFirstLineDelivered(t *testing.T) {
	// Review point 6: the retry must keep the requested LogsFromTime window until a
	// line is actually delivered; resetting to time.Now() on the first failed attach
	// would skip the startup output the fix is meant to recover.
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	line := rfc3339(base.Add(1*time.Second)) + " startup-line"

	var sinceTimes []string
	_, srv := newFakeLogServer(t,
		logResponse{status: http.StatusServiceUnavailable, body: "transient"},
		logResponse{status: http.StatusOK, body: line + "\n", onQuery: func(q url.Values) {
			sinceTimes = append(sinceTimes, q.Get("sinceTime"))
		}},
	)

	trk := newTestTracker(srv)
	trk.LogsFromTime = base

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stateCh := make(chan tracker.TrackerState, 1)
	done := make(chan error, 1)
	go func() { done <- trk.trackContainer(ctx, "c", stateCh) }()

	stateCh <- tracker.FollowingContainerLogs
	time.Sleep(50 * time.Millisecond)

	// First attach failed (503); the retry must still ask for logs since the original
	// LogsFromTime window, not since now.
	require.Eventually(t, func() bool {
		return len(sinceTimes) == 1
	}, 5*time.Second, 10*time.Millisecond)

	// The sinceTime param should be the original window (base), not "now".
	require.Equal(t, rfc3339(base), sinceTimes[0], "retry must keep the original LogsFromTime window before any line is delivered")

	// Stop the loop.
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("trackContainer did not exit after cancel")
	}
}

func TestTrackContainer_StopsOnPermanentError(t *testing.T) {
	// Review point 7: pod deleted (404) / no RBAC (403) never recover; the container
	// tracker must stop and surface the error instead of retrying every second.
	f, srv := newFakeLogServer(t,
		logResponse{status: http.StatusNotFound, body: `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"pods \\"demo\\" not found","reason":"NotFound","code":404}`},
	)

	trk := newTestTracker(srv)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stateCh := make(chan tracker.TrackerState, 1)
	done := make(chan error, 1)
	go func() { done <- trk.trackContainer(ctx, "c", stateCh) }()

	stateCh <- tracker.FollowingContainerLogs

	select {
	case err := <-done:
		require.Error(t, err)
		require.Contains(t, err.Error(), "stream logs of container")
	case <-time.After(5 * time.Second):
		t.Fatal("trackContainer must exit on a permanent 404 error instead of retrying")
	}
	require.Equal(t, int64(1), f.non2xxCount.Load(), "permanent error must not be retried")
}

func TestTrackContainer_RetriesTransientError(t *testing.T) {
	// Review point 7: transient errors are retried; the log window must advance to
	// the last delivered line, not reset to now.
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	first := rfc3339(base.Add(1*time.Second)) + " first-line"
	second := rfc3339(base.Add(2*time.Second)) + " second-line"

	f, srv := newFakeLogServer(t,
		logResponse{status: http.StatusOK, body: first + "\n"},
		logResponse{status: http.StatusServiceUnavailable, body: "transient"},
		logResponse{status: http.StatusOK, body: second + "\n", onQuery: func(q url.Values) {
		}},
	)

	trk := newTestTracker(srv)
	trk.LogsFromTime = base

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stateCh := make(chan tracker.TrackerState, 1)
	done := make(chan error, 1)
	go func() { done <- trk.trackContainer(ctx, "c", stateCh) }()

	stateCh <- tracker.FollowingContainerLogs

	// Each retry backs off for containerLogStreamRetryDelay (1s), so wait for the
	// third request (after the transient 503) to arrive.
	require.Eventually(t, func() bool {
		return len(f.requests) == 3
	}, 5*time.Second, 20*time.Millisecond)

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("trackContainer did not exit after cancel")
	}

	// First request: original window; third request (after the 503) must resume from
	// the last delivered line, not reset to now.
	require.Len(t, f.requests, 3)
	require.Equal(t, rfc3339(base), f.requests[0].Get("sinceTime"))
	require.Equal(t, rfc3339(base.Add(1*time.Second)), f.requests[2].Get("sinceTime"))
}
