package e2e_test

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kimayatech/yaaf/spec"
)

// sendGitHubEvent delivers an event the way GitHub does, and returns the status and what
// became of it for each trigger.
func sendGitHubEvent(t *testing.T, address, event, signature string, body []byte) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, address, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-Hub-Signature-256", signature)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Triggers map[string]any `json:"triggers"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out.Triggers
}

// An admin turns on the events of a GitHub App, and a labelled issue starts an agent.
func TestE2E_GitHubEventStartsAnAgent(t *testing.T) {
	env := setupTestEnv(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	hook := make(chan map[string]string, 1)
	gitHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := jwt.Parse(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), func(*jwt.Token) (any, error) { return &key.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}))
		switch {
		case err != nil:
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/app":
			_, _ = w.Write([]byte(`{"slug":"acme-agents","events":["issues"]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/app/hook/config":
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			hook <- in
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/app/hook/config":
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gitHub.Close()
	env.server.GitHubAPI = func(string) string { return gitHub.URL }
	env.server.PublicURL = "https://yaaf.example.com"

	access := env.postJSON("/v1/git-access", map[string]any{
		"kind": "github_app", "appId": "42", "repositories": []string{"github.com/acme/*"},
		"privateKey": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
	}, http.StatusCreated)["id"].(string)
	env.postJSON("/v1/git-access/"+access+"/events", map[string]any{}, http.StatusOK)
	set := <-hook
	address := env.cpSrv.URL + strings.TrimPrefix(set["url"], "https://yaaf.example.com")

	agent := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "triage"},
		Instructions: spec.InstructionsSpec{System: "You triage issues."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessOpenAIAgents, Model: "gpt-5.4-mini"},
	}, http.StatusCreated)["id"].(string)
	trigger := env.postJSON("/v1/triggers", map[string]any{
		"agentId": agent, "name": "issues", "source": "github", "environment": "dev", "prompt": "Triage issue {{issue.number}}: {{issue.title}}",
		"conditions": []map[string]any{{"field": "label.name", "values": []string{"agent"}}},
		"github":     map[string]any{"gitAccessId": access, "events": []string{"issues.labeled"}},
	}, http.StatusCreated)["id"].(string)

	body := []byte(`{"action":"labeled","label":{"name":"agent"},"issue":{"number":41,"title":"The export is empty"},"repository":{"full_name":"acme/shop"},"sender":{"login":"ann","type":"User"}}`)
	sign := func(secret string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	if code, _ := sendGitHubEvent(t, address, "issues", sign("guess"), body); code != http.StatusUnauthorized {
		t.Errorf("a forged event: %d", code)
	}
	var job string
	for i, want := range []string{"started", "duplicate"} {
		code, out := sendGitHubEvent(t, address, "issues", sign(set["secret"]), body)
		d, _ := out[trigger].(map[string]any)
		if code != http.StatusAccepted || d["status"] != want {
			t.Fatalf("delivery %d: %d %v", i, code, out)
		}
		job = d["jobId"].(string)
	}
	var got map[string]any
	for deadline := time.Now().Add(60 * time.Second); got["status"] != "completed"; time.Sleep(100 * time.Millisecond) {
		_, _, raw := doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/jobs/"+job, nil, nil)
		got = nil
		_ = json.Unmarshal(raw, &got)
		if got["status"] == "dead_letter" || time.Now().After(deadline) {
			t.Fatalf("the job: %s", raw)
		}
	}
	_, _, raw := doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/threads/"+got["threadId"].(string), nil, nil)
	if !strings.Contains(string(raw), "Triage issue 41") || !strings.Contains(string(raw), "The export is empty") {
		t.Errorf("the thread doesn't have the event: %s", raw)
	}
	_, _, raw = doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/runs?agentId="+agent, nil, nil)
	var runs struct{ Runs []map[string]any }
	if err := json.Unmarshal(raw, &runs); err != nil || len(runs.Runs) != 1 {
		t.Errorf("runs: %s", raw)
	}
}
