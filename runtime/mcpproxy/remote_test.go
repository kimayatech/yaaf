package mcpproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
