package enterprise

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kimayatech/yaaf/control-plane/triggers"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/spec"
)

// StateBundle is the persistence kind for the bundles a workspace has applied.
const StateBundle = "bundle"

// A Bundle describes a whole setup: agents that can name each other, the tool servers they
// use, schedules and evals. Applying it to a workspace creates or updates all of it.
type Bundle struct {
	// Name identifies the bundle in a workspace: applying a bundle of the same name again
	// updates what the first one created.
	Name        string `json:"name"`
	Version     string `json:"version"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	// Questions are asked before the bundle is applied. An answer replaces {{key}} in
	// every text of the bundle.
	Questions   []BundleQuestion   `json:"questions,omitempty"`
	ToolServers []BundleToolServer `json:"toolServers,omitempty"`
	Agents      []BundleAgent      `json:"agents"`
	Schedules   []BundleSchedule   `json:"schedules,omitempty"`
	Triggers    []BundleTrigger    `json:"triggers,omitempty"`
	Evals       []BundleEval       `json:"evals,omitempty"`
}

type BundleQuestion struct {
	Key      string `json:"key"`
	Prompt   string `json:"prompt"`
	Default  string `json:"default,omitempty"`
	Required bool   `json:"required,omitempty"`
}

// BundleToolServer is a tool server the bundle's agents use: one of the known servers, by
// its key, or any other by address and sign-in.
type BundleToolServer struct {
	Name        string            `json:"name"`
	Gallery     string            `json:"gallery,omitempty"`
	URL         string            `json:"url,omitempty"`
	Auth        *spec.MCPAuthSpec `json:"auth,omitempty"`
	Description string            `json:"description,omitempty"`
}

// BundleAgent is one agent. Name is how the rest of the bundle refers to it.
type BundleAgent struct {
	Name string         `json:"name"`
	Spec spec.AgentSpec `json:"spec"`
	// ToolServers names the bundle's tool servers this agent uses.
	ToolServers []string `json:"toolServers,omitempty"`
	// Delegates names the bundle's agents this one may hand work to.
	Delegates []string `json:"delegates,omitempty"`
}

type BundleSchedule struct {
	Name    string `json:"name"`
	Agent   string `json:"agent"`
	Cron    string `json:"cron"`
	Prompt  string `json:"prompt"`
	Enabled *bool  `json:"enabled,omitempty"`
}

// BundleTrigger starts an agent of the bundle when an event arrives: a signed webhook, or
// an event of a GitHub App the workspace has given access to. In its prompt, {{key}} is an
// answer if the bundle asks that question, and a field of the event otherwise.
type BundleTrigger struct {
	Name   string         `json:"name"`
	Agent  string         `json:"agent"`
	Source string         `json:"source,omitempty"`
	GitHub *GitHubTrigger `json:"github,omitempty"`
	Prompt string         `json:"prompt"`
	// Conditions say which events count.
	Conditions []triggers.Condition `json:"conditions,omitempty"`
	// Work has events start pieces of work instead of single runs.
	Work *WorkTrigger `json:"work,omitempty"`
	// Environment is the agent's environment the runs use. A bundle's agents land in
	// dev, so that is the default.
	Environment string `json:"environment,omitempty"`
	RunsPerDay  int    `json:"runsPerDay,omitempty"`
	Enabled     *bool  `json:"enabled,omitempty"`
}

// Trigger returns the trigger this part describes, checked and with its defaults, for the
// agent with that id.
func (bt BundleTrigger) Trigger(tenant, agentID string) (Trigger, error) {
	t := Trigger{
		TenantID: tenant, AgentID: agentID, Name: bt.Name, Source: bt.Source, GitHub: bt.GitHub, Prompt: bt.Prompt,
		Conditions: bt.Conditions, Work: bt.Work, Environment: bt.Environment, RunsPerDay: bt.RunsPerDay, Enabled: bt.Enabled == nil || *bt.Enabled,
	}
	if t.Environment == "" {
		t.Environment = "dev"
	}
	return t, t.Validate()
}

// TriggerLimit is the most triggers a workspace can have, given the limit set for it.
func TriggerLimit(limit int) int {
	if limit <= 0 || limit > maxTriggers {
		return maxTriggers
	}
	return limit
}

type BundleEval struct {
	Name  string     `json:"name"`
	Agent string     `json:"agent"`
	Cases []EvalCase `json:"cases"`
}

const (
	maxBundleAgents    = 20
	maxBundleParts     = 50
	maxBundleQuestions = 20
)

var (
	bundleName    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	bundleKey     = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,39}$`)
	bundleVersion = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,39}$`)
	bundleBlank   = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)
)

// Validate checks a bundle's own shape: names, references between its parts and sizes.
// The agent specs are checked when they are applied.
func (b Bundle) Validate() error {
	if !bundleName.MatchString(b.Name) {
		return errors.New("name: use lower-case letters, digits and dashes, at most 63")
	}
	if !bundleVersion.MatchString(b.Version) {
		return errors.New("version: give one, such as 1.0.0")
	}
	if len(b.Agents) == 0 || len(b.Agents) > maxBundleAgents {
		return fmt.Errorf("agents: give 1 to %d", maxBundleAgents)
	}
	if len(b.Questions) > maxBundleQuestions || len(b.ToolServers) > maxBundleParts || len(b.Schedules) > maxBundleParts || len(b.Triggers) > maxBundleParts || len(b.Evals) > maxBundleParts {
		return fmt.Errorf("a bundle has at most %d questions and %d tool servers, schedules, triggers and evals each", maxBundleQuestions, maxBundleParts)
	}
	seen := map[string]bool{}
	for i, q := range b.Questions {
		if !bundleKey.MatchString(q.Key) || seen[q.Key] {
			return fmt.Errorf("questions[%d].key: use letters, digits and _, starting with a letter, each key once", i)
		}
		if strings.TrimSpace(q.Prompt) == "" {
			return fmt.Errorf("questions[%d].prompt is required", i)
		}
		seen[q.Key] = true
	}
	servers := map[string]bool{}
	for i, t := range b.ToolServers {
		if !bundleName.MatchString(t.Name) || servers[t.Name] {
			return fmt.Errorf("toolServers[%d].name: use lower-case letters, digits and dashes, each name once", i)
		}
		servers[t.Name] = true
		if (t.Gallery == "") == (t.URL == "") {
			return fmt.Errorf("toolServers[%d]: give either gallery or url", i)
		}
		if t.Gallery != "" && t.Auth != nil {
			return fmt.Errorf("toolServers[%d]: a known server brings its own sign-in; leave auth out", i)
		}
		if t.Gallery != "" && !slices.ContainsFunc(MCPGallery(), func(g MCPGalleryEntry) bool { return g.Key == t.Gallery }) {
			return fmt.Errorf("toolServers[%d].gallery: %q is not a known server", i, t.Gallery)
		}
	}
	agents := map[string]bool{}
	for i, a := range b.Agents {
		if !bundleName.MatchString(a.Name) || agents[a.Name] {
			return fmt.Errorf("agents[%d].name: use lower-case letters, digits and dashes, each name once", i)
		}
		agents[a.Name] = true
		if a.Spec.Metadata.ID != "" || len(a.Spec.Tools.BuiltIn.DelegateAgents) > 0 {
			return fmt.Errorf("agents[%d]: leave spec.metadata.id and spec.tools.builtIn.delegateAgents out; name other agents under delegates", i)
		}
		for _, t := range a.ToolServers {
			if !servers[t] {
				return fmt.Errorf("agents[%d].toolServers: the bundle has no tool server %q", i, t)
			}
		}
	}
	for i, a := range b.Agents {
		for _, d := range a.Delegates {
			if !agents[d] || d == a.Name {
				return fmt.Errorf("agents[%d].delegates: %q is not another agent of the bundle", i, d)
			}
		}
	}
	names := map[string]bool{}
	for i, sc := range b.Schedules {
		if strings.TrimSpace(sc.Name) == "" || names[sc.Name] || !agents[sc.Agent] || strings.TrimSpace(sc.Cron) == "" || strings.TrimSpace(sc.Prompt) == "" {
			return fmt.Errorf("schedules[%d]: give a name of its own, an agent of the bundle, cron and prompt", i)
		}
		names[sc.Name] = true
	}
	names = map[string]bool{}
	for i, tr := range b.Triggers {
		if strings.TrimSpace(tr.Name) == "" || names[tr.Name] || !agents[tr.Agent] || strings.TrimSpace(tr.Prompt) == "" {
			return fmt.Errorf("triggers[%d]: give a name of its own, an agent of the bundle and a prompt", i)
		}
		names[tr.Name] = true
	}
	names = map[string]bool{}
	for i, ev := range b.Evals {
		if strings.TrimSpace(ev.Name) == "" || names[ev.Name] || !agents[ev.Agent] || len(ev.Cases) == 0 {
			return fmt.Errorf("evals[%d]: give a name of its own, an agent of the bundle and at least one case", i)
		}
		names[ev.Name] = true
	}
	return nil
}

// MissingAnswersError names the required questions that got no answer.
type MissingAnswersError struct{ Keys []string }

func (e *MissingAnswersError) Error() string {
	return "these questions need an answer: " + strings.Join(e.Keys, ", ")
}

// Fill returns the bundle with every {{key}} replaced by the answer to that question, or
// its default. It fails if a required question has no answer, an answer is for no
// question, or a text names a key the bundle doesn't ask for.
func (b Bundle) Fill(answers map[string]string) (Bundle, error) {
	values := map[string]string{}
	var missing []string
	for _, q := range b.Questions {
		v := strings.TrimSpace(answers[q.Key])
		if v == "" {
			v = q.Default
		}
		if v == "" && q.Required {
			missing = append(missing, q.Key)
		}
		values[q.Key] = v
	}
	for k := range answers {
		if _, ok := values[k]; !ok {
			return Bundle{}, fmt.Errorf("answers: the bundle has no question %q", k)
		}
	}
	if len(missing) > 0 {
		return Bundle{}, &MissingAnswersError{Keys: missing}
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return Bundle{}, err
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return Bundle{}, err
	}
	// A trigger's prompt is a template over the event as well: what isn't an answer there
	// is a field of the event, and stays.
	eventText := regexp.MustCompile(`^/triggers/\d+/prompt$`)
	var unknown []string
	var fill func(v any, path string) any
	fill = func(v any, path string) any {
		switch x := v.(type) {
		case string:
			if strings.HasPrefix(path, "/questions/") {
				return x // a question's own words aren't filled in
			}
			return bundleBlank.ReplaceAllStringFunc(x, func(m string) string {
				key := bundleBlank.FindStringSubmatch(m)[1]
				val, ok := values[key]
				if !ok && eventText.MatchString(path) {
					return m
				}
				if !ok {
					if !slices.Contains(unknown, key) {
						unknown = append(unknown, key)
					}
					return m
				}
				return val
			})
		case []any:
			for i := range x {
				x[i] = fill(x[i], fmt.Sprintf("%s/%d", path, i))
			}
		case map[string]any:
			for k := range x {
				x[k] = fill(x[k], path+"/"+k)
			}
		}
		return v
	}
	tree = fill(tree, "")
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return Bundle{}, fmt.Errorf("the bundle uses {{%s}} without a question for it", strings.Join(unknown, "}}, {{"))
	}
	raw, _ = json.Marshal(tree)
	var out Bundle
	if err := json.Unmarshal(raw, &out); err != nil {
		return Bundle{}, err
	}
	return out, nil
}

// AppliedBundle records what applying a bundle made in a workspace, so that the next apply
// updates it and can say what changes.
type AppliedBundle struct {
	TenantID  string                  `json:"tenantId"`
	Name      string                  `json:"name"`
	Version   string                  `json:"version"`
	Title     string                  `json:"title,omitempty"`
	Answers   map[string]string       `json:"answers,omitempty"`
	Agents    map[string]AppliedAgent `json:"agents"`              // by the agent's name in the bundle
	Schedules map[string]string       `json:"schedules,omitempty"` // schedule ids, by name in the bundle
	Triggers  map[string]string       `json:"triggers,omitempty"`  // trigger ids, by name in the bundle
	// Evals are kept as the bundle gave them, with their answers filled in, to run on demand.
	Evals []BundleEval `json:"evals,omitempty"`
	// Incomplete says the last apply stopped halfway. Version is then still the last one
	// that finished, or empty if none has. Agents, Schedules and Answers are those of
	// the apply that stopped, so that the next one goes on from there.
	Incomplete bool `json:"incomplete,omitempty"`
	// Attempted is the version the apply that stopped was writing.
	Attempted string `json:"attempted,omitempty"`
	// StaleSchedules are schedules a changed one replaced and that could not be deleted
	// then. The next apply deletes them.
	StaleSchedules []string  `json:"staleSchedules,omitempty"`
	AppliedBy      string    `json:"appliedBy,omitempty"`
	AppliedAt      time.Time `json:"appliedAt"`
	CreatedAt      time.Time `json:"createdAt"`
}

// AppliedAgent is an agent a bundle made: its id, the version the bundle last wrote and a
// hash of the spec it wrote then.
type AppliedAgent struct {
	ID       string `json:"id"`
	Version  int    `json:"version"`
	SpecHash string `json:"specHash"`
	// Spec is the spec the bundle asked for, kept to say what a later version changes.
	Spec *spec.AgentSpec `json:"spec,omitempty"`
}

func appliedBundleID(tenant, name string) string { return tenant + "/" + name }

// AppliedBundles lists the bundles a workspace has applied, by name. It reads the shared
// store each time.
func (g *Governance) AppliedBundles(tenant string) ([]AppliedBundle, error) {
	g.mu.RLock()
	p := g.persist
	all := maps.Clone(g.bundles)
	g.mu.RUnlock()
	if p != nil {
		raw, err := p.ListState(StateBundle)
		if err != nil {
			return nil, fmt.Errorf("reading the applied bundles: %w", err)
		}
		all = map[string]AppliedBundle{}
		for id, b := range raw {
			var a AppliedBundle
			if err := json.Unmarshal(b, &a); err != nil {
				return nil, fmt.Errorf("reading the applied bundle %s: %w", id, err)
			}
			all[id] = a
		}
	}
	out := []AppliedBundle{}
	for _, a := range all {
		if a.TenantID == tenant {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b AppliedBundle) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// AppliedBundle finds one of a workspace's applied bundles.
func (g *Governance) AppliedBundle(tenant, name string) (AppliedBundle, bool, error) {
	all, err := g.AppliedBundles(tenant)
	if err != nil {
		return AppliedBundle{}, false, err
	}
	for _, a := range all {
		if a.Name == name {
			return a, true, nil
		}
	}
	return AppliedBundle{}, false, nil
}

// SaveAppliedBundle records an applied bundle.
func (g *Governance) SaveAppliedBundle(a AppliedBundle) error {
	id := appliedBundleID(a.TenantID, a.Name)
	if err := g.saveStateErr(StateBundle, id, a); err != nil {
		return fmt.Errorf("saving the applied bundle: %w", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.bundles == nil {
		g.bundles = map[string]AppliedBundle{}
	}
	g.bundles[id] = a
	return nil
}

// ForgetAppliedBundle removes the record of an applied bundle. What the bundle made stays.
func (g *Governance) ForgetAppliedBundle(tenant, name string) error {
	id := appliedBundleID(tenant, name)
	if err := g.deleteStateErr(StateBundle, id); err != nil {
		return fmt.Errorf("deleting the applied bundle: %w", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.bundles, id)
	return nil
}
