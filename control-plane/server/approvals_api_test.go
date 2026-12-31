package server

import (
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

func TestApprovalsListsWhatWaits(t *testing.T) {
	e := newTestEnv(t)
	agent := e.newAgent(t, "Refunds")
	thread := e.newThread(t, agent, "")
	at := time.Now().UTC().Add(-time.Minute)
	event := func(run, typ, call string, payload map[string]any) {
		at = at.Add(time.Second)
		payload["callId"] = call
		e.srv.Store.AppendEvent(protocol.CanonicalEvent{ThreadID: thread, RunID: run, Type: typ, Timestamp: at, Payload: payload})
	}
	run := func(id, status string, eval bool) {
		e.srv.putRun(&RunRecord{ID: id, ThreadID: thread, AgentID: agent, Status: status, IsEval: eval, EndUserID: "ada", CreatedAt: at, UpdatedAt: at})
	}
	run("run_waits", "running", false)
	event("run_waits", protocol.EventApprovalRequired, "c1", map[string]any{"toolName": "orders:refund_order", "args": map[string]any{"id": "A-1"}, "reason": "Refunds move money"})
	event("run_waits", protocol.EventApprovalRequired, "c2", map[string]any{"toolName": "orders:cancel_order"})
	event("run_waits", protocol.EventApprovalResolved, "c2", map[string]any{"approved": true})
	// An app action waits for the page, not for a person.
	event("run_waits", protocol.EventActionRequired, "action_1", map[string]any{"toolName": "app:show_order"})
	run("run_done", "completed", false)
	event("run_done", protocol.EventApprovalRequired, "c3", map[string]any{"toolName": "orders:refund_order"})
	run("run_eval", "running", true)
	event("run_eval", protocol.EventApprovalRequired, "c4", map[string]any{"toolName": "orders:refund_order"})

	out := e.want(t, 200, "GET", "/v1/approvals", nil)
	list := out["approvals"].([]any)
	if len(list) != 1 {
		t.Fatalf("want the one call that still waits, got %v", list)
	}
	got := list[0].(map[string]any)
	for k, want := range map[string]any{"runId": "run_waits", "callId": "c1", "threadId": thread, "agentId": agent, "agentName": "Refunds", "endUserId": "ada", "toolName": "orders:refund_order", "reason": "Refunds move money"} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
	if got["args"].(map[string]any)["id"] != "A-1" {
		t.Errorf("args = %v", got["args"])
	}

}
