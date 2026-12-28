package broker

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

var fastPeers = peerTimes{leaseTTL: 600 * time.Millisecond, leaseRenew: 150 * time.Millisecond, poll: 100 * time.Millisecond, ack: 300 * time.Millisecond}

// redisBroker returns a broker connected like one more instance. stop is its sudden death.
func redisBroker(t *testing.T) (b *Broker, stop func()) {
	t.Helper()
	addr := os.Getenv("YAAF_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set YAAF_TEST_REDIS_ADDR")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b = New()
	ready, err := b.attachRedis(ctx, addr, fastPeers)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("not subscribed")
	}
	return b, cancel
}

func TestPeersCallEachOther(t *testing.T) {
	a, _ := redisBroker(t)
	b, killB := redisBroker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	started, cancelled := make(chan struct{}), make(chan struct{})
	b.Peers().Handle("echo", func(_ context.Context, p []byte) ([]byte, error) { return append([]byte("b:"), p...), nil })
	b.Peers().Handle("fail", func(context.Context, []byte) ([]byte, error) { return nil, errors.New("no luck") })
	b.Peers().Handle("wait", func(ctx context.Context, _ []byte) ([]byte, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	})

	big := strings.Repeat("x\r\n\x00", 1<<18)
	if out, err := a.Peers().Call(ctx, b.Peers().ID, "echo", []byte(big)); err != nil || string(out) != "b:"+big {
		t.Fatalf("echo: %d bytes, %v", len(out), err)
	}
	if _, err := a.Peers().Call(ctx, b.Peers().ID, "fail", nil); err == nil || err.Error() != "no luck" {
		t.Fatalf("fail: %v", err)
	}
	if _, err := a.Peers().Call(ctx, b.Peers().ID, "nothing", nil); err == nil {
		t.Fatal("a call nobody handles succeeded")
	}
	short, stop := context.WithCancel(ctx)
	go func() {
		<-started
		stop()
	}()
	if _, err := a.Peers().Call(short, b.Peers().ID, "wait", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("a call given up on: %v", err)
	}
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("the peer kept working for a caller that left")
	}

	killB()
	if _, err := a.Peers().Call(ctx, b.Peers().ID, "echo", nil); !errors.Is(err, ErrPeerGone) {
		t.Fatalf("calling a dead instance: %v", err)
	}
}

func TestLeasesLastAsLongAsTheirInstance(t *testing.T) {
	a, _ := redisBroker(t)
	b, killB := redisBroker(t)
	ctx := context.Background()
	key := "yaaf:test:" + randomPeerID()
	release, err := b.Peers().Lease(ctx, key, "v")
	if err != nil {
		t.Fatal(err)
	}
	held := func() bool {
		_, ok, err := a.Peers().Leased(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	time.Sleep(2 * fastPeers.leaseTTL)
	if !held() {
		t.Fatal("the lease was not renewed")
	}
	release()
	if held() {
		t.Fatal("still there after release")
	}
	if _, err = b.Peers().Lease(ctx, key, "v"); err != nil {
		t.Fatal(err)
	}
	killB()
	time.Sleep(2 * fastPeers.leaseTTL)
	if held() {
		t.Fatal("still there after its instance died")
	}
}

func TestThreadLockSpansInstances(t *testing.T) {
	a, _ := redisBroker(t)
	b, _ := redisBroker(t)
	thread := "thr_" + randomPeerID()
	unlock, err := b.LockThread(context.Background(), thread)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(context.Background(), 3*fastPeers.leaseTTL)
	defer cancel()
	if _, err := a.LockThread(short, thread); err == nil {
		t.Fatal("two instances hold the lock")
	}
	unlock()
	if unlock, err = a.LockThread(context.Background(), thread); err != nil {
		t.Fatal(err)
	}
	unlock()
}

func TestApprovalAnsweredOnAnotherInstance(t *testing.T) {
	a, _ := redisBroker(t)
	b, _ := redisBroker(t)
	run := "run_" + randomPeerID()
	if err := b.ResolveApproval(run, "c", true, ""); err == nil {
		t.Fatal("resolved an approval nobody asked for")
	}
	asked := make(chan struct{})
	a.OnApprovalRequested = func(PendingApproval) { close(asked) }
	type answer struct {
		ok     bool
		reason string
		args   map[string]any
	}
	got := make(chan answer, 1)
	go func() {
		ok, reason, args, _ := a.RequestApprovalWithEdits(context.Background(), run, "c", "tool", nil)
		got <- answer{ok, reason, args}
	}()
	<-asked
	if err := b.ResolveApprovalWithEdits(run, "c", true, "fine", map[string]any{"n": "1"}); err != nil {
		t.Fatal(err)
	}
	if g := <-got; !g.ok || g.reason != "fine" || g.args["n"] != "1" {
		t.Fatalf("got %+v", g)
	}
	if err := b.ResolveApproval(run, "c", true, ""); err == nil {
		t.Fatal("resolved twice")
	}
}

func TestAnnouncementsLastAsLongAsTheirInstance(t *testing.T) {
	a, _ := redisBroker(t)
	b, killB := redisBroker(t)
	ctx := context.Background()
	list := "yaaf:test:" + randomPeerID()
	entries := func(key ...string) map[string]string {
		t.Helper()
		m, err := a.Peers().Announced(ctx, list, key...)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if _, err := a.Peers().Announce(ctx, list, "a", "from a"); err != nil {
		t.Fatal(err)
	}
	release, err := b.Peers().Announce(ctx, list, "b", "from b, with spaces")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Peers().Announce(ctx, list, "b2", "x"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * fastPeers.leaseTTL)
	if m := entries(); len(m) != 3 || m["b"] != "from b, with spaces" {
		t.Fatalf("entries: %v", m)
	}
	if m := entries("a"); len(m) != 1 || m["a"] != "from a" {
		t.Fatalf("one entry: %v", m)
	}
	release()
	if m := entries("b"); len(m) != 0 {
		t.Fatalf("after release: %v", m)
	}
	killB()
	time.Sleep(2 * fastPeers.leaseTTL)
	if m := entries(); len(m) != 1 || m["a"] == "" {
		t.Fatalf("after b died: %v", m)
	}
}
