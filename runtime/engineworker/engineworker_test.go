package engineworker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/spec"
)

type fakeDriver struct {
	run func(cmd protocol.StartRunCommand, emit func(protocol.CanonicalEvent)) error
}

func (fakeDriver) Name() string { return "fake" }
func (d fakeDriver) ExecuteTurn(_ context.Context, cmd protocol.StartRunCommand, emit func(protocol.CanonicalEvent)) error {
	return d.run(cmd, emit)
}

// engine fronts the handler the way Agent Engine does: streamQuery on the
// engine's resource becomes a POST to StreamPath in the container.
func engine(t *testing.T, d drivers.RuntimeDriver) *drivers.VertexAgentEngineDriver {
	t.Helper()
	h := Handler(d)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta1/projects/p/locations/us-central1/reasoningEngines/7:streamQuery" || r.Header.Get("Authorization") != "Bearer fresh" {
			http.Error(w, "unexpected call", http.StatusForbidden)
			return
		}
		// It also parses input, and hands every number on as a float.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		body = wholeNumber.ReplaceAll(body, []byte("$1$2.0$3"))
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, StreamPath, bytes.NewReader(body)))
	}))
	t.Cleanup(srv.Close)
	return drivers.NewVertexAgentEngineDriver(drivers.HyperscalerConfig{
		GCPProject: "p", GCPReasoningEngineID: "7", GCPEndpointOverride: srv.URL,
		GCPTokenSource: func(context.Context) (string, error) { return "fresh", nil },
		WorkerProxyURL: "https://yaaf.example.com/v1/worker-proxy",
	})
}

var wholeNumber = regexp.MustCompile(`([^\\]":)(\d+)([,}])`)

func command() protocol.StartRunCommand {
	return protocol.StartRunCommand{
		RunID: "run_1", ThreadID: "thr_1", Prompt: "hi",
		Agent:        spec.AgentSpec{Metadata: spec.AgentMetadata{ID: "agt_1", Version: 3}},
		WorkspaceDir: "/host/files", NativeStatePath: "/host/state.json",
		MCPProxyURL: "http://127.0.0.1:4100/mcp", SessionToken: "yaaf_sess_x",
		ProviderEnv: map[string]string{
			"GOOGLE_GEMINI_BASE_URL": "http://127.0.0.1:4200/llm/gemini",
			"GEMINI_API_KEY":         "yaaf_sess_x",
		},
	}
}

func TestTurnThroughTheEngine(t *testing.T) {
	var got protocol.StartRunCommand
	d := engine(t, fakeDriver{run: func(cmd protocol.StartRunCommand, emit func(protocol.CanonicalEvent)) error {
		got = cmd
		if _, err := os.Stat(cmd.WorkspaceDir); err != nil {
			t.Errorf("the turn needs a working directory: %v", err)
		}
		emit(protocol.CanonicalEvent{Type: protocol.EventMessageDelta, Payload: map[string]any{"delta": "hello"}})
		emit(protocol.CanonicalEvent{Type: protocol.EventRunCompleted, Payload: map[string]any{"finalText": "hello"}})
		return nil
	}})
	var types []string
	if err := d.ExecuteTurn(context.Background(), command(), func(ev protocol.CanonicalEvent) { types = append(types, ev.Type) }); err != nil {
		t.Fatal(err)
	}
	if want := protocol.EventMessageDelta + "," + protocol.EventRunCompleted; strings.Join(types, ",") != want {
		t.Fatalf("events %v, want %s", types, want)
	}
	if got.MCPProxyURL != "https://yaaf.example.com/v1/worker-proxy/mcp" ||
		got.ProviderEnv["GOOGLE_GEMINI_BASE_URL"] != "https://yaaf.example.com/v1/worker-proxy/llm/gemini" {
		t.Fatalf("the worker can't call back on %s and %s", got.MCPProxyURL, got.ProviderEnv["GOOGLE_GEMINI_BASE_URL"])
	}
	if got.ProviderEnv["GEMINI_API_KEY"] != "yaaf_sess_x" || strings.HasPrefix(got.WorkspaceDir, "/host") || strings.HasPrefix(got.NativeStatePath, "/host") {
		t.Fatalf("unexpected command in the engine: %+v", got)
	}
	if _, err := os.Stat(got.WorkspaceDir); !os.IsNotExist(err) {
		t.Fatal("the turn's scratch files should be gone")
	}
}

func TestFailuresReachTheDriver(t *testing.T) {
	d := engine(t, fakeDriver{run: func(protocol.StartRunCommand, func(protocol.CanonicalEvent)) error {
		return errors.New("start worker: no such file")
	}})
	err := d.ExecuteTurn(context.Background(), command(), func(protocol.CanonicalEvent) {})
	if err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("a turn that never started must fail with its reason, got %v", err)
	}

	d = engine(t, fakeDriver{run: func(_ protocol.StartRunCommand, emit func(protocol.CanonicalEvent)) error {
		emit(protocol.CanonicalEvent{Type: protocol.EventMessageDelta})
		return nil
	}})
	if err := d.ExecuteTurn(context.Background(), command(), func(protocol.CanonicalEvent) {}); err == nil {
		t.Fatal("a stream cut off before the run finished must be an error")
	}
}

func TestRejectsOtherCalls(t *testing.T) {
	h := Handler(fakeDriver{})
	for body, want := range map[string]int{
		`{"class_method":"stream_query","input":{"message":"hi"}}`: http.StatusBadRequest,
		`{"class_method":"create_session","input":{}}`:             http.StatusBadRequest,
		`not json`: http.StatusBadRequest,
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, StreamPath, strings.NewReader(body)))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", body, w.Code, want)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusOK {
		t.Errorf("health check: %d", w.Code)
	}
}
