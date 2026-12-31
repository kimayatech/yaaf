package drivers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

func TestPodWithAThreadVolume(t *testing.T) {
	d := NewGKEgVisorDriver(GKEgVisorConfig{ThreadVolumeSize: "20Gi", WarmPoolSize: 2})
	if d.Cfg.WarmPoolSize != 0 {
		t.Error("a warm pod has no volume")
	}
	text := func(cmd protocol.StartRunCommand) string {
		t.Helper()
		pod, err := d.BuildSandboxPodSpec(cmd)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(pod)
		return string(b)
	}
	cmd := gkeTestCmd()
	cmd.ThreadID, cmd.FilesURL = "thr_1", "http://127.0.0.1:8092/files"
	claim := `"claimName":"` + volumeName("thr_1") + `"`
	got := text(cmd)
	for _, want := range []string{claim, `"subPath":"workspace"`, `"subPath":"yaaf"`, protocol.ThreadVolumeVar, "OnRootMismatch"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in %s", want, got)
		}
	}
	cmd.Environment = &protocol.SandboxSetup{Resources: spec.SandboxResources{DiskGB: 5}}
	if got := text(cmd); !strings.Contains(got, claim) || strings.Contains(got, `"5Gi"`) {
		t.Errorf("with an environment: %s", got)
	}
	// Setup scripts must not see a thread's files.
	cmd.Environment.Script = "true"
	if got := text(cmd); strings.Contains(got, "persistentVolumeClaim") {
		t.Errorf("a setup has the volume: %s", got)
	}
}

func TestIdleVolumes(t *testing.T) {
	var claims []volumeClaim
	if err := json.Unmarshal([]byte(`[
		{"metadata":{"name":"used","creationTimestamp":"2026-01-01T00:00:00Z","annotations":{"yaaf.dev/last-used":"2026-03-01T00:00:00Z"}}},
		{"metadata":{"name":"idle","creationTimestamp":"2026-01-01T00:00:00Z","annotations":{"yaaf.dev/last-used":"2026-01-05T00:00:00Z"}}},
		{"metadata":{"name":"unmarked","creationTimestamp":"2026-03-01T00:00:00Z"}},
		{"metadata":{"name":"going","creationTimestamp":"2026-01-01T00:00:00Z","deletionTimestamp":"2026-01-02T00:00:00Z"}}]`), &claims); err != nil {
		t.Fatal(err)
	}
	if got := idleVolumes(claims, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)); len(got) != 1 || got[0] != "idle" {
		t.Errorf("idle: %v", got)
	}
}

// A volume that is being deleted can't be used, so the turn waits for it to go.
func TestEnsureVolumeWaitsForADeletedOne(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "kubectl")
	script := `#!/bin/sh
cd ` + dir + `
echo "$*" >> calls
case "$*" in
*annotate*)
	if [ -e gone ]; then echo 'Error from server (NotFound): persistentvolumeclaims not found' >&2; exit 1; fi
	touch gone
	echo '{"metadata":{"name":"x","deletionTimestamp":"2026-01-02T00:00:00Z"}}';;
*create*) cat > created;;
*) echo '{"items":[]}';;
esac`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := NewGKEgVisorDriver(GKEgVisorConfig{ThreadVolumeSize: "20Gi", ThreadVolumeClass: "fast", KubectlBin: bin})
	d.pruned = time.Now()
	cmd := protocol.StartRunCommand{ThreadID: "thr_1", Environment: &protocol.SandboxSetup{Resources: spec.SandboxResources{DiskGB: 5}}}
	if err := d.ensureVolume(context.Background(), cmd); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "created"))
	for _, want := range []string{`"storage":"5Gi"`, `"storageClassName":"fast"`, volumeName("thr_1"), "ReadWriteOnce", volumeUsed} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %s in %s", want, b)
		}
	}
}

func TestValidVolumeSize(t *testing.T) {
	for size, want := range map[string]bool{"20Gi": true, "1.5Ti": true, "500M": true, "20": false, "0Gi": false, "20gb": false, "-1Gi": false} {
		if ValidVolumeSize(size) != want {
			t.Errorf("%s: %v", size, !want)
		}
	}
}
