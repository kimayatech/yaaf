package fleetclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/spec"
)

func testClient(t *testing.T, answer http.HandlerFunc) *Client {
	t.Helper()
	normal, refused := retryFor, refusedRetryFor
	t.Cleanup(func() { retryFor, refusedRetryFor = normal, refused })
	retryFor = 300 * time.Millisecond
	srv := httptest.NewServer(answer)
	t.Cleanup(srv.Close)
	return &Client{
		id: "one", cfg: Config{ControlPlaneURL: srv.URL, ClusterID: "c1"},
		runs: map[string]time.Time{}, live: map[string]context.CancelFunc{}, long: map[string]bool{"run_long": true}, ended: map[string]endedRun{},
		httpClient: srv.Client(), streamHTTP: srv.Client(),
	}
}

// The control plane is away, or refuses for a reason that passes, for longer than a normal
// run would wait.
func TestALongRunWaitsForTheControlPlane(t *testing.T) {
	for _, code := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized} {
		start := time.Now()
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Yaaf-Cluster") != "c1" {
				t.Errorf("headers: %v", r.Header)
			}
			if time.Since(start) < 700*time.Millisecond {
				http.Error(w, "not now", code)
				return
			}
			_, _ = io.WriteString(w, `{"approved":true}`)
		})
		if ok, _, err := c.RequestApproval(t.Context(), "run_long", "c", "t", nil); err != nil || !ok {
			t.Errorf("%d: the approval: %v %v", code, ok, err)
		}
		start = time.Now()
		if err := c.postRun(t.Context(), "run_long", "done", nil); err != nil {
			t.Errorf("%d: its end: %v", code, err)
		}
		start = time.Now()
		if err := c.postRun(t.Context(), "run_short", "done", nil); err == nil {
			t.Errorf("%d: a normal run waited", code)
		}
	}
}

func TestSomeAnswersAreFinal(t *testing.T) {
	var asked atomic.Int32
	code := http.StatusGone
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		http.Error(w, "no", code)
	})
	for _, code = range []int{http.StatusGone, http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
		asked.Store(0)
		if err := c.postRun(t.Context(), "run_long", "events", nil); err == nil || asked.Load() != 1 {
			t.Errorf("%d: asked %d times, %v", code, asked.Load(), err)
		}
	}
	code, refusedRetryFor = http.StatusInternalServerError, 400*time.Millisecond
	if err := c.postRun(t.Context(), "run_long", "events", nil); err == nil || asked.Load() < 2 {
		t.Errorf("asked %d times, %v", asked.Load(), err)
	}
}

// An answer after a long outage is not the end of the patience.
func TestRefusalsAreTimedApart(t *testing.T) {
	start := time.Now()
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		switch past := time.Since(start); {
		case past < 700*time.Millisecond:
			http.Error(w, "away", http.StatusServiceUnavailable)
		case past < 1200*time.Millisecond:
			http.Error(w, "not yet", http.StatusUnauthorized)
		}
	})
	refusedRetryFor = 600 * time.Millisecond
	if err := c.postRun(t.Context(), "run_long", "done", nil); err != nil {
		t.Error(err)
	}
}

// The instance that learned of the run's end is gone, and the next one asks for the run.
func TestAnEndedRunIsReportedAgain(t *testing.T) {
	got := make(chan string, 1)
	c := testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- r.URL.Path + " " + string(b)
	})
	c.ended["run_long"] = endedRun{map[string]any{"error": "no credit"}, time.Now()}
	cmd := dispatchRunPayload{RunID: "run_long", Resume: true, Agent: spec.AgentSpec{Runtime: spec.RuntimeSpec{LongRunning: true}}}
	if c.takes(cmd) {
		t.Error("the run would start again")
	}
	select {
	case s := <-got:
		if !strings.Contains(s, "run_long/done") || !strings.Contains(s, "no credit") {
			t.Error(s)
		}
	case <-time.After(5 * time.Second):
		t.Error("nothing was reported")
	}
}
