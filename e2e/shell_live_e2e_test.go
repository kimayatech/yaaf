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

// TestE2E_LiveShell has a real model on each harness repair a program in a container. It has
// to run the checks to know what is wrong, and again to know that it is done.
func TestE2E_LiveShell(t *testing.T) {
	requireLive(t)
	if err := e2e.BuildSandboxBin(); err != nil {
		t.Fatal(err)
	}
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
			dp, err := dataplane.New(dataplane.Config{
				DataDir: dir, RepoRoot: repo, DriverMode: "docker", ProviderEnv: h.env,
				MemoryStore: st, AuthBroker: vault.New("live-shell-vault-key", ""), ApprovalBroker: broker.New(),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dp.Close(context.Background()) })
			files := dp.WorkspaceDir("thr_slug")
			if err := os.MkdirAll(files, 0o755); err != nil {
				t.Fatal(err)
			}
			for name, text := range map[string]string{"slug.sh": slugScript, "check.sh": slugCheck} {
				if err := os.WriteFile(filepath.Join(files, name), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			agent := spec.AgentSpec{
				Metadata:     spec.AgentMetadata{ID: "agt_slug", Name: "repairs"},
				Instructions: spec.InstructionsSpec{System: "You repair programs in your workspace. Run them to see what they do."},
				Runtime:      h.runtime(),
				Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
				Policies:     spec.PoliciesSpec{DefaultAction: "allow", Budgets: spec.BudgetPolicy{MaxTurnsPerRun: 30}},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			var events []protocol.CanonicalEvent
			err = dp.RunTurn(ctx, "run_slug", "thr_slug", "usr_slug", agent, "`sh check.sh` fails. Repair slug.sh until it passes, and don't change check.sh.", nil, func(ev protocol.CanonicalEvent) { events = append(events, ev) })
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
			if check, _ := os.ReadFile(filepath.Join(files, "check.sh")); string(check) != slugCheck {
				t.Error("it changed the checks")
			}
			cmd := exec.Command("sh", "check.sh")
			cmd.Dir = files
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "all checks pass") || shell == 0 {
				script, _ := os.ReadFile(filepath.Join(files, "slug.sh"))
				t.Errorf("%d commands, and then: %v\n%s\n%s", shell, err, out, script)
			}
		})
	}
}
