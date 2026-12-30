package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

func (e *testEnv) newAgent(t *testing.T, name string) string {
	t.Helper()
	resp, out := e.do(http.MethodPost, "/v1/agents", "", agentBody(name))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("agent: %d %v", resp.StatusCode, out)
	}
	return out["id"].(string)
}

func (e *testEnv) endUserToken(t *testing.T, user string, agents ...string) string {
	t.Helper()
	resp, out := e.do(http.MethodPost, "/v1/auth/end-user-token", "", map[string]any{"endUserId": user, "agentIds": agents, "environment": "dev"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mint: %d %v", resp.StatusCode, out)
	}
	return "Bearer " + out["token"].(string)
}

func (e *testEnv) newThread(t *testing.T, agent, auth string) string {
	t.Helper()
	resp, out := e.do(http.MethodPost, "/v1/threads", "", map[string]any{"agentId": agent}, "Authorization", auth)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("thread: %d %v", resp.StatusCode, out)
	}
	return out["id"].(string)
}

func TestSameMessageStartsOneRun(t *testing.T) {
	e := newTestEnvWithRuns(t)
	agent := e.newAgent(t, "a")
	auth := e.endUserToken(t, "u", agent)
	one, two := e.newThread(t, agent, auth), e.newThread(t, agent, auth)
	send := func(thread, id string) string {
		resp, out := e.do(http.MethodPost, "/v1/threads/"+thread+"/messages", "", map[string]any{"content": "hi", "messageId": id}, "Authorization", auth)
		if resp.StatusCode != http.StatusAccepted {
			t.Errorf("send: %d %v", resp.StatusCode, out)
			return ""
		}
		return out["runId"].(string)
	}
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() { defer wg.Done(); ids[i] = send(one, "m1") }()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("one message started several runs: %v", ids)
		}
	}
	other, elsewhere := send(one, "m2"), send(two, "m1")
	if other == ids[0] || elsewhere == ids[0] {
		t.Fatal("another message got the first one's run")
	}
	waitRuns(e, ids[0], other, elsewhere)
	started := 0
	for _, ev := range e.srv.Store.ListEvents(one, 0) {
		if ev.Type == protocol.EventRunStarted && ev.RunID == ids[0] {
			started++
			if ev.Payload["messageId"] != "m1" {
				t.Fatalf("run.started has no messageId: %v", ev.Payload)
			}
		}
	}
	if started != 1 {
		t.Fatalf("the run started %d times", started)
	}
	resp, _ := e.do(http.MethodPost, "/v1/threads/"+one+"/messages", "", map[string]any{"content": "hi", "messageId": strings.Repeat("x", 129)}, "Authorization", auth)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("long messageId: %d", resp.StatusCode)
	}
}

func TestMessageClaimAcrossInstances(t *testing.T) {
	a, b, _, _ := twoInstances(t)
	sp := a.tenantAgent("agt_1", "default")
	tr, err := a.srv.Store.CreateThread("agt_1", "u")
	if err != nil {
		t.Fatal(err)
	}
	id := messageRunID(tr.ID, "m1")
	if _, taken, err := a.srv.claimMessageRun(id); taken || err != nil {
		t.Fatalf("the first claim lost: %v", err)
	}
	if _, taken, err := b.srv.claimMessageRun(id); taken || err == nil {
		t.Fatalf("both instances got the message: %v %v", taken, err)
	}
	a.srv.launchRunCtx(withChatMessage(context.Background(), chatMessage{RunID: id}), tr.ID, sp, "hi", "", false)
	if run, taken, err := b.srv.claimMessageRun(id); err != nil || !taken || run.ID != id || run.Harness == "" {
		t.Fatalf("the run it started: %+v %v %v", run, taken, err)
	}
}

// A refused message leaves no claim, or it could not be sent once the user may run again.
func TestRefusedMessageCanBeSentLater(t *testing.T) {
	e := newTestEnvWithRuns(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	agent := e.newAgent(t, "a")
	auth := e.endUserToken(t, "u", agent)
	path := "/v1/threads/" + e.newThread(t, agent, auth) + "/messages"
	body := map[string]any{"content": "hi", "messageId": "m1"}
	e.srv.life.mu.Lock()
	e.srv.life.draining = true
	e.srv.life.mu.Unlock()
	if resp, _ := e.do(http.MethodPost, path, "", body, "Authorization", auth); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("while restarting: %d", resp.StatusCode)
	}
	if left, _ := p.ListState(stateActiveRun); len(left) != 0 {
		t.Fatalf("the refused message is still claimed: %v", left)
	}
	e.srv.life.mu.Lock()
	e.srv.life.draining = false
	e.srv.life.mu.Unlock()
	resp, out := e.do(http.MethodPost, path, "", body, "Authorization", auth)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("later: %d %v", resp.StatusCode, out)
	}
	waitRuns(e, out["runId"].(string))
}

// flakyState fails chosen calls, before or after they took effect.
type flakyState struct {
	*enterprise.MemoryPersistence
	mu    sync.Mutex
	fails map[string]bool // "create active_run after", used once each
}

func (f *flakyState) fail(call string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.fails[call] {
		return nil
	}
	delete(f.fails, call)
	return errors.New("connection reset")
}

func (f *flakyState) CreateState(kind, id string, data []byte) (bool, error) {
	if err := f.fail("create " + kind + " before"); err != nil {
		return false, err
	}
	created, err := f.MemoryPersistence.CreateState(kind, id, data)
	if lost := f.fail("create " + kind + " after"); lost != nil {
		return false, lost
	}
	return created, err
}

func (f *flakyState) GetState(kind, id string) ([]byte, bool, error) {
	if err := f.fail("get " + kind); err != nil {
		return nil, false, err
	}
	return f.MemoryPersistence.GetState(kind, id)
}

// A message that gets a 503 because the database failed must run when it is sent again.
func TestMessageSurvivesDatabaseErrors(t *testing.T) {
	for _, fault := range []string{"create " + stateActiveRun + " before", "create " + stateActiveRun + " after"} {
		t.Run(fault, func(t *testing.T) {
			e := newTestEnvWithRuns(t)
			p := &flakyState{MemoryPersistence: enterprise.NewMemoryPersistence()}
			e.persistIn(p)
			agent := e.newAgent(t, "a")
			auth := e.endUserToken(t, "u", agent)
			thread := e.newThread(t, agent, auth)
			send := func() (int, map[string]any) {
				resp, out := e.do(http.MethodPost, "/v1/threads/"+thread+"/messages", "", map[string]any{"content": "hi", "messageId": "m1"}, "Authorization", auth)
				return resp.StatusCode, out
			}
			p.mu.Lock()
			p.fails = map[string]bool{fault: true}
			p.mu.Unlock()
			if code, out := send(); code != http.StatusServiceUnavailable {
				t.Fatalf("during the outage: %d %v", code, out)
			}
			code, out := send()
			if code != http.StatusAccepted {
				t.Fatalf("after it: %d %v", code, out)
			}
			waitRuns(e, out["runId"].(string))
			if n := e.countEvents(thread, protocol.EventRunStarted); n != 1 {
				t.Fatalf("the message ran %d times", n)
			}
		})
	}

	// The claim worked, but whether the run exists could not be read.
	e := newTestEnvWithRuns(t)
	p := &flakyState{MemoryPersistence: enterprise.NewMemoryPersistence(), fails: map[string]bool{"get " + enterprise.StateRun: true}}
	e.persistIn(p)
	if _, _, err := e.srv.claimMessageRun("run_1"); err == nil {
		t.Fatal("no error")
	}
	if _, taken, err := e.srv.claimMessageRun("run_1"); taken || err != nil {
		t.Fatalf("the next try: %v %v", taken, err)
	}
}

// An instance that dies right after it took a message must not keep it.
func TestClaimedMessageOfDeadInstance(t *testing.T) {
	e := newTestEnvWithRuns(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	sp := e.tenantAgent("agt_1", defaultTenant)
	tr, err := e.srv.Store.CreateThread("agt_1", "u")
	if err != nil {
		t.Fatal(err)
	}
	claimAndDie := func(id string, recorded bool) {
		t.Helper()
		e.srv.life.instance = "inst_dead"
		if _, taken, err := e.srv.claimMessageRun(id); taken || err != nil {
			t.Fatal(taken, err)
		}
		if recorded {
			rec := newRunRecord(id, tr.ID, store.EndUser{ID: "u"}, sp, "hi")
			e.srv.putRun(&rec)
		}
		e.srv.life.instance = "inst_next"
		if _, taken, err := e.srv.claimMessageRun(id); !recorded && (taken || err == nil) {
			t.Fatal("took a message that another instance is starting")
		}
		e.srv.failLostRuns(p, func(inst string) bool { return inst == "inst_dead" })
	}
	claimAndDie("run_1", true)
	if got, _ := e.srv.getRun("run_1"); got.Status != "failed" {
		t.Fatalf("the message's run is %q", got.Status)
	}
	if n := e.countEvents(tr.ID, protocol.EventRunFailed); n != 1 {
		t.Fatalf("the thread has %d failures, want 1", n)
	}
	claimAndDie("run_2", false)
	if _, taken, err := e.srv.claimMessageRun("run_2"); taken || err != nil {
		t.Fatalf("the message can't be sent again: %v %v", taken, err)
	}
}

func TestAcceptedMessageStaysAcceptedAfterArchive(t *testing.T) {
	e := newTestEnvWithRuns(t)
	agent := e.newAgent(t, "a")
	auth := e.endUserToken(t, "u", agent)
	thread := e.newThread(t, agent, auth)
	send := func(id string) (int, any) {
		resp, out := e.do(http.MethodPost, "/v1/threads/"+thread+"/messages", "", map[string]any{"content": "hi", "messageId": id}, "Authorization", auth)
		return resp.StatusCode, out["runId"]
	}
	code, run := send("m1")
	if code != http.StatusAccepted {
		t.Fatalf("send: %d", code)
	}
	waitRuns(e, run.(string))
	if _, err := e.srv.Store.SetArchived(agent, true); err != nil {
		t.Fatal(err)
	}
	if code, again := send("m1"); code != http.StatusAccepted || again != run {
		t.Fatalf("same message: %d %v, want 202 %v", code, again, run)
	}
	if code, _ := send("m2"); code != http.StatusConflict {
		t.Fatalf("new message: %d, want 409", code)
	}
}

// Threads that another agent or a schedule started carry their prompts, not the user's.
func TestEndUserListLeavesOutInternalThreads(t *testing.T) {
	e := newTestEnvWithRuns(t)
	parent, helper := e.newAgent(t, "parent"), e.newAgent(t, "helper")
	ann := e.endUserToken(t, "ann", parent, helper)
	mine := e.newThread(t, helper, ann)
	if _, err := e.srv.Store.PromoteAgent(helper, "prod", 1); err != nil {
		t.Fatal(err)
	}
	res, err := e.srv.DelegateToAgent(context.Background(), mcpproxy.DelegationRequest{
		ParentThreadID: e.newThread(t, parent, e.endUserToken(t, "bob", parent)), ParentAgentID: parent, TargetAgentID: helper,
		EndUserID: "ann", TenantID: defaultTenant, Prompt: "private instructions",
	})
	if err == nil {
		if tr, ok := e.srv.Store.GetThread(res.ChildThreadID); !ok || tr.EndUserID != "ann" {
			t.Fatalf("child thread: %+v", tr)
		}
	}
	all := 0
	for _, tr := range e.srv.Store.ListThreads() {
		if tr.EndUserID == "ann" {
			all++
		}
	}
	if all != 2 {
		t.Fatalf("ann has %d threads, want hers and the delegated one (%v)", all, err)
	}
	_, out := e.do(http.MethodGet, "/v1/threads", "", nil, "Authorization", ann)
	ths := out["threads"].([]any)
	if len(ths) != 1 || ths[0].(map[string]any)["id"] != mine {
		t.Fatalf("threads: %v", ths)
	}
}

func TestEndUserListsOnlyOwnThreads(t *testing.T) {
	e := newTestEnvWithRuns(t)
	a, b := e.newAgent(t, "a"), e.newAgent(t, "b")
	ann, annB, bob := e.endUserToken(t, "ann", a), e.endUserToken(t, "ann", b), e.endUserToken(t, "bob", a)
	mine := e.newThread(t, a, ann)
	onB := e.newThread(t, b, annB)
	e.newThread(t, a, bob)
	e.newThread(t, a, e.endUserToken(t, "annabel", a))
	for _, prompt := range []string{"first", "second"} {
		e.srv.Store.AppendEvent(protocol.CanonicalEvent{ThreadID: mine, Type: protocol.EventRunStarted, Payload: map[string]any{"prompt": prompt}})
	}
	list := func(query, auth string) (ids []string, raw []any) {
		resp, out := e.do(http.MethodGet, "/v1/threads"+query, "", nil, "Authorization", auth)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list: %d %v", resp.StatusCode, out)
		}
		raw = out["threads"].([]any)
		for _, th := range raw {
			ids = append(ids, th.(map[string]any)["id"].(string))
		}
		return ids, raw
	}
	ids, raw := list("", ann)
	if len(ids) != 1 || ids[0] != mine || raw[0].(map[string]any)["firstMessage"] != "first" {
		t.Fatalf("ann on a: %v", raw)
	}
	if ids, _ := list("?agentId="+b, ann); len(ids) != 0 {
		t.Fatalf("a token for one agent listed another's threads: %v", ids)
	}
	if ids, _ := list("?endUserId=bob", ann); len(ids) != 1 || ids[0] != mine {
		t.Fatalf("a filter widened the list: %v", ids)
	}
	if ids, _ := list("", annB); len(ids) != 1 || ids[0] != onB {
		t.Fatalf("ann on b: %v", ids)
	}
	resp, out := e.do(http.MethodGet, "/v1/threads", "", nil, "Authorization", "Bearer a.b.c")
	if resp.StatusCode != http.StatusUnauthorized || out["code"] != codeTokenInvalid {
		t.Fatalf("bad token: %d %v", resp.StatusCode, out)
	}
}

// A token without agents is the default workspace's: the same user id elsewhere is
// someone else.
func TestEndUserListStaysInWorkspace(t *testing.T) {
	e := newTestEnvWithRuns(t)
	e.tenantAgent("agt_here", defaultTenant)
	e.tenantAgent("agt_there", "org_other")
	for _, id := range []string{"agt_here", "agt_there"} {
		if _, err := e.srv.Store.CreateThread(id, "ann"); err != nil {
			t.Fatal(err)
		}
	}
	_, out := e.do(http.MethodGet, "/v1/threads", "", nil, "Authorization", e.endUserToken(t, "ann"))
	ths, _ := out["threads"].([]any)
	if len(ths) != 1 || ths[0].(map[string]any)["agentId"] != "agt_here" {
		t.Fatalf("threads: %v", out)
	}
}

func TestOfferAppActions(t *testing.T) {
	stored := []spec.AppActionSpec{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	names := func(ctx context.Context) string {
		sp := spec.AgentSpec{Tools: spec.ToolsSpec{AppActions: stored}}
		offerAppActions(ctx, &sp)
		var out []string
		for _, a := range sp.Tools.AppActions {
			out = append(out, a.Name)
		}
		return strings.Join(out, ",")
	}
	if got := names(context.Background()); got != "" {
		t.Fatalf("a turn without an app was offered %q", got)
	}
	if got := names(withChatMessage(context.Background(), chatMessage{AppActions: []string{"c", "unknown", "b"}})); got != "b,c" {
		t.Fatalf("offered %q", got)
	}
	if stored[0].Name != "a" || stored[1].Name != "b" {
		t.Fatalf("the stored spec changed: %v", stored)
	}
}

func TestActionResultEndpoint(t *testing.T) {
	e := newTestEnvWithRuns(t)
	agent := e.newAgent(t, "a")
	ann, bob := e.endUserToken(t, "ann", agent), e.endUserToken(t, "bob", agent)
	thread := e.newThread(t, agent, ann)
	e.srv.runsMu.Lock()
	e.srv.runs["run_1"] = &RunRecord{ID: "run_1", ThreadID: thread, AgentID: agent, TenantID: defaultTenant, EndUserID: "ann", Status: "running"}
	e.srv.runsMu.Unlock()
	got := make(chan protocol.ActionResult, 1)
	go func() {
		res, _ := e.srv.Broker.RequestAction(context.Background(), "run_1", "act_1", "app:x", nil)
		got <- res
	}()
	time.Sleep(50 * time.Millisecond)
	post := func(call, auth string, body any) (int, map[string]any) {
		resp, out := e.do(http.MethodPost, "/v1/runs/run_1/actions/"+call, "", body, "Authorization", auth)
		return resp.StatusCode, out
	}
	if code, _ := post("act_1", bob, map[string]any{"output": "x"}); code < 400 {
		t.Fatalf("another user answered: %d", code)
	}
	if code, _ := post("act_1", ann, map[string]any{"output": strings.Repeat("x", maxActionResult)}); code != http.StatusBadRequest {
		t.Fatalf("huge result: %d", code)
	}
	if code, out := post("act_1", ann, map[string]any{"output": map[string]any{"ok": true}}); code != http.StatusOK {
		t.Fatalf("answer: %d %v", code, out)
	}
	if res := <-got; res.IsError || res.Output.(map[string]any)["ok"] != true {
		t.Fatalf("result: %v", res)
	}
	if code, out := post("act_1", ann, map[string]any{}); code != http.StatusConflict || out["code"] != codeActionAnswered {
		t.Fatalf("second answer: %d %v", code, out)
	}
}

// gatedWriter is a client that reads nothing until its gate opens.
type gatedWriter struct {
	header http.Header
	gate   chan struct{}
	lines  chan string
}

func (w *gatedWriter) Header() http.Header { return w.header }
func (w *gatedWriter) WriteHeader(int)     {}
func (w *gatedWriter) Flush()              {}
func (w *gatedWriter) Write(b []byte) (int, error) {
	if strings.Contains(string(b), `"seq"`) {
		<-w.gate
	}
	w.lines <- string(b)
	return len(b), nil
}

// A burst larger than a subscriber's buffer reaches a slow stream completely and in order.
func TestStreamSendsDroppedEvents(t *testing.T) {
	e := newTestEnvWithRuns(t)
	agent := e.newAgent(t, "a")
	thread := e.newThread(t, agent, e.endUserToken(t, "u", agent))
	const n = 300
	w := &gatedWriter{header: http.Header{}, gate: make(chan struct{}), lines: make(chan string, 10*n)}
	add := func() {
		e.srv.Broker.Publish(e.srv.Store.AppendEvent(protocol.CanonicalEvent{ThreadID: thread, RunID: "r", Type: protocol.EventMessageDelta}))
	}
	add()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/v1/threads/"+thread+"/stream", nil)
	go e.srv.handleThreadStream(w, req, thread)
	time.Sleep(50 * time.Millisecond) // it is now stuck on the first event
	for range n - 1 {
		add()
	}
	close(w.gate)
	var last int64
	for got := 0; got < n; {
		select {
		case <-ctx.Done():
			t.Fatalf("only %d of %d events came", got, n)
		case text := <-w.lines:
			for _, line := range strings.Split(text, "\n") {
				var ev protocol.CanonicalEvent
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok || json.Unmarshal([]byte(data), &ev) != nil || ev.Seq == 0 {
					continue
				}
				if last != 0 && ev.Seq != last+1 {
					t.Fatalf("after event %d came %d", last, ev.Seq)
				}
				last = ev.Seq
				got++
			}
		}
	}
}

func TestErrorCodesAndRetryAfterForApps(t *testing.T) {
	e := newTestEnvWithRuns(t)
	agent := e.newAgent(t, "a")
	resp, out := e.do(http.MethodPost, "/v1/auth/end-user-token", "", map[string]any{"endUserId": "u", "agentIds": []string{agent}})
	if resp.StatusCode != http.StatusOK {
		t.Fatal(out)
	}
	prod := "Bearer " + out["token"].(string)
	thread := e.newThread(t, agent, prod)
	resp, out = e.do(http.MethodPost, "/v1/threads/"+thread+"/messages", "", map[string]any{"content": "hi"}, "Authorization", prod, "Origin", "https://app.example")
	if resp.StatusCode != http.StatusConflict || out["code"] != codeNotDeployed {
		t.Fatalf("not in prod: %d %v", resp.StatusCode, out)
	}
	if h := resp.Header.Get("Access-Control-Expose-Headers"); !strings.Contains(h, "Retry-After") {
		t.Fatalf("a page can't read Retry-After: %q", h)
	}
}
