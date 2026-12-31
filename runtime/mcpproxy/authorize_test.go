package mcpproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

type editingApprover struct {
	approved bool
	edited   map[string]any
}

func (a editingApprover) RequestApproval(context.Context, string, string, string, map[string]any) (bool, string, error) {
	return a.approved, "their words", nil
}

func (a editingApprover) RequestApprovalWithEdits(context.Context, string, string, string, map[string]any) (bool, string, map[string]any, error) {
	return a.approved, "their words", a.edited, nil
}

// A sandbox asks before it runs one of its own tools.
func TestAuthorize(t *testing.T) {
	var a spec.AgentSpec
	a.Policies.ToolRules = []spec.ToolPolicyRule{{Pattern: "workspace:bash", Action: "approve"}, {Pattern: "Write", Action: "block", Reason: "read only"}, {Pattern: "workspace:bash", Command: "git push", Action: "block"}}
	var events []string
	post := func(broker ApprovalBroker, token, body string) (int, protocol.Verdict) {
		p := &Proxy{sessions: map[string]*SessionContext{}, approvalBroker: broker}
		events = nil
		tok := p.RegisterSession(&SessionContext{RunID: "r", Agent: a, Emit: func(ev protocol.CanonicalEvent) {
			events = append(events, fmt.Sprint(ev.Type, " ", ev.Payload["toolName"]))
		}})
		if token == "" {
			token = tok
		}
		req := httptest.NewRequest(http.MethodPost, protocol.AuthorizePath, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		p.Handler().ServeHTTP(rec, req)
		var v protocol.Verdict
		_ = json.Unmarshal(rec.Body.Bytes(), &v)
		return rec.Code, v
	}
	bash := `{"tools":["Bash","workspace_bash"],"args":{"command":"make"}}`

	if code, _ := post(nil, "wrong", bash); code != http.StatusUnauthorized {
		t.Error(code)
	}
	if code, _ := post(nil, "", `{"args":{}}`); code != http.StatusBadRequest {
		t.Error(code)
	}
	if _, v := post(nil, "", `{"tools":["workspace_read_file"]}`); !v.Allowed || len(events) != 0 {
		t.Errorf("%+v %v", v, events)
	}
	if _, v := post(nil, "", bash); v.Allowed || !strings.Contains(v.Message, "no approver") {
		t.Errorf("%+v", v)
	}
	if _, v := post(editingApprover{approved: true}, "", bash); !v.Allowed || v.Args["command"] != "make" || strings.Join(events, ",") != "interrupt.approval_required Bash,interrupt.approval_resolved Bash" {
		t.Errorf("%+v %v", v, events)
	}
	if _, v := post(editingApprover{approved: true, edited: map[string]any{"command": "make -n"}}, "", bash); !v.Allowed || v.Args["command"] != "make -n" {
		t.Errorf("%+v", v)
	}
	if _, v := post(editingApprover{approved: true, edited: map[string]any{"command": "git push --force"}}, "", bash); v.Allowed || !strings.Contains(v.Message, `"git push"`) || len(events) != 3 {
		t.Errorf("edited into a blocked command: %+v %v", v, events)
	}
	if _, v := post(editingApprover{}, "", bash); v.Allowed || !strings.Contains(v.Message, "their words") {
		t.Errorf("%+v", v)
	}
	if _, v := post(editingApprover{approved: true}, "", `{"tools":["Write","workspace_write_file"]}`); v.Allowed || !strings.Contains(v.Message, "read only") {
		t.Errorf("%+v", v)
	}
}
