package server

import (
	"context"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

// A delegated child's own delegate_to_agent call arrives as a fresh request,
// so the depth limit and cycle check must come from the recorded chain.
func TestDelegationChainLimits(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := New(st, vault.New("test-secret", "http://127.0.0.1"), broker.New(), nil, "jwt")
	t.Cleanup(func() { closeServer(t, s) })

	// A -> B, and now B (in child thread thr_b) tries to delegate back to A.
	s.delegationChains.Store("thr_b", []string{"agent_a", "agent_b"})
	_, err = s.DelegateToAgent(context.Background(), mcpproxy.DelegationRequest{
		ParentThreadID: "thr_b", ParentAgentID: "agent_b", TargetAgentID: "agent_a", Prompt: "hi",
	})
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("want cycle error, got %v", err)
	}

	s.delegationChains.Store("thr_d", []string{"a", "b", "c", "d"})
	_, err = s.DelegateToAgent(context.Background(), mcpproxy.DelegationRequest{
		ParentThreadID: "thr_d", ParentAgentID: "d", TargetAgentID: "e", Prompt: "hi",
	})
	if err == nil || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("want depth error, got %v", err)
	}

	_, err = s.DelegateToAgent(context.Background(), mcpproxy.DelegationRequest{
		ParentThreadID: "thr_top", ParentAgentID: "x", TargetAgentID: "x", Prompt: "hi",
	})
	if err == nil || !strings.Contains(err.Error(), "itself") {
		t.Fatalf("want self-delegation error, got %v", err)
	}
}
