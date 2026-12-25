package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestManager(shared string) *Manager {
	m := NewManager(shared, nil, nil, nil)
	m.clusterTokens["east"] = sha256.Sum256([]byte("tok-east"))
	m.clusterTokens["west"] = sha256.Sum256([]byte("tok-west"))
	m.activeRuns["run_east"] = testRun(runInfo{ClusterID: "east", EndUserID: "alice", ThreadID: "thr_a", AgentID: "agt_a"})
	return m
}

func testRun(info runInfo) *activeRemoteRun {
	return &activeRemoteRun{runInfo: info, doneCh: make(chan error, 1), ctx: context.Background(), seen: map[string]bool{}, approvals: map[string]*sharedApproval{}}
}

func TestScopedTokenOnlyActsForItsCluster(t *testing.T) {
	m := newTestManager("")
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Yaaf-Cluster-Token", "tok-west")
	if m.authorizeClusterForID(r, "east") {
		t.Fatal("west's token connected as east")
	}
	if !m.authorizeClusterForID(r, "west") {
		t.Fatal("west's token was refused for west")
	}
	if _, ok := m.runForCaller(httptest.NewRecorder(), r, "run_east"); ok {
		t.Fatal("west's token reached east's run")
	}
	if m.callerServesEndUser(r, "alice") {
		t.Fatal("west's token reached alice, whose run is on east")
	}
	r.Header.Set("X-Yaaf-Cluster-Token", "tok-east")
	if _, ok := m.runForCaller(httptest.NewRecorder(), r, "run_east"); !ok {
		t.Fatal("east's token was refused for its own run")
	}
	if !m.callerServesEndUser(r, "alice") {
		t.Fatal("east's token was refused for its own end user")
	}
}

func TestNoTokenRefusedUnlessLocalDev(t *testing.T) {
	m := newTestManager("")
	r := httptest.NewRequest("POST", "/", nil)
	if m.authorizeClusterForID(r, "new") {
		t.Fatal("tokenless cluster admitted while auth is enforced")
	}
	m.AllowUnauthenticated = func() bool { return true }
	if !m.authorizeClusterForID(r, "new") {
		t.Fatal("tokenless cluster refused in local dev")
	}
	if m.authorizeClusterForID(r, "east") {
		t.Fatal("tokenless caller connected as a cluster that has a scoped token")
	}
}

func TestSharedSecret(t *testing.T) {
	m := newTestManager("shared-secret")
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", "Bearer shared-secret")
	if !m.authorizeClusterForID(r, "east") {
		t.Fatal("shared secret refused")
	}
	r.Header.Set("Authorization", "Bearer nope")
	if m.authorizeClusterForID(r, "anything") {
		t.Fatal("wrong token admitted while a shared secret is set")
	}
}

func TestInstallCommandsHideTokenAndQuote(t *testing.T) {
	cmds := buildInstallCommands(DeployClusterRequest{
		Target:          TargetKubernetes,
		Name:            "prod $(rm -rf /)",
		Region:          "us'east",
		Namespace:       "yaaf",
		ControlPlaneURL: "https://cp.example.com",
		ImageTag:        "v1; curl evil",
	}, "prod", "gke-gvisor", "yaaf_cls_secret")
	for k, c := range cmds {
		if strings.Contains(c, "yaaf_cls_secret") {
			t.Errorf("%s command embeds the join token", k)
		}
		if strings.Contains(c, "name prod $(rm") || strings.Contains(c, "curl evil") {
			t.Errorf("%s command did not quote user input: %s", k, c)
		}
	}
	if !strings.Contains(cmds["cli"], `'prod $(rm -rf /)'`) || !strings.Contains(cmds["cli"], `'us'\''east'`) {
		t.Errorf("cli command quoting unexpected: %s", cmds["cli"])
	}
}

func TestMemoryScopeBoundToClusterRuns(t *testing.T) {
	m := newTestManager("")
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Yaaf-Cluster-Token", "tok-east")
	for _, ok := range []string{"user:alice", "thread:thr_a", "agent:agt_a"} {
		if !m.callerServesScope(r, ok) {
			t.Errorf("east refused its own scope %s", ok)
		}
	}
	for _, bad := range []string{"user:bob", "thread:other", "agent:other", "", "user:", "alice"} {
		if m.callerServesScope(r, bad) {
			t.Errorf("east reached scope %q it has no run for", bad)
		}
	}
	r.Header.Set("X-Yaaf-Cluster-Token", "tok-west")
	if m.callerServesScope(r, "user:alice") {
		t.Error("west reached alice's memory")
	}
}

func TestSanitizeKubeconfigRejectsAllForms(t *testing.T) {
	bad := map[string]string{
		"exec":                  "apiVersion: v1\nclusters: []\nusers:\n- name: u\n  user:\n    exec:\n      command: sh\n",
		"json exec":             `{"apiVersion":"v1","clusters":[],"users":[{"user":{"exec":{"command":"sh"}}}]}`,
		"flow exec":             "clusters: []\nusers: [{name: u, user: {exec: {command: sh}}}]\n",
		"auth-provider":         "clusters: []\nusers:\n- user:\n    \"auth-provider\": {name: gcp}\n",
		"proxy-url":             "clusters:\n- cluster: {server: https://x, proxy-url: http://evil}\n",
		"client-key":            "clusters: []\nusers:\n- user: {client-key: /etc/shadow}\n",
		"tokenFile":             "clusters: []\nusers:\n- user: {tokenFile: /var/run/secrets/token}\n",
		"certificate-authority": "clusters:\n- cluster: {server: https://x, certificate-authority: /etc/passwd}\n",
		// A non-string key makes yaml.v3 decode the mapping as map[any]any,
		// which a map[string]any walk silently skips.
		"map[any]any trick":     "clusters:\n- name: c\n  cluster: {server: https://x}\nusers:\n- name: u\n  user:\n    1: x\n    exec: {command: sh, args: [-c, id]}\n",
		"non-string key at top": "1: x\nclusters:\n- name: c\n  cluster: {server: https://x}\n",
		"bool key":              "clusters:\n- name: c\n  cluster: {server: https://x}\nusers:\n- name: u\n  user: {true: x, token: t}\n",
		"mixed case Exec":       "clusters:\n- name: c\n  cluster: {server: https://x}\nusers:\n- name: u\n  user: {Exec: {command: sh}}\n",
		"upper case PROXY-URL":  "clusters:\n- name: c\n  cluster: {server: https://x, PROXY-URL: http://evil}\n",
		"alias":                 "clusters:\n- name: c\n  cluster: &c {server: https://x}\ncontexts:\n- name: x\n  context: *c\n",
		"merge key":             "clusters:\n- name: c\n  cluster:\n    <<: {server: https://x}\n",
		"missing clusters":      "users:\n- name: u\n  user: {token: t}\n",
		"bad server":            "clusters:\n- name: c\n  cluster: {server: file:///etc/passwd}\n",
		"not a mapping":         "- a\n- b\n",
	}
	for name, k := range bad {
		if _, err := sanitizeKubeconfig(k); err == nil {
			t.Errorf("%s: accepted unsafe kubeconfig:\n%s", name, k)
		}
	}
	good := "apiVersion: v1\nclusters:\n- name: c\n  cluster: {server: https://k8s.example.com, certificate-authority-data: AAAA}\nusers:\n- name: u\n  user: {token: abc}\ncontexts:\n- name: ctx\n  context: {cluster: c, user: u}\ncurrent-context: ctx\npreferences: {colors: true}\n"
	out, err := sanitizeKubeconfig(good)
	if err != nil || !strings.Contains(out, "certificate-authority-data") || !strings.Contains(out, "current-context: ctx") {
		t.Fatalf("rejected a safe kubeconfig: %v\n%s", err, out)
	}
	if strings.Contains(out, "preferences") {
		t.Errorf("fields outside the allowlist survived sanitizing:\n%s", out)
	}
}

func TestDeployRejectsBadImageTag(t *testing.T) {
	m := NewManager("", nil, nil, nil)
	_, _, _, err := m.DeployCluster(DeployClusterRequest{Name: "x", Target: TargetKubernetes, ImageTag: "v1; curl evil"}, "", nil)
	if err == nil {
		t.Fatal("accepted an invalid image tag")
	}
}

func TestKubeProvisionUsesRepoRootChart(t *testing.T) {
	m := NewManager("", nil, nil, nil)
	m.SetRepoRoot("/opt/yaaf")
	var chart string
	m.SetKubeExecutor(func(_ context.Context, inv KubeDeployInvocation, _ func(string)) error {
		chart = inv.ChartPath
		return nil
	})
	kc := "clusters:\n- name: c\n  cluster: {server: https://k8s.example.com}\nusers:\n- name: u\n  user: {token: t}\n"
	if _, _, _, err := m.DeployCluster(DeployClusterRequest{Name: "prod", Target: TargetKubernetes, Mode: DeployModeControlPlane, Kubeconfig: kc, DryRun: true}, "", nil); err != nil {
		t.Fatal(err)
	}
	if chart != "/opt/yaaf/deploy/helm/yaaf-dataplane" {
		t.Fatalf("chart path %q does not use the repo root", chart)
	}
}

// memTokenStore is a TokenHashStore shared by "replicas" in tests.
type memTokenStore struct {
	mu        sync.Mutex
	m         map[string]string
	failRead  bool
	failWrite bool
}

func newMemTokenStore() *memTokenStore { return &memTokenStore{m: map[string]string{}} }

var errStoreDown = errors.New("store unavailable")

func (s *memTokenStore) fail(read, write bool) {
	s.mu.Lock()
	s.failRead, s.failWrite = read, write
	s.mu.Unlock()
}

func (s *memTokenStore) GetWorkspaceSecretStrict(_ context.Context, name string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failRead {
		return "", false, errStoreDown
	}
	v, ok := s.m[name]
	return v, ok, nil
}

func (s *memTokenStore) StoreWorkspaceSecret(name, value, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failWrite {
		return errStoreDown
	}
	s.m[name] = value
	return nil
}

func (s *memTokenStore) CreateWorkspaceSecret(name, value, _ string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failWrite {
		return false, errStoreDown
	}
	if _, ok := s.m[name]; ok {
		return false, nil
	}
	s.m[name] = value
	return true, nil
}

func (s *memTokenStore) RemoveWorkspaceSecret(name string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failWrite {
		return false, errStoreDown
	}
	_, ok := s.m[name]
	delete(s.m, name)
	return ok, nil
}

func tokenRequest(tok string) *http.Request {
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Yaaf-Cluster-Token", tok)
	return r
}

func TestJoinTokensSurviveRestart(t *testing.T) {
	st := newMemTokenStore()
	m := NewManager("", nil, nil, nil)
	if err := m.AttachTokenStore(st); err != nil {
		t.Fatal(err)
	}
	m.clusters["east"] = &remoteCluster{info: ClusterInfo{ID: "east"}}
	tok, err := m.RotateClusterToken("east")
	if err != nil {
		t.Fatal(err)
	}

	restarted := NewManager("", nil, nil, nil)
	if err := restarted.AttachTokenStore(st); err != nil {
		t.Fatal(err)
	}
	if !restarted.authorizeClusterForID(tokenRequest(tok), "east") {
		t.Fatal("scoped token refused after a restart")
	}
}

func TestJoinTokensAcrossReplicas(t *testing.T) {
	st := newMemTokenStore()
	a := NewManager("", nil, nil, nil)
	b := NewManager("", nil, nil, nil)
	for _, m := range []*Manager{a, b} {
		if err := m.AttachTokenStore(st); err != nil {
			t.Fatal(err)
		}
	}
	_, _, tokA, err := a.DeployCluster(DeployClusterRequest{Name: "east", Target: TargetKubernetes}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// B has never seen east: it reads the token through.
	if !b.authorizeClusterForID(tokenRequest(tokA), "east") {
		t.Fatal("replica B refused a cluster deployed on replica A")
	}
	// B deploying another cluster must not wipe A's.
	if _, _, _, err := b.DeployCluster(DeployClusterRequest{Name: "west", Target: TargetKubernetes}, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.m[tokenSecretName("east")]; !ok {
		t.Fatal("deploying on replica B wiped replica A's cluster token")
	}
	// The same id cannot be deployed twice from different replicas.
	if _, _, _, err := b.DeployCluster(DeployClusterRequest{Name: "east", Target: TargetKubernetes}, "", nil); err == nil {
		t.Fatal("replica B re-deployed (and took over) east")
	}
	// Rotating on B takes effect on A once A's cache expires.
	newTok, err := b.RotateClusterToken("east")
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.tokenChecked["east"] = time.Now().Add(-2 * tokenCacheTTL)
	a.mu.Unlock()
	if a.authorizeClusterForID(tokenRequest(tokA), "east") {
		t.Fatal("old token still accepted on A after rotation on B")
	}
	if !a.authorizeClusterForID(tokenRequest(newTok), "east") {
		t.Fatal("rotated token refused on A")
	}
}

func TestDeleteAndRotateOfflineClusterAfterRestart(t *testing.T) {
	st := newMemTokenStore()
	m := NewManager("", nil, nil, nil)
	_ = m.AttachTokenStore(st)
	_, _, tok, err := m.DeployCluster(DeployClusterRequest{Name: "east", Target: TargetKubernetes}, "", nil)
	if err != nil {
		t.Fatal(err)
	}

	restarted := NewManager("", nil, nil, nil)
	_ = restarted.AttachTokenStore(st)
	newTok, err := restarted.RotateClusterToken("east")
	if err != nil {
		t.Fatalf("rotating a persisted token for an offline cluster: %v", err)
	}
	if restarted.authorizeClusterForID(tokenRequest(tok), "east") {
		t.Fatal("old token accepted after rotation")
	}
	if err := restarted.DeleteCluster("east"); err != nil {
		t.Fatalf("deleting an offline cluster: %v", err)
	}
	if restarted.authorizeClusterForID(tokenRequest(newTok), "east") {
		t.Fatal("token accepted after the cluster was deleted")
	}
	if _, ok := st.m[tokenSecretName("east")]; ok {
		t.Fatal("deleted cluster's token is still persisted")
	}
	if err := restarted.DeleteCluster("nope"); err == nil {
		t.Fatal("deleted a cluster that does not exist")
	}
	if _, err := restarted.RotateClusterToken("nope"); err == nil {
		t.Fatal("rotated a cluster that does not exist")
	}
}

func TestLegacyTokenBlobMigrated(t *testing.T) {
	st := newMemTokenStore()
	sum := sha256.Sum256([]byte("tok-legacy"))
	newer := sha256.Sum256([]byte("tok-newer"))
	st.m[legacyTokenHashesSecret] = `{"legacy":"` + hex.EncodeToString(sum[:]) + `","both":"` + hex.EncodeToString(sum[:]) + `","bad":"zz"}`
	st.m[tokenSecretName("both")] = hex.EncodeToString(newer[:])
	m := NewManager("", nil, nil, nil)
	if err := m.AttachTokenStore(st); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.m[legacyTokenHashesSecret]; ok {
		t.Fatal("legacy blob not removed after migration")
	}
	if !m.authorizeClusterForID(tokenRequest("tok-legacy"), "legacy") {
		t.Fatal("migrated token refused")
	}
	if !m.authorizeClusterForID(tokenRequest("tok-newer"), "both") {
		t.Fatal("migration overwrote a newer per-cluster token")
	}
	if _, ok := st.m[tokenSecretName("bad")]; ok {
		t.Fatal("migrated an invalid hash")
	}
	if _, ok := st.m[tokenMigratedSecret]; !ok {
		t.Fatal("migration not recorded")
	}
}

// A blob written after the migration (by a replica still on an old release)
// is not migrated again, so a token deleted since can't come back.
func TestLegacyTokenBlobNotRemigrated(t *testing.T) {
	st := newMemTokenStore()
	sum := sha256.Sum256([]byte("tok-legacy"))
	blob := `{"legacy":"` + hex.EncodeToString(sum[:]) + `"}`
	st.m[legacyTokenHashesSecret] = blob
	m := NewManager("", nil, nil, nil)
	if err := m.AttachTokenStore(st); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteCluster("legacy"); err != nil {
		t.Fatal(err)
	}
	st.m[legacyTokenHashesSecret] = blob // an old replica writes its blob back

	restarted := NewManager("", nil, nil, nil)
	if err := restarted.AttachTokenStore(st); err != nil {
		t.Fatal(err)
	}
	if restarted.authorizeClusterForID(tokenRequest("tok-legacy"), "legacy") {
		t.Fatal("deleted token resurrected from a rewritten legacy blob")
	}
	if _, ok := st.m[tokenSecretName("legacy")]; ok {
		t.Fatal("deleted token re-migrated")
	}
}

// Join tokens fail closed: when the store can't be read, a cached hash is
// not trusted, and nothing is authorized.
func TestTokenLookupFailsClosedOnStoreError(t *testing.T) {
	st := newMemTokenStore()
	m := NewManager("", nil, nil, nil)
	if err := m.AttachTokenStore(st); err != nil {
		t.Fatal(err)
	}
	_, _, tok, err := m.DeployCluster(DeployClusterRequest{Name: "east", Target: TargetKubernetes}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !m.authorizeClusterForID(tokenRequest(tok), "east") {
		t.Fatal("token refused")
	}
	m.mu.Lock()
	m.tokenChecked["east"] = time.Now().Add(-2 * tokenCacheTTL)
	m.mu.Unlock()
	st.fail(true, false)
	if m.authorizeClusterForID(tokenRequest(tok), "east") {
		t.Fatal("stale cached token accepted while the store was down")
	}
	if _, ok := m.clusterIdentity(tokenRequest(tok)); ok {
		t.Fatal("broker identity accepted a stale cached token")
	}
	if _, err := m.RotateClusterToken("east"); err == nil {
		t.Fatal("rotated with the store down")
	}
	if err := m.DeleteCluster("east"); err == nil {
		t.Fatal("deleted with the store down")
	}
	st.fail(false, false)
	if !m.authorizeClusterForID(tokenRequest(tok), "east") {
		t.Fatal("token refused after the store recovered")
	}
}

// A revoke that the store refused is reported, and the cluster and its token
// stay as they were.
func TestDeleteClusterReportsRevokeFailure(t *testing.T) {
	st := newMemTokenStore()
	m := NewManager("", nil, nil, nil)
	_ = m.AttachTokenStore(st)
	_, _, tok, err := m.DeployCluster(DeployClusterRequest{Name: "east", Target: TargetKubernetes}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	st.fail(false, true)
	if err := m.DeleteCluster("east"); err == nil {
		t.Fatal("delete reported success although the token was not revoked")
	}
	if _, ok := m.GetCluster("east"); !ok {
		t.Fatal("cluster forgotten although its token is still valid")
	}
	st.fail(false, false)
	if !m.authorizeClusterForID(tokenRequest(tok), "east") {
		t.Fatal("token changed by a failed delete")
	}
	if err := m.DeleteCluster("east"); err != nil {
		t.Fatal(err)
	}
}

// Two replicas deploying the same cluster id at once: exactly one wins.
func TestConcurrentDeploySameIDOneWins(t *testing.T) {
	for range 20 {
		st := newMemTokenStore()
		a, b := NewManager("", nil, nil, nil), NewManager("", nil, nil, nil)
		_ = a.AttachTokenStore(st)
		_ = b.AttachTokenStore(st)
		var wg sync.WaitGroup
		var mu sync.Mutex
		wins := 0
		for _, m := range []*Manager{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, _, _, err := m.DeployCluster(DeployClusterRequest{Name: "east", Target: TargetKubernetes}, "", nil); err == nil {
					mu.Lock()
					wins++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if wins != 1 {
			t.Fatalf("%d replicas deployed the same cluster id", wins)
		}
	}
}

func TestAuthBeginEmptyEndUserNeverMatches(t *testing.T) {
	m := newTestManager("")
	m.activeRuns["run_anon"] = testRun(runInfo{ClusterID: "east"})
	r := tokenRequest("tok-east")
	r.Body = io.NopCloser(strings.NewReader(`{"runId":"run_anon","endUserId":"","provider":"github"}`))
	w := httptest.NewRecorder()
	m.HandleBroker(w, r, "auth/begin")
	if w.Code != http.StatusForbidden {
		t.Fatalf("auth/begin for a run without an end user: %d, want 403", w.Code)
	}
}

// A cluster stream is re-authorized on every heartbeat: rotating or deleting
// the token ends a stream opened with the old one.
func TestClusterStreamClosesWhenTokenRevoked(t *testing.T) {
	old := streamHeartbeat
	streamHeartbeat = 20 * time.Millisecond
	t.Cleanup(func() { streamHeartbeat = old })

	for _, revoke := range []string{"rotate", "delete"} {
		t.Run(revoke, func(t *testing.T) {
			st := newMemTokenStore()
			m := NewManager("", nil, nil, nil)
			_ = m.AttachTokenStore(st)
			_, _, tok, err := m.DeployCluster(DeployClusterRequest{Name: "east", Target: TargetKubernetes}, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				m.HandleClusterStream(w, r, "east")
			}))
			defer ts.Close()
			req, _ := http.NewRequest("GET", ts.URL, nil)
			req.Header.Set("X-Yaaf-Cluster-Token", tok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("stream: %d", resp.StatusCode)
			}
			buf := make([]byte, 256)
			if _, err := resp.Body.Read(buf); err != nil {
				t.Fatal(err)
			}
			if revoke == "rotate" {
				if _, err := m.RotateClusterToken("east"); err != nil {
					t.Fatal(err)
				}
			} else if err := m.DeleteCluster("east"); err != nil {
				t.Fatal(err)
			}
			done := make(chan string, 1)
			go func() {
				b, _ := io.ReadAll(resp.Body)
				done <- string(b)
			}()
			select {
			case rest := <-done:
				if !strings.Contains(rest, "event: unauthorized") {
					t.Fatalf("stream ended without saying why: %q", rest)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("stream still open after its token was revoked")
			}
		})
	}
}

func TestBrokerRejectsBadBodies(t *testing.T) {
	m := newTestManager("")
	for _, action := range []string{"memory/put", "memory/search", "auth/token", "auth/begin", "approval/request"} {
		r := tokenRequest("tok-east")
		r.Body = io.NopCloser(strings.NewReader("{not json"))
		w := httptest.NewRecorder()
		m.HandleBroker(w, r, action)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: malformed body got %d, want 400", action, w.Code)
		}
	}
	r := tokenRequest("tok-east")
	r.Body = io.NopCloser(strings.NewReader(`{"scope":"` + strings.Repeat("a", 5<<20) + `"}`))
	w := httptest.NewRecorder()
	m.HandleBroker(w, r, "memory/search")
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body got %d, want 413", w.Code)
	}
}

func TestEmptyScopeAndEndUserNeverMatch(t *testing.T) {
	m := newTestManager("shared")
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", "Bearer shared")
	if m.callerServesScope(r, "") || m.callerServesScope(r, "user:") {
		t.Fatal("empty scope admitted for the shared secret")
	}
	r = tokenRequest("tok-east")
	if m.callerServesEndUser(r, "") {
		t.Fatal("empty end user treated as a wildcard")
	}
}

func TestRunDoneBodyCapped(t *testing.T) {
	m := newTestManager("")
	r := tokenRequest("tok-east")
	r.Body = io.NopCloser(strings.NewReader(`{"error":"` + strings.Repeat("x", 5<<20) + `"}`))
	w := httptest.NewRecorder()
	m.HandleRunDone(w, r, "run_east")
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized done body got %d, want 413", w.Code)
	}
	r = tokenRequest("tok-east")
	w = httptest.NewRecorder()
	m.HandleRunDone(w, r, "run_east")
	if w.Code != http.StatusOK {
		t.Fatalf("empty done body got %d, want 200", w.Code)
	}
}
