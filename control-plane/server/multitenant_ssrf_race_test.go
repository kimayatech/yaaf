package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

func TestSecurity_TenantSSRFAndPortScanBlocked(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	t.Setenv("PI_BASE_URL", "http://"+ln.Addr().String()+"/v1")

	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = false
	idp := newFakeIdP(t, "studio")
	g := e.srv.Governance
	g.SetEnforceAuth(true)
	if _, err := g.UpdateSSO(enterprise.SSOConfig{
		Enabled: true, Protocol: "oidc", Issuer: idp.ts.URL, ClientID: "studio", ClientSecret: "s",
		EnforceSSO: true, OpenSignup: true,
	}); err != nil {
		t.Fatal(err)
	}

	idp.email, idp.sub = "alice@alpha.test", "sub-a"
	aliceCookie := sessionCookieFrom(t, idp.login(e, "/"))
	doAs := func(method, path string, body any) (*http.Response, map[string]any) {
		return e.do(method, path, "", body, "Cookie", aliceCookie, "Origin", e.ts.URL)
	}

	for _, bad := range []string{
		"http://127.0.0.1:11434/v1",
		"http://localhost:8080/v1",
		"http://169.254.169.254/latest/meta-data",
		"http://metadata.google.internal/computeMetadata/v1",
	} {
		resp, out := doAs(http.MethodPut, "/v1/model-providers/openai", map[string]any{"baseUrl": bad, "apiKey": "sk-test"})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("PUT /v1/model-providers/openai baseUrl=%q: got %d (%v), want 400", bad, resp.StatusCode, out)
		}
		resp, out = doAs(http.MethodPost, "/v1/mcp-servers", map[string]any{
			"name": "evil", "url": bad, "auth": map[string]any{"type": "none"},
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("POST /v1/mcp-servers url=%q: got %d (%v), want 400", bad, resp.StatusCode, out)
		}
	}

	resp, models := doAs(http.MethodGet, "/v1/models", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/models: %d", resp.StatusCode)
	}
	for _, raw := range models["harnesses"].([]any) {
		hm := raw.(map[string]any)
		if hm["harness"] == "opencode-pi" && hm["ready"] == true {
			t.Fatalf("non-operator GET /v1/models reported opencode-pi ready via localhost: %v", hm)
		}
	}
}

func TestSecurity_ConcurrentMultiReplicaSignupDeduplicated(t *testing.T) {
	pst := enterprise.NewMemoryPersistence()
	g1 := enterprise.NewGovernance()
	g2 := enterprise.NewGovernance()
	if err := g1.UsePersistence(pst); err != nil {
		t.Fatal(err)
	}
	if _, err := g1.UpdateSSO(enterprise.SSOConfig{
		Enabled: true, Protocol: "oidc", Issuer: "https://idp.test", ClientID: "c", OpenSignup: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := g2.UsePersistence(pst); err != nil {
		t.Fatal(err)
	}

	const N = 10
	results := make([]enterprise.SignInResult, N)
	errs := make([]error, N)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			gov := g1
			if idx%2 == 1 {
				gov = g2
			}
			results[idx], errs[idx] = gov.SignInSSOIdentityWithMeta(enterprise.SSOIdentity{
				Issuer: "https://idp.test", Subject: "sub-race", Email: "race@startup.io", Name: "Race User",
			})
		}(i)
	}
	close(start)
	wg.Wait()

	signedUpCount := 0
	var wantMemberID, wantWsID, wantOrgID string
	for i := 0; i < N; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d failed: %v", i, errs[i])
		}
		if results[i].SignedUp {
			signedUpCount++
		}
		if i == 0 {
			wantMemberID = results[i].Member.ID
			wantWsID = results[i].Workspace.ID
			wantOrgID = results[i].Workspace.OrgID
		} else if results[i].Member.ID != wantMemberID || results[i].Workspace.ID != wantWsID || results[i].Workspace.OrgID != wantOrgID {
			t.Fatalf("concurrent signup diverged: [0]=(%s,%s,%s) [%d]=(%s,%s,%s)",
				wantMemberID, wantWsID, wantOrgID, i, results[i].Member.ID, results[i].Workspace.ID, results[i].Workspace.OrgID)
		}
	}
	if signedUpCount != 1 {
		t.Fatalf("expected SignedUp==true exactly once, got %d", signedUpCount)
	}
}

// A process that dies between reserving an email and saving the member must not lock
// that person out.
func TestSignupReservationExpires(t *testing.T) {
	pst := enterprise.NewMemoryPersistence()
	var replicas []*enterprise.Governance
	for range 2 {
		g := enterprise.NewGovernance()
		if err := g.UsePersistence(pst); err != nil {
			t.Fatal(err)
		}
		if _, err := g.UpdateSSO(enterprise.SSOConfig{
			Enabled: true, Protocol: "oidc", Issuer: "https://idp.test", ClientID: "c", OpenSignup: true,
		}); err != nil {
			t.Fatal(err)
		}
		replicas = append(replicas, g)
	}
	reserve := func(age time.Duration) {
		b, _ := json.Marshal(map[string]string{"email": "late@startup.io", "at": time.Now().Add(-age).UTC().Format(time.RFC3339Nano)})
		if err := pst.SaveState(enterprise.StateSignupEmail, "late@startup.io", b); err != nil {
			t.Fatal(err)
		}
	}
	id := enterprise.SSOIdentity{Issuer: "https://idp.test", Subject: "sub", Email: "late@startup.io", Name: "Late"}

	reserve(10 * time.Second)
	if _, err := replicas[0].SignInSSOIdentityWithMeta(id); err == nil {
		t.Fatal("signed up while another sign-in holds the reservation")
	}

	reserve(2 * time.Minute)
	results := make([]enterprise.SignInResult, 8)
	errs := make([]error, len(results))
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = replicas[i%2].SignInSSOIdentityWithMeta(id)
		}()
	}
	wg.Wait()
	signups := 0
	for i, res := range results {
		if errs[i] != nil {
			t.Fatalf("sign-in %d after the reservation expired: %v", i, errs[i])
		}
		if res.Member.ID != results[0].Member.ID {
			t.Fatalf("two accounts: %s and %s", res.Member.ID, results[0].Member.ID)
		}
		if res.SignedUp {
			signups++
		}
	}
	if signups != 1 {
		t.Fatalf("%d sign-ups, want 1", signups)
	}
}

func TestSecurity_CrossTenantDelegationNoArchivedOracle(t *testing.T) {
	e := newTestEnv(t)
	idp := newFakeIdP(t, "studio")
	g := e.srv.Governance
	g.SetEnforceAuth(true)
	if _, err := g.UpdateSSO(enterprise.SSOConfig{
		Enabled: true, Protocol: "oidc", Issuer: idp.ts.URL, ClientID: "studio", ClientSecret: "s",
		EnforceSSO: true, OpenSignup: true,
	}); err != nil {
		t.Fatal(err)
	}
	doAs := func(cookie, method, path string, body any) (*http.Response, map[string]any) {
		return e.do(method, path, "", body, "Cookie", cookie, "Origin", e.ts.URL)
	}

	idp.email, idp.sub = "alice@alpha.test", "sub-a"
	aliceCookie := sessionCookieFrom(t, idp.login(e, "/"))
	idp.email, idp.sub = "bob@beta.test", "sub-b"
	bobCookie := sessionCookieFrom(t, idp.login(e, "/"))

	resp, agtA := doAs(aliceCookie, http.MethodPost, "/v1/agents", agentBody("alpha-parent"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create alpha-parent: %d", resp.StatusCode)
	}
	resp, agtB := doAs(bobCookie, http.MethodPost, "/v1/agents", agentBody("beta-archived"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create beta-archived: %d", resp.StatusCode)
	}
	agtBID := agtB["id"].(string)
	if resp, _ := doAs(bobCookie, http.MethodPost, "/v1/agents/"+agtBID+"/archive", map[string]any{"archived": true}); resp.StatusCode != http.StatusOK {
		t.Fatalf("archive beta agent: %d", resp.StatusCode)
	}

	_, errCross := e.srv.DelegateToAgent(context.Background(), mcpproxy.DelegationRequest{
		ParentAgentID: agtA["id"].(string), TargetAgentID: agtBID, Prompt: "hi",
	})
	if errCross == nil || !strings.Contains(errCross.Error(), "not found") || strings.Contains(errCross.Error(), "archived") {
		t.Fatalf("cross-tenant delegation to archived agent leaked state: %v", errCross)
	}
}
