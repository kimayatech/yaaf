package server

import (
	"errors"
	"net/http"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/channels"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

func TestChannelRunsHonourEndUserLimits(t *testing.T) {
	e := newTestEnvWithRuns(t)
	_, a := e.do(http.MethodPost, "/v1/agents", "", agentBody("slack-bot"))
	id := a["id"].(string)
	if _, err := e.srv.Store.PromoteAgent(id, "prod", 1); err != nil {
		t.Fatal(err)
	}
	e.srv.Governance.UpdateWorkspace(enterprise.Workspace{EndUserLimits: &enterprise.EndUserLimits{RunsPerMinute: 1}})
	tr, err := e.srv.Store.CreateThread(id, "slack:U123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.StartThreadRun(tr.ID, "hi"); err != nil {
		t.Fatalf("first channel run: %v", err)
	}
	_, err = e.srv.StartThreadRun(tr.ID, "again")
	if !errors.Is(err, channels.ErrRateLimited) {
		t.Fatalf("second channel run within a minute: %v, want ErrRateLimited", err)
	}
}
