package mcpproxy

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// slowApp answers an app action when answer closes.
type slowApp struct{ answer chan struct{} }

func (a slowApp) RequestApproval(context.Context, string, string, string, map[string]any) (bool, string, error) {
	return true, "", nil
}

func (a slowApp) RequestAction(ctx context.Context, _, _, _ string, _ map[string]any) (protocol.ActionResult, error) {
	select {
	case <-a.answer:
		return protocol.ActionResult{Output: "opened"}, nil
	case <-ctx.Done():
		return protocol.ActionResult{}, ctx.Err()
	}
}

func actionSession(events chan<- protocol.CanonicalEvent) *SessionContext {
	var a spec.AgentSpec
	a.Tools.AppActions = []spec.AppActionSpec{{Name: "open"}}
	return &SessionContext{RunID: "run_1", ThreadID: "thr_1", Agent: a, Emit: func(ev protocol.CanonicalEvent) { events <- ev }}
}

func callOpen(t *testing.T, ctx context.Context, url, token string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"app__open"}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return http.DefaultClient.Do(req)
}

// HTTP clients give up on a response that stays silent, so a call that waits for a
// person or an app must send something, and the result must still be plain JSON.
func TestLongCallKeepsConnectionAlive(t *testing.T) {
	defer func(d time.Duration) { keepAliveEvery = d }(keepAliveEvery)
	keepAliveEvery = 10 * time.Millisecond
	app := slowApp{make(chan struct{})}
	p := New(nil, nil, app)
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()
	token := p.RegisterSession(actionSession(make(chan protocol.CanonicalEvent, 8)))

	resp, err := callOpen(t, context.Background(), srv.URL, token) // returns with the headers
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := bufio.NewReader(resp.Body)
	if b, err := body.ReadByte(); err != nil || b != ' ' {
		t.Fatalf("while waiting: %q %v", b, err)
	}
	close(app.answer)
	var out struct {
		ID     int            `json:"id"`
		Result map[string]any `json:"result"`
	}
	if err := json.NewDecoder(body).Decode(&out); err != nil || out.ID != 7 || out.Result == nil {
		t.Fatalf("result: %+v %v", out, err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
}

// net/http contains a panic in a handler; a goroutine that goes on writing would not.
func TestKeepAliveStopsWhenTheCallPanics(t *testing.T) {
	defer func(d time.Duration) { keepAliveEvery = d }(keepAliveEvery)
	keepAliveEvery = 5 * time.Millisecond
	p := New(nil, nil, panickyApp{})
	srv := httptest.NewUnstartedServer(p.Handler())
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.Start()
	defer srv.Close()
	token := p.RegisterSession(actionSession(make(chan protocol.CanonicalEvent, 8)))
	if resp, err := callOpen(t, context.Background(), srv.URL, token); err == nil {
		resp.Body.Close()
	}
	time.Sleep(50 * time.Millisecond)
}

type panickyApp struct{ slowApp }

func (panickyApp) RequestAction(context.Context, string, string, string, map[string]any) (protocol.ActionResult, error) {
	panic("a bug")
}

func TestActionEndsWhenTheWorkerGivesUp(t *testing.T) {
	events := make(chan protocol.CanonicalEvent, 8)
	p := New(nil, nil, slowApp{make(chan struct{})})
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()
	token := p.RegisterSession(actionSession(events))
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-events // action_required
		cancel()
	}()
	if resp, err := callOpen(t, ctx, srv.URL, token); err == nil {
		resp.Body.Close()
	}
	select {
	case ev := <-events:
		if ev.Type != protocol.EventActionResolved || ev.Payload["isError"] != true || ev.Payload["reason"] == "" {
			t.Fatalf("got %s %v", ev.Type, ev.Payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the app still shows the action as waiting")
	}
}

// The workspace can rename a server to "app" after the agent was checked.
func TestAppActionHidesServerToolOfSameName(t *testing.T) {
	remote, _ := fakeMCPServer(t) // has the tool "echo"
	sc := sessionWithServer(remote.URL, "")
	sc.Agent.Tools.MCPServers[0].Name = spec.AppServerName
	sc.Agent.Tools.MCPServers[0].Auth = spec.MCPAuthSpec{}
	sc.Agent.Tools.AppActions = []spec.AppActionSpec{{Name: "echo", Description: "the app's"}}
	p := New(nil, nil, slowApp{})
	tools, err := p.listTools(context.Background(), sc)
	if err != nil || len(tools) != 1 || tools[0].Description != "the app's" {
		t.Fatalf("tools: %+v %v", tools, err)
	}
}
