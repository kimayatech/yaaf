package enterprise

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/triggers"
)

const (
	// StateTrigger is the persistence kind for what starts agents on events.
	StateTrigger = "agent_trigger"
	// StateTriggerDelivery is what became of a trigger's last delivery, by the trigger's id.
	StateTriggerDelivery = "agent_trigger_delivery"

	maxTriggers = 200 // in a workspace

	DefaultTriggerRunsPerDay = 200
	maxTriggerRunsPerDay     = 100_000
)

// Trigger starts an agent when another service sends an event. Its signing secret is in the
// vault.
type Trigger struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenantId"`
	AgentID     string `json:"agentId"`
	Name        string `json:"name"`
	Environment string `json:"environment"`
	// Prompt is a template over the event, and Conditions say which events count.
	Prompt     string               `json:"prompt"`
	Conditions []triggers.Condition `json:"conditions,omitempty"`
	// The runs are for this user, or for one of the trigger's own.
	EndUserID  string    `json:"endUserId"`
	AccountID  string    `json:"accountId,omitempty"`
	RunsPerDay int       `json:"runsPerDay"`
	Enabled    bool      `json:"enabled"`
	CreatedBy  string    `json:"createdBy,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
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
	if err := triggers.CheckPrompt(t.Prompt); err != nil {
		return err
	}
	return triggers.CheckConditions(t.Conditions)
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
