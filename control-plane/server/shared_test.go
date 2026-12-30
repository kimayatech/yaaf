package server

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
)

type memObjects struct{ m sync.Map }

func (o *memObjects) PutObject(_ context.Context, key string, data []byte) (string, error) {
	o.m.Store(key, append([]byte(nil), data...))
	return key, nil
}

func (o *memObjects) GetObject(_ context.Context, key string) ([]byte, error) {
	v, ok := o.m.Load(key)
	if !ok {
		return nil, os.ErrNotExist
	}
	return v.([]byte), nil
}

func (o *memObjects) DeleteObject(_ context.Context, key string) error {
	o.m.Delete(key)
	return nil
}

// twoInstances share a store, saved state, files and Redis.
func twoInstances(t *testing.T) (a, b *testEnv, onA, onB *heldDriver) {
	t.Helper()
	addr := os.Getenv("YAAF_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set YAAF_TEST_REDIS_ADDR")
	}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	objects, state := &memObjects{}, enterprise.NewMemoryPersistence()
	start := func() (*testEnv, *heldDriver) {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		br := broker.New()
		if _, err := br.AttachRedis(ctx, addr); err != nil {
			t.Fatal(err)
		}
		e, d := heldInstance(t, st, br, objects)
		e.persistIn(state)
		e.srv.Channels.AttachState(state)
		return e, d
	}
	a, onA = start()
	b, onB = start()
	return a, b, onA, onB
}

func (e *testEnv) upload(thread, name, content string) {
	e.t.Helper()
	resp, out := e.do(http.MethodPost, "/v1/threads/"+thread+"/attachments", "", map[string]any{
		"name": name, "contentBase64": base64.StdEncoding.EncodeToString([]byte(content)),
	})
	if resp.StatusCode != http.StatusCreated {
		e.t.Fatalf("upload %s: %d %v", name, resp.StatusCode, out)
	}
}

func (e *testEnv) download(thread, name string) string {
	e.t.Helper()
	resp, err := http.Get(e.ts.URL + "/v1/threads/" + thread + "/artifacts/" + name)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Sprintf("%d", resp.StatusCode)
	}
	return string(b)
}

func TestFilesOnAnyInstance(t *testing.T) {
	a, b, onA, _ := twoInstances(t)
	sp := a.tenantAgent("agt_1", "default")
	tr, err := a.srv.Store.CreateThread("agt_1", "u")
	if err != nil {
		t.Fatal(err)
	}

	// No turn: files go through the snapshot.
	a.upload(tr.ID, "one.txt", "1")
	b.upload(tr.ID, "two.txt", "2")
	a.upload(tr.ID, "one.txt", "1 again")
	for _, e := range []*testEnv{a, b} {
		if x, y := e.download(tr.ID, "one.txt"), e.download(tr.ID, "two.txt"); x != "1 again" || y != "2" {
			t.Fatalf("files: %q %q", x, y)
		}
	}

	// During a turn on A, B passes requests to it.
	run := a.srv.launchRun(tr.ID, sp, "", "hello", "")
	onA.nextStart(t)
	big := strings.Repeat("0123456789abcdef", maxAttachmentBytes/16)
	b.upload(tr.ID, "during.bin", big)
	if got := a.download(tr.ID, "during.bin"); got != big {
		t.Fatalf("A has %d bytes", len(got))
	}
	if got := b.download(tr.ID, "during.bin"); got != big {
		t.Fatalf("B gets %d bytes", len(got))
	}
	if got := b.download(tr.ID, "nothing.txt"); got != "404" {
		t.Fatalf("missing file: %s", got)
	}
	_, out := b.do(http.MethodGet, "/v1/threads/"+tr.ID+"/artifacts", "", nil)
	if n := len(out["artifacts"].([]any)); n < 3 {
		t.Fatalf("B lists %v", out)
	}
	close(onA.finish)
	a.waitStatus(run.ID, "completed")
	if got := b.download(tr.ID, "during.bin"); got != big {
		t.Fatalf("after the turn B gets %d bytes", len(got))
	}
}

// An upload that arrives after the turn's own snapshot must still be saved.
func TestUploadsAtTheEndOfATurnAreKept(t *testing.T) {
	a, b, _, _ := twoInstances(t)
	a.tenantAgent("agt_1", "default")
	tr, err := a.srv.Store.CreateThread("agt_1", "u")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := a.srv.Broker.LockThread(t.Context(), tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	closeFiles, err := a.srv.openThreadFiles(t.Context(), tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	b.upload(tr.ID, "late.txt", "late")
	closeFiles()
	unlock()
	if got := b.download(tr.ID, "late.txt"); got != "late" {
		t.Fatalf("got %q", got)
	}
}

func TestChannelsOnAnyInstance(t *testing.T) {
	a, b, _, _ := twoInstances(t)
	a.tenantAgent("agt_1", "default")
	a.tenantAgent("agt_2", "default")
	slack := map[string]any{"signingSecret": "s", "botToken": "b", "defaultAgentId": "agt_1", "routes": []map[string]any{{"match": "C1", "agentId": "agt_2"}}}
	if resp, out := a.do(http.MethodPost, "/v1/channels/slack/config", "", slack); resp.StatusCode != http.StatusOK {
		t.Fatalf("configure: %d %v", resp.StatusCode, out)
	}
	// B doesn't know yet, and changes the routes.
	if resp, out := b.do(http.MethodPut, "/v1/channels/slack/routes", "", map[string]any{"defaultAgentId": "agt_2", "routes": []any{}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("routes on B: %d %v", resp.StatusCode, out)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	defer func(d time.Duration) { channelRefresh = d }(channelRefresh)
	channelRefresh = 10 * time.Millisecond
	watching := make(chan struct{})
	go func() { a.srv.WatchChannels(ctx); close(watching) }()
	defer func() { cancel(); <-watching }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		sc, _ := a.srv.Channels.Configs()
		if sc.DefaultAgentID == "agt_2" && len(sc.Routes) == 0 && sc.BotToken == "b" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("A still has %+v", sc)
		}
	}
}

func TestEvalsOfDeadInstancesFail(t *testing.T) {
	e, _ := heldEnv(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	e.srv.Governance.SaveEval(enterprise.Eval{ID: "evl_1", TenantID: "default", Status: "running", CreatedAt: time.Now(),
		Cases: []enterprise.EvalCase{{Input: "x"}}, Targets: []enterprise.EvalTarget{{}}})
	if err := p.SaveState(stateActiveRun, "evl_1", []byte(`{"instance":"inst_other"}`)); err != nil {
		t.Fatal(err)
	}
	e.srv.RecoverRuns(t.Context(), false)
	if ev, _ := e.srv.Governance.GetEval("evl_1"); ev.Status != "failed" || ev.Error != errEvalInterrupted || ev.CompletedAt == nil {
		t.Fatalf("eval: %+v", ev)
	}
}

func TestShutdownEndsEvals(t *testing.T) {
	e, d := heldEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	e.tenantAgent("agt_1", "default")
	var cases []map[string]any
	for i := range 2 * evalConcurrency {
		cases = append(cases, map[string]any{"input": fmt.Sprint(i)})
	}
	resp, out := e.do(http.MethodPost, "/v1/evals", "", map[string]any{"agentId": "agt_1", "cases": cases})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start: %d %v", resp.StatusCode, out)
	}
	d.nextStart(t)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	e.srv.Drain(ctx)
	ev, _ := e.srv.Governance.GetEval(out["id"].(string))
	if ev.Status != "failed" || ev.Error != errEvalInterrupted || len(ev.Results) > evalConcurrency+1 {
		t.Fatalf("eval after the shutdown: %s %q, %d results", ev.Status, ev.Error, len(ev.Results))
	}
}
