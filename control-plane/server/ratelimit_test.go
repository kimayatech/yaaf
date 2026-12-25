package server

import (
	"net/http"
	"testing"
	"time"
)

func TestEndUserLimiterWindows(t *testing.T) {
	l := newEndUserLimiter()
	now := time.Date(2026, 12, 16, 23, 59, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	if ok, _ := l.allow("u", 2, 3); !ok {
		t.Fatal("1st run refused")
	}
	if ok, _ := l.allow("u", 2, 3); !ok {
		t.Fatal("2nd run refused")
	}
	if ok, wait := l.allow("u", 2, 3); ok || wait <= 0 || wait > time.Minute {
		t.Fatalf("3rd run in a minute: ok=%v wait=%v", ok, wait)
	}
	if ok, _ := l.allow("other", 2, 3); !ok {
		t.Fatal("another user is limited by u's count")
	}
	now = now.Add(61 * time.Second) // next UTC day: the daily count resets too
	for i := 0; i < 2; i++ {
		if ok, _ := l.allow("u", 2, 3); !ok {
			t.Fatalf("run %d after the window refused", i)
		}
	}
	l2 := newEndUserLimiter()
	l2.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		now = now.Add(time.Minute)
		if ok, _ := l2.allow("u", 0, 3); !ok {
			t.Fatalf("run %d refused", i)
		}
	}
	if ok, wait := l2.allow("u", 0, 3); ok || wait < time.Hour {
		t.Fatalf("daily limit not enforced: ok=%v wait=%v", ok, wait)
	}
}

func TestEndUserRunLimitReturns429(t *testing.T) {
	e := newTestEnvWithRuns(t)
	resp, created := e.do(http.MethodPost, "/v1/agents", "", agentBody("limited"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, created)
	}
	id := created["id"].(string)
	if resp, out := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"endUserLimits": map[string]any{"runsPerMinute": 1}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("set limits: %d %v", resp.StatusCode, out)
	}
	_, out := e.do(http.MethodPost, "/v1/auth/end-user-token", "", map[string]any{"endUserId": "u1", "agentIds": []string{id}, "environment": "dev"})
	tok := out["token"].(string)
	var runs []string
	t.Cleanup(func() { waitRuns(e, runs...) })
	run := func() *http.Response {
		resp, out := e.do(http.MethodPost, "/v1/agents/"+id+"/runs", "", map[string]any{"prompt": "hi"}, "Authorization", "Bearer "+tok)
		if rid, ok := out["runId"].(string); ok {
			runs = append(runs, rid)
		} else if rid, ok := out["id"].(string); ok {
			runs = append(runs, rid)
		}
		return resp
	}
	if r := run(); r.StatusCode != http.StatusAccepted {
		t.Fatalf("first run: %d", r.StatusCode)
	}
	r := run()
	if r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" {
		t.Fatalf("second run: %d retry-after=%q", r.StatusCode, r.Header.Get("Retry-After"))
	}
	// Developers (API key / local admin) are not limited.
	resp, out = e.do(http.MethodPost, "/v1/agents/"+id+"/runs", "", map[string]any{"prompt": "hi"})
	if rid, ok := out["runId"].(string); ok {
		runs = append(runs, rid)
	}
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("developer run limited: %d", resp.StatusCode)
	}
}
