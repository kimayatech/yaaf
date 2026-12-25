package dataplane

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

func TestIsLocalURLMatchesHostnameOnly(t *testing.T) {
	cases := map[string]bool{
		"http://127.0.0.1:11434/v1":        true,
		"http://localhost/v1":              true,
		"http://host.docker.internal:8080": true,
		"http://[::1]:9000":                true,
		"http://127.0.0.2:8000/v1":         true,
		"http://0.0.0.0:11434":             true,
		"http://ollama.localhost:11434":    true,
		"http://LOCALHOST./v1":             true,
		"http://10.0.0.5/v1":               false,
		"http://example.com/?localhost":    false,
		"http://localhost.example.com/v1":  false,
		"https://api.anthropic.com":        false,
		"not a url":                        false,
	}
	for in, want := range cases {
		if got := isLocalURL(in); got != want {
			t.Errorf("isLocalURL(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestEndpointReady(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	live := "http://" + ln.Addr().String() + "/v1"

	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadURL := "http://" + dead.Addr().String() + "/v1"
	dead.Close()

	ap := &AgentPlane{}
	ctx := context.Background()
	cases := []struct {
		name, provider, base, key string
		want                      bool
	}{
		{"vendor endpoint with key", "anthropic", "https://api.anthropic.com", "sk", true},
		{"vendor endpoint without key", "anthropic", "https://api.anthropic.com", "", false},
		{"gateway without key", "openai", "https://llm-gateway.corp.example/v1", "", true},
		{"remote ollama without key", "pi", "http://ollama:11434/v1", "", true},
		{"local endpoint up", "pi", live, "", true},
		{"local endpoint down, even with key", "pi", deadURL, "sk-openai", false},
	}
	for _, c := range cases {
		if got := ap.endpointReady(ctx, c.provider, c.base, c.key); got != c.want {
			t.Errorf("%s: endpointReady = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestDemoRunStreamsAndCompletes(t *testing.T) {
	var evs []protocol.CanonicalEvent
	agent := spec.AgentSpec{Metadata: spec.AgentMetadata{ID: "agt_demo", Name: "hello-bot"}, Runtime: spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"}}
	handoff := &protocol.HandoffContext{Messages: []protocol.CanonicalMessage{{Role: "user", Content: "hi"}}}
	if err := runDemo(context.Background(), "run_1", "thr_1", agent, "Hello", handoff, func(e protocol.CanonicalEvent) { evs = append(evs, e) }); err != nil {
		t.Fatal(err)
	}
	last := evs[len(evs)-1]
	if last.Type != protocol.EventRunCompleted {
		t.Fatalf("last event = %s, want run.completed", last.Type)
	}
	text, _ := last.Payload["finalText"].(string)
	if !strings.Contains(text, `You said: "Hello"`) || !strings.Contains(text, "1 earlier message from you") {
		t.Fatalf("unexpected reply: %q", text)
	}
	for _, e := range evs {
		if e.RunID != "run_1" || e.ThreadID != "thr_1" || e.Harness != spec.HarnessDemo || e.AgentID != "agt_demo" {
			t.Fatalf("event missing ids: %+v", e)
		}
	}
}

func TestDemoRunToleratesNilOnEvent(t *testing.T) {
	agent := spec.AgentSpec{Runtime: spec.RuntimeSpec{Harness: spec.HarnessDemo}}
	if err := runDemo(context.Background(), "r", "t", agent, "hi", nil, nil); err != nil {
		t.Fatal(err)
	}
}
