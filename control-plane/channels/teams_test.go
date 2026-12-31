package channels

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/spec"
)

type noRuns struct{}

func (noRuns) StartThreadRun(string, string) (string, error) { return "", ErrNotDeployed }
func (noRuns) RunTenant(string) string                       { return "" }
func (noRuns) RunOver(string) bool                           { return true }
func (noRuns) RunStaffApprovals(string) bool                 { return false }

// fakeTeams is Microsoft's sign-in, signing keys and connector.
type fakeTeams struct {
	*httptest.Server
	key     *rsa.PrivateKey
	logins  chan string // path and secret of each token request
	replies chan string // Authorization of each reply
}

func newFakeTeams(t *testing.T) *fakeTeams {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeTeams{key: key, logins: make(chan string, 10), replies: make(chan string, 10)}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/openid":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": "https://api.botframework.com", "jwks_uri": f.URL + "/keys"})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"kty": "RSA", "kid": "k1",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
		case "/v3/conversations/conv1/activities":
			f.replies <- r.Header.Get("Authorization")
		default:
			f.logins <- r.URL.Path + " " + r.FormValue("client_id") + " " + r.FormValue("client_secret")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "bot-token", "expires_in": 3600})
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeTeams) token(aud, serviceURL string) string {
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	in := enc(map[string]any{"alg": "RS256", "kid": "k1"}) + "." + enc(map[string]any{
		"aud": aud, "iss": "https://api.botframework.com", "exp": time.Now().Add(time.Hour).Unix(), "serviceurl": serviceURL})
	sum := sha256.Sum256([]byte(in))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, sum[:])
	return "Bearer " + in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestTeamsRepliesCarryTheBotsToken(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAgent(spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_1", Name: "a"}, Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime: spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"},
	}); err != nil {
		t.Fatal(err)
	}
	ms := newFakeTeams(t)
	g := NewGateway(st, broker.New(), noRuns{})
	g.TeamsLoginURL = ms.URL
	g.SetAllowPrivateURLs(true)
	mux := http.NewServeMux()
	mux.HandleFunc("/teams/{workspace}/messages", g.HandleTeamsMessages)
	for ws, dir := range map[string]string{"ws_a": "", "ws_b": "dir-b"} {
		if _, err := g.ConfigureTeamsFor(ws, TeamsConfig{AppID: "app-" + ws, AppPassword: "pw-" + ws, TenantID: dir, OpenIDMetadataURL: ms.URL + "/openid", DefaultAgentID: "agt_1"}); err != nil {
			t.Fatal(err)
		}
	}
	send := func(ws, auth, serviceURL string) int {
		b, _ := json.Marshal(map[string]any{"type": "message", "text": "hi", "serviceUrl": serviceURL, "conversation": map[string]any{"id": "conv1"}, "from": map[string]any{"id": "u"}})
		r := httptest.NewRequest("POST", "/teams/"+ws+"/messages", bytes.NewReader(b))
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		g.relays.Wait()
		return w.Code
	}

	if code := send("ws_b", ms.token("app-ws_a", ms.URL), ms.URL); code != 401 {
		t.Fatalf("a token for another workspace's bot: %d", code)
	}
	if code := send("ws_a", ms.token("app-ws_a", "https://smba.example"), ms.URL); code != 401 {
		t.Fatalf("a serviceUrl that isn't the token's: %d", code)
	}
	for ws, login := range map[string]string{"ws_a": "/botframework.com/oauth2/v2.0/token app-ws_a pw-ws_a", "ws_b": "/dir-b/oauth2/v2.0/token app-ws_b pw-ws_b"} {
		for range 2 {
			if code := send(ws, ms.token("app-"+ws, ms.URL), ms.URL); code != 202 {
				t.Fatalf("%s: %d", ws, code)
			}
			if got := <-ms.replies; got != "Bearer bot-token" {
				t.Fatalf("%s replied with %q", ws, got)
			}
		}
		if got := <-ms.logins; got != login {
			t.Fatalf("signed in with %q, want %q", got, login)
		}
		if n := len(ms.logins); n != 0 {
			t.Fatalf("%d more sign-ins; the token should be reused", n)
		}
	}
	if a, b := g.Status("ws_a")[1].Threads, g.Status(DefaultWorkspace)[1].Threads; a != 1 || b != 0 {
		t.Fatalf("threads: %d and %d", a, b)
	}
}

// With verification off anyone can send an activity, so the address in it must not lead
// into the operator's network.
func TestUnverifiedTeamsActivityCannotReachPrivateAddresses(t *testing.T) {
	var hits atomic.Int32
	inside := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer inside.Close()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAgent(spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_1", Name: "a"}, Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime: spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"},
	}); err != nil {
		t.Fatal(err)
	}
	g := NewGateway(st, broker.New(), noRuns{})
	send := func() {
		b, _ := json.Marshal(map[string]any{"type": "message", "text": "hi", "serviceUrl": inside.URL, "conversation": map[string]any{"id": "c"}, "from": map[string]any{"id": "u"}})
		g.HandleTeamsMessages(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/channels/teams/messages", bytes.NewReader(b)))
		g.relays.Wait()
	}
	if _, err := g.ConfigureTeams(TeamsConfig{AppID: "app", DefaultAgentID: "agt_1"}); err != nil {
		t.Fatal(err)
	}
	send()
	if n := hits.Load(); n != 0 {
		t.Fatalf("reached a private address %d times", n)
	}
	g.SetAllowPrivateURLs(true) // what YAAF_ALLOW_PRIVATE_PROBES=1 does, for a local emulator
	send()
	if n := hits.Load(); n != 1 {
		t.Fatalf("a local emulator got %d replies, want 1", n)
	}
}
