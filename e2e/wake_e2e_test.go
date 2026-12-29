package e2e_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/spec"
)

// throttledHost stands in for Cloud Run with request-based billing: the server's process
// is frozen whenever no request is open.
type throttledHost struct {
	*httptest.Server
	mu    sync.Mutex
	open  int
	pid   int
	proxy http.Handler
}

func newThrottledHost(t *testing.T, addr string) *throttledHost {
	target, _ := url.Parse("http://" + addr)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	h := &throttledHost{proxy: readBodyFirst(proxy)}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.count(1)
		defer h.count(-1)
		h.proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		h.mu.Lock()
		if h.pid != 0 {
			_ = syscall.Kill(h.pid, syscall.SIGCONT)
			h.pid = 0
		}
		h.mu.Unlock()
		h.CloseClientConnections()
	})
	return h
}

func (h *throttledHost) count(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.open += n
	if h.pid == 0 {
		return
	}
	if h.open == 0 {
		_ = syscall.Kill(h.pid, syscall.SIGSTOP)
	} else {
		_ = syscall.Kill(h.pid, syscall.SIGCONT)
	}
}

// throttle starts freezing the process.
func (h *throttledHost) throttle(pid int) {
	h.mu.Lock()
	h.pid = pid
	h.mu.Unlock()
	h.count(0)
}

func (h *throttledHost) requests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.open
}

// startCloudTasks makes the calls it is asked for when they are due.
func startCloudTasks(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Task struct {
				ScheduleTime time.Time `json:"scheduleTime"`
				HTTPRequest  struct {
					URL     string            `json:"url"`
					Headers map[string]string `json:"headers"`
				} `json:"httpRequest"`
			} `json:"task"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		time.AfterFunc(time.Until(body.Task.ScheduleTime), func() {
			req, _ := http.NewRequest(http.MethodPost, body.Task.HTTPRequest.URL, nil)
			for k, v := range body.Task.HTTPRequest.Headers {
				req.Header.Set(k, v)
			}
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		})
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(s.Close)
	return s
}

// On a host that freezes the server between requests, a turn nobody watches finishes and
// schedules fire on time, but only with a wake queue.
func TestE2E_WorkContinuesOnThrottledHost(t *testing.T) {
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	// A model that takes a while, so that the turn outlives the request that started it.
	openAI, _ := url.Parse(sims.OpenAIBaseURL())
	model := readBodyFirst(httputil.NewSingleHostReverseProxy(&url.URL{Scheme: openAI.Scheme, Host: openAI.Host}))
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Second)
		model.ServeHTTP(w, r)
	}))
	defer slow.Close()

	for _, withQueue := range []bool{false, true} {
		name := "without a wake queue"
		if withQueue {
			name = "with a wake queue"
		}
		t.Run(name, func(t *testing.T) {
			addr := freeAddr(t)
			host := newThrottledHost(t, addr)
			env := []string{"YAAF_PUBLIC_URL=" + host.URL, "OPENAI_BASE_URL=" + slow.URL + openAI.Path}
			if withQueue {
				env = append(env, "YAAF_WAKE_QUEUE=projects/p/locations/l/queues/q", "YAAF_WAKE_ENDPOINT="+startCloudTasks(t).URL)
			}
			in := startInstance(t, bin, addr, sims, env...)
			in.cpSrv.URL = host.URL
			host.throttle(in.cmd.Process.Pid)

			agent := func(harness, model string) string {
				return in.postJSON("/v1/agents", spec.AgentSpec{
					Metadata:     spec.AgentMetadata{Name: harness},
					Instructions: spec.InstructionsSpec{System: "Help the user."},
					Runtime:      spec.RuntimeSpec{Harness: harness, Model: model},
				}, http.StatusCreated)["id"].(string)
			}
			runs := func(agentID string) []map[string]any {
				t.Helper()
				resp, err := http.Get(host.URL + "/v1/runs")
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var body struct {
					Runs []map[string]any `json:"runs"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				var out []map[string]any
				for _, r := range body.Runs {
					if r["agentId"] == agentID {
						out = append(out, r)
					}
				}
				return out
			}

			worker := agent(spec.HarnessOpenAIAgents, "gpt-4.1")
			thread := in.postJSON("/v1/threads", map[string]any{"agentId": worker, "endUserId": "carol"}, http.StatusCreated)["id"].(string)
			in.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": "hello"}, http.StatusAccepted)
			// Nobody asks about the turn. With the queue, the server ends its own request
			// when the turn is done.
			time.Sleep(3 * time.Second)
			for deadline := time.Now().Add(15 * time.Second); host.requests() > 0 && time.Now().Before(deadline); {
				time.Sleep(50 * time.Millisecond)
			}
			if n := host.requests(); n != 0 {
				t.Fatalf("%d requests still open", n)
			}
			if got := runs(worker)[0]; (got["status"] == "completed") != withQueue {
				t.Errorf("the turn nobody watched: %v", got)
			}

			demo := agent(spec.HarnessDemo, "demo")
			in.postJSON("/v1/schedules", map[string]any{"agentId": demo, "prompt": "tick", "cronExpr": "@every 2s"}, http.StatusCreated)
			time.Sleep(8 * time.Second)
			n := len(runs(demo))
			if withQueue && n < 2 {
				t.Errorf("a schedule due every 2s ran %d times in 8s, want at least 2", n)
			}
			if !withQueue && n > 0 {
				t.Errorf("a frozen server ran a schedule %d times: the test doesn't throttle it", n)
			}
		})
	}
}
