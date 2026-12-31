package e2e_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// Applying a bundle makes its tool server, its agents and its schedule in one call, and the
// agent it made runs and uses the tool server. A newer version of the bundle changes only
// what differs.
func TestE2E_ApplyBundle(t *testing.T) {
	env := setupTestEnv(t)
	agent := func(name, system string) map[string]any {
		return map[string]any{
			"metadata":     map[string]any{"name": name},
			"instructions": map[string]any{"system": system},
			"runtime":      map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"},
		}
	}
	bundle := func(version, notesPrompt string) map[string]any {
		return map[string]any{
			"bundle": map[string]any{
				"name": "team-notes", "version": version,
				"questions":   []map[string]any{{"key": "team", "prompt": "Which team is this for?", "required": true}},
				"toolServers": []map[string]any{{"name": "notebook", "url": env.sims.NotebookMCPURL(), "auth": map[string]any{"type": "none"}}},
				"agents": []map[string]any{
					{"name": "notes", "spec": agent("{{team}} notes", notesPrompt), "toolServers": []string{"notebook"}},
					{"name": "lead", "spec": agent("{{team}} lead", "Hand note taking to the notes agent."), "delegates": []string{"notes"}},
				},
				"schedules": []map[string]any{{"name": "weekly", "agent": "lead", "cron": "0 9 * * 1", "prompt": "Sum up the week for {{team}}.", "enabled": false}},
			},
			"answers": map[string]string{"team": "Ops"},
		}
	}
	actions := func(out map[string]any) map[string]string {
		got := map[string]string{}
		for _, raw := range out["steps"].([]any) {
			s := raw.(map[string]any)
			got[s["kind"].(string)+"/"+s["name"].(string)] = s["action"].(string)
		}
		return got
	}

	out := env.postJSON("/v1/bundles/apply", bundle("1.0.0", "Keep notes."), http.StatusOK)
	for part, action := range actions(out) {
		if action != "create" {
			t.Fatalf("first apply: %s is %q, want create", part, action)
		}
	}
	var notesID string
	for _, raw := range out["steps"].([]any) {
		if s := raw.(map[string]any); s["kind"] == "agent" && s["name"] == "notes" {
			notesID = s["id"].(string)
		}
	}
	if notesID == "" {
		t.Fatalf("no id for the notes agent: %v", out)
	}

	// The agent the bundle made takes a message and calls the bundle's tool server.
	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": notesID, "endUserId": "dana"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)
	run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": `call tool: notebook__add_note {"text":"standup at ten"}`}, http.StatusAccepted)
	if text := finalTextOf(waitForRunCompletion(t, stream, run["runId"].(string), nil)); !strings.Contains(text, "standup at ten") {
		t.Fatalf("the bundle's agent did not reach its tool server: %q", text)
	}

	// The next version changes one agent's instructions: that agent gets a new version, and
	// the rest is left as it is.
	next := bundle("1.1.0", "Keep short notes.")
	next["dryRun"] = true
	plan := env.postJSON("/v1/bundles/apply", next, http.StatusOK)
	want := map[string]string{"toolServer/notebook": "unchanged", "agent/notes": "update", "agent/lead": "unchanged", "schedule/weekly": "unchanged"}
	if got := actions(plan); len(got) != len(want) || got["agent/notes"] != "update" || got["agent/lead"] != "unchanged" || got["schedule/weekly"] != "unchanged" || got["toolServer/notebook"] != "unchanged" {
		t.Fatalf("upgrade plan: %v, want %v", got, want)
	}
	if plan["previous"] != "1.0.0" || plan["applied"] != false {
		t.Fatalf("upgrade plan: %v", plan)
	}
	delete(next, "dryRun")
	if got := actions(env.postJSON("/v1/bundles/apply", next, http.StatusOK)); got["agent/notes"] != "update" {
		t.Fatalf("upgrade: %v", got)
	}
	if got := actions(env.postJSON("/v1/bundles/apply", next, http.StatusOK)); got["agent/notes"] != "unchanged" {
		t.Fatalf("the same version again: %v", got)
	}
}
