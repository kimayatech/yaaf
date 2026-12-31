package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// shellHarness is a way to run an agent. bash is what its shell is called.
type shellHarness struct{ name, harness, model, claudeMode, bash string }

var shellHarnesses = []shellHarness{
	{"openai", spec.HarnessOpenAIAgents, "gpt-4.1", "", "workspace_bash"},
	{"pi", spec.HarnessPi, "qwen2.5-coder:32b", "", "workspace_bash"},
	{"google adk", spec.HarnessGoogleADK, "gemini-2.5-flash", "", "workspace_bash"},
	{"antigravity", spec.HarnessAntigravitySDK, "gemini-2.5-flash", "", "workspace_bash"},
	{"claude messages", spec.HarnessClaudeAgentSDK, "claude-sonnet-4-6", "messages", "workspace_bash"},
	{"claude agent sdk", spec.HarnessClaudeAgentSDK, "claude-sonnet-4-6", "agent-sdk", "Bash"},
}

// BuildSandboxBin puts yaaf-sandbox where the docker driver finds it, as `make build` does.
var BuildSandboxBin = sync.OnceValue(func() error {
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", "bin/yaaf-sandbox-linux-"+runtime.GOARCH, "./runtime/cmd/yaaf-sandbox")
	cmd.Dir, cmd.Env = "..", append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build yaaf-sandbox: %w\n%s", err, out)
	}
	return nil
})

type shellLab struct {
	t      *testing.T
	dp     *dataplane.AgentPlane
	agent  spec.AgentSpec
	broker *broker.Broker
	// answer decides about calls that need approval.
	answer func(tool string, args map[string]any) (bool, map[string]any)
	n      int
	// env and repos are what the runs' sandboxes have, if set.
	env   *spec.SandboxEnvironment
	repos []spec.Repository
}

func newShellLab(t *testing.T, cfg dataplane.Config, h shellHarness) *shellLab {
	t.Helper()
	sims := simulators.Start()
	t.Cleanup(sims.Close)
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir, cfg.RepoRoot = tempDataDir(t), repo
	st, err := store.New(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	l := &shellLab{t: t, broker: broker.New()}
	cfg.AllowPrivateProviderOverrides = true
	cfg.ProviderEnv = map[string]string{
		"ANTHROPIC_BASE_URL": sims.AnthropicBaseURL(), "ANTHROPIC_API_KEY": "sk-ant-test", "YAAF_CLAUDE_MODE": h.claudeMode,
		"OPENAI_BASE_URL": sims.OpenAIBaseURL(), "OPENAI_API_KEY": "sk-test",
		"PI_BASE_URL": sims.PiBaseURL(), "PI_API_KEY": "sk-pi-test",
		"GOOGLE_ADK_BASE_URL": sims.GoogleADKBaseURL(), "GEMINI_API_KEY": "AIza-test-key",
	}
	cfg.MemoryStore, cfg.AuthBroker, cfg.ApprovalBroker = st, vault.New("shell-e2e-vault-key", "http://127.0.0.1:8080"), l.broker
	if l.dp, err = dataplane.New(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.dp.Close(context.Background()) })
	l.agent = spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_shell", Name: "shell-test"},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: h.harness, Model: h.model},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
		Policies:     spec.PoliciesSpec{DefaultAction: "allow"},
	}
	return l
}

type toolCall struct {
	name string
	args map[string]any
}

// turn has the agent call tools, one after the other. It returns what each one answered, and
// the run's events.
func (l *shellLab) turn(calls ...toolCall) (results []string, events []protocol.CanonicalEvent) {
	l.t.Helper()
	var b strings.Builder
	b.WriteString("call tools: ")
	for _, c := range calls {
		args, _ := json.Marshal(c.args)
		fmt.Fprintf(&b, "%s %s ;; ", c.name, args)
	}
	results, events = l.prompt(b.String() + "end")
	if len(results) != len(calls) {
		out, _ := json.MarshalIndent(events, "", " ")
		l.t.Fatalf("%d results for %d calls\n%s", len(results), len(calls), out)
	}
	return results, events
}

// say returns the agent's answer to a prompt.
func (l *shellLab) say(prompt string) string {
	l.t.Helper()
	_, events := l.prompt(prompt)
	text, _ := EventsOf(events, protocol.EventRunCompleted)[0]["finalText"].(string)
	return text
}

func (l *shellLab) prompt(prompt string) (results []string, events []protocol.CanonicalEvent) {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if l.env != nil {
		ctx = dataplane.WithSandboxEnvironment(ctx, l.env)
	}
	ctx = dataplane.WithRepositories(ctx, l.repos)
	l.n++
	run := fmt.Sprintf("run_shell_%d", l.n)
	var mu sync.Mutex
	completed := false
	start := time.Now()
	err := l.dp.RunTurn(ctx, run, "thr_shell", "usr_shell", l.agent, prompt, nil, func(ev protocol.CanonicalEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, ev)
		switch ev.Type {
		case protocol.EventToolCallResult:
			results = append(results, fmt.Sprint(ev.Payload["output"]))
		case protocol.EventRunCompleted:
			completed = true
		case protocol.EventApprovalRequired:
			id, _ := ev.Payload["callId"].(string)
			tool, _ := ev.Payload["toolName"].(string)
			args, _ := ev.Payload["args"].(map[string]any)
			l.broker.Publish(ev) // as the server does: the call waits from here on, however fast the answer is
			go func() {
				ok, edited := l.answer(tool, args)
				_ = l.broker.ResolveApprovalWithEdits(run, id, ok, "said the test", edited)
			}()
		}
	})
	l.t.Logf("%s took %s: %q", run, time.Since(start).Round(time.Millisecond), results)
	if err != nil || !completed {
		out, _ := json.MarshalIndent(events, "", " ")
		l.t.Fatalf("%v, completed %v\n%s", err, completed, out)
	}
	return results, events
}

func (l *shellLab) has(got, want string) {
	l.t.Helper()
	if !strings.Contains(got, want) {
		l.t.Errorf("%q, want it to have %q", got, want)
	}
}

// worksWithShell has an agent write a program, run it, repair it and find it again in its next
// turn, under rules that ask a person and that refuse.
func worksWithShell(t *testing.T, cfg dataplane.Config, h shellHarness) {
	l := newShellLab(t, cfg, h)
	bash := func(command string) toolCall { return toolCall{h.bash, map[string]any{"command": command}} }
	served := h.bash == "workspace_bash" // the shell is yaaf's, with its file tools

	got, _ := l.turn(
		bash(`mkdir -p src && printf 'echo $(($1 - $2))\n' > src/add.sh && cd src && echo made`),
		bash(`sh ./add.sh 2 2 2>&1 || sh src/add.sh 2 2; echo "keys: $(env | grep -ci -e api_key -e yaaf_sess)"; exit 3`),
	)
	l.has(got[0], "made")
	l.has(got[1], "0\n")
	l.has(got[1], "3") // the exit code
	if served {
		l.has(got[1], "keys: 0\n")
		got, events := l.turn(
			toolCall{"workspace_edit_file", map[string]any{"path": "src/add.sh", "oldText": "$1 - $2", "newText": "$1 + $2"}},
			toolCall{"workspace_write_file", map[string]any{"path": "notes/done.txt", "content": "repaired\n"}},
			toolCall{"workspace_search_files", map[string]any{"pattern": `\+`, "glob": "*.sh"}},
			toolCall{"workspace_read_file", map[string]any{"path": "notes/done.txt"}},
			toolCall{"workspace_list_files", map[string]any{}},
			toolCall{"workspace_read_file", map[string]any{"path": "/etc/passwd"}},
		)
		for i, want := range []string{"Replaced it", "Wrote 9 bytes", "src/add.sh:1: echo $(($1 + $2))", "repaired", "notes/done.txt\nsrc/add.sh", "outside the workspace"} {
			l.has(got[i], want)
		}
		if made := EventsOf(events, protocol.EventArtifactCreated); len(made) != 1 || made[0]["name"] != "notes/done.txt" {
			t.Errorf("files made: %v", made)
		}
	} else {
		l.turn(bash(`sed -i 's/-/+/' src/add.sh`))
	}
	got, _ = l.turn(bash("pwd; sh src/add.sh 2 2"))
	l.has(got[0], "\n4") // and it starts in the workspace again

	// A person is asked. They can say no, and change the command.
	l.agent.Policies.Approvals.RequireApprovalFor = []string{"workspace_bash"}
	l.answer = func(tool string, args map[string]any) (bool, map[string]any) {
		command, _ := args["command"].(string)
		if strings.Contains(command, "rm ") {
			return false, nil
		}
		time.Sleep(time.Second)
		edited := map[string]any{"command": strings.Replace(command, "9", "10", 1)}
		return true, edited
	}
	got, events := l.turn(bash("sh src/add.sh 9 1"), bash("rm -r src"), bash("sh src/add.sh 1 1; ls"))
	l.has(got[0], "11")
	l.has(got[1], "said the test")
	l.has(got[2], "2\n")
	l.has(got[2], "src")
	asked := EventsOf(events, protocol.EventApprovalRequired)
	if len(asked) != 3 || len(EventsOf(events, protocol.EventApprovalResolved)) != 3 || asked[1]["args"].(map[string]any)["command"] != "rm -r src" {
		t.Errorf("asked: %v", asked)
	}

	// Rules for single commands: ls and cd may run, rm may not, and a person is asked about the
	// rest.
	rule := func(action, command string) spec.ToolPolicyRule {
		return spec.ToolPolicyRule{Pattern: "workspace:bash", Action: action, Command: command}
	}
	l.agent.Policies = spec.PoliciesSpec{DefaultAction: "allow", ToolRules: []spec.ToolPolicyRule{
		rule(spec.PolicyActionApprove, ""), rule(spec.PolicyActionAllow, "ls"), rule(spec.PolicyActionAllow, "cd"), rule(spec.PolicyActionBlock, "rm"),
	}}
	l.answer = func(string, map[string]any) (bool, map[string]any) { return true, nil }
	got, events = l.turn(bash("(cd src && ls)"), bash("ls && /bin/rm -r src"), bash("sh src/add.sh 3 4"))
	l.has(got[0], "add.sh")
	l.has(got[1], `Blocked by agent rule "rm"`)
	asked = EventsOf(events, protocol.EventApprovalRequired)
	if len(asked) != 1 || asked[0]["args"].(map[string]any)["command"] != "sh src/add.sh 3 4" {
		t.Errorf("asked about commands: %v", asked)
	}
	l.has(got[2], "7") // so src is still there

	// A rule that refuses, whichever name it has for the shell.
	l.agent.Policies = spec.PoliciesSpec{DefaultAction: "allow", ToolRules: []spec.ToolPolicyRule{{Pattern: "workspace:bash", Action: spec.PolicyActionBlock, Reason: "no shell on Fridays"}}}
	if served {
		got, events = l.turn(bash("echo no > no.txt"), toolCall{"workspace_list_files", map[string]any{}})
		l.has(got[0], "no shell on Fridays")
		if strings.Contains(got[1], "no.txt") || len(EventsOf(events, protocol.EventPolicyBlocked)) != 1 {
			t.Errorf("a blocked command: %q", got)
		}
	}
}

func TestE2E_ShellOnDocker(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	if err := BuildSandboxBin(); err != nil {
		t.Fatal(err)
	}
	for _, h := range shellHarnesses {
		t.Run(h.name, func(t *testing.T) {
			t.Parallel()
			worksWithShell(t, dataplane.Config{DriverMode: "docker"}, h)
		})
	}
}

// Needs the worker images of the harnesses, by the names that the variables give.
func TestE2E_ShellOnKubernetes(t *testing.T) {
	cfg, _, _ := k8sConfig(t)
	onEveryImage(t, cfg, func(t *testing.T, h shellHarness) { worksWithShell(t, cfg, h) })
}

// onEveryImage runs a test for each harness whose image is set, one by one, because the
// proxies have fixed ports.
func onEveryImage(t *testing.T, cfg dataplane.Config, test func(t *testing.T, h shellHarness)) {
	images := map[string]string{
		spec.HarnessOpenAIAgents: "OPENAI", spec.HarnessPi: "PI", spec.HarnessGoogleADK: "PYTHON", spec.HarnessAntigravitySDK: "ANTIGRAVITY",
	}
	for harness, name := range images {
		cfg.GKEConfig.HarnessImages[harness] = os.Getenv("YAAF_SANDBOX_IMAGE_" + name)
	}
	for _, h := range shellHarnesses {
		t.Run(h.name, func(t *testing.T) {
			if cfg.GKEConfig.HarnessImages[h.harness] == "" {
				t.Skip("no YAAF_SANDBOX_IMAGE_" + images[h.harness])
			}
			test(t, h)
		})
	}
}

// The process driver has a shell only if the operator allows it.
func TestE2E_ShellOnTheHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a Unix shell")
	}
	for _, h := range shellHarnesses {
		t.Run(h.name, func(t *testing.T) {
			l := newShellLab(t, dataplane.Config{}, h)
			if h.bash != "Bash" { // which the simulated Claude would call anyway
				_, events := l.turn(toolCall{"workspace_list_files", nil})
				if off := EventsOf(events, protocol.EventPolicyWarning); len(off) != 1 || off[0]["toolName"] != "Bash" {
					t.Errorf("without YAAF_ALLOW_PROCESS_BASH: %v", off)
				}
			}
			t.Setenv("YAAF_ALLOW_PROCESS_BASH", "1")
			worksWithShell(t, dataplane.Config{}, h)
		})
	}
}
