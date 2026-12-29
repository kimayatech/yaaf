package broker

import (
	"context"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

func TestSlowSubscriberLearnsThatEventsWereDropped(t *testing.T) {
	b := New()
	ch, lagged, unsub := b.SubscribeLagged("t")
	defer unsub()
	for i := 1; i <= cap(ch); i++ {
		b.Publish(protocol.CanonicalEvent{ThreadID: "t", Seq: int64(i)})
	}
	select {
	case <-lagged:
		t.Fatal("lagged although nothing was dropped")
	default:
	}
	b.Publish(protocol.CanonicalEvent{ThreadID: "t", Seq: 1000})
	select {
	case <-lagged:
	default:
		t.Fatal("an event was dropped without a sign")
	}
}

func TestActionAndApprovalAnswersDontMix(t *testing.T) {
	b := New()
	asked := false
	b.OnApprovalRequested = func(PendingApproval) { asked = true }
	b.Publish(protocol.CanonicalEvent{RunID: "r", Type: protocol.EventActionRequired, Payload: map[string]any{"callId": "act_1", "toolName": "app:x"}})
	if err := b.ResolveApproval("r", "act_1", true, ""); err == nil {
		t.Fatal("an approval answered an app action")
	}
	if err := b.ResolveAction("r", "appr_1", protocol.ActionResult{}); err == nil {
		t.Fatal("an app action's result answered an approval")
	}
	if err := b.ResolveAction("r", "act_1", protocol.ActionResult{Output: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := b.ResolveAction("r", "act_1", protocol.ActionResult{Output: "again"}); err == nil {
		t.Fatal("a second answer was accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	res, err := b.RequestAction(ctx, "r", "act_1", "app:x", nil)
	if err != nil || res.Output != "ok" {
		t.Fatalf("result %v, %v", res, err)
	}
	time.Sleep(20 * time.Millisecond)
	if asked {
		t.Fatal("reviewers were notified about an app action")
	}
}
