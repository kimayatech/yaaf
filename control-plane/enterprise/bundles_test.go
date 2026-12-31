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
