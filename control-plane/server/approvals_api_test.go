package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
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

func TestApprovalsStayInTheirWorkspace(t *testing.T) {
	e := tenantEnv(t)
	e.srv.Governance.RegisterAPIKey("acme-viewer", enterprise.Principal{TenantID: "acme", Subject: "viewer@acme.io", Role: enterprise.RoleViewer})
	resp, agent := e.do(http.MethodPost, "/v1/agents", "acme-dev", agentBody("acme-bot"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("agent: %d %v", resp.StatusCode, agent)
	}
	agentID := agent["id"].(string)
	_, thread := e.do(http.MethodPost, "/v1/threads", "acme-dev", map[string]any{"agentId": agentID, "endUserId": "u1"})
	threadID := thread["id"].(string)
	e.srv.putRun(&RunRecord{ID: "run_acme", ThreadID: threadID, AgentID: agentID, TenantID: "acme", Status: "running", CreatedAt: time.Now()})
	e.srv.Store.AppendEvent(protocol.CanonicalEvent{ThreadID: threadID, RunID: "run_acme", Type: protocol.EventApprovalRequired, Timestamp: time.Now(),
		Payload: map[string]any{"callId": "c1", "toolName": "orders:refund_order", "args": map[string]any{"id": "secret-order"}}})

	count := func(key string, hdr ...string) int {
		t.Helper()
		resp, out := e.do(http.MethodGet, "/v1/approvals", key, nil, hdr...)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %v", key, resp.StatusCode, out)
		}
		return len(out["approvals"].([]any))
	}
	if n := count("acme-dev"); n != 1 {
		t.Errorf("acme's developer sees %d, want 1", n)
	}
	if n := count("globex-admin"); n != 0 {
		t.Errorf("another workspace sees %d of acme's approvals", n)
	}
	// The operator sees a workspace's calls only when working in it.
	if n := count("root"); n != 0 {
		t.Errorf("the operator's own workspace lists %d of acme's approvals", n)
	}
	if n := count("root", WorkspaceHeader, "acme"); n != 1 {
		t.Errorf("the operator in acme's workspace sees %d, want 1", n)
	}
	if resp, _ := e.do(http.MethodGet, "/v1/approvals", "acme-viewer", nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a viewer got %d, want 403", resp.StatusCode)
	}

	// An answer shows at once, not after the reading has aged.
	e.srv.Store.AppendEvent(protocol.CanonicalEvent{ThreadID: threadID, RunID: "run_acme", Type: protocol.EventApprovalResolved, Timestamp: time.Now(), Payload: map[string]any{"callId": "c1", "approved": true}})
	if n := count("acme-dev"); n != 1 {
		t.Errorf("a reading was not reused: %d", n)
	}
	asked := make(chan error, 1)
	go func() {
		_, _, err := e.srv.Broker.RequestApproval(context.Background(), "run_acme", "c1", "orders:refund_order", nil)
		asked <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, out := e.do(http.MethodPost, "/v1/runs/run_acme/approvals/c1", "acme-dev", map[string]any{"approved": true})
		if resp.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("answer: %d %v", resp.StatusCode, out)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := <-asked; err != nil {
		t.Fatal(err)
	}
	if n := count("acme-dev"); n != 0 {
		t.Errorf("an answered call still waits: %d", n)
	}
}

// On Postgres the list reads only the approval events of a run, not its thread's history.
func TestRunEventsOfTypesOnPostgres(t *testing.T) {
	st := store.NewPostgresStore(testDatabase(t))
	var a spec.AgentSpec
	a.Metadata.Name = "refunds"
	a.Runtime = spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"}
	agent, err := st.CreateAgent(a)
	if err != nil {
		t.Fatal(err)
	}
	thread, err := st.CreateThread(agent.ID, "ada")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	add := func(run, typ string) {
		at = at.Add(time.Millisecond)
		st.AppendEvent(protocol.CanonicalEvent{ThreadID: thread.ID, RunID: run, Type: typ, Timestamp: at, Payload: map[string]any{"callId": "c1"}})
	}
	add("run_1", protocol.EventRunStarted)
	add("run_1", protocol.EventApprovalRequired)
	add("run_2", protocol.EventApprovalRequired)
	add("run_1", protocol.EventApprovalResolved)
	got := st.ListRunEventsOfTypes(thread.ID, "run_1", protocol.EventApprovalRequired, protocol.EventApprovalResolved)
	if len(got) != 2 || got[0].Type != protocol.EventApprovalRequired || got[1].Type != protocol.EventApprovalResolved || got[0].Payload["callId"] != "c1" {
		t.Fatalf("events: %+v", got)
	}
	if got := st.ListRunEventsOfTypes(thread.ID, "run_1"); len(got) != 0 {
		t.Fatalf("no types asked for, got %+v", got)
	}
}

// An agent can leave its approvals to the workspace's team: the person it works for
// can't answer one with their own token, and the team still can.
func TestStaffApprovalsRefuseTheEndUser(t *testing.T) {
	e := tenantEnv(t)
	body := agentBody("refunds")
	body["policies"] = map[string]any{"approvals": map[string]any{"approvers": "staff"}}
	resp, agent := e.do(http.MethodPost, "/v1/agents", "acme-dev", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("agent: %d %v", resp.StatusCode, agent)
	}
	agentID := agent["id"].(string)
	rec, _ := e.srv.Store.GetAgent(agentID)
	if !rec.Versions[rec.LatestVersion].StaffApprovals() {
		t.Fatalf("the setting was not kept: %+v", rec.Versions[rec.LatestVersion].Policies.Approvals)
	}
	bad := agentBody("refunds-2")
	bad["policies"] = map[string]any{"approvals": map[string]any{"approvers": "managers"}}
	if resp, out := e.do(http.MethodPost, "/v1/agents", "acme-dev", bad); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("an unknown approvers value: %d %v, want 400", resp.StatusCode, out)
	}

	_, thread := e.do(http.MethodPost, "/v1/threads", "acme-dev", map[string]any{"agentId": agentID, "endUserId": "alice"})
	threadID := thread["id"].(string)
	_, tok := e.do(http.MethodPost, "/v1/auth/end-user-token", "acme-dev", map[string]any{"endUserId": "alice", "agentIds": []string{agentID}})
	jwt, _ := tok["token"].(string)
	if jwt == "" {
		t.Fatalf("no token in %v", tok)
	}
	answer := func(run, key string, hdr ...string) (*http.Response, map[string]any) {
		return e.do(http.MethodPost, "/v1/runs/"+run+"/approvals/c1", key, map[string]any{"approved": true}, hdr...)
	}
	waitFor := func(run string) chan error {
		asked := make(chan error, 1)
		go func() {
			_, _, err := e.srv.Broker.RequestApproval(context.Background(), run, "c1", "orders:refund_order", nil)
			asked <- err
		}()
		return asked
	}
	until := func(what string, try func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !try(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}

	e.srv.putRun(&RunRecord{ID: "run_staff", ThreadID: threadID, AgentID: agentID, TenantID: "acme", EndUserID: "alice", Status: "running", CreatedAt: time.Now(), StaffApprovals: true})
	asked := waitFor("run_staff")
	resp, out := answer("run_staff", "", "Authorization", "Bearer "+jwt)
	if resp.StatusCode != http.StatusForbidden || out["code"] != "staff_approval" {
		t.Fatalf("alice answering for the team: %d %v, want 403 staff_approval", resp.StatusCode, out)
	}
	select {
	case err := <-asked:
		t.Fatalf("the refused answer let the call go: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	until("the team could not answer", func() bool {
		resp, _ := answer("run_staff", "acme-dev")
		return resp.StatusCode == http.StatusOK
	})
	if err := <-asked; err != nil {
		t.Fatal(err)
	}

	// Without the setting she answers her own, as before.
	e.srv.putRun(&RunRecord{ID: "run_own", ThreadID: threadID, AgentID: agentID, TenantID: "acme", EndUserID: "alice", Status: "running", CreatedAt: time.Now()})
	asked = waitFor("run_own")
	until("alice could not answer her own call", func() bool {
		resp, _ := answer("run_own", "", "Authorization", "Bearer "+jwt)
		return resp.StatusCode == http.StatusOK
	})
	if err := <-asked; err != nil {
		t.Fatal(err)
	}
}
