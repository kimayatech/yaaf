package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	if err := e2e.BuildSandboxBin(); err != nil {
		t.Fatal(err)
	}
	host, token, ref := e2e.GitHost(t)
	github := gitHubTools(t, token)
	server := strings.TrimSuffix(strings.TrimPrefix(host, "http://"), "/acme")
	in := connectedDocker(t, "YAAF_ALLOW_PRIVATE_EGRESS=1", "YAAF_ALLOW_PRIVATE_PROBES=1", "YAAF_GITHUB_MCP_URL="+server+"="+github)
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

	// Pull requests come from GitHub's tools, once the access allows them.
	open := `call tool: github__create_pull_request {"owner":"acme","repo":"%s","title":"Two","head":"yaaf/one","base":"main"}`
	ask := func(repo string) (string, []map[string]any) {
		t.Helper()
		id := in.postJSON("/v1/agents/"+agent+"/runs", map[string]any{"prompt": fmt.Sprintf(open, repo), "repositories": shop}, http.StatusAccepted)["id"].(string)
		_, evs := in.ended(id)
		if b, _ := json.Marshal(evs); strings.Contains(string(b), token) {
			t.Error("the events show the token")
		}
		return finalTextOf(evs), e2e.EventsOf(evs, protocol.EventPullRequestOpened)
	}
	if text, opened := ask("shop"); len(opened) != 0 {
		t.Errorf("without the permission: %q", text)
	}
	access["pullRequests"] = true
	in.request(http.MethodPut, path, access, http.StatusOK)
	if text, opened := ask("shop"); len(opened) != 1 || opened[0]["url"] != "https://github.example/acme/shop/pull/7" {
		t.Errorf("%q %v", text, opened)
	}
	if text, opened := ask("other"); len(opened) != 0 || !strings.Contains(text, "only with those of acme/shop") {
		t.Errorf("another repository: %q", text)
	}

	in.request(http.MethodDelete, path, nil, http.StatusNoContent)
	if rec, _ := run(shop, "true"); rec["status"] != "failed" || !strings.Contains(rec["error"].(string), "the workspace has no Git access for it") {
		t.Errorf("after the access was deleted: %v", rec)
	}
}

// gitHubTools plays GitHub's tool server.
func gitHubTools(t *testing.T, token string) string {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "sign in", http.StatusUnauthorized)
			return
		}
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct{ Arguments struct{ Title string } }
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		result := `{"protocolVersion":"2025-06-18","capabilities":{}}`
		switch msg.Method {
		case "tools/list":
			result = `{"tools":[{"name":"create_pull_request","description":"Open new pull request","inputSchema":{"type":"object","required":["owner","repo","title","head","base"],
				"properties":{"owner":{"type":"string"},"repo":{"type":"string"},"title":{"type":"string"},"head":{"type":"string"},"base":{"type":"string"}}}}]}`
		case "tools/call":
			number := "7"
			if n, ok := strings.CutPrefix(msg.Params.Arguments.Title, "Part "); ok {
				number = n
			}
			result = `{"content":[{"type":"text","text":"{\"id\":\"1\",\"url\":\"https://github.example/acme/shop/pull/` + number + `\"}"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":%s}`, msg.ID, result)
	}))
	t.Cleanup(h.Close)
	return h.URL
}
