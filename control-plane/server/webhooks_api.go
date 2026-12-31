package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// webhookSecretName is the vault entry holding a webhook's signing secret.
// Names starting with "__" are reserved and hidden from the secrets API.
func webhookSecretName(id string) string { return "__webhook:" + id }

// webhookRetryDelays are the waits between delivery attempts.
var webhookRetryDelays = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second}

// WebhookEvent is the body yaaf posts to a subscribed URL.
type WebhookEvent struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"createdAt"`
	TenantID  string    `json:"tenantId"`
	Data      any       `json:"data"`
}

// handleWebhooks serves GET/POST /v1/webhooks.
func (s *Server) handleWebhooks(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		events := enterprise.WebhookEvents
		if !s.isOperator(p) {
			filtered := make([]string, 0, len(enterprise.WebhookEvents))
			for _, ev := range enterprise.WebhookEvents {
				if enterprise.OperatorWebhookEvent(ev) {
					continue
				}
				filtered = append(filtered, ev)
			}
			events = filtered
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"webhooks": s.Governance.ListWebhooks(s.tenantFilter(p)),
			"events":   events,
		})
	case http.MethodPost:
		var req struct {
			URL         string   `json:"url"`
			Events      []string `json:"events"`
			Description string   `json:"description"`
			TenantID    string   `json:"tenantId"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.validateWebhookURL(strings.TrimSpace(req.URL)); err != nil {
			writeErr(w, http.StatusBadRequest, strings.Replace(err.Error(), "webhookUrl", "url", 1))
			return
		}
		// Tenant admins subscribe to their own tenant and cannot subscribe to
		// deployment-wide operator events such as member.signed_up.
		tenant := p.TenantID
		if s.isOperator(p) {
			tenant = strings.TrimSpace(req.TenantID)
		} else {
			for _, ev := range req.Events {
				if ev = strings.TrimSpace(ev); enterprise.OperatorWebhookEvent(ev) {
					writeErr(w, http.StatusForbidden, ev+" webhook events are restricted to workspace operators")
					return
				}
			}
		}
		secretBytes := make([]byte, 32)
		if _, err := rand.Read(secretBytes); err != nil {
			writeErr(w, http.StatusInternalServerError, "generating secret")
			return
		}
		secret := "whsec_" + hex.EncodeToString(secretBytes)
		if s.Vault == nil {
			writeErr(w, http.StatusInternalServerError, "vault not configured: webhook signing secrets cannot be stored")
			return
		}
		hook, err := s.Governance.CreateWebhook(enterprise.Webhook{
			TenantID:    tenant,
			URL:         req.URL,
			Events:      req.Events,
			Description: req.Description,
			CreatedBy:   p.Subject,
		})
		if err != nil {
			code := http.StatusBadRequest
			if strings.HasPrefix(err.Error(), "saving webhook") {
				code = http.StatusInternalServerError
			}
			writeErr(w, code, err.Error())
			return
		}
		if err := s.Vault.StoreWorkspaceSecret(webhookSecretName(hook.ID), secret, "webhook signing secret"); err != nil {
			_ = s.Governance.DeleteWebhook("", hook.ID)
			writeErr(w, http.StatusInternalServerError, "storing webhook secret: "+err.Error())
			return
		}
		s.Governance.RecordAudit(p, "webhook.created", hook.ID, map[string]any{"url": hook.URL, "events": hook.Events})
		// The secret is shown once; it can't be read back.
		writeJSON(w, http.StatusCreated, map[string]any{"webhook": hook, "secret": secret})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleWebhookByID serves DELETE /v1/webhooks/{id} and POST /v1/webhooks/{id}/test.
func (s *Server) handleWebhookByID(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/webhooks/"), "/"), "/")
	id := parts[0]
	var hook *enterprise.Webhook
	for _, h := range s.Governance.ListWebhooks(s.tenantFilter(p)) {
		if h.ID == id {
			h := h
			hook = &h
		}
	}
	if id == "" || hook == nil {
		writeErr(w, http.StatusNotFound, "webhook not found")
		return
	}
	switch {
	case len(parts) == 1 && r.Method == http.MethodDelete:
		if err := s.Governance.DeleteWebhook(s.tenantFilter(p), id); err != nil {
			if errors.Is(err, enterprise.ErrNotFound) {
				writeErr(w, http.StatusNotFound, "webhook not found")
			} else {
				writeErr(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		if s.Vault != nil {
			s.Vault.DeleteWorkspaceSecret(webhookSecretName(id))
		}
		s.Governance.RecordAudit(p, "webhook.deleted", id, nil)
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 2 && parts[1] == "test" && r.Method == http.MethodPost:
		ev := WebhookEvent{
			ID: newRandID("evt"), Type: "webhook.test", CreatedAt: time.Now().UTC(), TenantID: hook.TenantID,
			Data: map[string]any{"webhookId": hook.ID},
		}
		status, err := s.deliverWebhookOnce(r.Context(), *hook, ev)
		res := map[string]any{"delivered": err == nil, "status": status}
		if err != nil {
			res["error"] = err.Error()
		}
		writeJSON(w, http.StatusOK, res)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// signWebhook returns the X-Yaaf-Signature value for body: "t=<unix>,v1=<hex>",
// where v1 is HMAC-SHA256 over "<unix>.<body>" keyed by the webhook secret.
func signWebhook(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.", ts)
	mac.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))
}

// deliverWebhookOnce posts ev to hook once and reports the HTTP status.
func (s *Server) deliverWebhookOnce(ctx context.Context, hook enterprise.Webhook, ev WebhookEvent) (int, error) {
	if err := s.validateWebhookURL(hook.URL); err != nil {
		return 0, err
	}
	if s.Vault == nil {
		return 0, fmt.Errorf("vault not configured")
	}
	secret, ok, err := s.Vault.GetWorkspaceSecret(ctx, webhookSecretName(hook.ID))
	if err != nil || !ok {
		return 0, fmt.Errorf("webhook secret missing")
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hook.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "yaaf-webhooks/1")
	req.Header.Set("X-Yaaf-Event", ev.Type)
	req.Header.Set("X-Yaaf-Delivery", ev.ID)
	req.Header.Set("X-Yaaf-Signature", signWebhook(secret, time.Now().Unix(), body))
	resp, err := s.webhookClient().Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("endpoint answered %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

// emitWebhook delivers an event to every subscription that wants it, in the
// background, retrying failures. Delivery is at least once: receivers should
// de-duplicate on X-Yaaf-Delivery.
func (s *Server) emitWebhook(eventType, tenant string, data any) {
	s.emitWebhookID("", eventType, tenant, data)
}

// stableEventID derives a delivery id from the event's identity, so replicas
// that both notice the same occurrence send the same X-Yaaf-Delivery.
func stableEventID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "evt_" + hex.EncodeToString(sum[:12])
}

// emitWebhookID is emitWebhook with a caller-chosen delivery id ("" for a random one).
func (s *Server) emitWebhookID(id, eventType, tenant string, data any) {
	if tenant == "" {
		tenant = defaultTenant
	}
	if id == "" {
		id = newRandID("evt")
	}
	ev := WebhookEvent{ID: id, Type: eventType, CreatedAt: time.Now().UTC(), TenantID: tenant, Data: data}
	for _, hook := range s.Governance.ListWebhooks("") {
		if !hook.Wants(eventType) || (hook.TenantID != "" && hook.TenantID != tenant) {
			continue
		}
		s.enqueueWebhook(webhookJob{hook: hook, ev: ev})
	}
}

// runWebhookData is the run summary sent with run.* events.
func runWebhookData(rec RunRecord) map[string]any {
	return map[string]any{
		"runId":        rec.ID,
		"threadId":     rec.ThreadID,
		"agentId":      rec.AgentID,
		"version":      rec.Version,
		"endUserId":    rec.EndUserID,
		"accountId":    rec.AccountID,
		"harness":      rec.Harness,
		"model":        rec.Model,
		"status":       rec.Status,
		"finalText":    rec.FinalText,
		"error":        rec.Error,
		"inputTokens":  rec.InputTokens,
		"outputTokens": rec.OutputTokens,
		"costUsd":      rec.CostUSD,
		"durationMs":   rec.DurationMs,
	}
}

// onApprovalRequested emits approval.required for a pending tool call.
func (s *Server) onApprovalRequested(pa broker.PendingApproval) {
	if s.isEvalRun(pa.RunID) {
		// Evals run unattended: deny instead of paging an approver.
		_ = s.Broker.ResolveApproval(pa.RunID, pa.CallID, false, "evals don't wait for approvals")
		return
	}
	rec, ok := s.getRun(pa.RunID)
	if !ok {
		return
	}
	s.emitWebhookID(stableEventID(enterprise.WebhookApprovalRequired, pa.RunID, pa.CallID), enterprise.WebhookApprovalRequired, rec.TenantID, map[string]any{
		"runId":    pa.RunID,
		"threadId": rec.ThreadID,
		"agentId":  rec.AgentID,
		"callId":   pa.CallID,
		"toolName": pa.ToolName,
		"args":     pa.Args,
	})
	s.announceApproval(rec, pa)
}

// onApprovalResolved emits approval.resolved however the approval was
// answered (API, Slack, Teams) or when it timed out.
func (s *Server) onApprovalResolved(pa broker.PendingApproval, approved bool, reason string) {
	if s.isEvalRun(pa.RunID) {
		return
	}
	rec, ok := s.getRun(pa.RunID)
	if !ok {
		return
	}
	s.emitWebhookID(stableEventID(enterprise.WebhookApprovalResolved, pa.RunID, pa.CallID), enterprise.WebhookApprovalResolved, rec.TenantID, map[string]any{
		"runId":    pa.RunID,
		"threadId": rec.ThreadID,
		"agentId":  rec.AgentID,
		"callId":   pa.CallID,
		"toolName": pa.ToolName,
		"approved": approved,
		"reason":   reason,
	})
	s.Channels.ApprovalAnswered(pa.RunID, pa.CallID, approved, reason)
}
