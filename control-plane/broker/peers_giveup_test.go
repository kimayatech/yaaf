package broker

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// A caller may give up while its call is still on the way to the peer.
func TestGivingUpWhileSendingACallStopsThePeer(t *testing.T) {
	a, _ := redisBroker(t)
	b, _ := redisBroker(t)
	var running atomic.Int32
	b.Peers().Handle("wait", func(ctx context.Context, _ []byte) ([]byte, error) {
		running.Add(1)
		defer running.Add(-1)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	for i := range 300 {
		ctx, stop := context.WithTimeout(context.Background(), time.Duration(i)*5*time.Microsecond)
		_, _ = a.Peers().Call(ctx, b.Peers().ID, "wait", nil)
		stop()
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond) // for calls still in the inbox
		if running.Load() == 0 {
			return
		}
	}
	t.Fatalf("%d calls still run for callers that left", running.Load())
}
