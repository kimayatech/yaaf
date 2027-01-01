package enterprise

import (
	"errors"
	"slices"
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
	names := []string{}
	for _, b := range templates {
		names = append(names, b.Name)
	}
	if want := []string{"support-assistant", "customer-support", "hr-ops", "it-ops", "field-ops", "software-factory", "ops-copilot", "scheduled-reporter"}; !slices.Equal(names, want) {
		t.Fatalf("templates: %v, want %v", names, want)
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
			if strings.HasSuffix(q.Key, "_url") {
				answers[q.Key] = "https://tools.acme.example/mcp"
			}
			if q.Key == "repository" {
				answers[q.Key] = "github.com/Acme/shop"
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
			if strings.Contains(sp.Instructions.System, "{{") || !strings.Contains(sp.Metadata.Name+sp.Instructions.System, "Acme") {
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

// The support desk template: reads run, changes and refunds wait for the team and not for
// the customer, and nothing exports customer data.
func TestCustomerSupportTemplate(t *testing.T) {
	var desk Bundle
	for _, b := range BundleTemplates() {
		if b.Name == "customer-support" {
			desk = b
		}
	}
	filled, err := desk.Fill(map[string]string{"company": "Acme", "orders_url": "https://tools.acme.example/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	if err := filled.Validate(); err != nil {
		t.Fatal(err)
	}
	if s := filled.ToolServers[0]; s.URL != "https://tools.acme.example/mcp" || s.Auth == nil || s.Auth.SecretRef != "orders-api-key" || !s.Auth.SendIdentity {
		t.Errorf("the order system's tool server: %+v", s)
	}
	agents := map[string]spec.AgentSpec{}
	for _, a := range filled.Agents {
		agents[a.Name] = a.Spec
		if !a.Spec.StaffApprovals() {
			t.Errorf("%s lets its own user answer approvals", a.Name)
		}
		// The team needs longer than the default two minutes to answer.
		// The front desk outlasts the others, so that it can still answer when nobody did.
		want := 1500
		if a.Name == "front-desk" {
			want = 1800
		}
		if a.Spec.Policies.Budgets.SandboxTimeoutSec != want {
			t.Errorf("%s gives the team %d seconds", a.Name, a.Spec.Policies.Budgets.SandboxTimeoutSec)
		}
	}
	if d := filled.Agents[0].Delegates; filled.Agents[0].Name != "front-desk" || len(d) != 3 {
		t.Errorf("the front desk hands over to %v", d)
	}
	for _, c := range []struct{ agent, tool, want string }{
		{"orders", "orders__get_order", "allow"},
		{"orders", "orders__cancel_order", "approve"},
		{"orders", "orders__export_orders", "block"},
		{"billing", "orders__search_orders", "allow"},
		// Stripe and Linear hold more than this customer's data: nothing there runs
		// without the team, whatever the tools are called.
		{"billing", "stripe__list_charges", "approve"},
		{"billing", "stripe__stripe_api_read", "approve"},
		{"billing", "stripe__stripe_api_write", "approve"},
		{"billing", "stripe__export_customers", "block"},
		{"bug-desk", "linear__list_issues", "approve"},
		{"bug-desk", "linear__save_issue", "approve"},
		{"bug-desk", "linear__create_issue", "approve"},
		{"bug-desk", "linear__delete_issue", "block"},
	} {
		a := agents[c.agent]
		if got := spec.EvaluateToolCall([]string{c.tool}, nil, a, a.Policies.DefaultAction).Action; got != c.want {
			t.Errorf("%s: %s is %s, want %s", c.agent, c.tool, got, c.want)
		}
	}
}

// The HR desk template: an employee's own record is read without asking, everything else
// waits for HR and not for the employee, and payroll is out of reach.
func TestHROpsTemplate(t *testing.T) {
	var desk Bundle
	for _, b := range BundleTemplates() {
		if b.Name == "hr-ops" {
			desk = b
		}
	}
	filled, err := desk.Fill(map[string]string{"company": "Acme", "hr_url": "https://hr.acme.example/mcp", "handbook": "kn_1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := filled.Validate(); err != nil {
		t.Fatal(err)
	}
	if s := filled.ToolServers[0]; s.URL != "https://hr.acme.example/mcp" || s.Auth == nil || s.Auth.SecretRef != "hr-api-key" || !s.Auth.SendIdentity {
		t.Errorf("the HR system's tool server: %+v", s)
	}
	agents := map[string]spec.AgentSpec{}
	for _, a := range filled.Agents {
		agents[a.Name] = a.Spec
		if !a.Spec.StaffApprovals() {
			t.Errorf("%s lets its own user answer approvals", a.Name)
		}
		if k := a.Spec.Tools.BuiltIn.Knowledge; len(k) != 1 || k[0] != "kn_1" {
			t.Errorf("%s searches %v, not the handbook", a.Name, k)
		}
		// The desk outlasts the others, so that it can still answer when nobody in HR did.
		want := 1500
		if a.Name == "policy-desk" {
			want = 1800
			if len(a.ToolServers) != 0 {
				t.Errorf("the policy desk reaches %v itself", a.ToolServers)
			}
		}
		if a.Spec.Policies.Budgets.SandboxTimeoutSec != want {
			t.Errorf("%s gives HR %d seconds", a.Name, a.Spec.Policies.Budgets.SandboxTimeoutSec)
		}
	}
	if d := filled.Agents[0].Delegates; filled.Agents[0].Name != "policy-desk" || len(d) != 3 {
		t.Errorf("the policy desk hands over to %v", d)
	}
	for _, c := range []struct{ agent, tool, want string }{
		{"policy-desk", "search_knowledge", "allow"},
		{"policy-desk", "delegate_to_agent", "allow"},
		{"leave", "hr__get_leave_balance", "allow"},
		{"leave", "hr__list_team_absences", "allow"},
		{"leave", "search_knowledge", "allow"},
		{"leave", "read_document", "allow"},
		{"leave", "hr__create_leave_request", "approve"},
		{"leave", "hr__update_employee", "approve"},
		{"leave", "hr__get_payroll", "block"},
		{"leave", "payroll__get_payslip", "block"},
		{"onboarding", "hr__get_checklist", "allow"},
		{"onboarding", "hr__request_laptop", "approve"},
		{"onboarding", "hr__export_employees", "block"},
		{"letters", "hr__search_employees", "allow"},
		{"letters", "hr__send_letter", "approve"},
		{"letters", "hr__update_payroll_record", "block"},
	} {
		a := agents[c.agent]
		if got := spec.EvaluateToolCall([]string{c.tool}, nil, a, a.Policies.DefaultAction).Action; got != c.want {
			t.Errorf("%s: %s is %s, want %s", c.agent, c.tool, got, c.want)
		}
	}
	// The event that starts onboarding is made switched off, and its fields stay for the event.
	if len(filled.Triggers) != 1 {
		t.Fatalf("triggers: %+v", filled.Triggers)
	}
	tr := filled.Triggers[0]
	if tr.Agent != "onboarding" || tr.Source != "webhook" || tr.Enabled == nil || *tr.Enabled || !strings.Contains(tr.Prompt, "{{offer.name}}") || !strings.Contains(tr.Prompt, "Acme") {
		t.Errorf("the signed-offer trigger: %+v", tr)
	}
}

// The IT desk and the field service desk: reading runs, changes wait for the team, and the
// calls that only people make are blocked.
func TestOpsDeskTemplates(t *testing.T) {
	agents := map[string]spec.AgentSpec{}
	filled := map[string]Bundle{}
	for _, b := range BundleTemplates() {
		if b.Name != "it-ops" && b.Name != "field-ops" {
			continue
		}
		answers := map[string]string{"company": "Acme", "directory_url": "https://directory.acme.example/mcp", "monitoring_url": "https://monitoring.acme.example/mcp", "guides": "kn_guides"}
		if b.Name == "field-ops" {
			answers = map[string]string{"company": "Acme", "jobs_url": "https://jobs.acme.example/mcp", "manuals": "kn_manuals"}
		}
		f, err := b.Fill(answers)
		if err == nil {
			err = f.Validate()
		}
		if err != nil {
			t.Fatalf("%s: %v", b.Name, err)
		}
		filled[b.Name] = f
		for _, a := range f.Agents {
			agents[a.Name] = a.Spec
			if !a.Spec.StaffApprovals() {
				t.Errorf("%s lets its own user answer approvals", a.Name)
			}
			if len(a.Delegates) > 0 && a.Spec.Policies.Budgets.SandboxTimeoutSec != 1800 {
				t.Errorf("%s hands over and has %d seconds", a.Name, a.Spec.Policies.Budgets.SandboxTimeoutSec)
			}
		}
	}
	it, field := filled["it-ops"], filled["field-ops"]
	// The directory and the job system hear who asked. The monitoring server doesn't need to.
	if s := it.ToolServers; len(s) != 2 || !s[0].Auth.SendIdentity || s[1].Auth.SendIdentity || s[1].Auth.SecretRef != "monitoring-api-key" {
		t.Errorf("the IT desk's tool servers: %+v", s)
	}
	if s := field.ToolServers; len(s) != 1 || !s[0].Auth.SendIdentity || s[0].Auth.SecretRef != "jobs-api-key" {
		t.Errorf("the field desk's tool servers: %+v", s)
	}
	if s := it.Schedules; len(s) != 1 || s[0].Agent != "weekly-review" || s[0].Cron != "0 8 * * 1" || s[0].Enabled == nil || *s[0].Enabled {
		t.Errorf("the weekly review's schedule: %+v", s)
	}
	if tr := it.Triggers; len(tr) != 1 || tr[0].Agent != "on-call" || tr[0].Enabled == nil || *tr[0].Enabled || !strings.Contains(tr[0].Prompt, "{{alert.title}}") {
		t.Errorf("the alert trigger: %+v", tr)
	}
	for _, c := range []struct{ agent, tool, want string }{
		{"help-desk", "search_knowledge", "allow"},
		{"help-desk", "delegate_to_agent", "allow"},
		{"access", "directory__get_user", "allow"},
		{"access", "search_knowledge", "allow"},
		{"access", "directory__grant_access", "approve"},
		{"access", "directory__reset_password", "approve"},
		{"access", "directory__delete_user", "block"},
		{"on-call", "monitoring__query_logs", "allow"},
		{"on-call", "monitoring__list_deploys", "allow"},
		{"on-call", "monitoring__rollback", "approve"},
		{"on-call", "monitoring__restart_service", "approve"},
		{"weekly-review", "directory__list_seats", "allow"},
		{"weekly-review", "directory__revoke_seat", "block"},
		{"weekly-review", "directory__delete_user", "block"},

		{"job-guide", "jobs__find_jobs", "allow"},
		{"job-guide", "read_document", "allow"},
		{"job-guide", "delegate_to_agent", "allow"},
		{"job-guide", "memory:store", "allow"},
		{"job-guide", "jobs__update_job", "approve"},
		{"dispatcher", "delegate_to_agent", "allow"},
		{"dispatcher", "jobs__find_crews", "allow"},
		{"dispatcher", "jobs__reassign", "approve"},
		{"dispatcher", "jobs__cancel_job", "block"},
		{"parts", "jobs__get_stock", "allow"},
		{"parts", "jobs__order_part", "approve"},
		{"parts", "jobs__cancel_order", "block"},
		{"job-report", "jobs__get_job", "allow"},
		{"job-report", "jobs__file_report", "approve"},
		{"job-report", "jobs__export_customers", "block"},
	} {
		a, ok := agents[c.agent]
		if !ok {
			t.Fatalf("no agent %s", c.agent)
		}
		if got := spec.EvaluateToolCall([]string{c.tool}, nil, a, a.Policies.DefaultAction).Action; got != c.want {
			t.Errorf("%s: %s is %s, want %s", c.agent, c.tool, got, c.want)
		}
	}
}

func TestBundleTriggers(t *testing.T) {
	b := Bundle{
		Name: "desk", Version: "1",
		Questions: []BundleQuestion{{Key: "company", Prompt: "Company?", Required: true}},
		Agents:    []BundleAgent{{Name: "lead"}},
		Triggers:  []BundleTrigger{{Name: "new-ticket", Agent: "lead", Prompt: "For {{company}}: {{ticket.title}} {{ action }}"}},
	}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	// The answer is filled in. What isn't a question is the event's, and stays.
	got, err := b.Fill(map[string]string{"company": "Acme"})
	if err != nil || got.Triggers[0].Prompt != "For Acme: {{ticket.title}} {{ action }}" {
		t.Fatalf("filled: %q %v", got.Triggers[0].Prompt, err)
	}
	// Only there: elsewhere a key without a question is still a mistake.
	b.Triggers[0].Name = "{{ticket}}"
	if _, err := b.Fill(map[string]string{"company": "Acme"}); err == nil {
		t.Error("a key without a question outside a trigger's prompt was accepted")
	}
	tr, err := got.Triggers[0].Trigger("acme", "agt_1")
	if err != nil || tr.Environment != "dev" || tr.Source != TriggerWebhook || !tr.Enabled || tr.RunsPerDay != DefaultTriggerRunsPerDay {
		t.Errorf("the trigger: %+v %v", tr, err)
	}
	for name, bad := range map[string]BundleTrigger{
		"no agent":  {Name: "t", Agent: "nobody", Prompt: "x"},
		"no prompt": {Name: "t", Agent: "lead"},
		"twice":     {Name: "new-ticket", Agent: "lead", Prompt: "x"},
	} {
		c := b
		c.Triggers = []BundleTrigger{{Name: "new-ticket", Agent: "lead", Prompt: "x"}, bad}
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSoftwareFactoryTemplate(t *testing.T) {
	var factory Bundle
	for _, b := range BundleTemplates() {
		if b.Name == "software-factory" {
			factory = b
		}
	}
	filled, err := factory.Fill(map[string]string{"repository": "github.com/acme/shop", "git_access": "git_1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := filled.Validate(); err != nil {
		t.Fatal(err)
	}
	agents := map[string]spec.AgentSpec{}
	for _, a := range filled.Agents {
		sp := a.Spec
		// As apply does: the runtime comes from beside the bundle.
		sp.Runtime.Harness, sp.Runtime.Model = spec.HarnessClaudeAgentSDK, "claude-sonnet-4-6"
		if err := sp.Validate(); err != nil {
			t.Errorf("%s: %v", a.Name, err)
		}
		agents[a.Name] = sp
		if !sp.StaffApprovals() {
			t.Errorf("%s lets its own user answer approvals", a.Name)
		}
		repos := sp.Runtime.Repositories
		// Only the coder can push. The others still get the tools for pull requests,
		// which a read-only repository has only when it asks for them.
		if len(repos) != 1 || repos[0].URL != "https://github.com/acme/shop" || repos[0].ReadOnly == (a.Name == "coder") || repos[0].PullRequests == (a.Name == "coder") {
			t.Errorf("%s works in %+v", a.Name, repos)
		}
		// Without the shell setting an agent has no file tools at all.
		if w := sp.Tools.BuiltIn.Workspace; !w.Enabled || !w.Bash {
			t.Errorf("%s has no workspace tools: %+v", a.Name, w)
		}
	}
	if d := filled.Agents[0].Delegates; filled.Agents[0].Name != "planner" || !slices.Equal(d, []string{"coder", "reviewer"}) {
		t.Errorf("the planner gives tasks to %v", d)
	}
	if c := agents["coder"].Policies.Checks; len(c) != 1 || c[0].Command != "npm ci && npm test" {
		t.Errorf("the coder's checks: %+v", c)
	}
	for _, c := range []struct{ agent, tool, want string }{
		// A person reads the plan before anything is built.
		{"planner", "start_task", "approve"},
		// Nobody watches these runs, so what an agent needs must not wait for a person,
		// and what it must not do is refused at once.
		{"planner", "workspace_read_file", "allow"},
		{"planner", "Grep", "allow"},
		{"planner", "workspace_bash", "block"},
		{"planner", "Write", "block"},
		{"coder", "Bash", "allow"},
		{"coder", "Edit", "allow"},
		{"reviewer", "workspace_bash", "allow"},
		{"triage", "Read", "allow"},
		{"triage", "Glob", "allow"},
		{"triage", "Bash", "block"},
		{"triage", "workspace_write_file", "block"},
		{"triage", "Edit", "block"},
		{"release", "workspace_search_files", "allow"},
		{"release", "workspace_bash", "block"},
		{"planner", "list_tasks", "allow"},
		{"planner", "github__add_issue_comment", "allow"},
		{"planner", "github__create_pull_request", "approve"},
		{"coder", "github__create_pull_request", "allow"},
		{"coder", "github__pull_request_read", "allow"},
		// No agent has a tool that merges. One that appeared would wait for the team.
		{"coder", "github__merge_pull_request", "approve"},
		{"reviewer", "github__add_issue_comment", "allow"},
		{"reviewer", "github__update_pull_request", "approve"},
		{"triage", "github__add_issue_comment", "allow"},
		{"release", "github__create_pull_request", "approve"},
	} {
		a := agents[c.agent]
		// Claude's own tools are checked under yaaf's names for them too, as its worker does.
		names := append([]string{c.tool}, map[string][]string{
			"Read": {"workspace_read_file"}, "Write": {"workspace_write_file"}, "Edit": {"workspace_write_file", "workspace_edit_file"},
			"Glob": {"workspace_list_files"}, "Grep": {"workspace_read_file", "workspace_search_files"}, "Bash": {"workspace_bash"},
		}[c.tool]...)
		if got := spec.EvaluateToolCall(names, nil, a, a.Policies.DefaultAction).Action; got != c.want {
			t.Errorf("%s: %s is %s, want %s", c.agent, c.tool, got, c.want)
		}
	}
	// Every trigger is for the one repository and Git access, starts switched off, and
	// only the labelled issue starts a piece of work.
	if len(filled.Triggers) != 3 {
		t.Fatalf("triggers: %+v", filled.Triggers)
	}
	for _, bt := range filled.Triggers {
		tr, err := bt.Trigger("acme", "agt_1")
		if err != nil || tr.Enabled || tr.GitHub == nil || tr.GitHub.GitAccessID != "git_1" || !slices.Equal(tr.GitHub.Repositories, []string{"github.com/acme/shop"}) {
			t.Errorf("trigger %s: %+v %v", bt.Name, tr, err)
		}
		if (tr.Work != nil) != (bt.Name == "labelled-issue") {
			t.Errorf("trigger %s: work is %+v", bt.Name, tr.Work)
		}
	}
	if c := filled.Triggers[0].Conditions; len(c) != 1 || c[0].Field != "label.name" || !slices.Equal(c[0].Values, []string{"agent"}) {
		t.Errorf("the label that starts work: %+v", c)
	}
}
