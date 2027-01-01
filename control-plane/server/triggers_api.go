package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/triggers"
)

const (
	// maxEventBytes is how large a delivery can be.
	maxEventBytes = 2 << 20
	// triggerRunsPerMinute is how many runs a trigger starts in a minute at most.
	triggerRunsPerMinute = 30
)

func (s *Server) triggerRoutes() {
	s.mux.HandleFunc("GET /v1/triggers", s.handleTriggers)
	s.mux.HandleFunc("POST /v1/triggers", s.handleTriggerCreate)
	s.mux.HandleFunc("GET /v1/triggers/{id}", s.handleTrigger)
	s.mux.HandleFunc("PUT /v1/triggers/{id}", s.handleTriggerUpdate)
	s.mux.HandleFunc("DELETE /v1/triggers/{id}", s.handleTriggerDelete)
	s.mux.HandleFunc("POST /v1/triggers/{id}/secret", s.handleTriggerSecret)
	s.mux.HandleFunc("POST /v1/triggers/{id}/test", s.handleTriggerTest)
	s.mux.HandleFunc("POST /v1/triggers/{id}/events", s.handleTriggerEvent)
}

// isTriggerEvent reports whether a request is a delivery to a trigger, or from GitHub. Only
// its signature counts, whoever sends it.
func isTriggerEvent(r *http.Request) bool {
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, gitHubEventsPath) {
		return true
	}
	id, ok := strings.CutPrefix(r.URL.Path, "/v1/triggers/")
	return ok && r.Method == http.MethodPost && strings.HasSuffix(id, "/events")
}

// triggerSecretName is under the prefix that Vault.PurgeTenant removes, like
// gitAccessSecretName.
func triggerSecretName(t enterprise.Trigger) string {
	return "__tenant:" + t.TenantID + ":trigger:" + t.ID
}

func (s *Server) triggerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, enterprise.ErrNotFound):
		writeErrCode(w, http.StatusNotFound, codeNotFound, "trigger not found")
	case errors.Is(err, enterprise.ErrConflict):
		writeErr(w, http.StatusConflict, strings.TrimPrefix(err.Error(), enterprise.ErrConflict.Error()+": "))
	default:
		log.Printf("triggers: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not read or save the trigger; try again")
	}
}

// triggerView is a trigger with what isn't stored in it. The secret is there only when it is
// new.
type triggerView struct {
	enterprise.Trigger
	Path         string                      `json:"path,omitempty"`
	URL          string                      `json:"url,omitempty"`
	Secret       string                      `json:"secret,omitempty"`
	LastDelivery *enterprise.TriggerDelivery `json:"lastDelivery,omitempty"`
}

func (s *Server) viewTrigger(t enterprise.Trigger) triggerView {
	t.UserSince = time.Time{} // of no use to a client
	v := triggerView{Trigger: t}
	if t.Source == enterprise.TriggerWebhook {
		v.Path = "/v1/triggers/" + t.ID + "/events"
		if base := strings.TrimRight(s.PublicURL, "/"); base != "" {
			v.URL = base + v.Path
		}
	}
	last, err := s.Governance.LastTriggerDelivery(t.ID)
	if err != nil {
		log.Printf("triggers: the last delivery of %s: %v", t.ID, err)
	}
	v.LastDelivery = last
	return v
}

func (s *Server) handleTriggers(w http.ResponseWriter, r *http.Request) {
	_, tenant, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	agent := strings.TrimSpace(r.URL.Query().Get("agentId"))
	all, err := s.Governance.Triggers(func(t enterprise.Trigger) bool {
		return t.TenantID == tenant && (agent == "" || t.AgentID == agent)
	})
	if err != nil {
		s.triggerError(w, err)
		return
	}
	views := make([]triggerView, 0, len(all))
	for _, t := range all {
		views = append(views, s.viewTrigger(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"triggers": views})
}

// triggerFor finds the trigger that a request names, if the caller may see it.
func (s *Server) triggerFor(w http.ResponseWriter, r *http.Request, role enterprise.Role) (enterprise.Trigger, enterprise.Principal, bool) {
	p, _, ok := s.authorizeSelected(w, r, role)
	if !ok {
		return enterprise.Trigger{}, p, false
	}
	t, err := s.Governance.TriggerByID(r.PathValue("id"))
	if err == nil && p.TenantID != defaultTenant && t.TenantID != p.TenantID {
		err = enterprise.ErrNotFound
	}
	if err != nil {
		s.triggerError(w, err)
		return t, p, false
	}
	return t, p, true
}

// readTrigger takes what a request sets on a trigger, and checks it.
func (s *Server) readTrigger(w http.ResponseWriter, r *http.Request, t *enterprise.Trigger) bool {
	in := struct {
		AgentID     string                    `json:"agentId"`
		Name        string                    `json:"name"`
		Source      string                    `json:"source"`
		GitHub      *enterprise.GitHubTrigger `json:"github"`
		Environment string                    `json:"environment"`
		Prompt      string                    `json:"prompt"`
		Conditions  []triggers.Condition      `json:"conditions"`
		EndUserID   string                    `json:"endUserId"`
		AccountID   string                    `json:"accountId"`
		RunsPerDay  int                       `json:"runsPerDay"`
		Work        *enterprise.WorkTrigger   `json:"work"`
		Enabled     *bool                     `json:"enabled"`
	}{AgentID: t.AgentID, EndUserID: t.EndUserID, AccountID: t.AccountID}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return false
	}
	rec, exists := s.Store.GetAgent(in.AgentID)
	if !exists || agentTenant(rec) != t.TenantID {
		writeErr(w, http.StatusNotFound, "agent not found")
		return false
	}
	if in.Environment == "" {
		in.Environment = "prod"
	}
	if !store.ValidEnvironment(in.Environment) {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("unknown environment %q (expected one of %s)", in.Environment, strings.Join(store.Environments, ", ")))
		return false
	}
	t.AgentID, t.Name, t.Environment, t.Prompt, t.Conditions = in.AgentID, in.Name, in.Environment, in.Prompt, in.Conditions
	t.EndUserID, t.AccountID, t.RunsPerDay, t.Enabled = in.EndUserID, in.AccountID, in.RunsPerDay, in.Enabled == nil || *in.Enabled
	t.Work = in.Work
	was, before := t.Source, t.GitHub
	t.Source, t.GitHub = in.Source, in.GitHub
	if in.Source == "" {
		t.Source = was
	}
	if err := t.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return false
	}
	if was != "" && t.Source != was {
		writeErr(w, http.StatusBadRequest, "a trigger keeps its source; create another one")
		return false
	}
	// One that is there already can still be paused if the app is gone.
	if t.GitHub != nil && (before == nil || before.GitAccessID != t.GitHub.GitAccessID || before.Checkout != t.GitHub.Checkout) && !s.allowGitHubTrigger(w, r, *t, rec) {
		return false
	}
	_, ok := s.namedUser(w, t.TenantID, t.AccountID, t.EndUserID)
	return ok
}

// triggerLimit is the limit set for a workspace's number of triggers, or 0 for the usual one.
func (s *Server) triggerLimit(tenant string) int {
	if tenant == defaultTenant {
		return 0
	}
	return s.MaxSchedulesPerWorkspace
}

func (s *Server) handleTriggerCreate(w http.ResponseWriter, r *http.Request) {
	p, tenant, ok := s.authorizeSelected(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	t := enterprise.Trigger{TenantID: tenant, CreatedBy: p.Subject}
	if !s.readTrigger(w, r, &t) {
		return
	}
	if err := s.Governance.NewTrigger(&t, s.triggerLimit(tenant)); err != nil {
		s.triggerError(w, err)
		return
	}
	secret := ""
	if t.Source == enterprise.TriggerWebhook {
		secret = triggers.NewSecret()
		if err := s.Vault.StoreWorkspaceSecret(triggerSecretName(t), secret, ""); err != nil {
			s.triggerError(w, fmt.Errorf("saving the secret of %s: %w", t.ID, err))
			return
		}
	}
	t, err := s.Governance.SaveTrigger(t, false)
	if err != nil {
		s.Vault.DeleteWorkspaceSecret(triggerSecretName(t))
		s.triggerError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "trigger.create", t.ID, map[string]any{"agentId": t.AgentID, "name": t.Name})
	v := s.viewTrigger(t)
	v.Secret = secret
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) handleTrigger(w http.ResponseWriter, r *http.Request) {
	if t, _, ok := s.triggerFor(w, r, enterprise.RoleViewer); ok {
		writeJSON(w, http.StatusOK, s.viewTrigger(t))
	}
}

func (s *Server) handleTriggerUpdate(w http.ResponseWriter, r *http.Request) {
	t, p, ok := s.triggerFor(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	account, user := t.AccountID, t.EndUserID
	if !s.readTrigger(w, r, &t) {
		return
	}
	if t.EndUserID == "" {
		t.EndUserID = "trigger:" + t.ID
	}
	if t.AccountID != account || t.EndUserID != user {
		t.UserSince = time.Now().UTC()
	}
	t, err := s.Governance.SaveTrigger(t, true)
	if err != nil {
		s.triggerError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "trigger.update", t.ID, map[string]any{"agentId": t.AgentID, "name": t.Name, "enabled": t.Enabled})
	writeJSON(w, http.StatusOK, s.viewTrigger(t))
}

func (s *Server) handleTriggerDelete(w http.ResponseWriter, r *http.Request) {
	t, p, ok := s.triggerFor(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	if err := s.deleteTrigger(t); err != nil {
		s.triggerError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "trigger.delete", t.ID, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteTrigger(t enterprise.Trigger) error {
	if err := s.Governance.DeleteTrigger(t.ID); err != nil {
		return err
	}
	s.Vault.DeleteWorkspaceSecret(triggerSecretName(t))
	return nil
}

func (s *Server) deleteTriggers(match func(enterprise.Trigger) bool) error {
	all, err := s.Governance.Triggers(match)
	if err != nil {
		return err
	}
	for _, t := range all {
		if err := s.deleteTrigger(t); err != nil {
			return err
		}
	}
	return nil
}

// handleTriggerSecret makes a new secret. The old one stops working at once.
func (s *Server) handleTriggerSecret(w http.ResponseWriter, r *http.Request) {
	t, p, ok := s.triggerFor(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	if t.Source != enterprise.TriggerWebhook {
		writeErr(w, http.StatusBadRequest, "only a webhook trigger has a secret")
		return
	}
	secret := triggers.NewSecret()
	if err := s.Vault.StoreWorkspaceSecret(triggerSecretName(t), secret, ""); err != nil {
		s.triggerError(w, fmt.Errorf("saving the secret of %s: %w", t.ID, err))
		return
	}
	s.Governance.RecordAudit(p, "trigger.secret", t.ID, nil)
	v := s.viewTrigger(t)
	v.Secret = secret
	writeJSON(w, http.StatusOK, v)
}

const triggerPaused = "the trigger is paused"

// handleTriggerTest says what an event would do, and starts nothing.
func (s *Server) handleTriggerTest(w http.ResponseWriter, r *http.Request) {
	t, _, ok := s.triggerFor(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	body, ok := readEvent(w, r)
	if !ok {
		return
	}
	event, err := triggers.ParseEvent(body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	why := ""
	if t.GitHub != nil {
		if why, err = s.gitHubWouldIgnore(r.Context(), t, event); err != nil {
			s.triggerError(w, err)
			return
		}
	}
	if why == "" {
		why = triggers.Unmet(t.Conditions, event)
	}
	if why != "" {
		writeJSON(w, http.StatusOK, map[string]any{"starts": false, "reason": why})
		return
	}
	out := map[string]any{"starts": true, "prompt": triggers.Render(t.Prompt, event)}
	if !t.Enabled {
		out["starts"], out["reason"] = false, triggerPaused
	}
	if t.Work != nil {
		out["prompt"] = workEventPrompt(t, event)
		out["about"], out["title"] = t.Subject(event)
	}
	writeJSON(w, http.StatusOK, out)
}

func readEvent(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxEventBytes))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("an event can have at most %d MB", maxEventBytes>>20))
	case err != nil:
		writeErr(w, http.StatusBadRequest, "could not read the event")
	default:
		return body, true
	}
	return nil, false
}

// handleTriggerEvent takes a delivery from another service. Its signature is what allows it.
func (s *Server) handleTriggerEvent(w http.ResponseWriter, r *http.Request) {
	body, ok := readEvent(w, r)
	if !ok {
		return
	}
	t, err := s.Governance.TriggerByID(r.PathValue("id"))
	var secret string
	if err == nil {
		var found bool
		if secret, found, err = s.Vault.GetWorkspaceSecretStrict(r.Context(), triggerSecretName(t)); err == nil && !found {
			err = enterprise.ErrNotFound
		}
	}
	if errors.Is(err, enterprise.ErrNotFound) {
		// The same as for a wrong signature, so that nobody can find out which ids exist.
		writeErr(w, http.StatusUnauthorized, "there is no such trigger, or the signature is wrong")
		return
	}
	if err != nil {
		log.Printf("triggers: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return
	}
	id, err := triggers.Verify(secret, r.Header, body, time.Now())
	if err != nil {
		s.refusals.note(t.ID, func() {
			s.rememberDelivery(t, enterprise.TriggerDelivery{Status: "refused", Reason: err.Error()})
		})
		writeErr(w, http.StatusUnauthorized, "there is no such trigger, or the signature is wrong")
		return
	}
	event, err := triggers.ParseEvent(body)
	if err != nil {
		s.rememberDelivery(t, enterprise.TriggerDelivery{Status: "refused", Reason: err.Error()})
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	d, wait, err := s.fireTrigger(t, id, event, "")
	switch {
	case err != nil:
		writeErr(w, http.StatusServiceUnavailable, err.Error())
	case d.Status == "refused":
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		writeErr(w, http.StatusTooManyRequests, d.Reason+"; try again later")
	case d.Status == "started":
		writeJSON(w, http.StatusAccepted, d)
	default:
		writeJSON(w, http.StatusOK, d)
	}
}

func (s *Server) rememberDelivery(t enterprise.Trigger, d enterprise.TriggerDelivery) {
	if d.At.IsZero() {
		d.At = time.Now().UTC()
	}
	if err := s.Governance.SaveTriggerDelivery(t.ID, d); err != nil {
		log.Printf("triggers: remember the delivery to %s: %v", t.ID, err)
	}
}

// triggerJobID is the same for each copy of a delivery, so that the job store keeps one job.
func triggerJobID(t enterprise.Trigger, delivery string) string {
	sum := sha256.Sum256([]byte(t.ID + "\x00" + delivery))
	return "job_" + hex.EncodeToString(sum[:12])
}

// errNotSaved is for a delivery that the sender should send again.
var errNotSaved = errors.New("try again")

// fireTrigger starts the agent for a delivery that is genuine, unless the event doesn't count
// or came before. It works in the repository, if there is one. wait is for a trigger that has
// started as many runs as it may.
func (s *Server) fireTrigger(t enterprise.Trigger, delivery string, event any, repository string) (d enterprise.TriggerDelivery, wait time.Duration, err error) {
	defer func() {
		if err == nil {
			d.At = time.Now().UTC()
			s.rememberDelivery(t, d)
		}
	}()
	if !t.Enabled {
		return enterprise.TriggerDelivery{Status: "ignored", Reason: triggerPaused}, 0, nil
	}
	if why := triggers.Unmet(t.Conditions, event); why != "" {
		return enterprise.TriggerDelivery{Status: "ignored", Reason: why}, 0, nil
	}
	user := store.EndUser{AccountID: t.AccountID, ID: t.EndUserID}
	if gone, err := s.userGone(t.TenantID, user, t.ForUserSince()); err != nil {
		log.Printf("triggers: %s: %v", t.ID, err)
		return d, 0, errNotSaved
	} else if gone { // it is swept away soon
		return enterprise.TriggerDelivery{Status: "ignored", Reason: errUserDeleted.Error()}, 0, nil
	}
	id := triggerJobID(t, delivery)
	if _, found := s.Jobs.Get(id); found {
		return enterprise.TriggerDelivery{Status: "duplicate", JobID: id}, 0, nil
	}
	ok, wait, giveBack := s.limiter.take("trigger\x00"+t.ID, triggerRunsPerMinute, t.RunsPerDay)
	if !ok {
		return enterprise.TriggerDelivery{Status: "refused", Reason: "the trigger started as many runs as it may"}, wait, nil
	}
	job := jobs.Job{
		ID: id, TenantID: t.TenantID, AgentID: t.AgentID, EndUserID: t.EndUserID, AccountID: t.AccountID,
		Environment: t.Environment, Prompt: triggers.Render(t.Prompt, event), TriggerID: t.ID, Repository: repository,
	}
	if t.Work != nil {
		job.WorkAbout, job.WorkTitle = t.Subject(event)
		job.WorkID = eventWorkID(t, job)
		job.Prompt = workEventPrompt(t, event)
	}
	_, created, err := s.Jobs.EnqueueOnce(job)
	if err != nil {
		giveBack()
		log.Printf("triggers: %s: %v", t.ID, err)
		return d, 0, errNotSaved
	}
	if !created { // another copy was faster
		giveBack()
		return enterprise.TriggerDelivery{Status: "duplicate", JobID: id}, 0, nil
	}
	s.stayAwake()
	return enterprise.TriggerDelivery{Status: "started", JobID: id}, 0, nil
}

// refusals keeps deliveries with a wrong signature, which anyone can send, from writing to
// the store each time.
type refusals struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (r *refusals) note(id string, save func()) {
	r.mu.Lock()
	now := time.Now()
	if now.Sub(r.last[id]) < 10*time.Second {
		r.mu.Unlock()
		return
	}
	if r.last == nil || len(r.last) > 10_000 {
		r.last = map[string]time.Time{}
	}
	r.last[id] = now
	r.mu.Unlock()
	save()
}
