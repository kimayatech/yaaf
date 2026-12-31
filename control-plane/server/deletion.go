package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// Deleting an agent deletes its threads at once. The rest (files, runs, evals, jobs,
// schedules) follows when its turns have stopped, which other instances may be running,
// so it is written down first and tried again until it is done.

const stateAgentDeletion = "agent_deletion" // agent id -> agentData

var errOwnerDeleted = errors.New("the agent, its workspace or the user was deleted")

// agentData names what is left of a deleted agent.
type agentData struct {
	AgentID  string   `json:"agentId"`
	TenantID string   `json:"tenantId"`
	Threads  []string `json:"threads"`
	// DoneAt is when its data was deleted. A request that was already past its checks may
	// still store something, so the deletion is repeated until lateWrites later.
	DoneAt *time.Time `json:"doneAt,omitempty"`
}

// lateWrites is how long a request can take, at most.
const lateWrites = time.Hour

// agentDataTimeout bounds one attempt at deleting an agent's data.
const agentDataTimeout = 5 * time.Minute

var (
	// ownerCheck is how often a turn looks whether its agent still exists, for deletions
	// on other instances.
	ownerCheck = 10 * time.Second
	// stopWait is how long a deletion waits for turns to stop. Other instances need up to
	// ownerCheck to notice, and Governance a few seconds more.
	stopWait = 60 * time.Second
	// closeWait is how long other instances may still let the members of an organization in
	// after its deletion began: they read the shared settings every 5 seconds.
	closeWait = 6 * time.Second
	// deletionRetry is how often unfinished deletions are tried again.
	deletionRetry = 5 * time.Minute
)

// watchOwner cancels ctx when the agent, its workspace or the run's end user is deleted.
func (s *Server) watchOwner(ctx context.Context, cancel context.CancelCauseFunc, runID, tenant, agentID string) (stop func()) {
	look := make(chan struct{}, 1)
	l := s.life
	l.mu.Lock()
	l.watchSeq++
	id := l.watchSeq
	l.watched[id] = func() {
		select {
		case look <- struct{}{}:
		default:
		}
	}
	l.mu.Unlock()
	go func() {
		t := time.NewTicker(ownerCheck)
		defer t.Stop()
		// A stop may have been asked for before this turn was watched.
		if s.stopRequested(runID) {
			s.stops.Store(runID, true)
			cancel(errRunStopped)
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-look:
			case <-t.C:
			}
			s.registerAgain(runID)
			if s.stopRequested(runID) {
				s.stops.Store(runID, true)
				s.stopHelpers(runID)
				cancel(errRunStopped)
				return
			}
			if s.longRunOf(runID) != nil && !s.ownsRun(runID) {
				log.Printf("run %s: another instance has taken it over", runID)
				cancel(errRunMoved)
				return
			}
			if s.agentDeleted(agentID) || s.Governance.TenantClosed(tenant) || s.runUserGone(runID) {
				cancel(errOwnerDeleted)
				return
			}
		}
	}()
	return func() {
		l.mu.Lock()
		delete(l.watched, id)
		l.mu.Unlock()
	}
}

// recheckOwners makes this instance's turns look now.
func (s *Server) recheckOwners() {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	for _, look := range s.life.watched {
		look()
	}
}

// agentDeleted reports whether an agent was deleted and none has its id again.
func (s *Server) agentDeleted(agentID string) bool {
	if s.runPersistence() == nil {
		_, ok := s.deletedAgents.Load(agentID)
		return ok
	}
	_, ok, err := s.agentDeletion(agentID)
	return err == nil && ok
}

func (s *Server) agentDeletion(agentID string) (d agentData, ok bool, err error) {
	raw, ok, err := s.runPersistence().GetState(stateAgentDeletion, agentID)
	if err != nil || !ok {
		return d, false, err
	}
	return d, true, json.Unmarshal(raw, &d)
}

func (s *Server) saveAgentDeletion(d agentData) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return s.runPersistence().SaveState(stateAgentDeletion, d.AgentID, b)
}

// lockDeletion keeps an agent from being deleted twice at once, or created again while the
// data of the last one with its id is being deleted.
func (s *Server) lockDeletion(ctx context.Context, agentID string) (unlock func(), err error) {
	return s.Broker.LockThread(ctx, "agent-deletion:"+agentID)
}

var errStillDeleting = errors.New("its data is still being deleted")

// freeAgentID lets an id be used again whose last agent is deleted with its data. The
// caller creates the agent before it calls release.
func (s *Server) freeAgentID(ctx context.Context, id string) (release func(), err error) {
	if s.runPersistence() == nil {
		if s.agentDeleted(id) {
			return nil, errStillDeleting
		}
		return func() {}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	unlock, err := s.lockDeletion(ctx, id)
	if err != nil {
		return nil, errStillDeleting
	}
	d, ok, err := s.agentDeletion(id)
	if err == nil && ok && d.DoneAt == nil {
		err = errStillDeleting
	}
	if err == nil && ok {
		err = s.runPersistence().DeleteState(stateAgentDeletion, id)
	}
	if err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// deleteAgent deletes an agent and its threads. deleteAgentData must delete the rest.
func (s *Server) deleteAgent(ctx context.Context, id, tenant string) (agentData, error) {
	return s.deleteAgentIf(ctx, id, tenant, false)
}

// deleteAgentIf is deleteAgent, which with resume only goes on with a deletion that was
// interrupted. By now that one may be done and another agent have the id.
func (s *Server) deleteAgentIf(ctx context.Context, id, tenant string, resume bool) (agentData, error) {
	d := agentData{AgentID: id, TenantID: tenant}
	unlock, err := s.lockDeletion(ctx, id)
	if err != nil {
		return d, err
	}
	defer unlock()
	p, pending := s.runPersistence(), false
	if p != nil {
		before, ok, err := s.agentDeletion(id)
		if err != nil {
			return d, err
		}
		if resume && (!ok || before.DoneAt != nil) {
			return d, nil
		}
		pending, d.Threads = ok, before.Threads
	}
	tenants, err := s.Store.AgentTenants()
	if err != nil {
		return d, err
	}
	now, exists := tenants[id]
	if !exists {
		return d, nil // someone else just did
	}
	if now != tenant && !(now == "" && tenant == defaultTenant) {
		return d, fmt.Errorf("agent %s belongs to another workspace", id)
	}
	threads, err := s.Store.AgentThreadIDs(id)
	if err != nil {
		return d, err
	}
	for _, t := range threads {
		if !slices.Contains(d.Threads, t) {
			d.Threads = append(d.Threads, t)
		}
	}
	if p != nil {
		if err := s.saveAgentDeletion(d); err != nil {
			return d, err
		}
	} else {
		s.deletedAgents.Store(id, true)
	}
	if err := s.Store.DeleteAgent(id); err != nil {
		s.deletedAgents.Delete(id)
		if p != nil && !pending {
			_ = p.DeleteState(stateAgentDeletion, id)
		}
		return d, err
	}
	s.Governance.RevokeAgentMCPAccess(id)
	return d, nil
}

// deleteAgentData deletes what is left of a deleted agent. It can be repeated. Usage and
// audit entries stay: they belong to the workspace.
func (s *Server) deleteAgentData(ctx context.Context, d agentData) error {
	unlock, err := s.lockDeletion(ctx, d.AgentID)
	if err != nil {
		return err
	}
	defer unlock()
	p := s.runPersistence()
	if p != nil {
		var ok bool
		// What the caller read may be old: another agent may have the id by now.
		if d, ok, err = s.agentDeletion(d.AgentID); err != nil || !ok {
			return err
		}
		tenants, err := s.Store.AgentTenants()
		if err != nil {
			return err
		}
		if _, exists := tenants[d.AgentID]; exists {
			if d.DoneAt == nil {
				return errors.New("the agent itself isn't deleted yet")
			}
			return p.DeleteState(stateAgentDeletion, d.AgentID)
		}
	}
	if err := s.Scheduler.DeleteAgent(d.AgentID); err != nil {
		return fmt.Errorf("schedules: %w", err)
	}
	if err := s.deleteTriggers(func(t enterprise.Trigger) bool { return t.AgentID == d.AgentID }); err != nil {
		return err
	}
	if err := s.Governance.DeleteWork(map[string]string{"agentId": d.AgentID}, time.Time{}); err != nil {
		return err
	}
	if err := s.Jobs.Delete("", d.AgentID); err != nil {
		return fmt.Errorf("jobs: %w", err)
	}
	s.recheckOwners()
	if err := s.awaitStopped(ctx, func(rec RunRecord) bool { return rec.AgentID == d.AgentID }); err != nil {
		return err
	}
	threads, err := s.threadsInRuns(d.AgentID)
	if err != nil {
		return fmt.Errorf("runs: %w", err)
	}
	for _, id := range threads {
		if !slices.Contains(d.Threads, id) { // made while the agent was being deleted
			d.Threads = append(d.Threads, id)
		}
	}
	for _, id := range d.Threads {
		if err := s.deleteThreadFiles(ctx, id); err != nil {
			return fmt.Errorf("files of thread %s: %w", id, err)
		}
	}
	if s.Channels != nil {
		if err := s.Channels.ForgetThreads(d.Threads); err != nil {
			return fmt.Errorf("channel conversations: %w", err)
		}
	}
	if err := s.Governance.DeleteEvals("agentId", d.AgentID); err != nil {
		return fmt.Errorf("evals: %w", err)
	}
	if err := s.deleteRuns("agentId", d.AgentID); err != nil {
		return fmt.Errorf("runs: %w", err)
	}
	if p == nil {
		s.deletedAgents.Delete(d.AgentID)
		return nil
	}
	if d.DoneAt == nil {
		now := time.Now().UTC()
		d.DoneAt = &now
		return s.saveAgentDeletion(d)
	}
	if time.Since(*d.DoneAt) > lateWrites {
		return p.DeleteState(stateAgentDeletion, d.AgentID)
	}
	return nil
}

// deleteThreadFiles deletes a thread's files, once the turn that may use them is over.
func (s *Server) deleteThreadFiles(ctx context.Context, threadID string) error {
	unlock, err := s.Broker.LockThread(ctx, threadID)
	if err != nil {
		return err
	}
	defer unlock()
	if s.DataPlane != nil {
		if err := s.DataPlane.DeleteFiles(ctx, threadID); err != nil {
			return err
		}
	}
	if name := sanitizeFilename(threadID); name != "" {
		return os.RemoveAll(filepath.Join(os.TempDir(), "yaaf-thread-artifacts", name))
	}
	return nil
}

// awaitStopped waits until none of the matching turns and evals is under way, on any
// instance. An eval has only the ids of its agent and workspace.
func (s *Server) awaitStopped(ctx context.Context, match func(RunRecord) bool) error {
	ctx, cancel := context.WithTimeout(ctx, stopWait)
	defer cancel()
	for pause := 50 * time.Millisecond; ; pause = min(2*pause, time.Second) {
		n, err := s.activeRunsOf(match)
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d turns are still stopping", n)
		case <-time.After(pause):
		}
	}
}

func (s *Server) activeRunsOf(match func(RunRecord) bool) (int, error) {
	n := 0
	p := s.runPersistence()
	if p == nil {
		s.runsMu.RLock()
		defer s.runsMu.RUnlock()
		for _, rec := range s.runs {
			if rec.Status == "running" && match(*rec) {
				n++
			}
		}
		return n, nil
	}
	active, err := p.ListState(stateActiveRun)
	if err != nil {
		return 0, err
	}
	for id := range active {
		kind := enterprise.StateRun
		if strings.HasPrefix(id, "evl_") {
			kind = enterprise.StateEval
		}
		raw, ok, err := p.GetState(kind, id)
		if err != nil {
			return 0, err
		}
		var rec RunRecord
		if !ok {
			continue
		}
		if kind == enterprise.StateEval {
			var ev enterprise.Eval
			err = json.Unmarshal(raw, &ev)
			rec = RunRecord{AgentID: ev.AgentID, TenantID: ev.TenantID, EndUserID: "eval:" + id}
		} else {
			err = json.Unmarshal(raw, &rec)
		}
		if err == nil && match(rec) {
			n++
		}
	}
	return n, nil
}

// deleteRuns deletes the runs whose "tenantId" or "agentId" is value.
func (s *Server) deleteRuns(field, value string) error {
	s.dropRuns(func(rec *RunRecord) bool {
		return (field == "tenantId" && rec.TenantID == value) || (field == "agentId" && rec.AgentID == value)
	})
	if p := s.runPersistence(); p != nil {
		return enterprise.DeleteStateWhere(p, enterprise.StateRun, field, value)
	}
	return nil
}

// threadsInRuns lists the threads that an agent's stored runs belong to.
func (s *Server) threadsInRuns(agentID string) ([]string, error) {
	p := s.runPersistence()
	if p == nil {
		return nil, nil
	}
	all, err := p.ListState(enterprise.StateRun)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, raw := range all {
		var rec RunRecord
		if json.Unmarshal(raw, &rec) == nil && rec.AgentID == agentID && rec.ThreadID != "" && !slices.Contains(out, rec.ThreadID) {
			out = append(out, rec.ThreadID)
		}
	}
	return out, nil
}

func (s *Server) dropRuns(drop func(*RunRecord) bool) {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	for id, rec := range s.runs {
		if drop(rec) {
			delete(s.runs, id)
		}
	}
}

// forgetWorkspaces drops what this instance holds in memory of workspaces that were
// deleted here or elsewhere.
func (s *Server) forgetWorkspaces(ids []string) {
	gone := map[string]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	s.dropRuns(func(rec *RunRecord) bool { return gone[rec.TenantID] })
	s.Jobs.Forget(func(tenant string) bool { return gone[tenant] })
}

// FinishDeletions completes the deletions that were interrupted, now and until ctx ends.
func (s *Server) FinishDeletions(ctx context.Context) {
	go func() {
		t := time.NewTicker(deletionRetry)
		defer t.Stop()
		for {
			s.finishDeletions(ctx)
			s.finishUserDeletions(ctx)
			s.Governance.ExpireDeleted(time.Now(), s.sweepDeleted(ctx))
			s.dropFileCopies(ctx)
			s.sweepLongRuns()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

func (s *Server) finishDeletions(ctx context.Context) {
	p := s.runPersistence()
	if p == nil {
		return
	}
	all, err := p.ListState(stateAgentDeletion)
	if err != nil {
		log.Printf("deletions: listing unfinished ones: %v", err)
		return
	}
	tenants, err := s.Store.AgentTenants()
	if err != nil {
		log.Printf("deletions: listing agents: %v", err)
		return
	}
	for id, raw := range all {
		var d agentData
		if json.Unmarshal(raw, &d) != nil || d.AgentID != id {
			continue
		}
		func() {
			ctx, cancel := context.WithTimeout(ctx, agentDataTimeout)
			defer cancel()
			if _, exists := tenants[id]; exists && d.DoneAt == nil {
				// Interrupted before the agent itself was deleted.
				if _, err := s.deleteAgentIf(ctx, id, d.TenantID, true); err != nil {
					log.Printf("deletions: agent %s: %v", id, err)
					return
				}
			}
			if err := s.deleteAgentData(ctx, d); err != nil {
				log.Printf("deletions: data of agent %s: %v", id, err)
			}
		}()
	}
}

// sweepDeleted deletes what requests that were already past their checks stored for the
// workspaces of a deleted organization.
func (s *Server) sweepDeleted(ctx context.Context) (failed map[string]bool) {
	failed = map[string]bool{}
	for _, d := range s.Governance.Forgotten() {
		if err := s.sweepWorkspace(ctx, d); err != nil {
			failed[d.ID] = true
			log.Printf("deletions: late data of workspace %s: %v", d.ID, err)
		}
	}
	return failed
}

func (s *Server) sweepWorkspace(ctx context.Context, d enterprise.DeletedWorkspace) error {
	ctx, cancel := context.WithTimeout(ctx, agentDataTimeout)
	defer cancel()
	if err := s.removeAccess(d.OrgID, d.ID); err != nil {
		return err
	}
	if _, err := s.deleteWorkspaceAgents(ctx, d.OrgID, d.ID); err != nil {
		return err
	}
	if _, left, err := s.dropClusters(d.OrgID, d.ID); err != nil {
		return err
	} else if len(left) > 0 {
		log.Printf("deletions: engines left behind: %v", left)
	}
	if err := s.purgeWorkspace(ctx, d.ID); err != nil {
		return err
	}
	return s.Governance.PurgeLate(d)
}

// removeAccess is Governance.RemoveAccess with the secrets of the workspace's webhooks.
func (s *Server) removeAccess(orgID, tenant string) error {
	if err := s.Governance.Reload(); err != nil {
		return err
	}
	if s.Vault != nil {
		for _, w := range s.Governance.ListWebhooks(tenant) {
			if _, err := s.Vault.RemoveWorkspaceSecret(webhookSecretName(w.ID)); err != nil {
				return fmt.Errorf("webhook secrets: %w", err)
			}
		}
	}
	return s.Governance.RemoveAccess(orgID, tenant)
}

// dropClusters removes the clusters of a workspace that is being deleted.
func (s *Server) dropClusters(orgID, tenant string) (n int, leftEngines []string, err error) {
	clusters, err := s.Fleet.ClustersOwnedBy(tenant)
	if err != nil {
		return 0, nil, fmt.Errorf("clusters of %s: %w", tenant, err)
	}
	if err := s.Governance.NoteDeleted(orgID, clusters...); err != nil {
		return 0, nil, err
	}
	for _, c := range clusters {
		left, err := s.Fleet.DropCluster(c)
		if err != nil {
			return n, leftEngines, fmt.Errorf("cluster %s: %w", c, err)
		}
		if left != "" {
			leftEngines = append(leftEngines, left)
		}
		s.Governance.ForgetCluster(c)
		n++
	}
	return n, leftEngines, nil
}

// dropFileCopies removes the files this machine still has of threads that were deleted on
// another instance.
func (s *Server) dropFileCopies(ctx context.Context) {
	if !s.sharesFiles() {
		return
	}
	ids, err := s.DataPlane.FileCopies()
	if err != nil {
		log.Printf("deletions: listing thread files: %v", err)
		return
	}
	missing, err := s.Store.MissingThreads(ids)
	if err != nil {
		log.Printf("deletions: looking up threads: %v", err)
		return
	}
	for _, id := range missing {
		if ctx.Err() != nil {
			return
		}
		lctx, cancel := context.WithTimeout(ctx, time.Second)
		unlock, err := s.Broker.LockThread(lctx, id)
		cancel()
		if err != nil {
			continue
		}
		if err := s.DataPlane.DropFileCopy(id); err != nil {
			log.Printf("deletions: files of thread %s: %v", id, err)
		}
		unlock()
	}
}

// organizationTimeout bounds one attempt at deleting an organization.
const organizationTimeout = 10 * time.Minute

// handleDeleteOrganization serves POST /v1/organizations/{id}/delete.
func (s *Server) handleDeleteOrganization(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorizeUnscoped(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	if !s.isOperator(p) {
		writeErr(w, http.StatusForbidden, "organizations are deleted by admins of the operator's workspace")
		return
	}
	org, found := s.Governance.OrganizationByID(id)
	if !found && len(s.Governance.ListWorkspacesForOrg(id)) > 0 {
		org, found = enterprise.Organization{ID: id, Name: id}, true // known by its workspaces only
	}
	if !found {
		writeErr(w, http.StatusNotFound, "organization not found")
		return
	}
	if s.operatorOrg(id) {
		writeErr(w, http.StatusBadRequest, "the operator's own organization can't be deleted")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if body.Name != org.Name {
		writeErr(w, http.StatusBadRequest, "to delete an organization, send its name as \"name\"")
		return
	}
	for _, ws := range s.Governance.ListWorkspacesForOrg(id) {
		if n := s.Governance.StaticKeyCount(ws.ID); n > 0 {
			writeErr(w, http.StatusConflict, fmt.Sprintf("workspace %s has %d API key(s) configured at startup; remove them from the server's settings first", ws.ID, n))
			return
		}
	}
	// A deletion that was started goes on, even if the caller hangs up.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), organizationTimeout)
	defer cancel()
	stop := context.AfterFunc(s.life.ctx, cancel)
	defer stop()
	done, err := s.deleteOrganization(ctx, id)
	if err != nil {
		log.Printf("deleting organization %s: %v", id, err)
		w.Header().Set("Retry-After", "60")
		writeErr(w, http.StatusServiceUnavailable, "the organization is closed, but not all of its data is deleted yet; send the request again to go on")
		return
	}
	s.Governance.RecordAudit(p, "organization.deleted", id, map[string]any{
		"workspaces": done.Workspaces, "agents": done.Agents, "clusters": done.Clusters, "leftEngines": done.LeftEngines,
	})
	writeJSON(w, http.StatusOK, done)
}

type deletedOrganization struct {
	Deleted    bool   `json:"deleted"`
	ID         string `json:"id"`
	Workspaces int    `json:"workspaces"`
	Agents     int    `json:"agents"`
	Clusters   int    `json:"clusters"`
	// LeftEngines are engines in the customer's own Google Cloud project that yaaf
	// created and could no longer delete.
	LeftEngines []string `json:"leftEngines,omitempty"`
}

// deleteOrganization deletes an organization and everything stored for it. If it fails,
// the organization stays closed, and calling it again goes on.
func (s *Server) deleteOrganization(ctx context.Context, id string) (deletedOrganization, error) {
	out := deletedOrganization{Deleted: true, ID: id}
	unlock, err := s.Broker.LockThread(ctx, organizationLock(id))
	if err != nil {
		return out, err
	}
	_, err = s.Governance.BeginOrganizationDeletion(id)
	unlock()
	if err != nil {
		return out, err
	}
	workspaces := func() (ids []string) {
		for _, ws := range s.Governance.ListWorkspacesForOrg(id) {
			ids = append(ids, ws.ID)
		}
		return ids
	}
	tenants := workspaces()
	for _, t := range tenants {
		if err := s.removeAccess(id, t); err != nil {
			return out, fmt.Errorf("members and keys of %s: %w", t, err)
		}
		if err := s.purgeChannels(ctx, t); err != nil {
			return out, fmt.Errorf("channels of %s: %w", t, err)
		}
		if err := s.Jobs.Delete(t, ""); err != nil {
			return out, fmt.Errorf("jobs of %s: %w", t, err)
		}
	}
	s.recheckOwners()
	if s.peers() != nil {
		// What other instances still let in must be there to be found below.
		select {
		case <-time.After(closeWait):
		case <-ctx.Done():
			return out, ctx.Err()
		}
		if err := s.Governance.Reload(); err != nil {
			return out, err
		}
		tenants = workspaces()
		for _, t := range tenants {
			if err := s.removeAccess(id, t); err != nil {
				return out, fmt.Errorf("members and keys of %s: %w", t, err)
			}
		}
	}

	for _, t := range tenants {
		n, err := s.deleteWorkspaceAgents(ctx, id, t)
		out.Agents += n
		if err != nil {
			return out, err
		}
		clusters, left, err := s.dropClusters(id, t)
		out.Clusters += clusters
		if len(left) > 0 {
			if _, nerr := s.Governance.NoteLeftEngines(id, left...); nerr != nil {
				return out, nerr
			}
		}
		if err != nil {
			return out, err
		}
	}
	if out.LeftEngines, err = s.Governance.NoteLeftEngines(id); err != nil {
		return out, err
	}

	// The primary workspace goes last.
	org, _ := s.Governance.OrganizationByID(id)
	for _, primary := range []bool{false, true} {
		for _, t := range tenants {
			if (t == org.PrimaryWorkspaceID) != primary {
				continue
			}
			if err := s.purgeWorkspace(ctx, t); err != nil {
				return out, fmt.Errorf("workspace %s: %w", t, err)
			}
			if err := s.Governance.DeleteWorkspace(t); err != nil {
				return out, fmt.Errorf("workspace %s: %w", t, err)
			}
			out.Workspaces++
		}
	}
	if _, left := s.Governance.OrganizationByID(id); left {
		if err := s.Governance.ForgetOrganization(id); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (s *Server) deleteWorkspaceAgents(ctx context.Context, orgID, tenant string) (n int, err error) {
	all, err := s.Store.AgentTenants()
	if err != nil {
		return 0, fmt.Errorf("listing agents: %w", err)
	}
	var ids []string
	for id, t := range all {
		if t == tenant {
			ids = append(ids, id)
		}
	}
	// And agents that were deleted before, but not yet their data.
	pending := map[string]agentData{}
	if p := s.runPersistence(); p != nil {
		raw, err := p.ListState(stateAgentDeletion)
		if err != nil {
			return 0, err
		}
		for id, b := range raw {
			var d agentData
			if json.Unmarshal(b, &d) == nil && d.TenantID == tenant && all[id] == "" {
				pending[id] = d
				ids = append(ids, id)
			}
		}
	}
	if err := s.Governance.NoteDeleted(orgID, ids...); err != nil {
		return 0, err
	}
	for _, id := range ids {
		d, gone := pending[id]
		if !gone {
			if d, err = s.deleteAgent(ctx, id, tenant); err != nil {
				return n, fmt.Errorf("agent %s: %w", id, err)
			}
			n++
		}
		if err := s.deleteAgentData(ctx, d); err != nil {
			return n, fmt.Errorf("agent %s: %w", id, err)
		}
	}
	return n, nil
}
