package e2e_test

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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

// yaaf apply reads a bundle from a folder, shows what it would change, applies it, and on
// the next version shows which fields change.
func TestE2E_CLI_ApplyBundle(t *testing.T) {
	env := setupTestEnv(t)
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	bin := filepath.Join(work, "yaaf")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "./cli/cmd/yaaf")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the CLI: %v\n%s", err, out)
	}
	cli := func(wantOK bool, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "YAAF_URL="+env.cpSrv.URL, "HOME="+work)
		out, err := cmd.CombinedOutput()
		if (err == nil) != wantOK {
			t.Fatalf("yaaf %v: err=%v\n%s", args, err, out)
		}
		return string(out)
	}
	write := func(name, content string) {
		t.Helper()
		full := filepath.Join(work, "desk", name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	manifest := func(version string) string {
		return `{"name":"desk","version":"` + version + `",
		  "questions":[{"key":"team","prompt":"Which team?","required":true}],
		  "toolServers":[{"name":"notebook","url":"` + env.sims.NotebookMCPURL() + `","auth":{"type":"none"}}],
		  "agents":[
		    {"name":"notes","file":"agents/notes.json","instructionsFile":"agents/notes.md","toolServers":["notebook"]},
		    {"name":"lead","file":"agents/lead.json","delegates":["notes"]}],
		  "schedules":[{"name":"weekly","agent":"lead","cron":"0 9 * * 1","prompt":"Sum up the week for {{team}}.","enabled":false}]}`
	}
	write("bundle.json", manifest("1.0.0"))
	write("agents/notes.json", `{"metadata":{"name":"{{team}} notes"},"runtime":{"harness":"claude-agent-sdk","model":"claude-sonnet-4-6"}}`)
	write("agents/notes.md", "Keep notes for {{team}}.\n")
	write("agents/lead.json", `{"metadata":{"name":"{{team}} lead"},"instructions":{"system":"Hand note taking to the notes agent."},"runtime":{"harness":"claude-agent-sdk","model":"claude-sonnet-4-6"}}`)

	// Without an answer the command says which question is open, and makes nothing.
	if out := cli(false, "apply", "desk", "-yes"); !strings.Contains(out, "team") {
		t.Fatalf("no answer: %s", out)
	}
	if out := cli(true, "apply", "desk", "-answer", "team=Ops", "-dry-run"); !strings.Contains(out, "create") || strings.Contains(out, "Applied") {
		t.Fatalf("dry run: %s", out)
	}
	if out := cli(true, "agents"); strings.Contains(out, "Ops notes") {
		t.Fatalf("the dry run made agents: %s", out)
	}
	// It doesn't apply unasked when nobody is there to answer.
	if out := cli(false, "apply", "desk", "-answer", "team=Ops"); !strings.Contains(out, "-yes") {
		t.Fatalf("no -yes: %s", out)
	}
	out := cli(true, "apply", "desk", "-answer", "team=Ops", "-yes")
	if !strings.Contains(out, "Applied to dev:") || strings.Count(out, "created") != 4 {
		t.Fatalf("apply: %s", out)
	}
	if out := cli(true, "agents"); !strings.Contains(out, "Ops notes") || !strings.Contains(out, "Ops lead") {
		t.Fatalf("agents after the apply: %s", out)
	}

	// The same bundle again: nothing to do, and the answer of the first apply still stands.
	if out := cli(true, "apply", "desk", "-yes"); !strings.Contains(out, "Nothing to change.") {
		t.Fatalf("second apply: %s", out)
	}

	// A new version with other instructions for one agent.
	write("bundle.json", manifest("1.1.0"))
	write("agents/notes.md", "Keep short notes for {{team}}.\n")
	out = cli(true, "apply", "desk", "-dry-run")
	if !strings.Contains(out, "desk 1.1.0, now at 1.0.0") || !strings.Contains(out, "(instructions.system)") {
		t.Fatalf("upgrade plan: %s", out)
	}
	out = cli(true, "apply", "desk", "-yes")
	if strings.Count(out, "updated") != 1 || strings.Contains(out, "created") {
		t.Fatalf("upgrade: %s", out)
	}
}
