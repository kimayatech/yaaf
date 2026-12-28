package channels

import (
	"sync"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/spec"
)

func TestAConversationKeepsItsThread(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAgent(spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_1", Name: "a"}, Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime: spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"},
	}); err != nil {
		t.Fatal(err)
	}
	state := enterprise.NewMemoryPersistence()
	gateway := func() *Gateway {
		g := NewGateway(st, broker.New(), nil)
		g.AttachState(state)
		return g
	}
	a := gateway()
	const key = "slack:C1:1.2"
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[i], _ = a.getOrCreateThread(key, "agt_1", "slack:U1")
		}()
	}
	wg.Wait()
	b := gateway() // another instance, or the same one after a restart
	id, err := b.getOrCreateThread(key, "agt_1", "slack:U1")
	if err != nil || id == "" {
		t.Fatal(id, err)
	}
	for _, other := range ids {
		if other != id {
			t.Fatalf("one conversation has threads %v and %s", ids, id)
		}
	}
	c := gateway()
	if got := c.ChannelForThread(id); got != "slack" {
		t.Fatalf("channel of the thread: %q", got)
	}
	if n := c.Status(DefaultWorkspace)[0].Threads; n != 1 {
		t.Fatalf("%d slack threads", n)
	}
}
