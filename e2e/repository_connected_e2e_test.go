package e2e_test

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/e2e"
	"github.com/kimayatech/yaaf/protocol"
)

// Git access made through the API, used by an agent on a connected cluster.
func TestE2E_RepositoriesOnAConnectedCluster(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	host, token, ref := e2e.GitHost(t)
	in := connectedDocker(t, "YAAF_ALLOW_PRIVATE_EGRESS=1", "YAAF_ALLOW_PRIVATE_PROBES=1")
	access := map[string]any{"kind": "token", "repositories": []string{host + "/*"}, "token": "wrong"}
	path := "/v1/git-access/" + in.postJSON("/v1/git-access", access, http.StatusCreated)["id"].(string)
	try := func() map[string]any {
		return in.postJSON(path+"/test", map[string]any{"repository": host + "/shop"}, http.StatusOK)
	}
	if got := try(); got["ok"] != false {
		t.Errorf("with a wrong token: %v", got)
	}
	agent := in.agentIn("", "claude-sonnet-4-6", true) // with a simulated model, only these run the Agent SDK
	run := func(repos []map[string]any, command string) (map[string]any, []protocol.CanonicalEvent) {
		t.Helper()
		id := in.postJSON("/v1/agents/"+agent+"/runs", map[string]any{"prompt": "run command: " + command, "repositories": repos}, http.StatusAccepted)["id"].(string)
		return in.ended(id)
	}
	shop := []map[string]any{{"url": host + "/shop"}}
	if rec, _ := run(shop, "true"); rec["status"] != "failed" || !strings.Contains(rec["error"].(string), "Git access for it was refused") {
		t.Errorf("a run with a wrong token: %v", rec)
	}
	access["token"] = token
	in.request(http.MethodPut, path, access, http.StatusOK)
	if got := try(); got["ok"] != true {
		t.Errorf("with the token: %v", got)
	}

	rec, evs := run(shop, "cd shop && git checkout -qb yaaf/one && echo two > a.txt && ./test.sh && git commit -qam two && git push -q origin HEAD && echo pushed; git push -q origin HEAD:main 2>&1 | grep -o 'yaaf: .*'")
	pushed := e2e.EventsOf(evs, protocol.EventRepositoryPushed)
	if text := finalTextOf(evs); rec["status"] != "completed" || !strings.Contains(text, "tests pass\npushed\nyaaf: this agent may only push yaaf/*") || len(pushed) != 1 || pushed[0]["commit"] != ref("shop", "yaaf/one") {
		b, _ := json.MarshalIndent(evs, "", " ")
		t.Fatalf("%v %q\n%s", rec, text, b)
	}
	if b, _ := json.Marshal(evs); strings.Contains(string(b), token) {
		t.Error("the events show the token")
	}

	// What a thread asks for can be less than the access allows.
	other := []map[string]any{{"url": host + "/other", "path": "libs/other", "readOnly": true}}
	_, evs = run(other, "cd libs/other && git push origin HEAD:yaaf/two 2>&1 | grep -o 'yaaf: .*'; ls ../..")
	if text := finalTextOf(evs); !strings.Contains(text, "yaaf: this agent may not push to") || strings.Contains(text, "shop") {
		t.Errorf("%q", text)
	}

	in.request(http.MethodDelete, path, nil, http.StatusNoContent)
	if rec, _ := run(shop, "true"); rec["status"] != "failed" || !strings.Contains(rec["error"].(string), "the workspace has no Git access for it") {
		t.Errorf("after the access was deleted: %v", rec)
	}
}
