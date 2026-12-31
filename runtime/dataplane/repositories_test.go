package dataplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

func TestRepositoriesAreRefusedWhereTheyCannotBe(t *testing.T) {
	ap, run := longPlane(t, &scriptedDriver{steps: []func(context.Context, protocol.StartRunCommand, func(string)) error{finish}})
	repos := []spec.Repository{{URL: "https://github.com/acme/shop"}}
	if _, err := run(WithRepositories(context.Background(), repos), "r"); err == nil || !strings.Contains(err.Error(), "docker") {
		t.Errorf("on the process driver: %v", err)
	}
	ap.driver = &setupDriver{}
	agent := spec.AgentSpec{Runtime: spec.RuntimeSpec{Harness: spec.HarnessPi}}
	if err := ap.checkRepositories(agent, repos); err == nil || !strings.Contains(err.Error(), spec.HarnessClaudeAgentSDK) {
		t.Errorf("with another harness: %v", err)
	}
	agent.Runtime.Harness = spec.HarnessClaudeAgentSDK
	if err := ap.checkRepositories(agent, repos); err != nil {
		t.Error(err)
	}
	repos = []spec.Repository{{URL: "https://github.com/acme/shop", PullRequests: true}, {URL: "https://x.ghe.com/Acme/shop", Path: "other", PullRequests: true}}
	if err := ap.checkRepositories(agent, repos); err == nil || !strings.Contains(err.Error(), "same name") {
		t.Errorf("GitHub's tools can't tell them apart: %v", err)
	}
	agent.Tools.MCPServers = []spec.MCPServerSpec{{Name: "github"}}
	if err := ap.checkRepositories(agent, repos); err != nil {
		t.Errorf("with a server of its own: %v", err)
	}
	agent.Tools.MCPServers = nil
	repos[1].PullRequests = false
	if err := ap.checkRepositories(agent, repos); err != nil {
		t.Error(err)
	}
}

// The sandbox's token opens the Git proxy for as long as the run's setup is in use.
func TestARunsGitTokenEndsWithIt(t *testing.T) {
	ap, _ := longPlane(t, &scriptedDriver{})
	setup, end := ap.gitSetup(turn{runID: "r", repos: []spec.Repository{{URL: "https://github.com/acme/shop", Path: "shop"}}})
	answer := func() string {
		r := httptest.NewRequest(http.MethodGet, "/git/github.com/acme/other/info/refs?service=git-upload-pack", nil)
		r.Header.Set("Authorization", "Bearer "+setup.Token)
		w := httptest.NewRecorder()
		ap.git.ServeHTTP(w, r)
		return w.Body.String()
	}
	if got := answer(); !strings.Contains(got, "isn't one of this agent's repositories") {
		t.Errorf("another repository during the run: %s", got)
	}
	end()
	if got := answer(); !strings.Contains(got, "has ended") {
		t.Errorf("after the run: %s", got)
	}
}

func TestGitHubsToolServerForAHost(t *testing.T) {
	t.Setenv(GitHubMCPURLEnv, "github.acme.com=https://mcp.acme.com/?a=b, git.other.com=https://mcp.other.com")
	for url, want := range map[string]string{
		"https://github.com/acme/shop":      "https://api.githubcopilot.com/mcp/",
		"https://acme.ghe.com/acme/shop":    "https://copilot-api.acme.ghe.com/mcp",
		"https://github.acme.com/acme/shop": "https://mcp.acme.com/?a=b",
		"https://git.other.com/acme/shop":   "https://mcp.other.com",
		"https://gitlab.com/acme/shop":      "",
	} {
		if got, _, err := gitHubServerFor(spec.Repository{URL: url}); got != want || (err == nil) != (want != "") {
			t.Errorf("%s: %q %v", url, got, err)
		}
	}
}

func TestWhatAgentsAreToldAboutPullRequests(t *testing.T) {
	agent := spec.AgentSpec{}
	shop := spec.Repository{URL: "https://github.com/acme/shop", PullRequests: true, Push: []string{"yaaf/*"}}
	if got := aboutRepositories(agent, []spec.Repository{shop}); !strings.Contains(got, "github__create_pull_request") {
		t.Error(got)
	}
	shop.Push = nil
	if got := aboutRepositories(agent, []spec.Repository{shop}); strings.Contains(got, "push your branch") || !strings.Contains(got, "comment on them") {
		t.Error(got)
	}
	agent.Tools.MCPServers = []spec.MCPServerSpec{{Name: "github"}}
	if got := aboutRepositories(agent, []spec.Repository{shop}); strings.Contains(got, "github__") {
		t.Error(got)
	}
}
