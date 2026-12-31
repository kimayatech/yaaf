package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLoadBundleFromAFolder(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"bundle.json": `{"name":"desk","version":"1.0.0",
			"agents":[{"name":"lead","file":"agents/lead.json","instructionsFile":"agents/lead.md"},
			          {"name":"helper","spec":{"metadata":{"name":"helper"}},"instructionsFile":"agents/helper.md"}],
			"evals":[{"name":"basics","agent":"lead","file":"evals/basics.json"},{"name":"more","agent":"lead","file":"evals/more.json"}]}`,
		"agents/lead.json":  `{"metadata":{"name":"lead"},"instructions":{"system":"replaced"},"runtime":{"model":"m"}}`,
		"agents/lead.md":    "You lead.\n",
		"agents/helper.md":  "You help.\n",
		"evals/basics.json": `[{"input":"hi"}]`,
		"evals/more.json":   `{"cases":[{"input":"a"},{"input":"b"}]}`,
	})
	for _, path := range []string{dir, filepath.Join(dir, "bundle.json")} {
		b, err := loadBundle(path)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(b)
		var got struct {
			Agents []struct {
				Name string
				File string
				Spec struct {
					Instructions struct{ System string }
					Runtime      struct{ Model string }
				}
			}
			Evals []struct{ Cases []map[string]any }
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.Agents[0].Spec.Instructions.System != "You lead." || got.Agents[0].Spec.Runtime.Model != "m" || got.Agents[1].Spec.Instructions.System != "You help." {
			t.Errorf("agents: %s", raw)
		}
		if len(got.Evals[0].Cases) != 1 || len(got.Evals[1].Cases) != 2 {
			t.Errorf("evals: %s", raw)
		}
		if strings.Contains(string(raw), `"file"`) || strings.Contains(string(raw), "instructionsFile") {
			t.Errorf("file names are sent on: %s", raw)
		}
	}
}

// A bundle from someone else can't make the CLI send files from outside its folder.
func TestLoadBundleReadsOnlyItsFolder(t *testing.T) {
	outside := t.TempDir()
	writeFiles(t, outside, map[string]string{"secret.md": "a secret", "secret.json": `{"metadata":{"name":"x"}}`})
	for name, agent := range map[string]string{
		"parent":   `{"name":"a","instructionsFile":"../` + filepath.Base(outside) + `/secret.md"}`,
		"absolute": `{"name":"a","instructionsFile":"` + filepath.Join(outside, "secret.md") + `"}`,
		"spec":     `{"name":"a","file":"` + filepath.Join(outside, "secret.json") + `"}`,
		"link":     `{"name":"a","instructionsFile":"link.md"}`,
		"linkdir":  `{"name":"a","instructionsFile":"dir/secret.md"}`,
	} {
		dir := filepath.Join(filepath.Dir(outside), "bundle-"+name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		writeFiles(t, dir, map[string]string{"bundle.json": `{"name":"b","version":"1","agents":[` + agent + `]}`})
		_ = os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(dir, "link.md"))
		_ = os.Symlink(outside, filepath.Join(dir, "dir"))
		if b, err := loadBundle(dir); err == nil {
			t.Errorf("%s: read a file outside the bundle: %v", name, b)
		}
	}
}

func TestBundleAnswers(t *testing.T) {
	b := map[string]any{"questions": []any{
		map[string]any{"key": "company", "prompt": "Company?"},
		map[string]any{"key": "tone", "prompt": "Tone?", "default": "plain"},
		map[string]any{"key": "city", "prompt": "City?"},
		map[string]any{"key": "team", "prompt": "Team?"},
	}}
	var out bytes.Buffer
	got := bundleAnswers(b, map[string]string{"company": "Acme", "extra": "x"}, map[string]string{"company": "Old", "city": "Pune"},
		bufio.NewReader(strings.NewReader("\nOps\n")), &out, true)
	// Given beats the last apply's; the last apply's beats asking; an empty line leaves the default.
	want := map[string]string{"company": "Acme", "city": "Pune", "team": "Ops", "extra": "x"}
	if len(got) != len(want) {
		t.Fatalf("answers: %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
	if !strings.Contains(out.String(), "Tone? [plain]") || strings.Contains(out.String(), "City?") {
		t.Errorf("asked: %q", out.String())
	}
	// Not at a terminal: nothing is asked.
	out.Reset()
	if got := bundleAnswers(b, nil, nil, bufio.NewReader(strings.NewReader("")), &out, false); len(got) != 0 || out.Len() != 0 {
		t.Errorf("asked without a terminal: %v %q", got, out.String())
	}
}

func TestApplyAsksBeforeItChanges(t *testing.T) {
	var applied int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/bundles" {
			_, _ = w.Write([]byte(`{"bundles":[{"name":"desk","answers":{"company":"Acme"}}]}`))
			return
		}
		var body struct {
			DryRun  bool
			Answers map[string]string
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Answers["company"] != "Acme" {
			t.Errorf("the last apply's answers were not sent: %v", body.Answers)
		}
		if !body.DryRun {
			applied++
		}
		_, _ = w.Write([]byte(`{"name":"desk","version":"1.1.0","previous":"1.0.0","applied":` + map[bool]string{true: "false", false: "true"}[body.DryRun] + `,
			"steps":[{"kind":"agent","name":"lead","action":"update","id":"agt_1","changes":["instructions.system"]},{"kind":"schedule","name":"daily","action":"unchanged","id":"sch_1"}],
			"needs":[{"kind":"account","name":"github","toolServer":"github"}]}`))
	}))
	defer srv.Close()
	c := &apiClient{base: srv.URL, http: srv.Client()}
	b := map[string]any{"bundle": map[string]any{"name": "desk", "questions": []any{map[string]any{"key": "company", "prompt": "Company?"}}}}

	var out bytes.Buffer
	if err := applyBundle(c, b, nil, true, false, strings.NewReader(""), &out, false); err != nil || applied != 0 {
		t.Fatalf("dry run: %v, applied %d times", err, applied)
	}
	for _, want := range []string{"desk 1.1.0, now at 1.0.0", "update", "(instructions.system)", "a connected github account"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("dry run output lacks %q:\n%s", want, out.String())
		}
	}
	if err := applyBundle(c, b, nil, false, false, strings.NewReader(""), &out, false); err == nil || applied != 0 {
		t.Fatalf("applied without -yes and without a terminal: %v, %d", err, applied)
	}
	if err := applyBundle(c, b, nil, false, false, strings.NewReader("n\n"), &out, true); err == nil || applied != 0 {
		t.Fatalf("applied after a no: %v, %d", err, applied)
	}
	if err := applyBundle(c, b, nil, false, false, strings.NewReader("y\n"), &out, true); err != nil || applied != 1 {
		t.Fatalf("after a yes: %v, %d", err, applied)
	}
	out.Reset()
	if err := applyBundle(c, b, nil, false, true, strings.NewReader(""), &out, false); err != nil || applied != 2 {
		t.Fatalf("with -yes: %v, %d", err, applied)
	}
	if !strings.Contains(out.String(), "Applied to dev:") || !strings.Contains(out.String(), "updated") {
		t.Errorf("apply output:\n%s", out.String())
	}
}
