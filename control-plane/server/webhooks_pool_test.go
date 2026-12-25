package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

func TestEvalRunsSendNoRunWebhooks(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateWebhooks = true
	sink, got := webhookSink(t, http.StatusOK)
	if resp, out := e.do(http.MethodPost, "/v1/webhooks", "", map[string]any{"url": sink.URL, "events": []string{"run.completed"}}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, out)
	}
	e.srv.putRun(&RunRecord{ID: "run_eval", TenantID: defaultTenant, Status: "running", IsEval: true})
	e.srv.putRun(&RunRecord{ID: "run_real", TenantID: defaultTenant, Status: "running"})
	e.srv.finishRunRecord("run_eval", "completed", "ok", "", "")
	e.srv.finishRunRecord("run_real", "completed", "ok", "", "")
	waitHooks(t, got, 1)
	time.Sleep(200 * time.Millisecond)
	hooks := got()
	if len(hooks) != 1 {
		t.Fatalf("%d run webhooks delivered, want 1 (the eval run must not send one)", len(hooks))
	}
}

func TestWebhooksWithoutVault(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateWebhooks = true
	e.srv.Vault = nil
	resp, _ := e.do(http.MethodPost, "/v1/webhooks", "", map[string]any{"url": "http://127.0.0.1:9/hook"})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("create webhook without a vault: got %d, want 500", resp.StatusCode)
	}
	if n := len(e.srv.Governance.ListWebhooks("")); n != 0 {
		t.Fatalf("%d webhooks stored without a signing secret", n)
	}
}

// closeServer stops s's background work at the end of a test, so webhook
// deliveries and retry timers don't outlive it.
func closeServer(t *testing.T, s *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.Close(ctx)
}

func poolJob(hook, ev string) webhookJob {
	return webhookJob{hook: enterprise.Webhook{ID: hook}, ev: WebhookEvent{ID: ev, Type: "run.completed"}}
}

// A hanging endpoint may hold only its share of the workers: deliveries to
// other subscriptions still go out at once.
func TestWebhookPoolSlowHookCannotStarveOthers(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	inFlight := map[string]int{}
	maxSlow := 0
	fast := make(chan string, 16)
	p := newWebhookPool(func(ctx context.Context, j webhookJob) (int, error) {
		if j.hook.ID == "slow" {
			mu.Lock()
			inFlight["slow"]++
			if inFlight["slow"] > maxSlow {
				maxSlow = inFlight["slow"]
			}
			mu.Unlock()
			select {
			case <-release:
			case <-ctx.Done():
			}
			mu.Lock()
			inFlight["slow"]--
			mu.Unlock()
			return 200, nil
		}
		fast <- j.hook.ID
		return 200, nil
	})
	for i := range 50 {
		p.enqueue(poolJob("slow", fmt.Sprint("s", i)), false)
	}
	for i := range 5 {
		p.enqueue(poolJob(fmt.Sprint("fast", i), "f"), false)
	}
	for range 5 {
		select {
		case <-fast:
		case <-time.After(2 * time.Second):
			t.Fatal("deliveries to other endpoints were starved by a slow one")
		}
	}
	mu.Lock()
	if maxSlow > webhookPerHookWorkers {
		t.Fatalf("slow endpoint held %d workers, cap is %d", maxSlow, webhookPerHookWorkers)
	}
	mu.Unlock()
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// One subscription can't fill the shared queue: its own queue is bounded.
func TestWebhookPoolPerHookQueueBound(t *testing.T) {
	block := make(chan struct{})
	p := newWebhookPool(func(ctx context.Context, j webhookJob) (int, error) {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return 200, nil
	})
	for i := range webhookPerHookQueue * 3 {
		p.enqueue(poolJob("noisy", fmt.Sprint(i)), false)
	}
	p.mu.Lock()
	n := len(p.hooks["noisy"].pending)
	total := p.total
	p.mu.Unlock()
	if n != webhookPerHookQueue || total != webhookPerHookQueue {
		t.Fatalf("queued %d (total %d), want %d", n, total, webhookPerHookQueue)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := p.Close(ctx); err == nil {
		t.Fatal("close with deliveries still blocked should report the deadline")
	}
	close(block)
}

// Close stops retry timers and cancels hanging deliveries; nothing is
// delivered after it returns.
func TestWebhookPoolCloseStopsRetriesAndInflight(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 4)
	p := newWebhookPool(func(ctx context.Context, j webhookJob) (int, error) {
		calls.Add(1)
		if j.hook.ID == "hang" {
			started <- struct{}{}
			<-ctx.Done()
			return 0, ctx.Err()
		}
		return 503, errors.New("unavailable")
	})
	p.enqueue(poolJob("flaky", "e1"), false)
	p.enqueue(poolJob("hang", "e2"), false)
	<-started
	// Let the flaky delivery fail and schedule its retry.
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		n := len(p.timers)
		p.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no retry timer scheduled")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_ = p.Close(ctx)
	before := calls.Load()
	p.enqueue(poolJob("flaky", "e3"), false)
	time.Sleep(webhookRetryDelays[0] + 200*time.Millisecond)
	if after := calls.Load(); after != before {
		t.Fatalf("%d deliveries after Close", after-before)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.timers) != 0 || p.total != 0 || len(p.hooks) != 0 {
		t.Fatalf("pool not empty after close: timers=%d total=%d hooks=%d", len(p.timers), p.total, len(p.hooks))
	}
}
