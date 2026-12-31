package e2e_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/spec"
)

// A tool server that keeps a session gets one for each run: the second call of a run sees
// what the first one left, another run starts clean, and the session is ended with the run.
func TestE2E_ToolServerSession(t *testing.T) {
	for name, runtime := range map[string]spec.RuntimeSpec{
		"claude": {Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		"pi":     {Harness: spec.HarnessPi, Model: "gemini-3.8-flash"},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupTestEnv(t)
			agentID := env.postJSON("/v1/agents", spec.AgentSpec{
				Metadata:     spec.AgentMetadata{Name: "note-taker"},
				Instructions: spec.InstructionsSpec{System: "Keep notes."},
				Runtime:      runtime,
				Tools: spec.ToolsSpec{MCPServers: []spec.MCPServerSpec{{
					Name: "notebook", URL: env.sims.NotebookMCPURL(), Auth: spec.MCPAuthSpec{Type: "none"},
				}}},
			}, http.StatusCreated)["id"].(string)
			threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "dana"}, http.StatusCreated)["id"].(string)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stream := env.openSSE(ctx, threadID, 0)
			ask := func(prompt string) string {
				t.Helper()
				run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": prompt}, http.StatusAccepted)
				return finalTextOf(waitForRunCompletion(t, stream, run["runId"].(string), nil))
			}

			first := ask(`call tools: notebook__add_note {"text":"milk"} ;; notebook__add_note {"text":"eggs"} ;; end`)
			if !strings.Contains(first, "2 notes in notebook-") || !strings.Contains(first, "milk, eggs") {
				t.Fatalf("the second call did not see the first one's note: %q", first)
			}
			second := ask(`call tool: notebook__add_note {"text":"tea"}`)
			if !strings.Contains(second, "1 notes in notebook-") || strings.Contains(second, "milk") {
				t.Fatalf("another run did not get a session of its own: %q", second)
			}

			// Each run ended the session it started.
			deadline := time.Now().Add(10 * time.Second)
			for {
				started, ended := env.sims.NotebookSessions()
				if started == 2 && ended == 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%d sessions started and %d ended, want 2 and 2", started, ended)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}
