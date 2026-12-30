package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// collector records the spans it is sent, and answers with status and body.
type collector struct {
	*httptest.Server
	mu     sync.Mutex
	paths  []string
	keys   []string
	spans  []otlpSpan
	status []int // answers for the next requests; then 200
	body   string
}

func newCollector(t *testing.T) *collector {
	c := &collector{body: "{}"}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var doc struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []otlpSpan `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.paths, c.keys = append(c.paths, r.URL.Path), append(c.keys, r.Header.Get("X-Api-Key"))
		if len(c.status) > 0 {
			code := c.status[0]
			c.status = c.status[1:]
			w.WriteHeader(code)
			return
		}
		if json.Unmarshal(b, &doc) == nil {
			for _, rs := range doc.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					c.spans = append(c.spans, ss.Spans...)
				}
			}
		}
		_, _ = io.WriteString(w, c.body)
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *collector) got() []otlpSpan {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]otlpSpan(nil), c.spans...)
}

func (c *collector) waitFor(t *testing.T, n int) []otlpSpan {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if s := c.got(); len(s) >= n {
			return s
		}
	}
	t.Fatalf("%d spans arrived, want %d", len(c.got()), n)
	return nil
}

func attr(sp otlpSpan, key string) any {
	for _, a := range sp.Attributes {
		if a.Key == key {
			for _, v := range a.Value {
				return v
			}
		}
	}
	return nil
}

func twoTenants(e *testEnv) {
	g := e.srv.Governance
	g.SetEnforceAuth(true)
	g.RegisterAPIKey("root", enterprise.Principal{Subject: "root", Role: enterprise.RoleAdmin})
	for _, t := range []string{"acme", "globex"} {
		g.RegisterAPIKey(t+"-dev", enterprise.Principal{TenantID: t, Subject: "dev@" + t, Role: enterprise.RoleDeveloper})
		g.RegisterAPIKey(t+"-admin", enterprise.Principal{TenantID: t, Subject: "admin@" + t, Role: enterprise.RoleAdmin})
	}
}

func (e *testEnv) must(want int, method, path, key string, body any, hdr ...string) map[string]any {
	e.t.Helper()
	resp, out := e.do(method, path, key, body, hdr...)
	if resp.StatusCode != want {
		e.t.Fatalf("%s %s: %d %v, want %d", method, path, resp.StatusCode, out, want)
	}
	return out
}

func TestTraceExportGoesToTheRunsOwnWorkspace(t *testing.T) {
	e := newTestEnvWithDemo(t)
	twoTenants(e)
	e.srv.AllowPrivateWebhooks = true
	acme, globex := newCollector(t), newCollector(t)
	e.must(200, "PUT", "/v1/trace-export", "acme-admin", map[string]any{"endpoint": acme.URL, "headers": map[string]string{"x-api-key": "acme-key"}})
	e.must(200, "PUT", "/v1/trace-export", "globex-admin", map[string]any{"endpoint": globex.URL + "/otlp/v1/traces", "redact": true})

	run := func(tenant string) string {
		a := e.must(201, "POST", "/v1/agents", tenant+"-admin", demoAgent(tenant+" agent"))
		return e.must(202, "POST", "/v1/agents/"+a["id"].(string)+"/runs", tenant+"-admin", map[string]any{"prompt": "hi", "endUserId": "user-1"})["id"].(string)
	}
	acmeRun, globexRun := run("acme"), run("globex")
	for _, c := range []struct {
		*collector
		run, tenant, path, key string
		user                   any
	}{
		{acme, acmeRun, "acme", "/v1/traces", "acme-key", "user-1"},
		{globex, globexRun, "globex", "/otlp/v1/traces", "", nil},
	} {
		spans := c.waitFor(t, 2) // the run and its tool call
		if spans[0].Name != "invoke_agent "+c.tenant+" agent" || spans[1].ParentSpanID != spans[0].SpanID {
			t.Errorf("%s: %+v", c.tenant, spans)
		}
		for _, sp := range spans {
			if sp.ParentSpanID == "" && (attr(sp, "yaaf.run.id") != c.run || attr(sp, "yaaf.tenant.id") != c.tenant || attr(sp, "yaaf.end_user.id") != c.user) {
				t.Errorf("%s got %+v", c.tenant, sp)
			}
		}
		if c.paths[0] != c.path || c.keys[0] != c.key {
			t.Errorf("%s: path %q, key %q", c.tenant, c.paths[0], c.keys[0])
		}
	}

	// Paused, then removed: nothing more is sent. The other workspace isn't affected.
	e.must(200, "PUT", "/v1/trace-export", "acme-admin", map[string]any{"enabled": false})
	waitRuns(e, run("acme"))
	e.must(204, "DELETE", "/v1/trace-export", "acme-admin", nil)
	waitRuns(e, run("acme"))
	n := len(globex.got())
	run("globex")
	globex.waitFor(t, n+2)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.srv.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(acme.got()); got != 2 {
		t.Errorf("%d spans after pausing, want the 2 from before", got)
	}
}

func TestTraceExportSettings(t *testing.T) {
	e := newTestEnv(t)
	twoTenants(e)
	const path = "/v1/trace-export"
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		e.must(403, method, path, "acme-dev", map[string]any{})
		e.must(401, method, path, "", map[string]any{})
	}
	e.must(403, "POST", path+"/test", "acme-dev", nil)
	if out := e.must(200, "GET", path, "acme-admin", nil); out["traceExport"] != nil {
		t.Fatalf("before setup: %v", out)
	}
	e.must(404, "POST", path+"/test", "acme-admin", nil)

	for _, endpoint := range []string{"", "nonsense", "ftp://otel.example.com", "http://otel.example.com", "https://localhost:4318", "https://10.0.0.5", "https://169.254.169.254", "https://metadata.google.internal", "https://u:p@otel.example.com"} {
		e.must(400, "PUT", path, "acme-admin", map[string]any{"endpoint": endpoint})
	}
	for name, h := range map[string]map[string]string{
		"newline": {"X-Key": "a\r\nX-Other: b"}, "name": {"X Key": "v"}, "empty": {"X-Key": ""},
		"reserved": {"content-type": "text/plain"}, "host": {"Host": "x"}, "twice": {"X-Key": "a", "x-key": "b"},
		"large": {"X-Key": strings.Repeat("a", maxTraceHeaderBytes)},
	} {
		if resp, out := e.do("PUT", path, "acme-admin", map[string]any{"endpoint": "https://otel.example.com", "headers": h}); resp.StatusCode != 400 {
			t.Errorf("%s: %d %v", name, resp.StatusCode, out)
		}
	}

	set := func(body map[string]any) map[string]any {
		t.Helper()
		return e.must(200, "PUT", path, "acme-admin", body)["traceExport"].(map[string]any)
	}
	v := set(map[string]any{"endpoint": "https://otel.example.com/api?token=hush", "headers": map[string]string{"authorization": "Bearer s3cret"}})
	if v["endpoint"] != "https://otel.example.com/api/v1/traces?token=hush" || v["enabled"] != true || v["redact"] != false {
		t.Errorf("saved %v", v)
	}
	// The value can't be read back, and nobody else sees the settings.
	raw, _ := json.Marshal([]any{v, e.must(200, "GET", path, "acme-admin", nil)})
	if strings.Contains(string(raw), "s3cret") || !strings.Contains(string(raw), "Authorization") {
		t.Errorf("view %s", raw)
	}
	for _, key := range []string{"globex-admin", "root"} {
		if out := e.must(200, "GET", path, key, nil); out["traceExport"] != nil {
			t.Errorf("%s sees %v", key, out)
		}
	}
	if secrets, _ := json.Marshal(e.must(200, "GET", "/v1/secrets", "root", nil)); strings.Contains(string(secrets), "__otel") {
		t.Errorf("listed among the secrets: %s", secrets)
	}
	audit, _ := e.srv.Governance.QueryAudit(enterprise.AuditQuery{})
	if raw, _ := json.Marshal(audit); strings.Contains(string(raw), "hush") || strings.Contains(string(raw), "s3cret") || !strings.Contains(string(raw), "trace_export.updated") {
		t.Errorf("audit log: %s", raw)
	}

	// Saved headers stay with their host.
	if v = set(map[string]any{"endpoint": "https://otel.example.com/other", "redact": true}); len(v["headerNames"].([]any)) != 1 {
		t.Errorf("headers were dropped: %v", v)
	}
	e.must(400, "PUT", path, "acme-admin", map[string]any{"endpoint": "https://elsewhere.example.com"})
	if v = set(map[string]any{"endpoint": "https://elsewhere.example.com", "headers": map[string]string{}}); len(v["headerNames"].([]any)) != 0 || v["redact"] != true {
		t.Errorf("after moving: %v", v)
	}
	e.must(204, "DELETE", path, "acme-admin", nil)
	if out := e.must(200, "GET", path, "acme-admin", nil); out["traceExport"] != nil {
		t.Fatalf("after deleting: %v", out)
	}
}

func TestTraceExportTestReportsWhatTheCollectorSaid(t *testing.T) {
	e := newTestEnv(t)
	twoTenants(e)
	e.srv.AllowPrivateWebhooks = true
	c := newCollector(t)
	e.must(200, "PUT", "/v1/trace-export", "acme-admin", map[string]any{"endpoint": c.URL + "?key=hush", "enabled": false})
	last := func() map[string]any {
		return e.must(200, "GET", "/v1/trace-export", "acme-admin", nil)["traceExport"].(map[string]any)["lastAttempt"].(map[string]any)
	}
	test := func() map[string]any { return e.must(200, "POST", "/v1/trace-export/test", "acme-admin", nil) }

	if out := test(); out["delivered"] != true || last()["ok"] != true || c.got()[0].TraceID != out["traceId"] {
		t.Errorf("delivered: %v, %v", out, last())
	}
	c.status = []int{401}
	if out := test(); out["delivered"] != false || out["status"] != 401.0 || !strings.Contains(last()["error"].(string), "401") {
		t.Errorf("refused: %v, %v", out, last())
	}
	for _, n := range []string{`1`, `"1"`} {
		c.body = `{"partialSuccess":{"rejectedSpans":` + n + `,"errorMessage":"too old"}}`
		if out := test(); out["delivered"] != false || !strings.Contains(out["error"].(string), "too old") {
			t.Errorf("rejected spans %s: %v", n, out)
		}
	}
	c.body = `{"partialSuccess":{}}`
	if out := test(); out["delivered"] != true || last()["ok"] != true {
		t.Errorf("an empty partialSuccess is a success: %v", out)
	}
	c.Close()
	if out := test(); out["delivered"] != false || strings.Contains(out["error"].(string), "hush") {
		t.Errorf("unreachable: %v", out)
	}
	// Private addresses are refused again when sending, however the setting got there.
	e.srv.AllowPrivateWebhooks = false
	if out := test(); out["delivered"] != false || out["status"] != 0.0 {
		t.Errorf("private address: %v", out)
	}
}

func TestTraceExportRetries(t *testing.T) {
	was := webhookRetryDelays
	webhookRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { webhookRetryDelays = was }()
	e := newTestEnvWithDemo(t)
	e.srv.AllowPrivateWebhooks = true
	c := newCollector(t)
	c.status = []int{503, 429}
	e.must(200, "PUT", "/v1/trace-export", "", map[string]any{"endpoint": c.URL})
	a := e.must(201, "POST", "/v1/agents", "", demoAgent("a"))
	e.must(202, "POST", "/v1/agents/"+a["id"].(string)+"/runs", "", map[string]any{"prompt": "hi"})
	c.waitFor(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.srv.Close(ctx); err != nil { // also waits for the retry goroutine to finish
		t.Fatal(err)
	}
	if n := len(c.paths); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}
}

// Collectors refuse single spans, for example ones that are too old. The rest still goes out.
func TestTraceExportGoesOnAfterRefusedSpans(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateWebhooks = true
	c := newCollector(t)
	c.body = `{"partialSuccess":{"rejectedSpans":"1","errorMessage":"too\nold"}}`
	spans := make([]otlpSpan, 2*otelBatch+50)

	status, err := e.srv.sendSpans(t.Context(), traceExport{Endpoint: c.URL}, spans)
	if status != 200 || err == nil || err.Error() != `collector refused 3 of 450 spans: "too\nold"` || len(c.got()) != len(spans) {
		t.Errorf("workspace: status %d, %v, %d spans", status, err, len(c.got()))
	}

	exp := NewOTelExporter(c.URL, nil, "svc")
	exp.enqueue(spans)
	if err := exp.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(c.got()); n != 2*len(spans) {
		t.Errorf("server-wide: %d of %d spans", n-len(spans), len(spans))
	}

	for answer, want := range map[string]bool{
		``: false, `{}`: false, `{"partialSuccess":{"rejectedSpans":0}}`: false, `{"partialSuccess":{"rejectedSpans":"x\ny"}}`: false,
		`{"partialSuccess":{"rejectedSpans":2}}`: true, `{"partialSuccess":{"rejectedSpans":"2","errorMessage":"` + strings.Repeat("a", 60000) + `"}}`: true,
	} {
		if err := refusedIn([]byte(answer), 5); (err != nil) != want || (err != nil && len(err.Error()) > 300) {
			t.Errorf("%.60s: %v", answer, err)
		}
	}
}

func TestTraceExportOutcome(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	view := func(c traceExport) *traceExportTry { return e.srv.viewTraceExport("acme", c).LastAttempt }
	old := traceExport{UpdatedAt: time.Now().Add(-time.Hour)}
	cur := traceExport{UpdatedAt: time.Now()}

	e.srv.noteTraceExport(stateTraceExportTry, "acme", old, errors.New("refused"), false)
	if got := view(old); got == nil || got.OK || got.Error != "refused" {
		t.Errorf("failed: %+v", got)
	}
	if got := view(cur); got != nil {
		t.Errorf("an outcome of the old settings shows for the new ones: %+v", got)
	}
	e.srv.noteTraceExport(stateTraceExportTry, "acme", cur, nil, false)
	e.srv.noteTraceExport(stateTraceExportTry, "acme", old, errors.New("refused"), false) // was still under way
	first := view(cur)
	if first == nil || !first.OK {
		t.Fatalf("the late outcome of the old settings won: %+v", first)
	}
	// The same again is saved at most once a minute, a test always.
	time.Sleep(2 * time.Millisecond)
	e.srv.noteTraceExport(stateTraceExportTry, "acme", cur, nil, false)
	if got := view(cur); !got.At.Equal(first.At) {
		t.Error("saved again")
	}
	e.srv.noteTraceExport(stateTraceExportTry, "acme", cur, nil, true)
	if got := view(cur); !got.At.After(first.At) {
		t.Error("a test wasn't saved")
	}

	// A drop stays visible while deliveries go on.
	e.srv.noteTraceExport(stateTraceExportDrop, "acme", cur, nil, false)
	e.srv.noteTraceExport(stateTraceExportTry, "acme", cur, nil, true)
	v := e.srv.viewTraceExport("acme", cur)
	if v.DroppedAt == nil || v.LastAttempt == nil || !v.LastAttempt.OK {
		t.Errorf("after a drop and a delivery: %+v", v)
	}
	if e.srv.viewTraceExport("acme", old).DroppedAt != nil {
		t.Error("the drop shows for other settings")
	}
	if err := e.srv.forgetTraceExportTry("acme"); err != nil || view(cur) != nil || e.srv.viewTraceExport("acme", cur).DroppedAt != nil {
		t.Errorf("not forgotten: %v", err)
	}
}

// Workspaces whose endpoints hang don't keep another one's trace from going out.
func TestTraceExportWithHangingEndpoints(t *testing.T) {
	release := make(chan struct{})
	delivered := make(chan string, 1)
	p := newPool("trace export", traceExportLimits, func(_ context.Context, j webhookJob) (int, error) {
		if j.hook.ID == "ok" {
			delivered <- j.ev.ID
		} else {
			<-release
		}
		return 200, nil
	})
	job := func(tenant string) webhookJob { return webhookJob{hook: enterprise.Webhook{ID: tenant}} }
	for _, tenant := range strings.Split("abcdefghijklmno", "") { // 15 use 30 of the 32 workers
		for range traceExportLimits.perHookWorkers + traceExportLimits.perHookQueue {
			if !p.enqueue(job(tenant), false) {
				t.Fatal("dropped too early")
			}
		}
		if p.enqueue(job(tenant), false) {
			t.Fatal("no limit per workspace")
		}
	}
	if !p.enqueue(job("ok"), false) {
		t.Fatal("no room for another workspace")
	}
	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Error("held up")
	}
	close(release)
	if err := p.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A trace that fails while the queue is full has no room to wait for its retry.
func TestTraceExportShowsDroppedRetries(t *testing.T) {
	was := traceExportLimits
	traceExportLimits = poolLimits{workers: 1, perHookWorkers: 1, queue: 8, perHookQueue: 1}
	defer func() { traceExportLimits = was }()
	e := newTestEnv(t)
	e.srv.AllowPrivateWebhooks = true
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	c := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-release
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer c.Close()
	e.must(200, "PUT", "/v1/trace-export", "", map[string]any{"endpoint": c.URL})
	e.srv.queueRunTrace(RunRecord{ID: "run_1"})
	<-arrived
	e.srv.queueRunTrace(RunRecord{ID: "run_2"}) // takes the only place
	settings := func() map[string]any {
		return e.must(200, "GET", "/v1/trace-export", "", nil)["traceExport"].(map[string]any)
	}
	if v := settings(); v["droppedAt"] != nil {
		t.Fatalf("nothing was dropped yet: %v", v)
	}
	close(release)
	<-arrived // run_2 is only sent once run_1 is dealt with
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.srv.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if v := settings(); v["droppedAt"] == nil {
		t.Errorf("the drop doesn't show: %v", v)
	}
}
