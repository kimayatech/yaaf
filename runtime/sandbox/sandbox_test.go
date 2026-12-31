package sandbox

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/filesync"
	"github.com/kimayatech/yaaf/spec"
)

type box struct {
	plane string // the thread's files at the agent plane
	cmd   protocol.StartRunCommand
}

func newBox(t *testing.T, wrap func(http.Handler) http.Handler) *box {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("sandboxes run Linux")
	}
	dir := t.TempDir()
	b := &box{plane: filepath.Join(dir, "plane")}
	if err := os.MkdirAll(b.plane, 0o755); err != nil {
		t.Fatal(err)
	}
	var h http.Handler = &filesync.Plane{
		Tree:    filesync.Tree{"files": b.plane, "native": filepath.Join(dir, "plane-native")},
		Scratch: filepath.Join(dir, "scratch"),
	}
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	b.cmd = protocol.StartRunCommand{
		RunID: "r1", WorkspaceDir: filepath.Join(dir, "box"),
		NativeStatePath: filepath.Join(dir, "box-native", "session.json"),
		FilesURL:        srv.URL, SessionToken: "tok",
	}
	return b
}

func (b *box) run(t *testing.T, script string) (int, string) {
	t.Helper()
	line, err := json.Marshal(protocol.WorkerCommand{Type: "start_run", StartRun: &b.cmd})
	if err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	t.Setenv("BOX", b.cmd.WorkspaceDir)
	code := Run([]string{"sh", "-c", script}, bytes.NewReader(append(line, '\n')), &out, &errs)
	t.Logf("exit %d\n%s%s", code, out.String(), errs.String())
	return code, out.String()
}

const done = `echo '{"type":"run.completed"}'`

func TestFilesGoThereAndBack(t *testing.T) {
	b := newBox(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer tok" {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	if err := os.WriteFile(filepath.Join(b.plane, "in.txt"), []byte("in"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The worker reads the command on its stdin, as without yaaf-sandbox.
	code, out := b.run(t, `grep -q '"runId":"r1"' || exit 3; echo '{"type":"message.delta"}'; cat "$BOX/in.txt" > "$BOX/out.txt"; `+done)
	if code != 0 || strings.Count(out, "\n") != 2 {
		t.Fatalf("exit %d, output %q", code, out)
	}
	if got, _ := os.ReadFile(filepath.Join(b.plane, "out.txt")); string(got) != "in" {
		t.Fatalf("out.txt = %q", got)
	}
}

func TestAFailedRunKeepsItsFiles(t *testing.T) {
	b := newBox(t, nil)
	if code, _ := b.run(t, `echo half > "$BOX/half.txt"; exit 7`); code != 7 {
		t.Fatalf("exit %d", code)
	}
	if got, _ := os.ReadFile(filepath.Join(b.plane, "half.txt")); string(got) != "half\n" {
		t.Fatalf("half.txt = %q", got)
	}
}

func TestTransfersAreTriedAgain(t *testing.T) {
	tries := 0
	b := newBox(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tries++; tries%2 == 1 {
				http.Error(w, "busy", http.StatusBadGateway)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	if code, _ := b.run(t, `echo x > "$BOX/x"; `+done); code != 0 || tries != 4 {
		t.Fatalf("exit %d after %d requests", code, tries)
	}
	if _, err := os.Stat(filepath.Join(b.plane, "x")); err != nil {
		t.Fatal(err)
	}
}

// The person must learn that files are missing, and before the run ends.
func TestSaysWhenFilesWereNotSaved(t *testing.T) {
	b := newBox(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				http.Error(w, "too big", http.StatusRequestEntityTooLarge)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	_, out := b.run(t, `echo x > "$BOX/x"; `+done)
	warn, end := strings.Index(out, protocol.EventPolicyWarning), strings.Index(out, protocol.EventRunCompleted)
	if warn < 0 || end < warn {
		t.Fatalf("output %q", out)
	}
}

func TestFailsWithoutTheFiles(t *testing.T) {
	b := newBox(t, func(http.Handler) http.Handler { return http.NotFoundHandler() })
	code, out := b.run(t, "echo started")
	if code == 0 || strings.Contains(out, "started") || !strings.Contains(out, protocol.EventRunFailed) {
		t.Fatalf("exit %d, output %q", code, out)
	}
}

// Without a FilesURL, as on Docker, it only runs the worker.
// The agent plane was killed: the input ends, and the files are there for the next sandbox.
func TestALongRunSavesMeanwhileAndEndsWithItsInput(t *testing.T) {
	b := newBox(t, nil)
	b.cmd.Agent.Runtime.LongRunning, b.cmd.CheckpointSec = true, 1
	line, err := json.Marshal(protocol.WorkerCommand{Type: "start_run", StartRun: &b.cmd})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOX", b.cmd.WorkspaceDir)
	in, input := io.Pipe()
	var out, errs bytes.Buffer
	code := make(chan int, 1)
	go func() {
		code <- Run([]string{"sh", "-c", `read -r x; echo 1 > "$BOX/early"; trap 'echo 2 > "$BOX/late"; exit 3' TERM; while :; do sleep 0.1; done`}, in, &out, &errs)
	}()
	if _, err := input.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(b.plane, "early")); err == nil {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("nothing was saved while the worker ran")
		}
	}
	input.Close()
	select {
	case c := <-code:
		if c == 0 {
			t.Error("exit 0")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still running without its input")
	}
	if _, err := os.Stat(filepath.Join(b.plane, "late")); err != nil {
		t.Error(err)
	}
}

func TestRunsTheWorkerAlone(t *testing.T) {
	b := newBox(t, nil)
	b.cmd.FilesURL = ""
	if code, out := b.run(t, "printf last"); code != 0 || out != "last\n" {
		t.Fatalf("exit %d, output %q", code, out)
	}
}

func TestDoesNotWaitForWhatTheAgentLeftRunning(t *testing.T) {
	b := newBox(t, nil)
	start := time.Now()
	if code, _ := b.run(t, "sleep 60 & "+done); code != 0 || time.Since(start) > 30*time.Second {
		t.Fatalf("exit %d after %s", code, time.Since(start))
	}
}

func TestGivesUpAConnectionThatStandsStill(t *testing.T) {
	// As in production, one try stands still for longer than failures are tried again.
	idle, retry := transferIdle, transferRetry
	transferIdle, transferRetry = 600*time.Millisecond, 400*time.Millisecond
	t.Cleanup(func() { transferIdle, transferRetry = idle, retry })
	tries := 0
	b := newBox(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tries++; tries == 1 {
				_ = http.NewResponseController(w).Flush()
				time.Sleep(1500 * time.Millisecond)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	if code, _ := b.run(t, done); code != 0 || tries < 2 {
		t.Fatalf("exit %d after %d requests", code, tries)
	}
}

// The worker finds the shell among its tools, and what a command left running ends with the
// worker.
func TestServesTools(t *testing.T) {
	b := newBox(t, nil)
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"allowed":true}`)
	}))
	defer plane.Close()
	b.cmd.MCPProxyURL, b.cmd.SandboxTools = plane.URL+"/mcp", true
	b.cmd.ProviderEnv = map[string]string{"SOME_API_KEY": "x"}
	t.Setenv("SOME_API_KEY", "key-4711")
	code, out := b.run(t, `
read -r cmd
url=$(echo "$cmd" | sed 's/.*"mcpProxyUrl":"\([^"]*\)".*/\1/')
call() { curl -s --noproxy '*' -H 'Authorization: Bearer tok' -d '{"id":1,"method":"tools/call","params":{"name":"'$1'","arguments":'"$2"'}}' "$url" >&2; }
call workspace_write_file '{"path":"made.txt","content":"x"}'
call workspace_bash '{"command":"echo key:$SOME_API_KEY > key.txt; (while :; do date > ticks.txt; sleep 0.05; done) & until [ -f ticks.txt ]; do sleep 0.02; done"}'
`+done)
	if code != 0 || !strings.Contains(out, `"type":"artifact.created"`) || !strings.Contains(out, `"name":"made.txt"`) {
		t.Fatalf("exit %d, output %q", code, out)
	}
	if got, _ := os.ReadFile(filepath.Join(b.plane, "key.txt")); string(got) != "key:\n" {
		t.Errorf("key.txt = %q", got)
	}
	ticks := filepath.Join(b.cmd.WorkspaceDir, "ticks.txt")
	if err := os.Remove(ticks); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(ticks); err == nil {
		t.Error("the program is still running")
	}
}

func TestChecksRunAfterTheWorker(t *testing.T) {
	b := newBox(t, nil)
	b.cmd.Agent.Policies.Checks = []spec.Check{
		{Name: "passes", Command: "cat made.txt; echo checked > report.txt"},
		{Name: "fails", Command: "pwd; exit 3", Path: "sub"},
		{Name: "slow", Command: "sleep 30", TimeoutSec: 1},
		{Name: "nowhere", Command: "true", Path: "none"},
	}
	code, out := b.run(t, `mkdir "$BOX/sub"; echo made > "$BOX/made.txt"; `+done)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 5 || !strings.Contains(lines[4], "run.completed") {
		t.Fatalf("exit %d, %q", code, out)
	}
	for i, want := range [][]string{
		{`"passed":true`, `"output":"made\n"`},
		{`"passed":false`, "/sub", "[exit code 3]"},
		{`"passed":false`, "stopped after 1 seconds"},
		{`"passed":false`, "no folder none"},
	} {
		for _, w := range append(want, "check.completed") {
			if !strings.Contains(lines[i], w) {
				t.Errorf("check %d: no %s in %s", i, w, lines[i])
			}
		}
	}
	if got, _ := os.ReadFile(filepath.Join(b.plane, "report.txt")); string(got) != "checked\n" {
		t.Errorf("what a check wrote: %q", got)
	}

	// A run that failed has nothing to check.
	if _, out := b.run(t, `echo '{"type":"run.failed"}'; exit 1`); strings.Contains(out, "check.completed") {
		t.Errorf("%s", out)
	}
}
