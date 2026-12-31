package e2e_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/spec"
)

// TestE2E_LiveWebFetch has a real model on each harness read a page on the public web, and
// follow a link that it finds there.
func TestE2E_LiveWebFetch(t *testing.T) {
	requireLive(t)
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
				DataDir: dir, RepoRoot: repo, ProviderEnv: h.env,
				MemoryStore: st, AuthBroker: vault.New("live-web-vault-key", ""), ApprovalBroker: broker.New(),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dp.Close(context.Background()) })
			agent := spec.AgentSpec{
				Metadata:     spec.AgentMetadata{ID: "agt_web", Name: "reads"},
				Instructions: spec.InstructionsSpec{System: "You answer from pages that you read with your tools, and never from memory."},
				Runtime:      h.runtime(),
				Policies:     spec.PoliciesSpec{DefaultAction: "allow"},
			}
			agent.Tools.BuiltIn.WebFetch = spec.WebFetchPolicy{Enabled: true, AllowedHosts: []string{"iana.org", "*.iana.org"}}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			read, final := "", ""
			err = dp.RunTurn(ctx, "run_web", "thr_web", "usr_web", agent, "Read https://www.iana.org/help/example-domains and then the page that its link \"IANA-managed Reserved Domains\" leads to. Which A-label does that second page give for the test domain in Yiddish?", nil, func(ev protocol.CanonicalEvent) {
				switch ev.Type {
				case protocol.EventToolCallResult:
					t.Logf("%v: %.200v", ev.Payload["toolName"], ev.Payload["output"])
					read += fmt.Sprint(ev.Payload["output"]) + "\n"
				case protocol.EventRunCompleted:
					final = fmt.Sprint(ev.Payload["finalText"])
				case protocol.EventRunFailed:
					t.Errorf("run failed: %v", ev.Payload["error"])
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(read, "# Example Domains") || !strings.Contains(read, "Address: https://www.iana.org/domains/reserved") || !strings.Contains(final, "xn--deba0ad") {
				t.Errorf("it read %q and said %q", read, final)
			}
		})
	}
}
