package mcpproxy

import (
	"compress/gzip"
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
	if _, err := read("text/event-stream", "data: {\"method\":\"ping\",\"id\":1}\n\n", 100); err == nil {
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

// The limits hold for what a compressed answer unpacks to.
func TestRemoteAnswersAreLimited(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		defer z.Close()
		io.WriteString(z, `{"jsonrpc":"2.0","id":1,"result":{}}`)
		pad := strings.Repeat(" ", 1<<20)
		for range 17 {
			io.WriteString(z, pad)
		}
	}))
	defer remote.Close()
	p := New(nil, nil, nil)
	sc := sessionWithServer(remote.URL, "")
	srv := sc.Agent.Tools.MCPServers[0]
	if _, err := p.fetchRemoteTools(context.Background(), sc, srv, ""); !errors.Is(err, errResponseTooLarge) {
		t.Errorf("tools/list: %v", err)
	}
	if _, err := p.callRemoteTool(context.Background(), sc, srv, "echo", nil, ""); !errors.Is(err, errResponseTooLarge) {
		t.Errorf("tools/call: %v", err)
	}
}

func TestReadRPCResponseAfterBrokenConnection(t *testing.T) {
	read := func(body string) error {
		_, err := ReadRPCResponse(&http.Response{
			Header: http.Header{"Content-Type": {"application/json"}},
			Body:   io.NopCloser(io.MultiReader(strings.NewReader(body), brokenReader{})),
		}, 100)
		return err
	}
	if err := read(`{"result":{}}`); err != nil {
		t.Errorf("a whole answer was refused: %v", err)
	}
	if err := read(`{"result":`); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("half an answer: %v", err)
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
