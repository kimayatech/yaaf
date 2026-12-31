package mcpproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

func TestGitHubToolsAreKeptToTheRunsRepositories(t *testing.T) {
	var calls []string // with the token they came with
	refused := ""
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refused != "" && r.Header.Get("Authorization") == refused {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		result := `{"protocolVersion":"2025-06-18","capabilities":{}}`
		switch msg.Method {
		case "tools/list":
			result = `{"tools":[{"name":"create_pull_request"},{"name":"merge_pull_request"},{"name":"push_files"},{"name":"pull_request_read"},{"name":"search_code"}]}`
		case "tools/call":
			calls = append(calls, fmt.Sprint(r.Header.Get("Authorization"), " ", msg.Params.Name, " ", msg.Params.Arguments["repo"]))
			result = `{"content":[{"type":"text","text":"{\"id\":\"1\",\"url\":\"https://github.com/acme/shop/pull/7\"}"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":%s}`, msg.ID, result)
	}))
	defer github.Close()

	asked := 0
	repo := func(name string) *GitHubRepository {
		return &GitHubRepository{Repository: "https://github.com/acme/" + name, Name: "acme/" + name, Server: github.URL, Token: func(context.Context) (string, time.Time, error) {
			asked++
			return "token-" + name, time.Now().Add(time.Hour), nil
		}}
	}
	var events []protocol.CanonicalEvent
	sc := &SessionContext{RunID: "r", GitHub: []*GitHubRepository{repo("shop"), repo("docs")}, Emit: func(ev protocol.CanonicalEvent) { events = append(events, ev) }}
	sc.Agent.Policies.DefaultAction = "allow"
	p := New(nil, nil, nil)
	p.RegisterSession(sc)

	tools, err := p.listTools(t.Context(), sc)
	var names []string
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	if got := strings.Join(names, " "); err != nil || got != "github__create_pull_request github__pull_request_read" {
		t.Error(got, err)
	}
	call := func(tool, owner, repo string) string {
		out, err := p.callTool(t.Context(), sc, "github__"+tool, map[string]any{"owner": owner, "repo": repo, "title": "T", "head": "yaaf/x", "base": "main"})
		if err != nil {
			t.Error(tool, err)
		}
		b, _ := json.Marshal(out)
		return string(b)
	}
	call("create_pull_request", "Acme", "shop")
	call("pull_request_read", "acme", "docs")
	for _, bad := range [][3]string{{"merge_pull_request", "acme", "shop"}, {"push_files", "acme", "shop"}, {"create_pull_request", "acme", "other"}, {"create_pull_request", "", ""}, {"pull_request_read", "acme/shop", ""}} {
		if out := call(bad[0], bad[1], bad[2]); !strings.Contains(out, `"isError":true`) {
			t.Error(bad, out)
		}
	}
	if got := strings.Join(calls, ", "); got != "Bearer token-shop create_pull_request shop, Bearer token-docs pull_request_read docs" || asked != 2 {
		t.Error(got, asked)
	}
	if len(events) != 1 || events[0].Type != protocol.EventPullRequestOpened || events[0].Payload["url"] != "https://github.com/acme/shop/pull/7" || events[0].Payload["head"] != "yaaf/x" {
		t.Errorf("%+v", events)
	}

	// A token that was replaced is asked for again, once.
	refused = "Bearer token-shop"
	call("pull_request_read", "acme", "shop")
	if out := call("pull_request_read", "acme", "docs"); asked != 3 || strings.Contains(out, "isError") {
		t.Error(asked, out)
	}
	if out := call("pull_request_read", "acme", "shop"); asked != 4 || !strings.Contains(out, "refused the workspace's credential") {
		t.Error(asked, out)
	}
	refused = ""

	// The agent's tool rules hold here too.
	sc.Agent.Policies.ToolRules = []spec.ToolPolicyRule{{Pattern: "github:create_*", Action: spec.PolicyActionBlock}}
	if out := call("create_pull_request", "acme", "shop"); !strings.Contains(out, "blocked by policy") {
		t.Error(out)
	}
	// An agent with a server of its own by this name gets that one.
	sc.Agent.Tools.MCPServers = []spec.MCPServerSpec{{Name: "github", URL: github.URL}}
	if len(gitHubRepositories(sc)) != 0 {
		t.Error("two servers with one name")
	}
}

// A credential that doesn't work for pull requests takes away nothing else.
func TestToolsWithoutGitHubsCredential(t *testing.T) {
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"create_pull_request"}]}}`)
	}))
	defer github.Close()
	repo := func(name, token string) *GitHubRepository {
		return &GitHubRepository{Repository: name, Name: "acme/" + name, Server: github.URL, Token: func(context.Context) (string, time.Time, error) {
			return token, time.Now().Add(time.Hour), nil
		}}
	}
	p := New(nil, nil, nil)
	list := func(repos ...*GitHubRepository) string {
		sc := &SessionContext{RunID: "r", GitHub: repos}
		sc.Agent.Tools.BuiltIn.Workspace.Enabled = true
		tools, err := p.listTools(t.Context(), sc)
		if err != nil {
			t.Error(err)
		}
		var names []string
		for _, tool := range tools {
			names = append(names, tool.Name)
		}
		return strings.Join(names, " ")
	}
	plain := list()
	if plain == "" {
		t.Fatal("this needs a tool of yaaf's")
	}
	if got := list(repo("a", "")); got != plain {
		t.Error(got)
	}
	if got := list(repo("a", ""), repo("b", "good")); got != plain+" github__create_pull_request" {
		t.Error(got)
	}
	// A server that is away is asked once.
	var asked int
	away := repo("a", "good")
	away.Server = "http://127.0.0.1:1"
	next := repo("b", "good")
	next.Server, next.Token = away.Server, func(context.Context) (string, time.Time, error) { asked++; return "", time.Time{}, nil }
	if got := list(away, next, repo("c", "good")); got != plain+" github__create_pull_request" || asked != 0 {
		t.Error(got, asked)
	}
}
