package e2e_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/triggers"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/spec"
)

// deliverEvent sends a signed event to a trigger, as another service would.
func (in *instance) deliverEvent(trigger, secret, id string, at time.Time, event string) (int, map[string]any) {
	signature, err := triggers.Sign(secret, id, at, []byte(event))
	if err != nil {
		in.t.Error(err)
		return 0, nil
	}
	req, _ := http.NewRequest(http.MethodPost, in.cpSrv.URL+"/v1/triggers/"+trigger+"/events", strings.NewReader(event))
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(at.Unix(), 10))
	req.Header.Set("webhook-signature", signature)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		in.t.Error(err)
		return 0, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func (in *instance) jobsOf(agent string) (out []map[string]any) {
	in.t.Helper()
	_, _, raw := doJSONWithHeaders(in.t, http.MethodGet, in.cpSrv.URL+"/v1/jobs", nil, nil)
	var all struct{ Jobs []map[string]any }
	if err := json.Unmarshal(raw, &all); err != nil {
		in.t.Fatal(err)
	}
	for _, j := range all.Jobs {
		if j["agentId"] == agent {
			out = append(out, j)
		}
	}
	return out
}

// Copies of a delivery reach two instances at the same time, among forged and old ones. The
// agent runs once, and what one instance changes counts on the other at once.
func TestE2E_TriggersOnSeveralInstances(t *testing.T) {
	pgURL, redisAddr := os.Getenv("YAAF_TEST_DATABASE_URL"), os.Getenv("YAAF_TEST_REDIS_ADDR")
	if pgURL == "" || redisAddr == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL (Postgres with pgvector) and YAAF_TEST_REDIS_ADDR")
	}
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	env := []string{"YAAF_DATABASE_URL=" + testDatabase(t, pgURL), "YAAF_REDIS_ADDR=" + redisAddr, "YAAF_INSTANCE_TIMEOUT_SECONDS=3"}
	a, b := startInstance(t, bin, freeAddr(t), sims, env...), startInstance(t, bin, freeAddr(t), sims, env...)

	agent := a.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "triage"},
		Instructions: spec.InstructionsSpec{System: "You triage issues."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessOpenAIAgents, Model: "gpt-5.4-mini"},
	}, http.StatusCreated)["id"].(string)
	trigger := a.postJSON("/v1/triggers", map[string]any{
		"agentId": agent, "name": "issues", "environment": "dev", "prompt": "Triage issue {{issue.number}}: {{issue.title}}",
		"conditions": []map[string]any{{"field": "label.name", "values": []string{"agent"}}},
	}, http.StatusCreated)
	id, secret := trigger["id"].(string), trigger["secret"].(string)

	const event = `{"label":{"name":"agent"},"issue":{"number":41,"title":"The export is empty"}}`
	now := time.Now()
	forged := triggers.NewSecret()
	var wg sync.WaitGroup
	var mu sync.Mutex
	answers := map[string]int{}
	for i := range 24 {
		in, key, at := a, secret, now
		if i%2 == 1 {
			in = b
		}
		switch i / 2 % 4 {
		case 2:
			key = forged
		case 3:
			at = now.Add(-10 * time.Minute)
		}
		wg.Go(func() {
			code, out := in.deliverEvent(id, key, "msg_1", at, event)
			status, _ := out["status"].(string)
			mu.Lock()
			answers[strings.TrimSpace(strconv.Itoa(code)+" "+status)]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if answers["202 started"] != 1 || answers["200 duplicate"] != 11 || answers["401"] != 12 {
		t.Errorf("answers: %v", answers)
	}

	var job map[string]any
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		all := b.jobsOf(agent)
		if len(all) != 1 {
			t.Fatalf("%d jobs: %v", len(all), all)
		}
		if job = all[0]; job["status"] == "completed" {
			break
		}
		if job["status"] == "dead_letter" || time.Now().After(deadline) {
			t.Fatalf("the job: %v", job)
		}
	}
	if job["triggerId"] != id || job["attempts"] != 1.0 {
		t.Errorf("job: %v", job)
	}
	_, _, raw := doJSONWithHeaders(t, http.MethodGet, a.cpSrv.URL+"/v1/runs?agentId="+agent, nil, nil)
	var runs struct{ Runs []map[string]any }
	if err := json.Unmarshal(raw, &runs); err != nil || len(runs.Runs) != 1 || runs.Runs[0]["status"] != "completed" {
		t.Fatalf("runs: %s", raw)
	}
	_, _, raw = doJSONWithHeaders(t, http.MethodGet, a.cpSrv.URL+"/v1/threads/"+job["threadId"].(string), nil, nil)
	if text := string(raw); !strings.Contains(text, "Triage issue 41") || !strings.Contains(text, "The export is empty") {
		t.Errorf("the thread doesn't have the event: %s", raw)
	}

	if code, out := b.deliverEvent(id, secret, "msg_2", time.Now(), `{"label":{"name":"bug"}}`); code != http.StatusOK || out["status"] != "ignored" {
		t.Errorf("another label: %d %v", code, out)
	}
	renewed := a.postJSON("/v1/triggers/"+id+"/secret", nil, http.StatusOK)["secret"].(string)
	if code, out := b.deliverEvent(id, secret, "msg_3", time.Now(), event); code != http.StatusUnauthorized {
		t.Errorf("the old secret on the other instance: %d %v", code, out)
	}
	if code, out := b.deliverEvent(id, renewed, "msg_1", time.Now(), event); code != http.StatusOK || out["status"] != "duplicate" {
		t.Errorf("the first event with the new secret: %d %v", code, out)
	}
	if code, _, raw := doJSONWithHeaders(t, http.MethodDelete, a.cpSrv.URL+"/v1/triggers/"+id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, raw)
	}
	if code, out := b.deliverEvent(id, renewed, "msg_4", time.Now(), event); code != http.StatusUnauthorized {
		t.Errorf("a deleted trigger: %d %v", code, out)
	}
	if n := len(a.jobsOf(agent)); n != 1 {
		t.Errorf("%d jobs", n)
	}
}
