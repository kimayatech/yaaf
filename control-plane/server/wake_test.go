package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/jobs"
)

const testWakeQueue = "projects/p/locations/l/queues/q"

type bookedTask struct {
	Name         string    `json:"name"`
	ScheduleTime time.Time `json:"scheduleTime"`
	HTTPRequest  struct {
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	} `json:"httpRequest"`
}

// fakeCloudTasks records tasks and, like Cloud Tasks, takes each name once.
type fakeCloudTasks struct {
	*httptest.Server
	mu    sync.Mutex
	tasks []bookedTask
	down  bool
}

func newFakeCloudTasks(t *testing.T) *fakeCloudTasks {
	f := &fakeCloudTasks{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Task bookedTask `json:"task"`
		}
		if r.URL.Path != "/v2/"+testWakeQueue+"/tasks" || json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		for _, old := range f.tasks {
			if old.Name == body.Task.Name {
				http.Error(w, "exists", http.StatusConflict)
				return
			}
		}
		f.tasks = append(f.tasks, body.Task)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeCloudTasks) booked() []bookedTask {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bookedTask(nil), f.tasks...)
}

func (f *fakeCloudTasks) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

func enableWake(t *testing.T, e *testEnv) *fakeCloudTasks {
	t.Helper()
	f := newFakeCloudTasks(t)
	if err := e.srv.EnableWake(WakeConfig{Queue: testWakeQueue, PublicURL: e.ts.URL, Endpoint: f.URL}); err != nil {
		t.Fatal(err)
	}
	e.srv.wake.minHold = 50 * time.Millisecond
	return f
}

func (w *waker) open() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.holds
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

func callWake(t *testing.T, e *testEnv, headers map[string]string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+WakePath, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestWakeBooksTheNextSchedule(t *testing.T) {
	e, _ := heldEnv(t)
	tasks := enableWake(t, e)
	s := e.srv.Scheduler
	add := func(cron string) jobs.Schedule {
		sc, err := s.Create(jobs.Schedule{AgentID: "a", Prompt: "p", CronExpr: cron, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return sc
	}

	hourly := add("@every 1h")
	got := tasks.booked()
	if len(got) != 1 || !got[0].ScheduleTime.After(hourly.NextRunAt) || got[0].ScheduleTime.Sub(hourly.NextRunAt) > 2*time.Second {
		t.Fatalf("booked %+v for a schedule due at %s", got, hourly.NextRunAt)
	}
	if got[0].HTTPRequest.URL != e.ts.URL+WakePath {
		t.Errorf("wakes %s", got[0].HTTPRequest.URL)
	}
	add("@every 2h")
	s.Tick(time.Now())
	if n := len(tasks.booked()); n != 1 {
		t.Errorf("%d tasks after a later schedule, want 1", n)
	}

	// An outage of Cloud Tasks is made up for on the next tick.
	tasks.setDown(true)
	sooner := add("@every 10m")
	tasks.setDown(false)
	s.Tick(time.Now())
	if got = tasks.booked(); len(got) != 2 || got[1].ScheduleTime.Sub(sooner.NextRunAt) > 2*time.Second {
		t.Errorf("after an outage: %+v, want one for %s", got, sooner.NextRunAt)
	}

	// Once a schedule has fired, the next slot is booked.
	s.Tick(sooner.NextRunAt)
	next, _ := s.Get(sooner.ID)
	if got = tasks.booked(); len(got) != 3 || got[2].ScheduleTime.Unix() != next.NextRunAt.Unix()+1 {
		t.Errorf("after firing: %+v, next at %s", got, next.NextRunAt)
	}
}

func TestWakeFarScheduleStaysWithinCloudTasksLimit(t *testing.T) {
	e, _ := heldEnv(t)
	tasks := enableWake(t, e)
	for i := 0; i < 2; i++ {
		if err := e.srv.wake.book(time.Now().Add(300 * 24 * time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	got := tasks.booked()
	if len(got) != 1 {
		t.Fatalf("%d tasks, want 1", len(got))
	}
	if ahead := time.Until(got[0].ScheduleTime); ahead > 29*24*time.Hour || ahead < 26*24*time.Hour {
		t.Errorf("booked %s ahead", ahead)
	}
}

func TestWakeNeedsItsToken(t *testing.T) {
	e, _ := heldEnv(t)
	if code, _ := callWake(t, e, nil); code != http.StatusNotFound {
		t.Errorf("without a queue: %d, want 404", code)
	}
	enableWake(t, e)
	token := e.srv.wake.token
	for _, c := range []struct {
		headers map[string]string
		want    int
	}{
		{nil, http.StatusUnauthorized},
		{map[string]string{wakeTokenHeader: "nope"}, http.StatusUnauthorized},
		{map[string]string{wakeTokenHeader: token, wakeInstanceHeader: "inst_other"}, http.StatusConflict},
		{map[string]string{wakeTokenHeader: token}, http.StatusOK},
	} {
		if code, _ := callWake(t, e, c.headers); code != c.want {
			t.Errorf("%v: %d, want %d", c.headers, code, c.want)
		}
	}
}

// A turn nobody waits for keeps one request open until it is over.
func TestBackgroundTurnKeepsARequestOpen(t *testing.T) {
	e, d := heldEnv(t)
	enableWake(t, e)
	sp := e.tenantAgent("agt_1", "default")

	first := e.launch(sp)
	if n := e.srv.wake.open(); n != 1 {
		t.Fatalf("%d requests open once the turn was accepted, want 1", n)
	}
	second := e.launch(sp)
	d.nextStart(t)
	d.nextStart(t)
	if n := e.srv.wake.open(); n != 1 {
		t.Fatalf("%d requests open for two turns, want 1", n)
	}
	d.finish <- struct{}{}
	time.Sleep(400 * time.Millisecond) // longer than the check for remaining work
	if n := e.srv.wake.open(); n != 1 {
		t.Fatalf("%d requests open while a turn still runs, want 1", n)
	}
	d.finish <- struct{}{}
	e.waitStatus(first.ID, "completed")
	e.waitStatus(second.ID, "completed")
	waitUntil(t, "the request ends", func() bool { return e.srv.wake.open() == 0 })
}

func TestLongTurnGetsANewRequest(t *testing.T) {
	e, d := heldEnv(t)
	enableWake(t, e)
	e.srv.wake.maxSelfHold = 300 * time.Millisecond
	run := e.launch(e.tenantAgent("agt_1", "default"))
	d.nextStart(t)
	time.Sleep(time.Second) // several requests long
	waitUntil(t, "a request is open again", func() bool { return e.srv.wake.open() == 1 })
	d.finish <- struct{}{}
	e.waitStatus(run.ID, "completed")
	waitUntil(t, "the request ends", func() bool { return e.srv.wake.open() == 0 })
}

// A server that can't reach itself still runs the turn.
func TestTurnRunsWhenTheServerCannotReachItself(t *testing.T) {
	e, d := heldEnv(t)
	enableWake(t, e)
	e.srv.wake.url = "http://127.0.0.1:1" + WakePath
	e.srv.wake.opened = 50 * time.Millisecond
	run := e.launch(e.tenantAgent("agt_1", "default"))
	d.nextStart(t)
	d.finish <- struct{}{}
	e.waitStatus(run.ID, "completed")
}

// The call that Cloud Tasks makes fires the schedule and lasts as long as its turn.
func TestWakeRunsDueSchedule(t *testing.T) {
	e, d := heldEnv(t)
	tasks := enableWake(t, e)
	e.tenantAgent("agt_1", "default")
	sc, err := e.srv.Scheduler.Create(jobs.Schedule{AgentID: "agt_1", Prompt: "p", CronExpr: "@every 1s", Enabled: true})
	if err != nil {
		t.Skipf("no such interval: %v", err)
	}
	time.Sleep(time.Until(sc.NextRunAt) + 50*time.Millisecond)

	answered := make(chan map[string]any, 1)
	go func() {
		_, out := callWake(t, e, tasks.booked()[0].HTTPRequest.Headers)
		answered <- out
	}()
	d.nextStart(t)
	// The call checks for due schedules again when it ends, and on a slow machine that is
	// more than a second later.
	e.srv.Scheduler.SetEnabled(sc.ID, false)
	select {
	case out := <-answered:
		t.Fatalf("answered %v while the turn runs", out)
	case <-time.After(500 * time.Millisecond):
	}
	close(d.finish)
	select {
	case out := <-answered:
		if out["fired"] != float64(1) {
			t.Errorf("answered %v, want one schedule fired", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer after the turn")
	}
}

func TestEnableWakeChecksItsSettings(t *testing.T) {
	e, _ := heldEnv(t)
	for _, c := range []WakeConfig{
		{Queue: "my-queue", PublicURL: "https://yaaf.example.com"},
		{Queue: testWakeQueue, PublicURL: "http://localhost:8080"},
		{Queue: testWakeQueue},
	} {
		if err := e.srv.EnableWake(c); err == nil || strings.TrimSpace(err.Error()) == "" {
			t.Errorf("%+v was accepted", c)
		}
	}
}

// Cloud Tasks repeats a wake-up whose successor could not be booked, or no schedule would
// ever wake the server again.
func TestWakeFailsWhenTheNextOneIsNotBooked(t *testing.T) {
	e, _ := heldEnv(t)
	tasks := enableWake(t, e)
	if _, err := e.srv.Scheduler.Create(jobs.Schedule{AgentID: "a", Prompt: "p", CronExpr: "@every 1h", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	headers := tasks.booked()[0].HTTPRequest.Headers
	tasks.setDown(true)
	if code, _ := callWake(t, e, headers); code != http.StatusServiceUnavailable {
		t.Errorf("while Cloud Tasks is down: %d, want 503", code)
	}
	tasks.setDown(false)
	if code, _ := callWake(t, e, headers); code != http.StatusOK {
		t.Errorf("afterwards: %d, want 200", code)
	}
}

// During a deploy, our own request can reach the new instance, which refuses it.
func TestServerKeepsTryingToReachItself(t *testing.T) {
	e, d := heldEnv(t)
	enableWake(t, e)
	w := e.srv.wake
	w.retry, w.opened = 10*time.Millisecond, 50*time.Millisecond
	var mu sync.Mutex
	refused := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		refused++
		refuse := refused <= 5
		mu.Unlock()
		if refuse {
			http.Error(rw, "another instance", http.StatusConflict)
			return
		}
		e.srv.handleWake(rw, r)
	}))
	defer proxy.Close()
	w.url = proxy.URL + WakePath
	run := e.launch(e.tenantAgent("agt_1", "default"))
	d.nextStart(t)
	waitUntil(t, "a request is open", func() bool { return w.open() == 1 })
	d.finish <- struct{}{}
	e.waitStatus(run.ID, "completed")
	waitUntil(t, "the request ends", func() bool { return w.open() == 0 })
}

func TestCustomerScheduleLimits(t *testing.T) {
	e, _ := heldEnv(t)
	for cron, ok := range map[string]bool{
		"@every 1s": false, "* * * * *": false, "0,5 3 * * *": false, "59 0-1 * * *": true,
		"*/15 * * * *": true, "@every 15m": true, "@daily": true, "0 0 1 1 *": true, "0 0 31 2 *": true, "nope": false,
	} {
		if err := e.srv.checkScheduleLimits("ten_customer", cron); (err == nil) != ok {
			t.Errorf("%q: %v", cron, err)
		}
	}
	if err := e.srv.checkScheduleLimits(defaultTenant, "@every 1s"); err != nil {
		t.Errorf("the operator's workspace: %v", err)
	}
	for i := 0; i < e.srv.MaxSchedulesPerWorkspace; i++ {
		if _, err := e.srv.Scheduler.Create(jobs.Schedule{TenantID: "ten_customer", AgentID: "a", Prompt: "p", CronExpr: "@daily"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.srv.checkScheduleLimits("ten_customer", "@daily"); err == nil {
		t.Error("an 11th schedule was accepted")
	}
	if err := e.srv.checkScheduleLimits("ten_other", "@daily"); err != nil {
		t.Errorf("another workspace: %v", err)
	}
}
