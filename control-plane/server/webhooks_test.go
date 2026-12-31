package server

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
)

type capturedHook struct {
	event, sig string
	body       []byte
}

func webhookSink(t *testing.T, status int) (*httptest.Server, func() []capturedHook) {
	t.Helper()
	var mu sync.Mutex
	var got []capturedHook
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, capturedHook{event: r.Header.Get("X-Yaaf-Event"), sig: r.Header.Get("X-Yaaf-Signature"), body: b})
		mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(ts.Close)
	return ts, func() []capturedHook {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedHook(nil), got...)
	}
}

func waitHooks(t *testing.T, get func() []capturedHook, n int) []capturedHook {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := get(); len(got) >= n {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected %d webhook deliveries, got %d", n, len(get()))
	return nil
}

func TestWebhookPrivateURLRefused(t *testing.T) {
	e := newTestEnv(t)
	resp, out := e.do(http.MethodPost, "/v1/webhooks", "", map[string]any{"url": "http://127.0.0.1:9/hook"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d %v", resp.StatusCode, out)
	}
}

func TestWebhookSignedDeliveryOnRunFinish(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateWebhooks = true
	sink, got := webhookSink(t, http.StatusOK)

	resp, out := e.do(http.MethodPost, "/v1/webhooks", "", map[string]any{
		"url": sink.URL, "events": []string{"run.completed", "approval.required"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, out)
	}
	secret, _ := out["secret"].(string)
	if !strings.HasPrefix(secret, "whsec_") {
		t.Fatalf("secret not returned: %v", out)
	}
	hookID := out["webhook"].(map[string]any)["id"].(string)

	// The secret is not readable back, and not listed as a workspace secret.
	_, list := e.do(http.MethodGet, "/v1/webhooks", "", nil)
	if b, _ := json.Marshal(list); strings.Contains(string(b), secret) {
		t.Fatal("list leaked the signing secret")
	}
	_, secrets := e.do(http.MethodGet, "/v1/secrets", "", nil)
	if b, _ := json.Marshal(secrets); strings.Contains(string(b), "__webhook") {
		t.Fatalf("secrets list shows webhook secret: %s", b)
	}

	// A failed run is not subscribed; a completed one is.
	e.srv.putRun(&RunRecord{ID: "run_a", TenantID: defaultTenant, Status: "running"})
	e.srv.putRun(&RunRecord{ID: "run_b", TenantID: defaultTenant, Status: "running"})
	e.srv.finishRunRecord("run_a", "failed", "", "boom", "")
	e.srv.finishRunRecord("run_b", "completed", "done", "", "")
	e.srv.onApprovalRequested(brokerPending("run_b", "call_1", "delete_repo"))

	hooks := waitHooks(t, got, 2)
	time.Sleep(100 * time.Millisecond)
	if n := len(got()); n != 2 {
		t.Fatalf("expected exactly 2 deliveries, got %d", n)
	}
	events := map[string]capturedHook{}
	for _, h := range hooks {
		events[h.event] = h
	}
	h, ok := events["run.completed"]
	if !ok {
		t.Fatalf("no run.completed delivery: %+v", hooks)
	}
	if _, ok := events["approval.required"]; !ok {
		t.Fatalf("no approval.required delivery: %+v", hooks)
	}
	var ev WebhookEvent
	if err := json.Unmarshal(h.body, &ev); err != nil || ev.Type != "run.completed" {
		t.Fatalf("bad body %s", h.body)
	}
	// Verify the signature the way a receiver would.
	var ts int64
	var v1 string
	for _, part := range strings.Split(h.sig, ",") {
		k, v, _ := strings.Cut(part, "=")
		switch k {
		case "t":
			ts, _ = strconv.ParseInt(v, 10, 64)
		case "v1":
			v1 = v
		}
	}
	if want := signWebhook(secret, ts, h.body); want != h.sig || v1 == "" {
		t.Fatalf("signature mismatch: got %q want %q", h.sig, want)
	}

	// Test endpoint and delete.
	resp, out = e.do(http.MethodPost, "/v1/webhooks/"+hookID+"/test", "", nil)
	if resp.StatusCode != 200 || out["delivered"] != true {
		t.Fatalf("test delivery: %d %v", resp.StatusCode, out)
	}
	resp, _ = e.do(http.MethodDelete, "/v1/webhooks/"+hookID, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	if _, ok, _ := e.srv.Vault.GetWorkspaceSecret(t.Context(), webhookSecretName(hookID)); ok {
		t.Fatal("secret left in vault after delete")
	}
	resp, _ = e.do(http.MethodDelete, "/v1/webhooks/"+hookID, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second delete: %d", resp.StatusCode)
	}
}

func TestWebhookTenantScoping(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateWebhooks = true
	sink, got := webhookSink(t, http.StatusOK)
	if _, err := e.srv.Governance.CreateWebhook(enterprise.Webhook{TenantID: "acme", URL: sink.URL}); err != nil {
		t.Fatal(err)
	}
	// The hook has no vault secret, so seed one to let delivery sign.
	for _, h := range e.srv.Governance.ListWebhooks("acme") {
		_ = e.srv.Vault.StoreWorkspaceSecret(webhookSecretName(h.ID), "s", "")
	}
	e.srv.putRun(&RunRecord{ID: "run_other", TenantID: "globex", Status: "running"})
	e.srv.putRun(&RunRecord{ID: "run_acme", TenantID: "acme", Status: "running"})
	e.srv.finishRunRecord("run_other", "completed", "", "", "")
	e.srv.finishRunRecord("run_acme", "completed", "", "", "")
	hooks := waitHooks(t, got, 1)
	time.Sleep(100 * time.Millisecond)
	if len(got()) != 1 || !strings.Contains(string(hooks[0].body), "run_acme") {
		t.Fatalf("expected only acme's run, got %d deliveries", len(got()))
	}
}

func brokerPending(runID, callID, tool string) broker.PendingApproval {
	return broker.PendingApproval{RunID: runID, CallID: callID, ToolName: tool}
}

func TestCreateAgentNeverReplacesExisting(t *testing.T) {
	e := newTestEnv(t)
	body := agentBody("first")
	body["metadata"].(map[string]any)["id"] = "agt_fixed"
	if resp, out := e.do(http.MethodPost, "/v1/agents", "", body); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, out)
	}
	body["metadata"].(map[string]any)["name"] = "second"
	if resp, _ := e.do(http.MethodPost, "/v1/agents", "", body); resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate id: %d, want 409", resp.StatusCode)
	}
	rec, _ := e.srv.Store.GetAgent("agt_fixed")
	if rec.ActiveSpec().Metadata.Name != "first" {
		t.Fatal("existing agent was replaced")
	}
}

func TestApprovalWebhooksFromBroker(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateWebhooks = true
	sink, got := webhookSink(t, http.StatusOK)
	if resp, out := e.do(http.MethodPost, "/v1/webhooks", "", map[string]any{"url": sink.URL, "events": []string{"approval.required", "approval.resolved"}}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, out)
	}
	e.srv.putRun(&RunRecord{ID: "run_ap", TenantID: defaultTenant, Status: "running"})
	done := make(chan bool)
	go func() {
		ok, _, _ := e.srv.Broker.RequestApproval(t.Context(), "run_ap", "call_9", "deploy", nil)
		done <- ok
	}()
	waitHooks(t, got, 1)
	// Resolve the way Slack and Teams do: straight on the broker.
	if err := e.srv.Broker.ResolveApproval("run_ap", "call_9", true, "ok"); err != nil {
		t.Fatal(err)
	}
	if !<-done {
		t.Fatal("approval not granted")
	}
	hooks := waitHooks(t, got, 2)
	var resolved WebhookEvent
	for _, h := range hooks {
		if h.event == "approval.resolved" {
			_ = json.Unmarshal(h.body, &resolved)
		}
	}
	if resolved.ID == "" || resolved.Data.(map[string]any)["approved"] != true {
		t.Fatalf("no approval.resolved delivery: %+v", hooks)
	}
	if resolved.ID != stableEventID("approval.resolved", "run_ap", "call_9") {
		t.Fatalf("delivery id %q is not stable", resolved.ID)
	}
}

func TestIsPrivateIPCoversSpecialRanges(t *testing.T) {
	for _, s := range []string{"100.64.1.1", "198.18.0.1", "64:ff9b::a9fe:a9fe", "::ffff:10.0.0.1", "169.254.169.254", "fd00::1", "127.0.0.1",
		"0.0.0.0", "0.1.2.3", "255.255.255.255", "240.0.0.1", "::ffff:127.0.0.1", "::ffff:169.254.169.254", "::1", "::"} {
		if !isPrivateIP(net.ParseIP(s)) {
			t.Errorf("%s should be blocked", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "2606:4700::1111", "1.1.1.1", "::ffff:8.8.8.8"} {
		if isPrivateIP(net.ParseIP(s)) {
			t.Errorf("%s should be allowed", s)
		}
	}
}

func TestTenantWorkspaceLimitsApply(t *testing.T) {
	e := newTestEnv(t)
	if _, err := e.srv.Governance.CreateWorkspace(enterprise.Workspace{ID: "acme", Name: "Acme", EndUserLimits: &enterprise.EndUserLimits{RunsPerMinute: 1}}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if !e.srv.allowUserRun(w, "acme", store.EndUser{ID: "u1"}, true) {
		t.Fatal("first acme run refused")
	}
	if e.srv.allowUserRun(httptest.NewRecorder(), "acme", store.EndUser{ID: "u1"}, true) {
		t.Fatal("acme limit not applied")
	}
	if !e.srv.allowUserRun(httptest.NewRecorder(), "globex", store.EndUser{ID: "u1"}, true) || !e.srv.allowUserRun(httptest.NewRecorder(), "globex", store.EndUser{ID: "u1"}, true) {
		t.Fatal("acme's limit leaked to globex")
	}
}
