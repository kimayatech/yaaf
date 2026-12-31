package mcpproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// lateApprover approves only once the waiting is over.
type lateApprover struct{ asked chan struct{} }

func (a lateApprover) RequestApproval(ctx context.Context, _, _, _ string, _ map[string]any) (bool, string, error) {
	close(a.asked)
	<-ctx.Done()
	return true, "yes", nil
}

// A sandbox was lost while a call of it waited for approval. The run's next sandbox asks
// again, so the first call must never run, whatever becomes of its connection.
func TestCallsEndWithTheirSession(t *testing.T) {
	asked := make(chan struct{})
	p := &Proxy{sessions: map[string]*SessionContext{}, approvalBroker: lateApprover{asked}}
	events := make(chan protocol.CanonicalEvent, 8)
	dir := t.TempDir()
	var a spec.AgentSpec
	a.Tools.BuiltIn.Workspace.Enabled = true
	a.Policies.DefaultAction = "allow"
	a.Policies.Approvals.RequireApprovalFor = []string{"workspace_write_file"}
	tok := p.RegisterSession(&SessionContext{RunID: "r", Agent: a, WorkspaceDir: dir, Emit: func(ev protocol.CanonicalEvent) { events <- ev }})
	answered := make(chan string, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"workspace_write_file","arguments":{"path":"f","content":"x"}}}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		p.handleMCP(rec, req)
		answered <- rec.Body.String()
	}()
	<-asked
	p.UnregisterSession(tok)
	if ev := <-events; ev.Type != protocol.EventApprovalRequired {
		t.Fatal(ev.Type)
	}
	select { // sent before the session's end was reported
	case ev := <-events:
		if ev.Type != protocol.EventApprovalResolved || ev.Payload["approved"] != false {
			t.Errorf("%s %v", ev.Type, ev.Payload)
		}
	default:
		t.Error("the approval is still open")
	}
	if got := <-answered; !strings.Contains(got, "error") {
		t.Error(got)
	}
	if _, err := os.Stat(filepath.Join(dir, "f")); !os.IsNotExist(err) {
		t.Errorf("the call ran: %v", err)
	}
}
