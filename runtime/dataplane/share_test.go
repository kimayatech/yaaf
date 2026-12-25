package dataplane

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/runtime/llmproxy"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

// memSharer connects planes in one process.
type memSharer struct {
	mu       sync.Mutex
	sessions map[string][]byte
	owner    *AgentPlane
	seen     [][]byte // everything that left a plane
}

func (m *memSharer) ShareSession(_ context.Context, id string, data []byte) (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[id] = data
	m.seen = append(m.seen, []byte(id), data)
	return func() { m.mu.Lock(); delete(m.sessions, id); m.mu.Unlock() }, nil
}

func (m *memSharer) FindSession(_ context.Context, id string) ([]byte, string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.sessions[id]
	return data, "owner", ok, nil
}

func (m *memSharer) Forward(ctx context.Context, _ string, payload []byte) ([]byte, error) {
	out, err := m.owner.AnswerForwarded(ctx, payload)
	m.mu.Lock()
	m.seen = append(m.seen, payload, out)
	m.mu.Unlock()
	return out, err
}

func TestAnotherInstanceAnswersCallbacks(t *testing.T) {
	var gotKey string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, "model says hi")
	}))
	defer upstream.Close()

	sharer := &memSharer{sessions: map[string][]byte{}}
	planes := make([]*AgentPlane, 2)
	for i := range planes {
		ap, err := New(Config{DataDir: t.TempDir(), RepoRoot: "../.."})
		if err != nil {
			t.Fatal(err)
		}
		defer ap.Close(context.Background())
		planes[i] = ap.WithDriver(&drivers.VertexAgentEngineDriver{}, "https://yaaf.example/v1/worker-proxy")
		planes[i].SetSessionSharer(sharer)
	}
	running, other := planes[0], planes[1]
	sharer.owner = running

	token := running.mcpProxy.RegisterSession(&mcpproxy.SessionContext{RunID: "run_1"})
	sess := &llmproxy.Session{Token: token, RunID: "run_1",
		Providers: map[string]llmproxy.ProviderTarget{"openai": {BaseURL: upstream.URL, APIKey: "sk-secret"}}}
	stop := running.shareSession(context.Background(), sess)

	call := func(path, token, body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		other.WorkerProxyHandler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	if code, body := call("/llm/openai/v1/chat/completions", token, `{}`); code != 200 || body != "model says hi" || gotKey != "Bearer sk-secret" {
		t.Fatalf("model call: %d %q, key %q", code, body, gotKey)
	}
	if code, body := call("/mcp", token, `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`); code != 200 || !strings.Contains(body, `"tools"`) {
		t.Fatalf("tool call: %d %s", code, body)
	}
	for _, path := range []string{"/llm/openai/v1/chat/completions", "/mcp"} {
		if code, _ := call(path, "wrong", `{}`); code != http.StatusUnauthorized {
			t.Errorf("%s with a wrong token: %d", path, code)
		}
	}
	for _, b := range sharer.seen {
		for _, secret := range []string{token, "sk-secret", "tools/list", "run_1"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%q leaves the instance in the clear", secret)
			}
		}
	}
	stop()
	if code, _ := call("/llm/openai/v1/chat/completions", token, `{}`); code != http.StatusUnauthorized {
		t.Errorf("model call after the run: %d", code)
	}
}
