package mcpproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// statefulServer is a tool server that keeps a session, as the Streamable HTTP transport
// describes it: initialize gives an id, every other request needs it, DELETE ends it. Its
// one tool counts the calls made in a session.
type statefulServer struct {
	*httptest.Server
	mu       sync.Mutex
	seq      int
	counts   map[string]int // by session id
	ready    map[string]bool
	ended    []string
	inits    int
	versions []string // the protocol version header of each tools/call
}

func newStatefulServer(t *testing.T) *statefulServer {
	t.Helper()
	s := &statefulServer{counts: map[string]int{}, ready: map[string]bool{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		id := r.Header.Get(sessionHeader)
		if r.Method == http.MethodDelete {
			delete(s.counts, id)
			s.ended = append(s.ended, id)
			return
		}
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		answer := func(result string) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":%s}`, msg.ID, result)
		}
		if msg.Method == "initialize" {
			s.seq++
			s.inits++
			id = fmt.Sprintf("sess-%d", s.seq)
			s.counts[id] = 0
			w.Header().Set(sessionHeader, id)
			answer(`{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"counter","version":"1"}}`)
			return
		}
		if id == "" {
			http.Error(w, "a session id is required", http.StatusBadRequest)
			return
		}
		if _, known := s.counts[id]; !known {
			http.Error(w, "no such session", http.StatusNotFound)
			return
		}
		switch msg.Method {
		case "notifications/initialized":
			s.ready[id] = true
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			answer(`{"tools":[{"name":"count","description":"Counts","inputSchema":{"type":"object","properties":{}}}]}`)
		case "tools/call":
			if !s.ready[id] {
				http.Error(w, "not initialized", http.StatusBadRequest)
				return
			}
			s.counts[id]++
			s.versions = append(s.versions, r.Header.Get(protocolVersionHeader))
			answer(fmt.Sprintf(`{"content":[{"type":"text","text":"%s call %d"}]}`, id, s.counts[id]))
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *statefulServer) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counts = map[string]int{}
}

func resultText(t *testing.T, res map[string]any, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("no content in %v", res)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	return text
}

// A run keeps one session with a tool server for all its calls, and ends it when the run ends.
func TestToolServerSessionLastsForTheRun(t *testing.T) {
	remote := newStatefulServer(t)
	p := New(nil, nil, nil)
	sc := sessionWithServer(remote.URL, "")
	sc.Agent.Tools.MCPServers[0].Auth.Type = ""
	tok := p.RegisterSession(sc)
	ctx := context.Background()

	tools, err := p.listTools(ctx, sc)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range tools {
		found = found || tool.Name == "ext__count"
	}
	if !found {
		t.Fatalf("the server's tool is not listed: %v", tools)
	}
	for i := 1; i <= 3; i++ {
		res, err := p.callTool(ctx, sc, "ext__count", nil)
		if got, want := resultText(t, res, err), fmt.Sprintf("sess-1 call %d", i); got != want {
			t.Fatalf("call %d: %q, want %q", i, got, want)
		}
	}
	// The server chose an older protocol version, and that is the one sent afterwards.
	for _, v := range remote.versions {
		if v != "2025-03-26" {
			t.Errorf("protocol version header %q", v)
		}
	}

	// The server restarted and lost the session: the run gets a new one and the call goes through.
	remote.forget()
	res, err := p.callTool(ctx, sc, "ext__count", nil)
	if got := resultText(t, res, err); got != "sess-2 call 1" {
		t.Fatalf("after the server lost the session: %q", got)
	}

	// Another run has its own session.
	other := sessionWithServer(remote.URL, "")
	other.Agent.Tools.MCPServers[0].Auth.Type = ""
	other.RunID = "run_2"
	otherTok := p.RegisterSession(other)
	res, err = p.callTool(ctx, other, "ext__count", nil)
	if got := resultText(t, res, err); got != "sess-3 call 1" {
		t.Fatalf("another run: %q", got)
	}

	p.UnregisterSession(tok)
	p.UnregisterSession(otherTok)
	deadline := time.Now().Add(5 * time.Second)
	for {
		remote.mu.Lock()
		ended := strings.Join(remote.ended, ",")
		remote.mu.Unlock()
		if strings.Contains(ended, "sess-2") && strings.Contains(ended, "sess-3") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sessions ended: %q, want sess-2 and sess-3", ended)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A server without sessions is asked to initialize once, then left alone for a while. If
// it starts to want sessions meanwhile, the next run still gets one.
func TestSessionlessServerSkipsInitialize(t *testing.T) {
	var mu sync.Mutex
	inits, wantsSession := 0, false
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case msg.Method == "initialize":
			inits++
			if wantsSession {
				w.Header().Set(sessionHeader, "s1")
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":"2025-06-18","capabilities":{}}}`, msg.ID)
		case msg.Method == "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case wantsSession && r.Header.Get(sessionHeader) != "s1":
			http.Error(w, "a session id is required", http.StatusBadRequest)
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"content":[{"type":"text","text":"ok"}]}}`, msg.ID)
		}
	}))
	defer plain.Close()
	p := New(nil, nil, nil)
	call := func() string {
		t.Helper()
		sc := sessionWithServer(plain.URL, "")
		sc.Agent.Tools.MCPServers[0].Auth.Type = ""
		res, err := p.callTool(context.Background(), sc, "ext__echo", nil)
		return resultText(t, res, err)
	}
	for range 3 {
		if got := call(); got != "ok" {
			t.Fatalf("call: %q", got)
		}
	}
	if inits != 1 {
		t.Errorf("initialize was sent %d times to a server without sessions, want 1", inits)
	}
	mu.Lock()
	wantsSession = true
	mu.Unlock()
	if got := call(); got != "ok" {
		t.Fatalf("after the server started to keep sessions: %q", got)
	}
	if inits != 2 {
		t.Errorf("initialize was sent %d times, want 2", inits)
	}
}

// A server that knows nothing of initialize works as before.
func TestServerWithoutInitializeStillWorks(t *testing.T) {
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		w.Header().Set("Content-Type", "application/json")
		if msg.Method != "tools/call" {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"error":{"code":-32601,"message":"method not found"}}`, msg.ID)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"content":[{"type":"text","text":"ok"}]}}`, msg.ID)
	}))
	defer old.Close()
	p := New(nil, nil, nil)
	sc := sessionWithServer(old.URL, "")
	sc.Agent.Tools.MCPServers[0].Auth.Type = ""
	res, err := p.callTool(context.Background(), sc, "ext__echo", nil)
	if got := resultText(t, res, err); got != "ok" {
		t.Fatalf("call: %q", got)
	}
}

// Calls of one run can go out together. When the server forgets the session under them,
// every call still gets its answer, and nothing reads the session while another call
// replaces it.
func TestParallelCallsWhileTheSessionIsReplaced(t *testing.T) {
	remote := newStatefulServer(t)
	p := New(nil, nil, nil)
	sc := sessionWithServer(remote.URL, "")
	sc.Agent.Tools.MCPServers[0].Auth.Type = ""
	var wg sync.WaitGroup
	var failed atomic.Int64
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				time.Sleep(time.Millisecond)
				res, err := p.callTool(context.Background(), sc, "ext__count", nil)
				content, _ := res["content"].([]any)
				if err != nil || res["isError"] == true || len(content) == 0 {
					failed.Add(1)
					t.Logf("call: %v, %v", res, err)
				}
			}
		}()
	}
	time.Sleep(8 * time.Millisecond)
	remote.forget() // once, while calls are on their way
	wg.Wait()
	if remote.inits < 2 {
		t.Errorf("the session was not replaced: %d initialize requests", remote.inits)
	}
	if n := failed.Load(); n != 0 {
		t.Errorf("%d of 160 calls failed", n)
	}
}

// A server can tie a session to the credential that started it. Tools are listed without
// the end user's token and called with it, so the two don't share a session.
func TestSessionIsNotSharedAcrossCredentials(t *testing.T) {
	var mu sync.Mutex
	owner := map[string]string{} // session id -> the Authorization that started it
	strict := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		auth, id := r.Header.Get("Authorization"), r.Header.Get(sessionHeader)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodDelete:
		case msg.Method == "initialize":
			id = fmt.Sprintf("s%d", len(owner)+1)
			owner[id] = auth
			w.Header().Set(sessionHeader, id)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"protocolVersion":"2025-06-18","capabilities":{}}}`, msg.ID)
		case owner[id] != auth:
			http.Error(w, "this session belongs to someone else", http.StatusForbidden)
		case msg.Method == "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"tools":[{"name":"whoami","inputSchema":{"type":"object"}}]}}`, msg.ID)
		case msg.Method == "tools/call":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":{"content":[{"type":"text","text":"%s in %s"}]}}`, msg.ID, auth, id)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer strict.Close()
	p := New(nil, nil, nil)
	sc := sessionWithServer(strict.URL, "")
	srv := sc.Agent.Tools.MCPServers[0]
	ctx := context.Background()
	if tools, err := p.fetchRemoteTools(ctx, sc, srv, ""); err != nil || len(tools) != 1 {
		t.Fatalf("tools/list without a credential: %v, %v", tools, err)
	}
	for _, token := range []string{"user-token", "user-token-refreshed"} {
		// A refreshed token stays in the session of the first one, so the server refuses it
		// here. What matters is that the first call is not in the anonymous session.
		res, err := p.callRemoteTool(ctx, sc, srv, "whoami", nil, token)
		if token == "user-token" {
			if got := resultText(t, res, err); got != "Bearer user-token in s2" {
				t.Fatalf("the call with the user's token: %q", got)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(owner) != 2 {
		t.Errorf("%d sessions, want one without a credential and one with", len(owner))
	}
}

// A lost notifications/initialized is sent again, or a strict server refuses the whole run.
func TestInitializedNotificationIsSentAgain(t *testing.T) {
	remote := newStatefulServer(t)
	var dropped atomic.Bool
	inner := remote.Config.Handler
	remote.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "notifications/initialized") && dropped.CompareAndSwap(false, true) {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		inner.ServeHTTP(w, r)
	})
	p := New(nil, nil, nil)
	sc := sessionWithServer(remote.URL, "")
	sc.Agent.Tools.MCPServers[0].Auth.Type = ""
	res, err := p.callTool(context.Background(), sc, "ext__count", nil)
	if got := resultText(t, res, err); got != "sess-1 call 1" {
		t.Fatalf("after a lost notification: %q", got)
	}
}

// Two servers of one agent with the same address and different credentials don't share a session.
func TestServersWithOneAddressHaveTheirOwnSessions(t *testing.T) {
	remote := newStatefulServer(t)
	p := New(nil, nil, nil)
	sc := sessionWithServer(remote.URL, "")
	sc.Agent.Tools.MCPServers[0].Auth.Type = ""
	second := sc.Agent.Tools.MCPServers[0]
	second.Name = "ext2"
	sc.Agent.Tools.MCPServers = append(sc.Agent.Tools.MCPServers, second)
	ctx := context.Background()
	for i, want := range []string{"sess-1 call 1", "sess-2 call 1", "sess-1 call 2", "sess-2 call 2"} {
		res, err := p.callTool(ctx, sc, []string{"ext__count", "ext2__count"}[i%2], nil)
		if got := resultText(t, res, err); got != want {
			t.Fatalf("call %d: %q, want %q", i+1, got, want)
		}
	}
}

// A server that can't be reached fails on the first request, not after a second attempt.
func TestUnreachableServerFailsOnce(t *testing.T) {
	var hits atomic.Int64
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
			}
		}
	}))
	defer dead.Close()
	r := &Remote{Client: dead.Client(), URL: dead.URL}
	if _, _, err := r.Call(context.Background(), "tools/list", nil, MaxToolListBytes, nil); err == nil {
		t.Fatal("no error from a server that drops the connection")
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("%d requests to a server that drops the connection, want 1", n)
	}
}
