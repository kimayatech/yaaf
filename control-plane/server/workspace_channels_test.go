package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// slackPost sends a request signed with secret and returns the status and body.
func (e *testEnv) slackPost(path, secret, body string) (int, string) {
	e.t.Helper()
	now := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + now + ":" + body))
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+path, strings.NewReader(body))
	req.Header.Set("X-Slack-Request-Timestamp", now)
	req.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func slackMention(channel, ts string) string {
	b, _ := json.Marshal(map[string]any{"type": "event_callback", "event": map[string]any{
		"type": "app_mention", "user": "U1", "text": "<@UBOT> hello", "channel": channel, "ts": ts,
	}})
	return string(b)
}

func (p person) channel(name, ws string) map[string]any {
	p.e.t.Helper()
	for _, c := range p.must(200, "GET", "/v1/channels", nil, ws)["channels"].([]any) {
		if c.(map[string]any)["channel"] == name {
			return c.(map[string]any)
		}
	}
	p.e.t.Fatalf("no %s channel", name)
	return nil
}

func TestWorkspacesConnectTheirOwnSlack(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	e.srv.AllowPrivateProbes = true
	posted := make(chan string, 10) // the token each reply was sent with
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posted <- r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true,"ts":"9.9"}`))
	}))
	defer slack.Close()

	alice, bob := e.signIn("alice@a.test"), e.signIn("bob@b.test")
	agentA := alice.must(201, "POST", "/v1/agents", agentBody("a"), "")["id"].(string)
	agentB := bob.must(201, "POST", "/v1/agents", agentBody("b"), "")["id"].(string)
	base := "/v1/channels/slack/" + alice.home

	// Slack checks the address before the app is saved here.
	if code, body := e.slackPost(base+"/events", "", `{"type":"url_verification","challenge":"c1"}`); code != 200 || !strings.Contains(body, "c1") {
		t.Fatalf("challenge: %d %s", code, body)
	}
	if code, _ := e.slackPost(base+"/events", "", slackMention("C1", "1.1")); code != 503 {
		t.Fatalf("event before setup: %d", code)
	}

	cfg := func(agent, secret string) map[string]any {
		return map[string]any{"signingSecret": secret, "botToken": "xoxb-" + secret, "apiBaseUrl": slack.URL, "defaultAgentId": agent}
	}
	bob.must(400, "POST", "/v1/channels/slack/config", cfg(agentA, "sb"), "") // another workspace's agent
	alice.must(200, "POST", "/v1/channels/slack/config", cfg(agentA, "sa"), "")
	bob.must(200, "POST", "/v1/channels/slack/config", cfg(agentB, "sb"), "")
	bob.must(400, "PUT", "/v1/channels/slack/routes", map[string]any{"routes": []any{map[string]any{"match": "C1", "agentId": agentA}}}, "")
	bob.must(403, "POST", "/v1/channels/slack/config", cfg(agentB, "x"), alice.home)

	if c := alice.channel("slack", ""); c["configured"] != true || c["webhookPath"] != base || strings.Contains(toJSON(c), "xoxb") {
		t.Fatalf("alice's slack: %v", c)
	}

	// Each app's requests count only for its own workspace.
	if code, _ := e.slackPost(base+"/events", "sb", slackMention("C1", "1.1")); code != 401 {
		t.Fatalf("bob's signature at alice's address: %d", code)
	}
	if code, body := e.slackPost(base+"/events", "sa", slackMention("C1", "1.1")); code != 200 {
		t.Fatalf("event: %d %s", code, body)
	}
	if code, body := e.slackPost("/v1/channels/slack/"+bob.home+"/events", "sb", slackMention("C1", "1.1")); code != 200 {
		t.Fatalf("event: %d %s", code, body)
	}
	got := map[string]int{}
	for range 2 {
		select {
		case tok := <-posted:
			got[tok]++
		case <-time.After(20 * time.Second):
			t.Fatal("no reply in Slack")
		}
	}
	if got["Bearer xoxb-sa"] != 1 || got["Bearer xoxb-sb"] != 1 {
		t.Fatalf("replies: %v", got)
	}
	perAgent := map[string]int{}
	for _, th := range e.srv.Store.ListThreads() {
		perAgent[th.AgentID]++
	}
	if perAgent[agentA] != 1 || perAgent[agentB] != 1 {
		t.Fatalf("threads: %v", perAgent)
	}
	if n := bob.channel("slack", "")["threads"]; n != float64(1) {
		t.Fatalf("bob counts %v threads", n)
	}

	// Disconnecting stops the app and nothing else.
	alice.must(200, "DELETE", "/v1/channels/slack/config", nil, "")
	if code, _ := e.slackPost(base+"/events", "sa", slackMention("C1", "2.2")); code != 503 {
		t.Fatalf("after disconnecting: %d", code)
	}
	if bob.channel("slack", "")["configured"] != true {
		t.Fatal("bob's app went too")
	}
}

func TestSlackApprovalsStayInTheirWorkspace(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice, mallory := e.signIn("alice@a.test"), e.signIn("m@evil.test")
	for _, p := range []person{alice, mallory} {
		agent := p.must(201, "POST", "/v1/agents", agentBody("a"), "")["id"]
		p.must(200, "POST", "/v1/channels/slack/config", map[string]any{"signingSecret": "s-" + p.home, "botToken": "x", "defaultAgentId": agent}, "")
	}
	e.srv.runsMu.Lock()
	e.srv.runs["run_a"] = &RunRecord{ID: "run_a", TenantID: alice.home, Status: "running"}
	e.srv.runsMu.Unlock()
	answered := make(chan bool, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		ok, _, _ := e.srv.Broker.RequestApproval(ctx, "run_a", "call_1", "delete_all", nil)
		answered <- ok
	}()
	time.Sleep(50 * time.Millisecond)
	body := "payload=" + url.QueryEscape(`{"user":{"id":"U1"},"actions":[{"action_id":"yaaf_approve","value":"run_a|call_1"}]}`)
	click := func(p person) {
		if code, out := e.slackPost("/v1/channels/slack/"+p.home+"/interactions", "s-"+p.home, body); code != 200 {
			t.Fatalf("interaction: %d %s", code, out)
		}
	}
	click(mallory)
	select {
	case <-answered:
		t.Fatal("another workspace answered the approval")
	case <-time.After(200 * time.Millisecond):
	}
	click(alice)
	select {
	case ok := <-answered:
		if !ok {
			t.Fatal("not approved")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("alice's answer didn't arrive")
	}
}

func TestWorkspaceChannelsRefuseUnsafeSettings(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	p := e.signIn("m@evil.test")
	agent := p.must(201, "POST", "/v1/agents", agentBody("a"), "")["id"]
	for name, extra := range map[string]map[string]any{
		"private address": {"apiBaseUrl": "https://169.254.169.254/"},
		"plain http":      {"apiBaseUrl": "http://slack.example.com"},
	} {
		body := map[string]any{"signingSecret": "s", "botToken": "b", "defaultAgentId": agent}
		for k, v := range extra {
			body[k] = v
		}
		if code, _ := p.do("POST", "/v1/channels/slack/config", body, ""); code != 400 {
			t.Errorf("slack with %s: %d", name, code)
		}
	}
	for name, body := range map[string]map[string]any{
		"no password":      {"appId": "app"},
		"a shared secret":  {"appId": "app", "appPassword": "p", "jwtVerifySecret": "s"},
		"private metadata": {"appId": "app", "appPassword": "p", "openIdMetadataUrl": "https://10.0.0.1/x"},
		"a bad directory":  {"appId": "app", "appPassword": "p", "tenantId": "../x"},
	} {
		body["defaultAgentId"] = agent
		if code, _ := p.do("POST", "/v1/channels/teams/config", body, ""); code != 400 {
			t.Errorf("teams with %s: %d", name, code)
		}
	}
	// Requests are always verified, whatever the settings say.
	p.must(200, "POST", "/v1/channels/teams/config", map[string]any{"appId": "app", "appPassword": "p", "defaultAgentId": agent, "requireRs256": false}, "")
	if p.channel("teams", "")["requireRs256"] != true {
		t.Error("verification is off")
	}
	resp, _ := e.do("POST", "/v1/channels/teams/"+p.home+"/messages", "", map[string]any{"type": "message", "text": "hi"})
	if resp.StatusCode != 401 {
		t.Errorf("unsigned activity: %d", resp.StatusCode)
	}
}

func TestWorkspaceChannelsAreStoredEncryptedAndDeleted(t *testing.T) {
	pst := enterprise.NewMemoryPersistence()
	e := signupEnv(t, enterprise.SSOConfig{})
	e.persistIn(pst)
	e.srv.Channels.AttachState(pst)
	p := e.signIn("a@a.test")
	second := p.must(201, "POST", "/v1/workspaces", map[string]any{"name": "second"}, "")["id"].(string)
	agent := p.must(201, "POST", "/v1/agents", agentBody("a"), second)["id"].(string)
	p.must(200, "POST", "/v1/channels/slack/config", map[string]any{"signingSecret": "sign-1", "botToken": "xoxb-1", "defaultAgentId": agent}, second)
	if p.channel("slack", "")["configured"] != false {
		t.Fatal("the other workspace of the organization has it too")
	}
	stored, _ := pst.ListState(stateChannel)
	if len(stored) != 1 || bytes.Contains(stored["slack/"+second], []byte("xoxb-1")) || bytes.Contains(stored["slack/"+second], []byte("sign-1")) {
		t.Fatalf("stored: %s", stored)
	}

	// Another instance with the same stores.
	other := newTestEnv(t)
	other.srv.Vault = e.srv.Vault
	other.persistIn(pst)
	other.srv.RestoreChannels()
	if sc, _ := other.srv.Channels.ConfigsFor(second); sc == nil || sc.BotToken != "xoxb-1" {
		t.Fatalf("restored: %+v", sc)
	}
	p.must(200, "PUT", "/v1/channels/slack/routes", map[string]any{"routes": []any{map[string]any{"match": "C9", "agentId": agent}}}, second)
	other.srv.RestoreChannels()
	if sc, _ := other.srv.Channels.ConfigsFor(second); len(sc.Routes) != 1 || sc.SigningSecret != "sign-1" {
		t.Fatalf("after a change: %+v", sc)
	}

	p.must(200, "DELETE", "/v1/agents/"+agent, nil, second)
	p.must(200, "DELETE", "/v1/workspaces/"+second, nil, "")
	if stored, _ := pst.ListState(stateChannel); len(stored) != 0 {
		t.Fatalf("left behind: %s", stored)
	}
	if names, _ := e.srv.Vault.WorkspaceSecretNames("__tenant:" + second + ":"); len(names) != 0 {
		t.Fatalf("secrets left behind: %v", names)
	}
	other.srv.RestoreChannels()
	if sc, _ := other.srv.Channels.ConfigsFor(second); sc != nil {
		t.Fatal("the other instance still has it")
	}
}

// unsavedKind fails writes of one kind of state.
type unsavedKind struct {
	enterprise.Persistence
	kind string
}

func (p unsavedKind) SaveState(kind, id string, b []byte) error {
	if kind == p.kind {
		return errors.New("store down")
	}
	return p.Persistence.SaveState(kind, id, b)
}

func TestARefusedChannelChangeIsNotKeptInTheVault(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	mem := enterprise.NewMemoryPersistence()
	e.persistIn(mem)
	openSignup(t, e, enterprise.SSOConfig{})
	alice := e.signIn("alice@a.test")
	agent := alice.must(201, "POST", "/v1/agents", agentBody("a"), "")["id"].(string)
	cfg := func(secret string) map[string]any {
		return map[string]any{"signingSecret": secret, "botToken": "xoxb-" + secret, "defaultAgentId": agent}
	}
	alice.must(200, "POST", "/v1/channels/slack/config", cfg("old"), "")
	e.persistIn(unsavedKind{mem, stateChannel})
	alice.must(503, "POST", "/v1/channels/slack/config", cfg("refused"), "")
	v, ok, err := e.srv.Vault.GetWorkspaceSecretStrict(context.Background(), channelSecretName(alice.home, "slack"))
	if err != nil || !ok || !strings.Contains(v, "xoxb-old") || strings.Contains(v, "refused") {
		t.Errorf("stored: %v %v %q", ok, err, v)
	}
}
