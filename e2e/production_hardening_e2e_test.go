package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/runtime/fleetclient"
	"github.com/kimayatech/yaaf/runtime/workspace"
	"github.com/kimayatech/yaaf/spec"
)

func TestE2E_S3ObjectStore_SigV4SignedSnapshotRoundTrip(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	var putSigned, getSigned bool

	s3Sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		validSigV4 := strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIA_YAAF_TEST/") &&
			strings.Contains(auth, "/us-east-1/s3/aws4_request") &&
			r.Header.Get("X-Amz-Date") != "" &&
			r.Header.Get("X-Amz-Content-Sha256") != ""
		if !validSigV4 {
			http.Error(w, "invalid sigv4 signature: "+auth, http.StatusForbidden)
			return
		}
		switch r.Method {
		case http.MethodPut:
			putSigned = true
			data, _ := io.ReadAll(r.Body)
			mu.Lock()
			objects[r.URL.Path] = data
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			getSigned = true
			mu.Lock()
			data, ok := objects[r.URL.Path]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		case http.MethodDelete:
			mu.Lock()
			delete(objects, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer s3Sim.Close()

	s3Store := workspace.NewS3ObjectStore(workspace.S3Config{
		Endpoint:  s3Sim.URL,
		Bucket:    "yaaf-snapshots",
		Region:    "us-east-1",
		AccessKey: "AKIA_YAAF_TEST",
		SecretKey: "SECRET_YAAF_TEST",
	})

	dirA := t.TempDir()
	mgrA, err := workspace.NewManagerWithStore(dirA, s3Store)
	if err != nil {
		t.Fatal(err)
	}
	wsDir, _, err := mgrA.Prepare("thr_s3_01", spec.HarnessClaudeAgentSDK, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "report.md"), []byte("# Snapshot verified in S3"), 0o644); err != nil {
		t.Fatal(err)
	}
	ref, err := mgrA.Snapshot("thr_s3_01")
	if err != nil {
		t.Fatalf("s3 snapshot failed: %v", err)
	}
	if !strings.HasPrefix(ref, "s3://yaaf-snapshots/") {
		t.Fatalf("expected s3:// ref, got %q", ref)
	}

	// Restore onto a brand-new ephemeral pod directory from S3!
	dirB := t.TempDir()
	mgrB, err := workspace.NewManagerWithStore(dirB, s3Store)
	if err != nil {
		t.Fatal(err)
	}
	wsDirB, _, err := mgrB.Prepare("thr_s3_01", spec.HarnessOpenAIAgents, nil)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(filepath.Join(wsDirB, "report.md"))
	if err != nil || string(restored) != "# Snapshot verified in S3" {
		t.Fatalf("expected restored S3 snapshot file, err=%v content=%q", err, string(restored))
	}
	if !putSigned || !getSigned {
		t.Fatalf("expected SigV4 signed PUT & GET: put=%v get=%v", putSigned, getSigned)
	}
	if err := mgrB.Delete(t.Context(), "thr_s3_01"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(objects) != 0 {
		t.Fatalf("%d objects left after deleting the thread's files", len(objects))
	}
}

func TestE2E_Vault_AutoRefreshExpiredOAuthToken(t *testing.T) {
	var refreshCalls int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "rt_old_123" {
			http.Error(w, "bad refresh request", http.StatusBadRequest)
			return
		}
		atomic.AddInt32(&refreshCalls, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "at_refreshed_fresh_999",
			"refresh_token": "rt_rotated_456",
			"expires_in":    3600,
		})
	}))
	defer oauthSrv.Close()

	v := vault.New("refresh-test-key", "http://127.0.0.1:8080")
	v.RegisterProvider(vault.ProviderConfig{
		Name:         "google",
		ClientID:     "cid",
		ClientSecret: "csec",
		AuthURL:      oauthSrv.URL + "/auth",
		TokenURL:     oauthSrv.URL + "/token",
	})
	// Store an already-expired access token with a valid refresh token.
	err := v.StoreToken("alice", "google", vault.TokenRecord{
		AccessToken:  "at_expired_000",
		RefreshToken: "rt_old_123",
		ExpiresAt:    time.Now().UTC().Add(-5 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	tok, ok, err := v.GetAccessToken(context.Background(), "alice", "google")
	if err != nil || !ok {
		t.Fatalf("expected auto-refreshed token, ok=%v err=%v", ok, err)
	}
	if tok != "at_refreshed_fresh_999" {
		t.Fatalf("expected refreshed token at_refreshed_fresh_999, got %q", tok)
	}
	if atomic.LoadInt32(&refreshCalls) != 1 {
		t.Fatalf("expected 1 refresh call, got %d", refreshCalls)
	}
	// Second call should use cached fresh token without calling refresh again.
	tok2, ok2, err2 := v.GetAccessToken(context.Background(), "alice", "google")
	if err2 != nil || !ok2 || tok2 != "at_refreshed_fresh_999" || atomic.LoadInt32(&refreshCalls) != 1 {
		t.Fatalf("expected cached refreshed token on second call, tok=%q calls=%d", tok2, refreshCalls)
	}
}

func TestE2E_MultiReplica_RedisPubSubFanOut(t *testing.T) {
	// Real local TCP RESP2 Pub/Sub broker supporting PING, PSUBSCRIBE, and PUBLISH.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var subMu sync.Mutex
	var subConns []net.Conn
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimSpace(line)
					if !strings.HasPrefix(line, "*") {
						return
					}
					n, _ := strconv.Atoi(line[1:])
					args := make([]string, 0, n)
					for i := 0; i < n; i++ {
						szLine, _ := r.ReadString('\n')
						sz, _ := strconv.Atoi(strings.TrimSpace(szLine)[1:])
						buf := make([]byte, sz+2)
						_, _ = io.ReadFull(r, buf)
						args = append(args, string(buf[:sz]))
					}
					if len(args) == 0 {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "PING":
						_, _ = c.Write([]byte("+PONG\r\n"))
					case "SET":
						_, _ = c.Write([]byte("+OK\r\n"))
					case "BLPOP": // nothing arrives before the wait is over
						wait, _ := strconv.ParseFloat(args[2], 64)
						time.Sleep(time.Duration(wait * float64(time.Second)))
						_, _ = c.Write([]byte("*-1\r\n"))
					case "PSUBSCRIBE":
						subMu.Lock()
						subConns = append(subConns, c)
						subMu.Unlock()
						pat := args[1]
						_, _ = fmt.Fprintf(c, "*3\r\n$10\r\npsubscribe\r\n$%d\r\n%s\r\n:1\r\n", len(pat), pat)
					case "PUBLISH":
						ch, msg := args[1], args[2]
						frame := fmt.Sprintf("*4\r\n$8\r\npmessage\r\n$13\r\nyaaf:thread:*\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n",
							len(ch), ch, len(msg), msg)
						subMu.Lock()
						for _, sc := range subConns {
							_, _ = sc.Write([]byte(frame))
						}
						subMu.Unlock()
						_, _ = c.Write([]byte(":1\r\n"))
					}
				}
			}(conn)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	replicaA := broker.New()
	replicaB := broker.New()
	readyA, err := replicaA.AttachRedis(ctx, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	readyB, err := replicaB.AttachRedis(ctx, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	<-readyA
	<-readyB

	// Subscribe on Replica B, publish on Replica A!
	chB, unsubB := replicaB.Subscribe("thr_ha_01")
	defer unsubB()

	replicaA.Publish(protocol.CanonicalEvent{
		ID:       "evt_ha_1",
		Seq:      7,
		RunID:    "run_ha_1",
		ThreadID: "thr_ha_01",
		Type:     protocol.EventMessageDelta,
		Payload:  map[string]any{"delta": "Cross-replica SSE token!"},
	})

	select {
	case got := <-chB:
		if got.Payload["delta"] != "Cross-replica SSE token!" {
			t.Fatalf("unexpected cross-replica payload: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cross-replica Redis Pub/Sub event on replicaB")
	}
}

func TestE2E_DurableJobQueue_RetryAndDeadLetter(t *testing.T) {
	var flakyAttempts int32
	q := jobs.NewQueue(func(_ context.Context, job *jobs.Job) error {
		if job.Prompt == "always-fail" {
			return fmt.Errorf("permanent upstream outage")
		}
		if atomic.AddInt32(&flakyAttempts, 1) < 3 {
			return fmt.Errorf("transient 503")
		}
		return nil
	}, 20*time.Millisecond)

	j1 := q.Enqueue(jobs.Job{AgentID: "agt_1", ThreadID: "thr_1", Prompt: "flaky-then-ok", MaxAttempts: 3})
	j2 := q.Enqueue(jobs.Job{AgentID: "agt_1", ThreadID: "thr_2", Prompt: "always-fail", MaxAttempts: 2})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		g1, _ := q.Get(j1.ID)
		g2, _ := q.Get(j2.ID)
		if g1.Status == jobs.StatusCompleted && g2.Status == jobs.StatusDeadLetter {
			if g1.Attempts != 3 || g2.Attempts != 2 {
				t.Fatalf("unexpected attempt counts: j1=%+v j2=%+v", g1, g2)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for job retries and dead-letter transition")
}

func TestE2E_BedrockAgentCore_SigV4Signing(t *testing.T) {
	var gotAuth string
	awsSim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		b, _ := json.Marshal(protocol.CanonicalEvent{Type: protocol.EventRunCompleted, Payload: map[string]any{"finalText": "sigv4-ok"}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", string(b))
	}))
	defer awsSim.Close()

	drv := drivers.NewBedrockAgentCoreDriver(drivers.HyperscalerConfig{
		AWSRegion:           "us-west-2",
		AWSRuntimeARN:       "arn:aws:bedrock-agentcore:us-west-2:123:runtime/yaaf",
		AWSEndpointOverride: awsSim.URL,
		AWSAccessKey:        "AKIA_BEDROCK_TEST",
		AWSSecretKey:        "SECRET_BEDROCK_TEST",
	})
	var final string
	err := drv.ExecuteTurn(context.Background(), protocol.StartRunCommand{
		RunID: "run_sigv4", ThreadID: "thr_sigv4",
		Agent: spec.AgentSpec{Runtime: spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"}},
	}, func(ev protocol.CanonicalEvent) {
		if ev.Type == protocol.EventRunCompleted {
			final, _ = ev.Payload["finalText"].(string)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKIA_BEDROCK_TEST/") ||
		!strings.Contains(gotAuth, "/us-west-2/bedrock-agentcore/aws4_request") || final != "sigv4-ok" {
		t.Fatalf("expected SigV4 signed Bedrock request, got auth=%q final=%q", gotAuth, final)
	}
}

type fakePodLifecycle struct {
	seq     int64
	deleted int64
}

func (f *fakePodLifecycle) SpawnWarmPod(_ context.Context, harness string) (drivers.WarmPod, error) {
	n := atomic.AddInt64(&f.seq, 1)
	return drivers.WarmPod{
		Name:      fmt.Sprintf("yaaf-warm-%s-%d", harness, n),
		Harness:   harness,
		Namespace: "yaaf-sandboxes",
		CreatedAt: time.Now().UTC(),
	}, nil
}

func (f *fakePodLifecycle) DeletePod(_ context.Context, _ drivers.WarmPod) error {
	atomic.AddInt64(&f.deleted, 1)
	return nil
}

func TestE2E_GKE_WarmPodPool_ClaimReplenishRecycle(t *testing.T) {
	lc := &fakePodLifecycle{}
	pool := drivers.NewWarmPodPool(2, lc)
	ctx := context.Background()

	if err := pool.EnsureWarm(ctx, spec.HarnessClaudeAgentSDK); err != nil {
		t.Fatal(err)
	}
	pod, wasWarm, err := pool.Claim(ctx, spec.HarnessClaudeAgentSDK)
	if err != nil || !wasWarm {
		t.Fatalf("expected warm pod claim, wasWarm=%v err=%v", wasWarm, err)
	}
	if err := pool.Recycle(ctx, pod); err != nil {
		t.Fatal(err)
	}

	// Wait briefly for async replenishment back to targetSize=2.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		idle, claimed, recycled := pool.Stats(spec.HarnessClaudeAgentSDK)
		if idle == 2 && claimed == 1 && recycled == 1 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	idle, claimed, recycled := pool.Stats(spec.HarnessClaudeAgentSDK)
	t.Fatalf("unexpected warm pool stats: idle=%d claimed=%d recycled=%d", idle, claimed, recycled)
}

func TestE2E_MultiTenantIsolation_AndEndUserJWTVerification(t *testing.T) {
	env := setupTestEnv(t)
	env.server.Governance.EnforceAuth = true
	env.server.Governance.RegisterAPIKey("key-acme", enterprise.Principal{TenantID: "acme", Subject: "eng@acme.io", Role: enterprise.RoleDeveloper})
	env.server.Governance.RegisterAPIKey("key-globex", enterprise.Principal{TenantID: "globex", Subject: "eng@globex.io", Role: enterprise.RoleDeveloper})

	reqWith := func(method, path, key, bearer string, body any) (*http.Response, map[string]any) {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, env.cpSrv.URL+path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("X-Yaaf-API-Key", key)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}

	// Acme creates an agent.
	resp, created := reqWith(http.MethodPost, "/v1/agents", "key-acme", "", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "acme-private-agent"},
		Instructions: spec.InstructionsSpec{System: "Acme internal"},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for acme create, got %d", resp.StatusCode)
	}
	acmeAgentID := created["id"].(string)

	// Globex lists agents -> MUST NOT see Acme's agent!
	resp, globexList := reqWith(http.MethodGet, "/v1/agents", "key-globex", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for globex list, got %d", resp.StatusCode)
	}
	if agents, ok := globexList["agents"].([]any); ok && len(agents) != 0 {
		t.Fatalf("TENANT ISOLATION BREACH: globex saw acme agents: %+v", agents)
	}

	// Mint End-User JWT for alice scoped ONLY to acmeAgentID.
	_, tokResp := reqWith(http.MethodPost, "/v1/auth/end-user-token", "key-acme", "", map[string]any{
		"endUserId": "alice_verified",
		"agentIds":  []string{acmeAgentID},
	})
	jwtTok := tokResp["token"].(string)

	// Valid JWT creates thread AND overrides spoofed endUserId with JWT sub ("alice_verified")!
	resp, thr := reqWith(http.MethodPost, "/v1/threads", "", jwtTok, map[string]any{
		"agentId":   acmeAgentID,
		"endUserId": "spoofed_bob",
	})
	if resp.StatusCode != http.StatusCreated || thr["endUserId"] != "alice_verified" {
		t.Fatalf("expected verified JWT sub=alice_verified, status=%d thr=%+v", resp.StatusCode, thr)
	}

	// Valid JWT attempting to access a different agentId is rejected 403!
	resp, _ = reqWith(http.MethodPost, "/v1/threads", "", jwtTok, map[string]any{"agentId": "agt_other"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized agentId in JWT, got %d", resp.StatusCode)
	}

	// Tampered JWT is rejected 401!
	resp, _ = reqWith(http.MethodPost, "/v1/threads", "", jwtTok+"tampered", map[string]any{"agentId": acmeAgentID})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for tampered JWT, got %d", resp.StatusCode)
	}
}

func TestE2E_TeamsChannel_JWTVerification(t *testing.T) {
	env := setupTestEnv(t)
	agentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "teams-secure"},
		Instructions: spec.InstructionsSpec{System: "Teams agent"},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
	}, http.StatusCreated)["id"].(string)
	// Channels and end users run the production deployment.
	env.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)

	jwtSecret := "teams-bot-framework-secret"
	env.postJSON("/v1/channels/teams/config", map[string]any{
		"appId":           "teams-app-99",
		"jwtVerifySecret": jwtSecret,
		"defaultAgentId":  agentID,
	}, http.StatusOK)

	teamsDone := make(chan string, 1)
	teamsCb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var act map[string]any
		_ = json.NewDecoder(r.Body).Decode(&act)
		if txt, ok := act["text"].(string); ok {
			select {
			case teamsDone <- txt:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer teamsCb.Close()

	payload, _ := json.Marshal(map[string]any{
		"type":         "message",
		"id":           "m1",
		"serviceUrl":   teamsCb.URL,
		"text":         "hello teams jwt",
		"from":         map[string]any{"id": "u1"},
		"conversation": map[string]any{"id": "c1"},
	})

	// Unsigned request -> 401.
	resp, err := http.Post(env.cpSrv.URL+"/v1/channels/teams/messages", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unsigned Teams request, got %d", resp.StatusCode)
	}

	// Signed valid HS256 JWT with aud=teams-app-99 -> 202 + completes run cleanly!
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	clBytes, _ := json.Marshal(map[string]any{"aud": "teams-app-99", "exp": time.Now().Add(5 * time.Minute).Unix()})
	cl := base64.RawURLEncoding.EncodeToString(clBytes)
	mac := hmac.New(sha256.New, []byte(jwtSecret))
	_, _ = mac.Write([]byte(hdr + "." + cl))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	validJWT := hdr + "." + cl + "." + sig

	req, _ := http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/channels/teams/messages", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+validJWT)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 for valid Teams JWT, got %d", resp.StatusCode)
	}
	select {
	case reply := <-teamsDone:
		if !strings.Contains(reply, "hello teams jwt") {
			t.Fatalf("unexpected Teams reply: %q", reply)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Teams JWT-authenticated reply")
	}
}

func TestE2E_BYOC_MutualTLS_OutboundTunnel(t *testing.T) {
	// Generate ephemeral CA + Server cert + Client cert for real TLS 1.3 mTLS verification.
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "yaaf-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	makeCert := func(cn string, isServer bool) tls.Certificate {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
		}
		if isServer {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		} else {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}
		der, _ := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
	}

	serverCert := makeCert("yaaf-cp", true)
	clientCert := makeCert("byoc-cluster-1", false)

	st, _ := store.New(t.TempDir())
	v := vault.New("mtls-secret", "")
	br := broker.New()
	srv := server.New(st, v, br, nil, "mtls-jwt")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	})

	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	ts.StartTLS()
	defer ts.Close()

	// 1. Unauthenticated TLS client (no client cert) MUST fail handshake!
	noCertClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: caPool}},
	}
	if _, err := noCertClient.Get(ts.URL + "/healthz"); err == nil {
		t.Fatal("expected mTLS server to reject client without certificate")
	}

	// 2. BYOC fleetclient WITH valid mTLS client cert connects cleanly!
	repoRoot, _ := filepath.Abs("..")
	byoc, err := fleetclient.New(fleetclient.Config{
		ControlPlaneURL: ts.URL,
		ClusterID:       "byoc-mtls-1",
		ClusterName:     "mTLS Verified VPC",
		Region:          "eu-west-1",
		DataDir:         t.TempDir(),
		RepoRoot:        repoRoot,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{clientCert},
			RootCAs:      caPool,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer byoc.Close(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	go func() { _ = byoc.Run(ctx, ready) }()

	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for mTLS BYOC outbound tunnel handshake")
	}

	cls := srv.Fleet.ListClusters()
	if len(cls) != 1 || cls[0].ID != "byoc-mtls-1" || cls[0].Status != "online" {
		t.Fatalf("expected online mTLS cluster byoc-mtls-1, got: %+v", cls)
	}
}
