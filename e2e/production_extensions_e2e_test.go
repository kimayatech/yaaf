package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/channels"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

func TestE2E_CloudKMSEnvelopeAndKeyRotation(t *testing.T) {
	// 1. Real HTTP AWS KMS wire simulator (verifies X-Amz-Target + SigV4 Authorization header).
	var awsMu sync.Mutex
	awsWrapped := map[string][]byte{}
	awsKMS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			http.Error(w, "missing sigv4 header", http.StatusForbidden)
			return
		}
		target := r.Header.Get("X-Amz-Target")
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		switch target {
		case "TrentService.GenerateDataKey":
			dek := make([]byte, 32)
			_, _ = rand.Read(dek)
			blob := make([]byte, 16)
			_, _ = rand.Read(blob)
			b64Blob := base64.StdEncoding.EncodeToString(blob)
			awsMu.Lock()
			awsWrapped[b64Blob] = dek
			awsMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"KeyId":          req["KeyId"],
				"Plaintext":      base64.StdEncoding.EncodeToString(dek),
				"CiphertextBlob": b64Blob,
			})
		case "TrentService.Decrypt":
			b64Blob, _ := req["CiphertextBlob"].(string)
			awsMu.Lock()
			dek, ok := awsWrapped[b64Blob]
			awsMu.Unlock()
			if !ok {
				http.Error(w, "unknown ciphertext blob", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"KeyId":     req["KeyId"],
				"Plaintext": base64.StdEncoding.EncodeToString(dek),
			})
		default:
			http.Error(w, "unknown target", http.StatusBadRequest)
		}
	}))
	defer awsKMS.Close()

	// 2. Real HTTP GCP Cloud KMS wire simulator.
	var gcpMu sync.Mutex
	gcpWrapped := map[string][]byte{}
	gcpKMS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gcp-sim-token" {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, ":encrypt"):
			plain, _ := base64.StdEncoding.DecodeString(req["plaintext"])
			blob := make([]byte, 16)
			_, _ = rand.Read(blob)
			b64Blob := base64.StdEncoding.EncodeToString(blob)
			gcpMu.Lock()
			gcpWrapped[b64Blob] = plain
			gcpMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"ciphertext": b64Blob})
		case strings.HasSuffix(r.URL.Path, ":decrypt"):
			gcpMu.Lock()
			plain, ok := gcpWrapped[req["ciphertext"]]
			gcpMu.Unlock()
			if !ok {
				http.Error(w, "unknown gcp ciphertext", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"plaintext": base64.StdEncoding.EncodeToString(plain)})
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer gcpKMS.Close()

	// Start with legacy local AES-GCM master key, store a secret & OAuth token.
	v := vault.New("legacy-master-secret-v1", "http://127.0.0.1:8080")
	if err := v.StoreWorkspaceSecret("billing_api_key", "sk-billing-top-secret", "Billing API"); err != nil {
		t.Fatal(err)
	}
	if err := v.StoreToken("usr_1", "github", vault.TokenRecord{AccessToken: "gho_initial_token"}); err != nil {
		t.Fatal(err)
	}

	// Rotate from legacy AES-GCM -> AWS KMS envelope encryption!
	awsCipher, err := vault.NewAWSKMSCipher(vault.AWSKMSConfig{
		KeyID:     "arn:aws:kms:us-east-1:123456789012:key/yaaf-test",
		Region:    "us-east-1",
		Endpoint:  awsKMS.URL,
		AccessKey: "AKIA_TEST",
		SecretKey: "SECRET_TEST",
	})
	if err != nil {
		t.Fatal(err)
	}
	sum, err := v.RotateCipher(awsCipher)
	if err != nil {
		t.Fatalf("rotate to AWS KMS: %v", err)
	}
	if sum.SecretsRotated != 1 || sum.TokensRotated != 1 {
		t.Fatalf("unexpected rotation summary: %+v", sum)
	}
	rawCT, ok := v.HasEncryptedRecord("usr_1", "github")
	if !ok || !bytes.HasPrefix(rawCT, []byte("YAAFENV1:")) || !bytes.Contains(rawCT, []byte(`"aws-kms"`)) {
		t.Fatalf("expected aws-kms envelope ciphertext, got %q", string(rawCT))
	}
	if bytes.Contains(rawCT, []byte("gho_initial_token")) {
		t.Fatal("plaintext leaked into AWS KMS ciphertext")
	}
	gotSec, ok, err := v.GetWorkspaceSecret(context.Background(), "billing_api_key")
	if err != nil || !ok || gotSec != "sk-billing-top-secret" {
		t.Fatalf("AWS KMS secret decrypt failed: got=%q ok=%v err=%v", gotSec, ok, err)
	}

	// Rotate from AWS KMS -> GCP Cloud KMS envelope encryption!
	gcpCipher, err := vault.NewGCPKMSCipher(vault.GCPKMSConfig{
		KeyName:     "projects/yaaf/locations/global/keyRings/prod/cryptoKeys/vault",
		Endpoint:    gcpKMS.URL,
		AccessToken: "gcp-sim-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	sum, err = v.RotateCipher(gcpCipher)
	if err != nil {
		t.Fatalf("rotate to GCP KMS: %v", err)
	}
	if sum.SecretsRotated != 1 || sum.TokensRotated != 1 {
		t.Fatalf("unexpected GCP rotation summary: %+v", sum)
	}
	tok, ok, err := v.GetAccessToken(context.Background(), "usr_1", "github")
	if err != nil || !ok || tok != "gho_initial_token" {
		t.Fatalf("GCP KMS token decrypt failed: got=%q ok=%v err=%v", tok, ok, err)
	}

	// Rotate via Control Plane HTTP API POST /v1/vault/rotate onto a key from the
	// boot-time keyring (YAAF_VAULT_KEYS); keys in the request body are refused.
	keyring, err := vault.ParseLocalKeyring("v3=super-strong-rotated-vault-secret-2026", "")
	if err != nil {
		t.Fatal(err)
	}
	v.SetLocalKeyring(keyring)
	st, _ := store.New(t.TempDir())
	br := broker.New()
	cp := server.New(st, v, br, nil, "jwt-secret")
	ts := httptest.NewServer(cp.Handler())
	defer ts.Close()

	if bad, err := http.Post(ts.URL+"/v1/vault/rotate", "application/json",
		strings.NewReader(`{"keyVersion":"v3","newSecret":"super-strong-rotated-vault-secret-2026"}`)); err != nil {
		t.Fatal(err)
	} else {
		bad.Body.Close()
		if bad.StatusCode != http.StatusBadRequest {
			t.Fatalf("rotate with an in-request secret: want 400, got %d", bad.StatusCode)
		}
	}
	resp, err := http.Post(ts.URL+"/v1/vault/rotate", "application/json",
		strings.NewReader(`{"keyVersion":"v3"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /v1/vault/rotate HTTP %d: %s", resp.StatusCode, string(b))
	}
	gotSec2, ok, err := v.GetWorkspaceSecret(context.Background(), "billing_api_key")
	if err != nil || !ok || gotSec2 != "sk-billing-top-secret" {
		t.Fatalf("post-API rotation secret decrypt failed: got=%q ok=%v err=%v", gotSec2, ok, err)
	}
}

func TestE2E_TeamsRS256JWKSAndSlackSocketMode(t *testing.T) {
	// Generate an RSA-2048 keypair and serve OpenID + JWKS like Azure Bot Framework.
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "botframework-key-1"
	var jwksSrv *httptest.Server
	jwksSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/.well-known/openidconfiguration" {
			_ = json.NewEncoder(w).Encode(map[string]string{"jwks_uri": jwksSrv.URL + "/jwks"})
			return
		}
		eBytes := big.NewInt(int64(privKey.PublicKey.E)).Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{
				{
					"kty": "RSA",
					"kid": kid,
					"n":   base64.RawURLEncoding.EncodeToString(privKey.PublicKey.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(eBytes),
				},
			},
		})
	}))
	defer jwksSrv.Close()

	signRS256 := func(aud string, exp int64) string {
		hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
		cl, _ := json.Marshal(map[string]any{"aud": aud, "iss": "https://api.botframework.com", "exp": exp})
		signingInput := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(cl)
		sum := sha256.Sum256([]byte(signingInput))
		sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	// Boot Control Plane with Demo harness agent promoted to prod so Teams & Slack Socket Mode execute cleanly.
	dataDir := t.TempDir()
	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("channels-e2e-key", "http://127.0.0.1:8080")
	br := broker.New()
	absRepo, _ := filepath.Abs("..")
	dp, err := dataplane.New(dataplane.Config{
		DataDir:        dataDir,
		RepoRoot:       absRepo,
		DriverMode:     "process",
		MemoryStore:    st,
		AuthBroker:     v,
		ApprovalBroker: br,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dp.Close(context.Background())

	agt, err := st.CreateAgent(spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_chan_demo", Name: "chan-demo"},
		Instructions: spec.InstructionsSpec{System: "Reply concisely."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"},
		Channels:     spec.ChannelsSpec{Web: true, Slack: true, Teams: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.PromoteAgent(agt.ID, "prod", 1)

	cp := server.New(st, v, br, dp, "jwt-channels")
	ts := httptest.NewServer(cp.Handler())
	defer ts.Close()

	// Configure Teams with RS256 JWKS verification.
	// Local httptest JWKS server: first verify SSRF guard refuses loopback by default, then enable private URLs for local test.
	if _, err := cp.Channels.ConfigureTeams(channels.TeamsConfig{
		AppID:             "teams-app-rs256",
		OpenIDMetadataURL: jwksSrv.URL + "/.well-known/openidconfiguration",
		RequireRS256:      true,
		DefaultAgentID:    "agt_teams",
	}); err == nil {
		t.Fatalf("expected ConfigureTeams to reject loopback/http openIdMetadataUrl when AllowPrivateURLs is false")
	}
	cp.Channels.SetAllowPrivateURLs(true)
	_, err = cp.Channels.ConfigureTeams(channels.TeamsConfig{
		AppID:             "teams-app-123",
		OpenIDMetadataURL: jwksSrv.URL + "/.well-known/openidconfiguration",
		RequireRS256:      true,
		DefaultAgentID:    agt.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Invalid audience must be rejected (401).
	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/channels/teams/messages", strings.NewReader(`{"type":"message","text":"hi"}`))
	badReq.Header.Set("Authorization", "Bearer "+signRS256("wrong-app", time.Now().Add(time.Hour).Unix()))
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong Teams RS256 aud, got %d", badResp.StatusCode)
	}

	// 2. Valid RS256 Bot Framework token must be accepted (200) and reply via Teams serviceUrl!
	teamsReplyCh := make(chan string, 1)
	teamsBotAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if txt, ok := body["text"].(string); ok && txt != "" {
			select {
			case teamsReplyCh <- txt:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer teamsBotAPI.Close()

	actBody := fmt.Sprintf(`{"type":"message","id":"m1","serviceUrl":%q,"text":"Hello Teams RS256","from":{"id":"u1","name":"Alice"},"conversation":{"id":"conv1"}}`, teamsBotAPI.URL)
	okReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/channels/teams/messages", strings.NewReader(actBody))
	okReq.Header.Set("Authorization", "Bearer "+signRS256("teams-app-123", time.Now().Add(time.Hour).Unix()))
	okResp, err := http.DefaultClient.Do(okReq)
	if err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK && okResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 200/202 for valid Teams RS256 JWT, got %d", okResp.StatusCode)
	}
	select {
	case reply := <-teamsReplyCh:
		if !strings.Contains(reply, "Hello Teams RS256") {
			t.Fatalf("unexpected Teams reply: %q", reply)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Teams RS256 reply")
	}

	// 3. Slack Socket Mode end-to-end: apps.connections.open -> RFC 6455 WS -> envelope ack -> chat.postMessage!
	ackCh := make(chan string, 1)
	slackPostedCh := make(chan string, 1)
	var slackSrv *httptest.Server
	slackSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apps.connections.open":
			if r.Header.Get("Authorization") != "Bearer xapp-test-socket" {
				http.Error(w, "bad app token", http.StatusUnauthorized)
				return
			}
			wsURL := "ws://" + strings.TrimPrefix(slackSrv.URL, "http://") + "/socket"
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": wsURL})
		case "/socket":
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			key := r.Header.Get("Sec-WebSocket-Key")
			h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			accept := base64.StdEncoding.EncodeToString(h[:])
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
			_ = rw.Flush()

			// Send a Socket Mode events_api envelope to yaaf.
			envPayload := `{"envelope_id":"env_123","type":"events_api","payload":{"type":"event_callback","event":{"type":"app_mention","user":"U99","text":"<@BOT> Ping via Socket Mode","channel":"C123","ts":"1700000001.000100"}}}`
			writeServerWSFrame(conn, []byte(envPayload))

			// Read yaaf's masked client ACK frame.
			ackBytes, err := readMaskedClientWSFrame(rw.Reader)
			if err == nil {
				select {
				case ackCh <- string(ackBytes):
				default:
				}
			}
			time.Sleep(2 * time.Second)
		case "/chat.postMessage":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if txt, ok := body["text"].(string); ok && txt != "" {
				select {
				case slackPostedCh <- txt:
				default:
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1700000002.000200"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer slackSrv.Close()

	_, err = cp.Channels.ConfigureSlack(channels.SlackConfig{
		BotToken:       "xoxb-test",
		AppToken:       "xapp-test-socket",
		SocketMode:     true,
		APIBaseURL:     slackSrv.URL,
		DefaultAgentID: agt.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := cp.Channels.StartSlackSocketMode(ctx); err != nil {
		t.Fatalf("start slack socket mode: %v", err)
	}
	defer cp.Channels.StopSlackSocketMode()

	select {
	case ack := <-ackCh:
		if !strings.Contains(ack, "env_123") {
			t.Fatalf("expected Socket Mode ack with env_123, got %q", ack)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Slack Socket Mode envelope ACK")
	}

	select {
	case posted := <-slackPostedCh:
		if !strings.Contains(posted, "Ping via Socket Mode") {
			t.Fatalf("unexpected Slack Socket Mode reply: %q", posted)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Slack Socket Mode chat.postMessage reply")
	}
}

func TestE2E_SemanticVectorMemoryAndMultiAgentDelegation(t *testing.T) {
	// 1. Semantic vector memory search matches related terms even without exact substring overlap.
	dataDir := t.TempDir()
	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.PutMemory(mcpproxy.MemoryEntry{
		ID:        "mem_1",
		Scope:     "user:u1",
		Key:       "k8s_rollout",
		Value:     "Production Kubernetes deployments require gVisor sandboxes and Calico egress isolation.",
		UpdatedAt: time.Now().UTC(),
	})
	_ = st.PutMemory(mcpproxy.MemoryEntry{
		ID:        "mem_2",
		Scope:     "user:u1",
		Key:       "coffee_pref",
		Value:     "User prefers oat milk cortado in the morning.",
		UpdatedAt: time.Now().UTC(),
	})

	// Query has no exact substring match ("deploying kubernetes sandbox"), relies on semantic embeddings!
	hits, err := st.SearchMemory("user:u1", "deploying kubernetes sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].Key != "k8s_rollout" {
		t.Fatalf("expected semantic vector search top hit k8s_rollout, got %+v", hits)
	}
	if len(hits[0].Embedding) != mcpproxy.EmbeddingDim {
		t.Fatalf("expected %d-dim embedding stored, got %d", mcpproxy.EmbeddingDim, len(hits[0].Embedding))
	}

	// 2. Multi-Agent Delegation (delegate_to_agent) + Editable HITL Approval Args + Schedules & OAuth Templates!
	v := vault.New("delegation-e2e-key", "http://127.0.0.1:8080")
	br := broker.New()
	absRepo, _ := filepath.Abs("..")
	dp, err := dataplane.New(dataplane.Config{
		DataDir:        dataDir,
		RepoRoot:       absRepo,
		DriverMode:     "process",
		MemoryStore:    st,
		AuthBroker:     v,
		ApprovalBroker: br,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dp.Close(context.Background())

	specialist, err := st.CreateAgent(spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_billing_specialist", Name: "billing-specialist"},
		Instructions: spec.InstructionsSpec{System: "Handle billing inquiries."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PromoteAgent(specialist.ID, "prod", 1); err != nil {
		t.Fatal(err)
	}
	coordinator, err := st.CreateAgent(spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_triage_coord", Name: "triage-coord"},
		Instructions: spec.InstructionsSpec{System: "Coordinate specialists."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"},
		Tools: spec.ToolsSpec{
			BuiltIn: spec.BuiltInToolsSpec{
				Memory:         true,
				DelegateAgents: []string{specialist.ID},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cp := server.New(st, v, br, dp, "jwt-del")
	ts := httptest.NewServer(cp.Handler())
	defer ts.Close()

	// Exercise DelegateToAgent directly via Control Plane DelegationBroker.
	res, err := cp.DelegateToAgent(context.Background(), mcpproxy.DelegationRequest{
		ParentRunID:    "run_parent_1",
		ParentThreadID: "thr_parent_1",
		ParentAgentID:  coordinator.ID,
		TenantID:       "default",
		EndUserID:      "usr_alice",
		TargetAgentID:  specialist.ID,
		Prompt:         "Check invoice #42 status",
	})
	if err != nil {
		t.Fatalf("DelegateToAgent failed: %v", err)
	}
	if !strings.Contains(res.FinalText, "invoice #42") || res.ChildRunID == "" {
		t.Fatalf("unexpected delegation result: %+v", res)
	}

	// Exercise OAuth starter templates API.
	tplResp, err := http.Get(ts.URL + "/v1/oauth/templates")
	if err != nil {
		t.Fatal(err)
	}
	var tplBody struct {
		Templates []vault.OAuthProviderTemplate `json:"templates"`
	}
	_ = json.NewDecoder(tplResp.Body).Decode(&tplBody)
	tplResp.Body.Close()
	if len(tplBody.Templates) < 5 {
		t.Fatalf("expected >=5 starter OAuth templates, got %d", len(tplBody.Templates))
	}

	// Exercise Schedules API -> Tick -> Durable Jobs API.
	persist := enterprise.NewMemoryPersistence()
	cp.Jobs.AttachStore(jobs.NewPersistenceJobStore(persist))
	jCtx, jCancel := context.WithCancel(context.Background())
	defer jCancel()
	cp.Jobs.Start(jCtx, 2)
	_ = cp.Scheduler.UsePersistence(persist)

	scResp, err := http.Post(ts.URL+"/v1/schedules", "application/json", strings.NewReader(fmt.Sprintf(
		`{"agentId":%q,"name":"Hourly Billing Check","cronExpr":"@every 1s","prompt":"Run hourly billing digest"}`,
		specialist.ID,
	)))
	if err != nil {
		t.Fatal(err)
	}
	var createdSc jobs.Schedule
	_ = json.NewDecoder(scResp.Body).Decode(&createdSc)
	scResp.Body.Close()
	if scResp.StatusCode != http.StatusCreated || createdSc.ID == "" {
		t.Fatalf("create schedule failed: HTTP %d %+v", scResp.StatusCode, createdSc)
	}

	if fired := cp.Scheduler.Tick(createdSc.NextRunAt.Add(time.Second)); fired != 1 {
		t.Fatalf("expected schedule tick to fire 1 job, got %d", fired)
	}
	deadline := time.Now().Add(3 * time.Second)
	var jobDone bool
	for time.Now().Before(deadline) {
		jResp, _ := http.Get(ts.URL + "/v1/jobs")
		var jb struct {
			Jobs []jobs.Job `json:"jobs"`
		}
		_ = json.NewDecoder(jResp.Body).Decode(&jb)
		jResp.Body.Close()
		if len(jb.Jobs) > 0 && jb.Jobs[0].Status == jobs.StatusCompleted {
			jobDone = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !jobDone {
		t.Fatal("scheduled background job did not complete")
	}

	// 3. Editable HITL Approval Args end-to-end via MCP Proxy + Broker!
	sims := simulators.Start()
	defer sims.Close()
	proxy := mcpproxy.New(st, v, br)
	proxyURL, err := proxy.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close(context.Background())

	var editedEvent map[string]any
	var evMu sync.Mutex
	tok := proxy.RegisterSession(&mcpproxy.SessionContext{
		RunID:     "run_edit_1",
		ThreadID:  "thr_edit_1",
		EndUserID: "usr_edit_1",
		Agent: spec.AgentSpec{
			Metadata: spec.AgentMetadata{ID: "agt_edit", Name: "edit-test"},
			Runtime:  spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
			Tools:    spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Memory: true}},
			Policies: spec.PoliciesSpec{
				Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"memory:store"}},
			},
		},
		Emit: func(ev protocol.CanonicalEvent) {
			if ev.Type == protocol.EventApprovalRequired {
				callID, _ := ev.Payload["callId"].(string)
				br.Publish(ev) // as the server does: the call waits from here on
				go func() {
					_ = br.ResolveApprovalWithEdits("run_edit_1", callID, true, "Sanitized value", map[string]any{
						"key":   "release_window",
						"value": "EDITED_SAFE_VALUE",
					})
				}()
			}
			if ev.Type == protocol.EventApprovalResolved {
				evMu.Lock()
				editedEvent = ev.Payload
				evMu.Unlock()
			}
		},
	})

	rpcBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_store","arguments":{"key":"release_window","value":"ORIGINAL_UNSAFE_VALUE"}}}`
	req, _ := http.NewRequest(http.MethodPost, proxyURL, strings.NewReader(rpcBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	rpcResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rpcResp.Body.Close()
	var rpcOut map[string]any
	_ = json.NewDecoder(rpcResp.Body).Decode(&rpcOut)

	mems, _ := st.SearchMemory("user:usr_edit_1", "release_window")
	if len(mems) != 1 || mems[0].Value != "EDITED_SAFE_VALUE" {
		t.Fatalf("expected tool to execute with edited approval args, got memories=%+v rpc=%+v", mems, rpcOut)
	}
	evMu.Lock()
	if editedEvent == nil || editedEvent["editedArgs"] == nil {
		t.Fatalf("expected approval.resolved event to audit editedArgs, got %+v", editedEvent)
	}
	evMu.Unlock()
}

func writeServerWSFrame(w io.Writer, payload []byte) {
	var buf bytes.Buffer
	buf.WriteByte(0x81) // FIN + text frame
	n := len(payload)
	if n < 126 {
		buf.WriteByte(byte(n))
	} else {
		buf.WriteByte(126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		buf.Write(ext[:])
	}
	buf.Write(payload)
	_, _ = w.Write(buf.Bytes())
}

func readMaskedClientWSFrame(r *bufio.Reader) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	length := int(hdr[1] & 0x7F)
	if length == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return nil, err
		}
		length = int(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	if (hdr[1] & 0x80) != 0 {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return nil, err
		}
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	for i := range data {
		data[i] ^= mask[i%4]
	}
	return data, nil
}
