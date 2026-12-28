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
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// Deleting an agent deletes its threads at once. The rest (files, runs, evals, jobs,
// schedules) follows when its turns have stopped, which other instances may be running,
// so it is written down first and tried again until it is done.

const stateAgentDeletion = "agent_deletion" // agent id -> agentData, until it is deleted

var errOwnerDeleted = errors.New("the agent or its workspace was deleted")

// agentData names what is left of a deleted agent.
type agentData struct {
	AgentID  string   `json:"agentId"`
	TenantID string   `json:"tenantId"`
	Threads  []string `json:"threads"`
}

// agentDataTimeout bounds one attempt at deleting an agent's data.
const agentDataTimeout = 5 * time.Minute

var (
	// ownerCheck is how often a turn looks whether its agent still exists, for deletions
	// on other instances.
	ownerCheck = 10 * time.Second
	// stopWait is how long a deletion waits for turns to stop. Other instances need up to
	// ownerCheck to notice, and Governance a few seconds more.
	stopWait = 45 * time.Second
	// closeWait is how long other instances may still let the members of an organization in
	// after its deletion began: they read the shared settings every 5 seconds.
	closeWait = 6 * time.Second
	// deletionRetry is how often unfinished deletions are tried again.
	deletionRetry = 5 * time.Minute
)

// watchOwner cancels ctx when the agent or its workspace is deleted.
func (s *Server) watchOwner(ctx context.Context, cancel context.CancelCauseFunc, tenant, agentID string) (stop func()) {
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
		for {
			select {
			case <-ctx.Done():
				return
			case <-look:
			case <-t.C:
			}
			if s.agentDeleted(agentID) || s.Governance.TenantClosed(tenant) {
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

func (s *Server) agentDeleted(agentID string) bool {
	p := s.runPersistence()
	if p == nil {
		_, ok := s.deletedAgents.Load(agentID)
		return ok
	}
	_, ok, err := p.GetState(stateAgentDeletion, agentID)
	return err == nil && ok
}

// deleteAgent deletes an agent and its threads. deleteAgentData must delete the rest.
func (s *Server) deleteAgent(id, tenant string) (agentData, error) {
	d := agentData{AgentID: id, TenantID: tenant}
	var err error
	if d.Threads, err = s.Store.AgentThreadIDs(id); err != nil {
		return d, err
	}
	p := s.runPersistence()
	if p != nil {
		b, _ := json.Marshal(d)
		if err := p.SaveState(stateAgentDeletion, id, b); err != nil {
			return d, err
		}
	} else {
		s.deletedAgents.Store(id, true)
	}
	if err := s.Store.DeleteAgent(id); err != nil {
		if tenants, lerr := s.Store.AgentTenants(); lerr == nil {
			if _, exists := tenants[id]; !exists {
				return d, nil // someone else just did
			}
		}
		s.deletedAgents.Delete(id)
		if p != nil {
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
	for _, sc := range s.Scheduler.List("", d.AgentID) {
		s.Scheduler.Delete(sc.ID)
	}
	if err := s.Jobs.Delete("", d.AgentID); err != nil {
		return fmt.Errorf("jobs: %w", err)
	}
	s.recheckOwners()
	if err := s.awaitStopped(ctx, d.AgentID); err != nil {
		return err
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
	if p := s.runPersistence(); p != nil {
		if err := p.DeleteState(stateAgentDeletion, d.AgentID); err != nil {
			return err
		}
	}
	s.deletedAgents.Delete(d.AgentID)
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

// awaitStopped waits until none of the agent's turns and evals is under way, on any
// instance.
func (s *Server) awaitStopped(ctx context.Context, agentID string) error {
	ctx, cancel := context.WithTimeout(ctx, stopWait)
	defer cancel()
	for pause := 50 * time.Millisecond; ; pause = min(2*pause, time.Second) {
		n, err := s.activeRunsOf(agentID)
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d of the agent's turns are still stopping", n)
		case <-time.After(pause):
		}
	}
}

func (s *Server) activeRunsOf(agentID string) (int, error) {
	n := 0
	p := s.runPersistence()
	if p == nil {
		s.runsMu.RLock()
		defer s.runsMu.RUnlock()
		for _, rec := range s.runs {
			if rec.AgentID == agentID && rec.Status == "running" {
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
		var rec struct {
			AgentID string `json:"agentId"`
		}
		if ok && json.Unmarshal(raw, &rec) == nil && rec.AgentID == agentID {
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
			s.dropFileCopies(ctx)
			s.Governance.ExpireDeleted(time.Now())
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
		if _, exists := tenants[id]; exists {
			// Interrupted before the agent itself was deleted.
			if d, err = s.deleteAgent(id, d.TenantID); err != nil {
				log.Printf("deletions: agent %s: %v", id, err)
				continue
			}
		}
		if err := s.deleteAgentData(ctx, d); err != nil {
			log.Printf("deletions: data of agent %s: %v", id, err)
		}
	}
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
	for _, id := range ids {
		if _, ok := s.Store.GetThread(id); ok || ctx.Err() != nil {
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, time.Second)
		unlock, err := s.Broker.LockThread(lctx, id)
		cancel()
		if err != nil {
			continue
		}
		// If the database merely didn't answer, the copy comes back from the snapshot.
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
		"workspaces": done.Workspaces, "agents": done.Agents, "clusters": done.Clusters,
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
	if _, err := s.Governance.BeginOrganizationDeletion(id); err != nil {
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
		if err := s.Governance.RemoveAccess(id, t); err != nil {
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
			if err := s.Governance.RemoveAccess(id, t); err != nil {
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
		clusters, err := s.Fleet.ClustersOwnedBy(t)
		if err != nil {
			return out, fmt.Errorf("clusters of %s: %w", t, err)
		}
		if err := s.Governance.NoteDeleted(id, clusters...); err != nil {
			return out, err
		}
		for _, c := range clusters {
			left, err := s.Fleet.DropCluster(c)
			if err != nil {
				return out, fmt.Errorf("cluster %s: %w", c, err)
			}
			if left != "" {
				out.LeftEngines = append(out.LeftEngines, left)
			}
			s.Governance.ForgetCluster(c)
			out.Clusters++
		}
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
			if d, err = s.deleteAgent(id, tenant); err != nil {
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
