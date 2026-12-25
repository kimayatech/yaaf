package dataplane

import (
	"context"
	"testing"

	"github.com/kimayatech/yaaf/runtime/drivers"
)

// The kubernetes driver runs sandbox pods without gVisor. It must never fall
// through to the unsandboxed process driver.
func TestKubernetesDriverUsesSandboxPods(t *testing.T) {
	t.Setenv("YAAF_PROXY_LISTEN_HOST", "127.0.0.1")
	for env, want := range map[string]string{"": "none", "kata": "kata"} {
		t.Setenv("YAAF_SANDBOX_RUNTIME_CLASS", env)
		ap, err := New(Config{DataDir: t.TempDir(), DriverMode: "kubernetes", LLMProxyPort: 18091, MCPProxyPort: 18092})
		if err != nil {
			t.Fatal(err)
		}
		d, ok := ap.driver.(*drivers.GKEgVisorDriver)
		if !ok {
			t.Fatalf("driver is %T", ap.driver)
		}
		if d.Cfg.RuntimeClass != want {
			t.Errorf("runtime class %q, want %q", d.Cfg.RuntimeClass, want)
		}
		_ = ap.Close(context.Background())
	}
}
