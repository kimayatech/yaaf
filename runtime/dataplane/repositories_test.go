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
