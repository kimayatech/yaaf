package drivers

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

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
			stop := func() error {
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
