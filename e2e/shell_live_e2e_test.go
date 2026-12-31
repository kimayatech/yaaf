package e2e_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/e2e"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/spec"
)

const (
	slugScript = `#!/bin/sh
# Prints its argument as a slug: "Hello, World" is hello-world.
echo "$1" | tr 'A-Z' 'a-z' | tr -c 'a-z0-9\n' '-'
`
	slugCheck = `#!/bin/sh
fail=0
check() { got=$(sh slug.sh "$1"); [ "$got" = "$2" ] || { echo "slug.sh \"$1\" printed \"$got\", expected \"$2\""; fail=1; }; }
check "Hello World" hello-world
check "Hello, World" hello-world
check "  What's new?  " what-s-new
[ $fail = 0 ] && echo "all checks pass"
exit $fail
`
)

// TestE2E_LiveShell has a real model on each harness repair a program in a Git repository and
// push a branch, from a container with no network of its own. It has to run the checks to know
// what is wrong, and again to know that it is done. The repository's AGENTS.md says how to
// write the commit's message.
func TestE2E_LiveShell(t *testing.T) {
	requireLive(t)
	if err := e2e.BuildSandboxBin(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YAAF_ALLOW_PRIVATE_EGRESS", "true") // for the Git server
	adk := livePi(t)
	adk.harness, adk.env = spec.HarnessGoogleADK, map[string]string{"GEMINI_API_KEY": adk.env["PI_API_KEY"]}
	for _, h := range []liveHarness{liveClaude(t), liveOpenAI(t), liveGemini(t), livePi(t), adk} {
		t.Run(h.harness, func(t *testing.T) {
			t.Parallel()
			repo, err := filepath.Abs("..")
			if err != nil {
				t.Fatal(err)
			}
			dir := tempDataDir(t)
			st, err := store.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			url, access, show := e2e.GitHostWith(t, map[string]string{"slug.sh": slugScript, "check.sh": slugCheck, "AGENTS.md": "Begin the message of every commit with YF-7 and a colon.\n"})
			dp, err := dataplane.New(dataplane.Config{
				DataDir: dir, RepoRoot: repo, DriverMode: "docker", ProviderEnv: h.env,
				MemoryStore: st, AuthBroker: vault.New("live-shell-vault-key", ""), ApprovalBroker: broker.New(), RepositoryBroker: access,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dp.Close(context.Background()) })
			agent := spec.AgentSpec{
				Metadata:     spec.AgentMetadata{ID: "agt_slug", Name: "repairs"},
				Instructions: spec.InstructionsSpec{System: "You repair programs in your workspace. Run them to see what they do."},
				Runtime:      h.runtime(),
				Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
				Policies:     spec.PoliciesSpec{DefaultAction: "allow", Budgets: spec.BudgetPolicy{MaxTurnsPerRun: 30}},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			ctx = dataplane.WithSandboxEnvironment(ctx, &spec.SandboxEnvironment{ID: "senv_slug", Name: "slug"})
			ctx = dataplane.WithRepositories(ctx, []spec.Repository{{URL: url, Push: []string{"yaaf/*"}}})
			var events []protocol.CanonicalEvent
			err = dp.RunTurn(ctx, "run_slug", "thr_slug", "usr_slug", agent, "In the repository shop, `sh check.sh` fails. Repair slug.sh until it passes, and don't change check.sh. Then commit it and push it as the branch yaaf/slug.", nil, func(ev protocol.CanonicalEvent) { events = append(events, ev) })
			shell := 0
			for _, call := range e2e.EventsOf(events, protocol.EventToolCallStarted) {
				t.Logf("%v %.300v", call["toolName"], call["args"])
				if call["toolName"] == "workspace_bash" || call["toolName"] == "Bash" {
					shell++
				}
			}
			for _, p := range e2e.EventsOf(events, protocol.EventRunFailed) {
				t.Errorf("run failed: %v", p["error"])
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(show("yaaf/slug", "check.sh")) != strings.TrimSpace(slugCheck) {
				t.Error("it changed the checks, or pushed nothing")
			}
			if got := show("yaaf/slug", ""); !strings.Contains(got, "YF-7:") {
				t.Errorf("it didn't follow the repository's AGENTS.md: %s", got)
			}
			files := t.TempDir()
			script := show("yaaf/slug", "slug.sh")
			for name, text := range map[string]string{"slug.sh": script, "check.sh": slugCheck} {
				if err := os.WriteFile(filepath.Join(files, name), []byte(text+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "check.sh")
			cmd.Dir = files
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "all checks pass") || shell == 0 {
				t.Errorf("%d commands, and then: %v\n%s\n%s", shell, err, out, script)
			}
		})
	}
}
