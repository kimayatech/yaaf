package enterprise

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"time"
)

// StateWebhook is the persistence kind for webhook subscriptions.
const StateWebhook = "webhook"

// Webhook event types a subscription can ask for.
const (
	WebhookRunCompleted     = "run.completed"
	WebhookRunFailed        = "run.failed"
	WebhookRunCancelled     = "run.cancelled"
	WebhookApprovalRequired = "approval.required"
	WebhookApprovalResolved = "approval.resolved"
	WebhookMemberSignedUp   = "member.signed_up"
	WebhookMemberInvited    = "member.invited"
)

// WebhookEvents lists every event a webhook can subscribe to.
var WebhookEvents = []string{WebhookRunCompleted, WebhookRunFailed, WebhookRunCancelled, WebhookApprovalRequired, WebhookApprovalResolved, WebhookMemberSignedUp, WebhookMemberInvited}

// OperatorWebhookEvent reports whether an event is about the whole server, so that only
// the operator's workspace can subscribe to it.
func OperatorWebhookEvent(e string) bool {
	return e == WebhookMemberSignedUp || e == WebhookMemberInvited
}

// Webhook is a workspace's subscription to run and approval events. Its
// signing secret lives in the vault, not here.
type Webhook struct {
	ID          string    `json:"id"`
	TenantID    string    `json:"tenantId"`
	URL         string    `json:"url"`
	Events      []string  `json:"events"`
	Description string    `json:"description,omitempty"`
	Enabled     bool      `json:"enabled"`
	CreatedBy   string    `json:"createdBy,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

// Wants reports whether the webhook subscribes to event.
func (w Webhook) Wants(event string) bool {
	if !w.Enabled {
		return false
	}
	for _, e := range w.Events {
		if e == event || e == "*" {
			return true
		}
	}
	return false
}

func validWebhookEvent(e string) bool {
	if e == "*" {
		return true
	}
	for _, known := range WebhookEvents {
		if e == known {
			return true
		}
	}
	return false
}

// CreateWebhook validates and stores a subscription. URL safety (public
// address) is checked by the caller, which knows the deployment's policy.
func (g *Governance) CreateWebhook(w Webhook) (Webhook, error) {
	u, err := url.Parse(strings.TrimSpace(w.URL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return Webhook{}, fmt.Errorf("url must be an absolute http or https URL")
	}
	w.URL = u.String()
	if w.TenantID = strings.TrimSpace(w.TenantID); w.TenantID == "" {
		w.TenantID = "default"
	}
	if len(w.Events) == 0 {
		w.Events = []string{WebhookRunCompleted, WebhookRunFailed}
	}
	for _, e := range w.Events {
		if !validWebhookEvent(e) {
			return Webhook{}, fmt.Errorf("unknown webhook event %q (expected one of %s)", e, strings.Join(WebhookEvents, ", "))
		}
	}
	w.ID = newGovID("whk")
	w.Enabled = true
	w.CreatedAt = time.Now().UTC()
	if err := g.saveStateErr(StateWebhook, w.ID, w); err != nil {
		return Webhook{}, fmt.Errorf("saving webhook: %w", err)
	}
	g.mu.Lock()
	if g.webhooks == nil {
		g.webhooks = make(map[string]Webhook)
	}
	g.webhooks[w.ID] = w
	g.mu.Unlock()
	return w, nil
}

// ListWebhooks returns the subscriptions of a tenant ("" for all), oldest first.
func (g *Governance) ListWebhooks(tenant string) []Webhook {
	all := g.loadWebhooks()
	out := make([]Webhook, 0, len(all))
	for _, w := range all {
		if tenant == "" || w.TenantID == tenant {
			out = append(out, w)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// DeleteWebhook removes a tenant's subscription.
func (g *Governance) DeleteWebhook(tenant, id string) error {
	all := g.loadWebhooks()
	w, ok := all[id]
	if !ok || (tenant != "" && w.TenantID != tenant) {
		return ErrNotFound
	}
	if err := g.deleteStateErr(StateWebhook, id); err != nil {
		return fmt.Errorf("deleting webhook: %w", err)
	}
	g.mu.Lock()
	delete(g.webhooks, id)
	g.mu.Unlock()
	return nil
}

// loadWebhooks reads through to the Persistence so every replica delivers
// to the same subscriptions.
func (g *Governance) loadWebhooks() map[string]Webhook {
	g.mu.RLock()
	p := g.persist
	out := make(map[string]Webhook, len(g.webhooks))
	for k, v := range g.webhooks {
		out[k] = v
	}
	g.mu.RUnlock()
	if p == nil {
		return out
	}
	raw, err := p.ListState(StateWebhook)
	if err != nil {
		log.Printf("governance: listing webhooks: %v", err)
		return out
	}
	out = make(map[string]Webhook, len(raw))
	for id, b := range raw {
		var w Webhook
		if json.Unmarshal(b, &w) == nil && w.ID != "" {
			out[id] = w
		}
	}
	return out
}
