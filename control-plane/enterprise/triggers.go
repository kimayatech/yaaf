package enterprise

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/triggers"
	"github.com/kimayatech/yaaf/control-plane/work"
)

const (
	// StateTrigger is the persistence kind for what starts agents on events.
	StateTrigger = "agent_trigger"
	// StateTriggerDelivery is what became of a trigger's last delivery, by the trigger's id.
	StateTriggerDelivery = "agent_trigger_delivery"

	maxTriggers = 200 // in a workspace

	DefaultTriggerRunsPerDay = 200
	maxTriggerRunsPerDay     = 100_000

	TriggerWebhook = "webhook" // any service that signs its events
	TriggerGitHub  = "github"  // a GitHub App

	maxGitHubEvents = 50
)

// Trigger starts an agent when another service sends an event. The signing secret of a
// webhook trigger is in the vault.
type Trigger struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenantId"`
	AgentID     string `json:"agentId"`
	Name        string `json:"name"`
	Environment string `json:"environment"`
	// Source is where the events come from.
	Source string         `json:"source"`
	GitHub *GitHubTrigger `json:"github,omitempty"`
	// Prompt is a template over the event, and Conditions say which events count.
	Prompt     string               `json:"prompt"`
	Conditions []triggers.Condition `json:"conditions,omitempty"`
	// Work has events start pieces of work instead of single runs.
	Work *WorkTrigger `json:"work,omitempty"`
	// The runs are for this user, or for one of the trigger's own.
	EndUserID  string    `json:"endUserId"`
	AccountID  string    `json:"accountId,omitempty"`
	UserSince  time.Time `json:"userSince,omitzero"`
	RunsPerDay int       `json:"runsPerDay"`
	Enabled    bool      `json:"enabled"`
	CreatedBy  string    `json:"createdBy,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// WorkTrigger has the agent lead a piece of work. Later events about the same thing go to the
// same piece of work.
type WorkTrigger struct {
	// About and Title are fields of the event. About is what tells things apart, such as the
	// address of an issue. Without it, each event is a piece of work of its own. For GitHub's
	// events both default to the issue or pull request.
	About  string      `json:"about,omitempty"`
	Title  string      `json:"title,omitempty"`
	Limits work.Limits `json:"limits"`
}

// Subject returns what an event is about, and a title for it.
func (t Trigger) Subject(event any) (about, title string) {
	for _, path := range []string{t.Work.About, "issue.html_url", "pull_request.html_url"} {
		if about, _ = triggers.Text(event, path); about != "" || t.Source != TriggerGitHub || t.Work.About != "" {
			break
		}
	}
	for _, path := range []string{t.Work.Title, "issue.title", "pull_request.title"} {
		if title, _ = triggers.Text(event, path); title != "" || t.Source != TriggerGitHub || t.Work.Title != "" {
			break
		}
	}
	return about, title
}

// GitHubTrigger says which events of a GitHub App count.
type GitHubTrigger struct {
	// GitAccessID is the workspace's Git access with the app. Only events from its repositories
	// count.
	GitAccessID string `json:"gitAccessId"`
	// Events are names such as issues.labeled, or issues for all of its actions.
	Events []string `json:"events"`
	// Repositories narrow it to some of the entry's, in the same form.
	Repositories []string `json:"repositories,omitempty"`
	// Checkout has the agent work in the event's repository, in place of its own ones.
	Checkout bool `json:"checkout,omitempty"`
	// Bots lets events count that other apps caused. Those of the app itself never do.
	Bots bool `json:"bots,omitempty"`
}

var gitHubEvent = regexp.MustCompile(`^[a-z][a-z_]*(\.[a-z][a-z_]*)?$`)

func (g *GitHubTrigger) validate() error {
	if g.GitAccessID == "" {
		return errors.New("github.gitAccessId is required")
	}
	if len(g.Events) == 0 || len(g.Events) > maxGitHubEvents {
		return fmt.Errorf("github.events needs 1 to %d names, such as issues.labeled", maxGitHubEvents)
	}
	for _, e := range g.Events {
		if !gitHubEvent.MatchString(e) {
			return fmt.Errorf("%q isn't the name of a GitHub event, such as issues.labeled or push", e)
		}
	}
	if len(g.Repositories) > maxGitAccessPattern {
		return fmt.Errorf("github.repositories can name at most %d", maxGitAccessPattern)
	}
	for i, raw := range g.Repositories {
		p, err := parseRepositoryPattern(raw)
		if err != nil {
			return err
		}
		g.Repositories[i] = strings.TrimPrefix(p, "https://")
	}
	return nil
}

// Unmet returns why an event of GitHub doesn't count, or "". action is empty for events that
// have none.
func (g *GitHubTrigger) Unmet(event, action, repository string) string {
	name := event
	if action != "" {
		name += "." + action
	}
	if !slices.Contains(g.Events, event) && !slices.Contains(g.Events, name) {
		return "it isn't for " + name
	}
	if len(g.Repositories) > 0 && (GitAccess{Repositories: g.Repositories}).covers(repository) == 0 {
		return "it isn't for " + strings.TrimPrefix(repository, "https://")
	}
	return ""
}

// TriggerDelivery is what became of a delivery.
type TriggerDelivery struct {
	At time.Time `json:"at"`
	// Status is started, duplicate, ignored or refused.
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	JobID  string `json:"jobId,omitempty"`
}

// Validate checks a trigger and fills its defaults.
func (t *Trigger) Validate() error {
	t.Name = strings.TrimSpace(t.Name)
	if t.Name == "" {
		return errors.New("name is required")
	}
	if len(t.Name) > 200 {
		return errors.New("name can have at most 200 characters")
	}
	if t.RunsPerDay == 0 {
		t.RunsPerDay = DefaultTriggerRunsPerDay
	}
	if t.RunsPerDay < 1 || t.RunsPerDay > maxTriggerRunsPerDay {
		return fmt.Errorf("runsPerDay must be between 1 and %d", maxTriggerRunsPerDay)
	}
	if t.Source == "" {
		t.Source = TriggerWebhook
	}
	switch {
	case t.Source == TriggerWebhook && t.GitHub != nil:
		return errors.New("github is for triggers with the source github")
	case t.Source == TriggerGitHub && t.GitHub == nil:
		return errors.New("github is required: it says which events count")
	case t.Source == TriggerGitHub:
		if err := t.GitHub.validate(); err != nil {
			return err
		}
	case t.Source != TriggerWebhook:
		return fmt.Errorf("source must be %q or %q", TriggerWebhook, TriggerGitHub)
	}
	if t.Work != nil {
		for name, path := range map[string]string{"about": t.Work.About, "title": t.Work.Title} {
			if path != "" && !triggers.IsField(path) {
				return fmt.Errorf("work.%s must name a field of the event, such as issue.title", name)
			}
		}
		if err := t.Work.Limits.Check(); err != nil {
			return fmt.Errorf("work.%w", err)
		}
	}
	if err := triggers.CheckPrompt(t.Prompt); err != nil {
		return err
	}
	return triggers.CheckConditions(t.Conditions)
}

// ForUserSince is when the trigger got the user that its runs are for. A deletion of that user's
// data before then doesn't concern it.
func (t Trigger) ForUserSince() time.Time {
	if t.UserSince.IsZero() {
		return t.CreatedAt
	}
	return t.UserSince
}

// Triggers returns the triggers that match, oldest first.
func (g *Governance) Triggers(match func(Trigger) bool) ([]Trigger, error) {
	raw, err := g.appStore().ListState(StateTrigger)
	if err != nil {
		return nil, fmt.Errorf("reading the triggers: %w", err)
	}
	out := []Trigger{}
	for id, b := range raw {
		var t Trigger
		if err := json.Unmarshal(b, &t); err != nil {
			return nil, fmt.Errorf("reading trigger %s: %w", id, err)
		}
		if match(t) {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b Trigger) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// TriggerByID finds a trigger of any workspace.
func (g *Governance) TriggerByID(id string) (t Trigger, err error) {
	raw, found, err := g.appStore().GetState(StateTrigger, id)
	if err != nil {
		return t, fmt.Errorf("reading trigger %s: %w", id, err)
	}
	if !found {
		return t, ErrNotFound
	}
	if err := json.Unmarshal(raw, &t); err != nil {
		return t, fmt.Errorf("reading trigger %s: %w", id, err)
	}
	return t, nil
}

// NewTrigger gives a valid trigger its id, unless the workspace has too many. limit is lower
// than the usual one if it isn't 0.
func (g *Governance) NewTrigger(t *Trigger, limit int) error {
	all, err := g.Triggers(func(o Trigger) bool { return o.TenantID == t.TenantID })
	if err != nil {
		return err
	}
	if limit <= 0 || limit > maxTriggers {
		limit = maxTriggers
	}
	if len(all) >= limit {
		return fmt.Errorf("%w: this workspace already has %d triggers, the most it can have; delete one first", ErrConflict, len(all))
	}
	t.ID, t.CreatedAt = newGovID("trg"), time.Now().UTC()
	if t.EndUserID == "" {
		t.EndUserID = "trigger:" + t.ID
	}
	return nil
}

// SaveTrigger saves a trigger. A changed one is saved only if it is still there.
func (g *Governance) SaveTrigger(t Trigger, changed bool) (Trigger, error) {
	store := g.appStore()
	t.UpdatedAt = time.Now().UTC()
	b, err := json.Marshal(t)
	if err != nil {
		return t, err
	}
	if changed {
		old, found, err := store.GetState(StateTrigger, t.ID)
		if err != nil {
			return t, fmt.Errorf("reading trigger %s: %w", t.ID, err)
		}
		if !found {
			return t, ErrNotFound
		}
		if c, ok := store.(StateCreator); ok {
			if replaced, err := c.ReplaceState(StateTrigger, t.ID, old, b); err != nil {
				return t, fmt.Errorf("saving trigger %s: %w", t.ID, err)
			} else if !replaced {
				return t, fmt.Errorf("%w: someone else changed the trigger; try again", ErrConflict)
			}
			return t, nil
		}
	}
	if err := store.SaveState(StateTrigger, t.ID, b); err != nil {
		return t, fmt.Errorf("saving trigger %s: %w", t.ID, err)
	}
	return t, nil
}

// DeleteTrigger deletes a trigger and what it remembers.
func (g *Governance) DeleteTrigger(id string) error {
	store := g.appStore()
	if err := store.DeleteState(StateTrigger, id); err != nil {
		return fmt.Errorf("deleting trigger %s: %w", id, err)
	}
	if err := store.DeleteState(StateTriggerDelivery, id); err != nil {
		return fmt.Errorf("deleting the last delivery of trigger %s: %w", id, err)
	}
	return nil
}

// SaveTriggerDelivery remembers what became of a trigger's last delivery.
func (g *Governance) SaveTriggerDelivery(id string, d TriggerDelivery) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return g.appStore().SaveState(StateTriggerDelivery, id, b)
}

// LastTriggerDelivery returns nil if there was none.
func (g *Governance) LastTriggerDelivery(id string) (*TriggerDelivery, error) {
	raw, found, err := g.appStore().GetState(StateTriggerDelivery, id)
	if err != nil || !found {
		return nil, err
	}
	var d TriggerDelivery
	return &d, json.Unmarshal(raw, &d)
}
