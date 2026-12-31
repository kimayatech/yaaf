package enterprise

import (
	"errors"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/spec"
)

func testBundle() Bundle {
	agent := func(name, system string) BundleAgent {
		a := BundleAgent{Name: name}
		a.Spec.Metadata.Name = name
		a.Spec.Instructions.System = system
		return a
	}
	return Bundle{
		Name: "desk", Version: "1.0.0",
		Questions: []BundleQuestion{{Key: "company", Prompt: "Company?", Required: true}, {Key: "tone", Prompt: "Tone?", Default: "plain"}},
		Agents:    []BundleAgent{agent("lead", "You work for {{company}}. Be {{ tone }}."), agent("helper", "Help.")},
		Schedules: []BundleSchedule{{Name: "daily", Agent: "lead", Cron: "0 9 * * *", Prompt: "Report for {{company}}"}},
	}
}

func TestBundleValidate(t *testing.T) {
	if err := testBundle().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Bundle){
		"name":             func(b *Bundle) { b.Name = "Desk!" },
		"version":          func(b *Bundle) { b.Version = "" },
		"agents":           func(b *Bundle) { b.Agents = nil },
		"agent twice":      func(b *Bundle) { b.Agents[1].Name = "lead" },
		"unknown delegate": func(b *Bundle) { b.Agents[0].Delegates = []string{"ghost"} },
		"own delegate":     func(b *Bundle) { b.Agents[0].Delegates = []string{"lead"} },
		"unknown server":   func(b *Bundle) { b.Agents[0].ToolServers = []string{"ghost"} },
		"unknown gallery":  func(b *Bundle) { b.ToolServers = []BundleToolServer{{Name: "x", Gallery: "ghost"}} },
		"gallery and url": func(b *Bundle) {
			b.ToolServers = []BundleToolServer{{Name: "x", Gallery: "stripe", URL: "https://x.example"}}
		},
		"neither":            func(b *Bundle) { b.ToolServers = []BundleToolServer{{Name: "x"}} },
		"schedule's agent":   func(b *Bundle) { b.Schedules[0].Agent = "ghost" },
		"eval's agent":       func(b *Bundle) { b.Evals = []BundleEval{{Name: "e", Agent: "ghost", Cases: []EvalCase{{}}}} },
		"question key twice": func(b *Bundle) { b.Questions[1].Key = "company" },
		"ids in the spec": func(b *Bundle) {
			b.Agents[0].Spec.Tools.BuiltIn.DelegateAgents = []string{"agt_1"}
		},
	} {
		b := testBundle()
		change(&b)
		if err := b.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := testBundle()
	ok.ToolServers = []BundleToolServer{{Name: "stripe", Gallery: "stripe"}, {Name: "own", URL: "https://tools.example.com/mcp", Auth: &spec.MCPAuthSpec{Type: "none"}}}
	ok.Agents[0].ToolServers = []string{"stripe", "own"}
	ok.Agents[0].Delegates = []string{"helper"}
	if err := ok.Validate(); err != nil {
		t.Errorf("a full bundle: %v", err)
	}
}

func TestBundleFill(t *testing.T) {
	b := testBundle()
	_, err := b.Fill(nil)
	var missing *MissingAnswersError
	if !errors.As(err, &missing) || len(missing.Keys) != 1 || missing.Keys[0] != "company" {
		t.Fatalf("missing answers: %v", err)
	}
	if _, err := b.Fill(map[string]string{"company": "Acme", "color": "red"}); err == nil {
		t.Error("an answer to no question was accepted")
	}
	got, err := b.Fill(map[string]string{"company": `Acme "Tools" {{tone}}`})
	if err != nil {
		t.Fatal(err)
	}
	// An answer goes in as it is: quotes don't break the bundle and its own {{...}} isn't filled.
	if want := `You work for Acme "Tools" {{tone}}. Be plain.`; got.Agents[0].Spec.Instructions.System != want {
		t.Errorf("system: %q, want %q", got.Agents[0].Spec.Instructions.System, want)
	}
	if !strings.HasPrefix(got.Schedules[0].Prompt, "Report for Acme") {
		t.Errorf("schedule: %q", got.Schedules[0].Prompt)
	}
	if got.Questions[0].Prompt != "Company?" {
		t.Errorf("questions changed: %v", got.Questions)
	}
	b.Agents[1].Spec.Instructions.System = "Ask {{nobody}}."
	if _, err := b.Fill(map[string]string{"company": "Acme"}); err == nil {
		t.Error("a blank with no question was accepted")
	}
}

// Every template that comes with yaaf is a valid bundle, fills in with its questions'
// defaults, and its agents are valid once a harness and model are chosen.
func TestBundleTemplates(t *testing.T) {
	templates := BundleTemplates()
	if len(templates) != 3 || templates[0].Name != "support-assistant" || templates[1].Name != "ops-copilot" || templates[2].Name != "scheduled-reporter" {
		t.Fatalf("templates: %d", len(templates))
	}
	for _, b := range templates {
		if b.Title == "" || b.Description == "" {
			t.Errorf("%s: no title or description", b.Name)
		}
		if err := b.Validate(); err != nil {
			t.Errorf("%s: %v", b.Name, err)
			continue
		}
		answers := map[string]string{}
		for _, q := range b.Questions {
			if q.Required {
				answers[q.Key] = "Acme"
			}
		}
		filled, err := b.Fill(answers)
		if err != nil {
			t.Errorf("%s: %v", b.Name, err)
			continue
		}
		for _, a := range filled.Agents {
			if a.Spec.Runtime.Harness != "" || a.Spec.Runtime.Model != "" {
				t.Errorf("%s/%s names a harness or model; the person applying it chooses", b.Name, a.Name)
			}
			sp := a.Spec
			sp.Runtime.Harness, sp.Runtime.Model = spec.HarnessClaudeAgentSDK, "claude-sonnet-4-6"
			if err := sp.Validate(); err != nil {
				t.Errorf("%s/%s: %v", b.Name, a.Name, err)
			}
			if strings.Contains(sp.Instructions.System, "{{") || !strings.Contains(sp.Metadata.Name, "Acme") {
				t.Errorf("%s/%s was not filled in: %q", b.Name, a.Name, sp.Metadata.Name)
			}
		}
	}
}

// The copilot template reads without asking: the reading tools of GitHub's and Linear's
// servers and its own memory are allowed, changes wait for a person, and tools named for
// deleting are blocked.
func TestOpsCopilotTemplateRules(t *testing.T) {
	var copilot spec.AgentSpec
	for _, b := range BundleTemplates() {
		if b.Name == "ops-copilot" {
			copilot = b.Agents[0].Spec
		}
	}
	for tool, want := range map[string]string{
		"github__get_file_contents":           "allow",
		"github__list_pull_requests":          "allow",
		"github__search_code":                 "allow",
		"github__issue_read":                  "allow",
		"github__pull_request_read":           "allow",
		"github__actions_get":                 "allow",
		"github__actions_list":                "allow",
		"linear__list_issues":                 "allow",
		"memory_search":                       "allow",
		"memory_store":                        "allow",
		"github__issue_write":                 "approve",
		"github__mark_all_notifications_read": "approve",
		"github__label_write":                 "approve",
		"github__create_pull_request":         "approve",
		"linear__create_issue":                "approve",
		"github__delete_file":                 "block",
		"linear__delete_comment":              "block",
	} {
		if got := spec.EvaluateToolCall([]string{tool}, nil, copilot, copilot.Policies.DefaultAction).Action; got != want {
			t.Errorf("%s is %s, want %s", tool, got, want)
		}
	}

	// The reporter has no tools its rules block.
	for _, b := range BundleTemplates() {
		if b.Name == "scheduled-reporter" && b.Agents[0].Spec.Tools.BuiltIn.Workspace.Enabled {
			t.Error("the reporter has a workspace that its rules block")
		}
	}
}
