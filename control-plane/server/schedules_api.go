package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/store"
)

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	_, tenant, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": s.Jobs.List(tenant)})
}

func (s *Server) handleJobByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, _, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/jobs/")
	id = strings.Trim(id, "/")
	job, found := s.Jobs.Get(id)
	if !found {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	if p.TenantID != defaultTenant && job.TenantID != "" && job.TenantID != p.TenantID {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		_, tenant, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		agentID := strings.TrimSpace(r.URL.Query().Get("agentId"))
		writeJSON(w, http.StatusOK, map[string]any{"schedules": s.Scheduler.List(tenant, agentID)})
	case http.MethodPost:
		p, tenant, ok := s.authorizeSelected(w, r, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		var req struct {
			AgentID     string `json:"agentId"`
			Name        string `json:"name"`
			CronExpr    string `json:"cronExpr"`
			Prompt      string `json:"prompt"`
			EndUserID   string `json:"endUserId"`
			AccountID   string `json:"accountId"`
			Environment string `json:"environment"`
			WebhookURL  string `json:"webhookUrl"`
			Enabled     *bool  `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		rec, exists := s.Store.GetAgent(req.AgentID)
		if !exists || agentTenant(rec) != tenant {
			writeErr(w, http.StatusNotFound, "agent not found")
			return
		}
		if req.Environment != "" && !store.ValidEnvironment(req.Environment) {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("unknown environment %q (expected one of %s)", req.Environment, strings.Join(store.Environments, ", ")))
			return
		}
		if req.WebhookURL != "" {
			if err := s.validateWebhookURL(req.WebhookURL); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		if _, ok := s.namedUser(w, tenant, req.AccountID, req.EndUserID); !ok {
			return
		}
		if err := s.checkScheduleLimits(tenant, req.CronExpr); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		sc, err := s.Scheduler.Create(jobs.Schedule{
			TenantID:    tenant,
			AgentID:     req.AgentID,
			Name:        req.Name,
			CronExpr:    req.CronExpr,
			Prompt:      req.Prompt,
			EndUserID:   req.EndUserID,
			AccountID:   req.AccountID,
			Environment: req.Environment,
			WebhookURL:  req.WebhookURL,
			Enabled:     enabled,
		})
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "schedule.create", sc.ID, map[string]any{
			"agentId":  sc.AgentID,
			"cronExpr": sc.CronExpr,
		})
		writeJSON(w, http.StatusCreated, sc)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// checkScheduleLimits keeps a customer workspace's schedules from keeping the operator's
// server busy all day.
func (s *Server) checkScheduleLimits(tenant, cronExpr string) error {
	if tenant == defaultTenant {
		return nil
	}
	if err := s.checkScheduleInterval(tenant, cronExpr); err != nil {
		return err
	}
	if most := s.MaxSchedulesPerWorkspace; most > 0 && len(s.Scheduler.List(tenant, "")) >= most {
		return fmt.Errorf("this workspace already has %d schedules, the most it can have; delete one first", most)
	}
	return nil
}

// checkScheduleInterval refuses a cron expression that runs more often than the
// workspace may.
func (s *Server) checkScheduleInterval(tenant, cronExpr string) error {
	cron, err := jobs.ParseCron(cronExpr)
	if err != nil {
		return err
	}
	if least := s.MinScheduleInterval; tenant != defaultTenant && least > 0 {
		if every := cron.MinInterval(); every > 0 && every < least {
			return fmt.Errorf("schedules can run at most every %g minutes", least.Minutes())
		}
	}
	return nil
}

func (s *Server) handleScheduleByID(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/schedules/"), "/")
	if id == "" {
		writeErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		p, _, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		sc, found := s.Scheduler.Get(id)
		if !found || (p.TenantID != defaultTenant && sc.TenantID != p.TenantID) {
			writeErr(w, http.StatusNotFound, "schedule not found")
			return
		}
		writeJSON(w, http.StatusOK, sc)
	case http.MethodPatch:
		p, _, ok := s.authorizeSelected(w, r, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		sc, found := s.Scheduler.Get(id)
		if !found || (p.TenantID != defaultTenant && sc.TenantID != p.TenantID) {
			writeErr(w, http.StatusNotFound, "schedule not found")
			return
		}
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		updated, _ := s.Scheduler.SetEnabled(id, req.Enabled)
		s.Governance.RecordAudit(p, "schedule.update", id, map[string]any{"enabled": req.Enabled})
		writeJSON(w, http.StatusOK, updated)
	case http.MethodDelete:
		p, _, ok := s.authorizeSelected(w, r, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		sc, found := s.Scheduler.Get(id)
		if !found || (p.TenantID != defaultTenant && sc.TenantID != p.TenantID) {
			writeErr(w, http.StatusNotFound, "schedule not found")
			return
		}
		if err := s.Scheduler.Delete(id); err != nil {
			log.Printf("deleting schedule %s: %v", id, err)
			writeErr(w, http.StatusInternalServerError, "couldn't delete the schedule; try again")
			return
		}
		s.Governance.RecordAudit(p, "schedule.delete", id, nil)
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// backgroundJobRunTimeout bounds how long a job waits for its run to finish.
const backgroundJobRunTimeout = 30 * time.Minute

// executeBackgroundJob starts the job's run and waits for it to finish, so the
// queue only marks the job completed when the run completed, and retries or
// dead-letters it when the run failed.
func (s *Server) executeBackgroundJob(ctx context.Context, job *jobs.Job) error {
	if job.WorkID != "" && job.WorkStep == "" {
		return s.executeWorkEvent(ctx, job)
	}
	if job.WorkID != "" {
		return s.executeWorkJob(ctx, job)
	}
	rec, ok := s.Store.GetAgent(job.AgentID)
	if !ok {
		return fmt.Errorf("agent %q not found", job.AgentID)
	}
	if rec.Archived {
		return fmt.Errorf("agent %q is archived", job.AgentID)
	}
	agentSpec := rec.ActiveSpec()
	if job.Environment != "" {
		if !store.ValidEnvironment(job.Environment) { // from before schedules were checked
			return fmt.Errorf("unknown environment %q. Delete this schedule and create it again for %s", job.Environment, strings.Join(store.Environments, " or "))
		}
		// Never another version instead: in prod that would be a draft.
		if agentSpec, ok = rec.SpecFor(job.Environment); !ok {
			return fmt.Errorf("agent %q has no version in %s. Promote one to %s first", job.AgentID, job.Environment, job.Environment)
		}
		ctx = withEnvironment(ctx, job.Environment)
	}
	// Jobs share a few workers: one that would only wait for a turn must not hold one.
	if s.life.isDraining() || s.turnsBusy(ctx, agentSpec) {
		return jobs.ErrLater
	}
	user := store.EndUser{AccountID: job.AccountID, ID: job.EndUserID}
	if gone, err := s.userGone(agentTenant(rec), user, job.CreatedAt); err != nil {
		return err
	} else if gone {
		return errUserDeleted
	}
	if job.TriggerID != "" { // events come from outside, as many as others send
		if err := s.budgetError(agentTenant(rec)); err != nil {
			return err
		}
	}
	thrID := job.ThreadID
	if thrID == "" {
		thr, err := s.Store.CreateUserThread(job.AgentID, user, true, jobRepositories(agentSpec, job.Repository)...)
		if err != nil {
			return err
		}
		thrID = thr.ID
		// The queue copies this back, so retries reuse the thread and
		// GET /v1/jobs/{id} shows it.
		job.ThreadID = thrID
	}
	if _, ok := s.Store.GetThread(thrID); !ok {
		return fmt.Errorf("thread %q not found", thrID)
	}
	if agentSpec.Runtime.LongRunning {
		// It can take many hours: the job is done once the run has started, and doesn't
		// start it again. The run has a record and a webhook of its own.
		s.launchRunCtx(context.WithoutCancel(ctx), thrID, agentSpec, job.Prompt, job.WebhookURL, false)
		return nil
	}
	run := s.launchRunCtx(ctx, thrID, agentSpec, job.Prompt, job.WebhookURL, false)
	return s.waitForRunFinish(ctx, run.ID, backgroundJobRunTimeout)
}

// waitForRunFinish polls the run record until it leaves "running". It reads the
// record rather than the event stream so a run finishing on any path (including
// ones that emit no run.* event) is seen.
func (s *Server) waitForRunFinish(ctx context.Context, runID string, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if rr, ok := s.getRun(runID); ok && rr.Status != "running" {
			if rr.Status == "completed" || rr.Status == "cancelled" {
				// Someone stopped it on purpose: trying the job again would undo that.
				return nil
			}
			if rr.Error != "" {
				return fmt.Errorf("run %s %s: %s", runID, rr.Status, rr.Error)
			}
			return fmt.Errorf("run %s %s", runID, rr.Status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("run %s did not finish within %s", runID, timeout)
		case <-tick.C:
		}
	}
}
