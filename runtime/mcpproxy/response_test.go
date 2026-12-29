package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A server that only answers clients that accept an event stream, sends a
// notification first and keeps the stream open after the response.
func TestRemoteToolsOverEventStream(t *testing.T) {
	done := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			http.Error(w, "not acceptable", http.StatusNotAcceptable)
			return
		}
		var req jsonRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		io.WriteString(w, ": hello\r\n\r\nevent: message\r\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\r\n\r\n")
		if req.Method == "tools/list" {
			io.WriteString(w, "event: message\r\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\r\ndata: \"result\":{\"tools\":[{\"name\":\"echo\"}]}}\r\n\r\n")
		} else {
			io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n\n")
		}
		w.(http.Flusher).Flush()
		select {
		case <-done:
		case <-r.Context().Done():
		}
	}))
	defer remote.Close()
	defer close(done)

	p := New(nil, nil, nil)
	p.SetSecretBroker(fakeSecrets{"k": "v"})
	sc := sessionWithServer(remote.URL, "k")
	tools, err := p.listTools(context.Background(), sc)
	if err != nil || len(tools) != 1 || tools[0].Name != "ext__echo" {
		t.Fatalf("tools = %v, err = %v", tools, err)
	}
	res, err := p.callTool(context.Background(), sc, "ext__echo", nil)
	if got, _ := json.Marshal(res); err != nil || !strings.Contains(string(got), `"text":"ok"`) {
		t.Fatalf("result = %s, err = %v", got, err)
	}
}

func TestReadRPCResponseErrors(t *testing.T) {
	read := func(contentType, body string, limit int64) ([]byte, error) {
		return ReadRPCResponse(&http.Response{
			Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body)),
		}, limit)
	}
	if _, err := read("text/event-stream", "data: {\"method\":\"ping\",\"id\":1}\n\n", 0); err == nil {
		t.Error("a stream without a response was accepted")
	}
	for _, ct := range []string{"application/json", "text/event-stream"} {
		if _, err := read(ct, "data: "+strings.Repeat("x", 100), 50); !errors.Is(err, errResponseTooLarge) {
			t.Errorf("%s over the limit: %v", ct, err)
		}
	}
	if got, err := read("application/json", "{}", 2); err != nil || string(got) != "{}" {
		t.Errorf("a body of exactly the limit: %q, %v", got, err)
	}
}
