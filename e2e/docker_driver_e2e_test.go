package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/spec"
)

// Runs the Python harnesses in real containers with the docker driver. Enable
// with YAAF_DOCKER_E2E=1 on a machine with a running Docker daemon.
func TestE2E_DockerDriverPythonHarnesses(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run the docker driver E2E test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	sims := simulators.Start()
	defer sims.Close()
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	type testCase struct{ name, harness, baseURL, mode string }
	cases := []testCase{
		{"google-adk", spec.HarnessGoogleADK, sims.GoogleADKBaseURL(), ""},
		{"antigravity on yaaf's loop", spec.HarnessAntigravitySDK, sims.GoogleADKBaseURL(), ""},
	}
	// Needs a worker image with Google's SDK, built from deploy/Dockerfile.worker.
	if os.Getenv("YAAF_SANDBOX_IMAGE_ANTIGRAVITY") != "" {
		cases = append(cases, testCase{"antigravity sdk", spec.HarnessAntigravitySDK, sims.GeminiBaseURL(), "sdk"})
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			st, err := store.New(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			dp, err := dataplane.New(dataplane.Config{
				DataDir:                       dataDir,
				RepoRoot:                      repo,
				DriverMode:                    "docker",
				AllowPrivateProviderOverrides: true,
				ProviderEnv: map[string]string{
					"GOOGLE_ADK_BASE_URL": tc.baseURL,
					"GEMINI_API_KEY":      "AIza-test-key",
					"YAAF_AGY_MODE":       tc.mode,
				},
				MemoryStore:    st,
				AuthBroker:     vault.New("docker-e2e-vault-key", "http://127.0.0.1:8080"),
				ApprovalBroker: broker.New(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer dp.Close(context.Background())
			agent := spec.AgentSpec{
				Metadata:     spec.AgentMetadata{ID: fmt.Sprintf("agt_docker_%d", i), Name: "docker-test"},
				Instructions: spec.InstructionsSpec{System: "You are a test agent."},
				Runtime:      spec.RuntimeSpec{Harness: tc.harness, Model: "gemini-2.5-flash"},
			}
			var final string
			err = dp.RunTurn(ctx, fmt.Sprintf("run_docker_%d", i), fmt.Sprintf("thr_docker_%d", i), "usr_docker", agent, "Say hello.", nil, func(ev protocol.CanonicalEvent) {
				if ev.Type == protocol.EventRunCompleted {
					final, _ = ev.Payload["finalText"].(string)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if want := "Acknowledged: Say hello."; !strings.Contains(final, want) {
				t.Fatalf("final text %q, want it to contain %q", final, want)
			}
		})
	}
}

// A turn that is stopped takes its container with it.
func TestE2E_DockerDriverStopsTheContainer(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run the docker driver E2E test")
	}
	sims := simulators.Start()
	defer sims.Close()
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	dp, err := dataplane.New(dataplane.Config{
		DataDir:                       dataDir,
		RepoRoot:                      repo,
		DriverMode:                    "docker",
		AllowPrivateProviderOverrides: true,
		ProviderEnv:                   map[string]string{"GOOGLE_ADK_BASE_URL": sims.GoogleADKBaseURL(), "GEMINI_API_KEY": "AIza-test-key"},
		MemoryStore:                   st,
		AuthBroker:                    vault.New("docker-e2e-vault-key", "http://127.0.0.1:8080"),
		ApprovalBroker:                broker.New(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dp.Close(context.Background())
	agent := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_docker_stop", Name: "docker-stop"},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessGoogleADK, Model: "gemini-2.5-flash"},
	}
	running := func() string {
		out, err := exec.Command("docker", "ps", "-q", "--filter", "name=yaaf-run_docker_stop").Output()
		if err != nil {
			t.Fatalf("docker ps: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Minute)
	defer stop()
	var once sync.Once
	wrote := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		// The simulator holds the second half of this answer back for a minute.
		done <- dp.RunTurn(ctx, "run_docker_stop", "thr_docker_stop", "usr_docker", agent, "Take your time with this one", nil, func(ev protocol.CanonicalEvent) {
			if ev.Type == protocol.EventMessageDelta {
				once.Do(func() { close(wrote) })
			}
		})
	}()
	select {
	case <-wrote:
	case err := <-done:
		t.Fatalf("the turn ended before it wrote anything: %v", err)
	case <-ctx.Done():
		t.Fatal("the turn wrote nothing")
	}
	if running() == "" {
		t.Fatal("no container is running for the turn")
	}
	began := time.Now()
	stop()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a stopped turn reported no error")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the turn did not end")
	}
	for deadline := time.Now().Add(20 * time.Second); running() != ""; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("container %s is still running %s after the stop", running(), time.Since(began).Round(time.Second))
		}
	}
}
