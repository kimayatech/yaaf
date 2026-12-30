package drivers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// The turn can be stopped while its pod is still being created.
func TestStopsAPodThatDoesntExistYet(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "kubectl")
	script := `#!/bin/sh
cd ` + dir + `
case "$1" in
run) sleep 1; : > pod; until [ -e deleted ]; do sleep 0.05; done; exit 1 ;;
delete) [ -e pod ] || { echo "NotFound" >&2; exit 1; }; : > deleted ;;
esac
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := NewGKEgVisorDriver(GKEgVisorConfig{KubectlBin: fake, HarnessImages: map[string]string{spec.HarnessClaudeAgentSDK: "x"}})
	var a spec.AgentSpec
	a.Runtime.Harness = spec.HarnessClaudeAgentSDK
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := d.ExecuteTurn(ctx, protocol.StartRunCommand{RunID: "r", Agent: a}, func(protocol.CanonicalEvent) {})
	if err == nil || time.Since(start) > 8*time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
	if _, err := os.Stat(filepath.Join(dir, "deleted")); err != nil {
		t.Fatal("the pod was left running")
	}
}

func TestStreamWorkerWhenTheTurnIsStopped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	for name, tc := range map[string]struct {
		script   string // $1 is the file that stop makes
		stopErr  error
		complete bool
		atMost   time.Duration
	}{
		"completes while it is saving": {`until [ -e "$1" ]; do sleep 0.05; done; echo '{"type":"run.completed"}'; exit 1`, nil, true, 5 * time.Second},
		"ends early":                   {`until [ -e "$1" ]; do sleep 0.05; done; exit 1`, nil, false, 5 * time.Second},
		"doesn't end":                  {`exec sleep 60`, nil, false, 10 * time.Second},
		"can't be asked to end":        {`exec sleep 60`, errors.New("no"), false, 1500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			file := filepath.Join(t.TempDir(), "stop")
			stop := func(<-chan struct{}) error {
				_ = os.WriteFile(file, nil, 0o600)
				return tc.stopErr
			}
			completed := false
			start := time.Now()
			err := streamWorker(ctx, exec.CommandContext(ctx, "sh", "-c", tc.script, "sh", file), protocol.StartRunCommand{}, stop, 2*time.Second,
				func(ev protocol.CanonicalEvent) { completed = ev.Type == protocol.EventRunCompleted })
			if completed != tc.complete || (err == nil) != tc.complete || time.Since(start) > tc.atMost {
				t.Fatalf("completed %v, err %v after %s", completed, err, time.Since(start))
			}
			if err != nil && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%v doesn't say that time ran out", err)
			}
		})
	}
}

// kubectl prints a pod's whole log when it loses the connection to it.
func TestStreamWorkerSkipsRepeatedLines(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	proc := exec.CommandContext(t.Context(), "sh", "-c", `cat >/dev/null
a='{"line":1,"type":"message.delta"}'; b='{"line":2,"type":"usage.metrics"}'
echo "$a"; echo; echo "$b"; echo "$a"; echo "$b"; echo '{"line":3,"type":"run.completed"}'; echo '{"type":"old.image"}'`)
	var got []string
	err := streamWorker(context.Background(), proc, protocol.StartRunCommand{}, nil, time.Second, func(ev protocol.CanonicalEvent) { got = append(got, ev.Type) })
	if want := "[message.delta usage.metrics run.completed old.image]"; err != nil || fmt.Sprint(got) != want {
		t.Errorf("%v, %v", got, err)
	}
}
