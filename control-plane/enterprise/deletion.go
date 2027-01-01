package enterprise

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"
)

const (
	StateDeletedWorkspace = "deleted_workspace"
	stateOrgDeletion      = "org_deletion" // organization id -> orgDeletion, until it is done
)

// forgetAfter is how long the ids of a deleted organization's workspaces are kept, so
// that no instance saves something for them that was still under way.
const forgetAfter = 24 * time.Hour

// DeletedWorkspace marks a workspace that was deleted. Nothing more is stored for it, and
// only its own organization, which still has its audit log and usage, may use its id again.
type DeletedWorkspace struct {
	ID    string    `json:"id"`
	OrgID string    `json:"orgId"`
	At    time.Time `json:"at"`
	// ForgottenAt is when the organization's audit log and usage were deleted as well.
	ForgottenAt *time.Time `json:"forgottenAt,omitempty"`
	// Resources are the ids whose audit entries went with them.
	Resources []string `json:"resources,omitempty"`
}

func (d DeletedWorkspace) forgotten() bool { return d.ForgottenAt != nil }

type orgDeletion struct {
	Resources []string `json:"resources"`
	// LeftEngines are engines that couldn't be deleted, for the answer at the end.
	LeftEngines []string `json:"leftEngines,omitempty"`
}

// LedgerPurger is implemented by a Persistence that can delete audit entries and usage.
type LedgerPurger interface {
	// PurgeLedger deletes what tenants recorded, the organization's usage, and the audit
	// entries others made about resources.
	PurgeLedger(orgID string, tenants, resources []string) error
}

// StateFieldDeleter is an optional Persistence extension that deletes entries by a field
// of their JSON without reading them all.
type StateFieldDeleter interface {
	DeleteStateWhere(kind, field, value string) error
	// DeleteStateMatching deletes the entries that have all of fields. A field that an
	// entry leaves out is "".
	DeleteStateMatching(kind string, fields map[string]string) error
}

// StateFieldLister is an optional Persistence extension that finds entries by a field of
// their JSON without reading them all.
type StateFieldLister interface {
	ListStateWhere(kind, field, value string) (map[string][]byte, error)
}

// ListStateWhere returns the entries of a kind whose field has the value.
func ListStateWhere(p Persistence, kind, field, value string) (map[string][]byte, error) {
	if l, ok := p.(StateFieldLister); ok {
		return l.ListStateWhere(kind, field, value)
	}
	all, err := p.ListState(kind)
	if err != nil {
		return nil, err
	}
	for id, raw := range all {
		var fields map[string]any
		if json.Unmarshal(raw, &fields) != nil || !hasFields(fields, map[string]string{field: value}) {
			delete(all, id)
		}
	}
	return all, nil
}

// DeleteStateWhere deletes the entries of a kind whose field has the value.
func DeleteStateWhere(p Persistence, kind, field, value string) error {
	if d, ok := p.(StateFieldDeleter); ok {
		return d.DeleteStateWhere(kind, field, value)
	}
	return DeleteStateMatching(p, kind, map[string]string{field: value})
}

// DeleteStateMatching deletes the entries of a kind that have all of fields. A field that
// an entry leaves out is "".
func DeleteStateMatching(p Persistence, kind string, want map[string]string) error {
	if len(want) == 0 {
		return errors.New("name the fields to match")
	}
	if d, ok := p.(StateFieldDeleter); ok {
		return d.DeleteStateMatching(kind, want)
	}
	all, err := p.ListState(kind)
	if err != nil {
		return err
	}
	for id, raw := range all {
		var fields map[string]any
		if json.Unmarshal(raw, &fields) != nil || !hasFields(fields, want) {
			continue
		}
		if err := p.DeleteState(kind, id); err != nil {
			return err
		}
	}
	return nil
}

// DeleteStateCreatedUntil is DeleteStateMatching that keeps the entries whose "createdAt"
// is after until, if that is set.
func DeleteStateCreatedUntil(p Persistence, kind string, want map[string]string, until time.Time) error {
	if until.IsZero() {
		return DeleteStateMatching(p, kind, want)
	}
	if len(want) == 0 {
		return errors.New("name the fields to match")
	}
	all, err := p.ListState(kind)
	if err != nil {
		return err
	}
	for id, raw := range all {
		var fields map[string]any
		var made struct {
			CreatedAt time.Time `json:"createdAt"`
		}
		if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &made) != nil || made.CreatedAt.After(until) || !hasFields(fields, want) {
			continue
		}
		if err := p.DeleteState(kind, id); err != nil {
			return err
		}
	}
	return nil
}

func hasFields(fields map[string]any, want map[string]string) bool {
	for f, v := range want {
		if got, _ := fields[f].(string); got != v {
			return false
		}
	}
	return true
}

// BelongsTo reports whether an entry was recorded in one of tenants or is about one of
// resources, or an agent among them.
func (e AuditEntry) BelongsTo(tenants, resources []string) bool {
	agent, _ := e.Details["agentId"].(string)
	return slices.Contains(tenants, e.TenantID) || slices.Contains(resources, e.ResourceID) ||
		(agent != "" && slices.Contains(resources, agent))
}

// BelongsTo reports whether usage is the organization's or one of tenants'.
func (u UsageRecord) BelongsTo(orgID string, tenants []string) bool {
	return (orgID != "" && u.OrgID == orgID) || slices.Contains(tenants, u.TenantID)
}

func (m *MemoryPersistence) PurgeLedger(orgID string, tenants, resources []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audit = slices.DeleteFunc(m.audit, func(e AuditEntry) bool { return e.BelongsTo(tenants, resources) })
	m.usage = slices.DeleteFunc(m.usage, func(u UsageRecord) bool { return u.BelongsTo(orgID, tenants) })
	return nil
}

// OnForget sets a function to call with the ids of workspaces whose organization was
// deleted, here or on another instance. Call it before UsePersistence.
func (g *Governance) OnForget(f func(workspaces []string)) { g.onForget = f }

// TenantClosed reports whether a workspace was deleted or is being deleted with its
// organization, so that nothing may run or start for it.
func (g *Governance) TenantClosed(tenant string) bool {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	if _, ok := g.deletedWorkspaces[tenant]; ok {
		return true
	}
	return g.organizations[g.workspaces[tenant].OrgID].DeletingAt != nil
}

// WorkspaceDeleted reports whether a workspace was deleted, as far as this instance knows.
func (g *Governance) WorkspaceDeleted(id string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	_, ok := g.deletedWorkspaces[id]
	return ok
}

// DeleteEvals deletes the evals whose "tenantId" or "agentId" is value.
func (g *Governance) DeleteEvals(field, value string) error {
	g.mu.Lock()
	for id, e := range g.evals {
		if (field == "tenantId" && e.TenantID == value) || (field == "agentId" && e.AgentID == value) {
			delete(g.evals, id)
		}
	}
	p := g.persist
	g.mu.Unlock()
	if p == nil {
		return nil
	}
	return DeleteStateWhere(p, StateEval, field, value)
}

// DeleteEval deletes one eval.
func (g *Governance) DeleteEval(id string) error {
	g.mu.Lock()
	delete(g.evals, id)
	g.mu.Unlock()
	return g.deleteStateErr(StateEval, id)
}

// BeginOrganizationDeletion closes an organization: from the next few seconds on, every
// instance refuses its runs. It can be repeated.
func (g *Governance) BeginOrganizationDeletion(orgID string) (Organization, error) {
	if err := g.reloadState(true); err != nil {
		return Organization{}, err
	}
	g.mu.RLock()
	org, ok := g.organizations[orgID]
	own := orgID == DefaultOrgID || orgID == g.workspace.OrgID
	for _, ws := range g.workspaces {
		if !ok && ws.OrgID == orgID {
			// An operator can name an organization when creating a workspace.
			org, ok = Organization{ID: orgID, Name: orgID, CreatedAt: time.Now().UTC()}, true
		}
	}
	g.mu.RUnlock()
	if !ok {
		return Organization{}, ErrNotFound
	}
	if own {
		return Organization{}, errors.New("the operator's own organization can't be deleted")
	}
	if org.DeletingAt == nil {
		now := time.Now().UTC()
		org.DeletingAt = &now
		if err := g.saveStateErr(StateOrganization, orgID, org); err != nil {
			return Organization{}, err
		}
		g.mu.Lock()
		g.organizations[orgID] = org
		g.mu.Unlock()
	}
	// Its identity provider could go on adding people.
	if err := g.deleteStateErr(StateOrgSSO, orgID); err != nil {
		return Organization{}, err
	}
	g.mu.Lock()
	delete(g.orgSSO, orgID)
	p := g.persist
	g.mu.Unlock()
	if p != nil {
		for _, kind := range []string{StateOIDCPending, StateSAMLPending} {
			if err := DeleteStateWhere(p, kind, "org", orgID); err != nil {
				return Organization{}, err
			}
		}
	}
	return org, nil
}

// NoteDeleted remembers ids that belong to an organization being deleted. The audit
// entries about them are deleted at the end, even if the deletion is interrupted before.
func (g *Governance) NoteDeleted(orgID string, resources ...string) error {
	g.mu.RLock()
	p := g.persist
	_, known := g.organizations[orgID]
	g.mu.RUnlock()
	if !known {
		return nil // it is deleted, and this is what came in late
	}
	if p == nil {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.audit = slices.DeleteFunc(slices.Clone(g.audit), func(e AuditEntry) bool { return e.BelongsTo(nil, resources) })
		return nil
	}
	d, err := g.orgDeletion(orgID)
	if err != nil {
		return err
	}
	before := len(d.Resources)
	for _, r := range resources {
		if r != "" && !slices.Contains(d.Resources, r) {
			d.Resources = append(d.Resources, r)
		}
	}
	if len(d.Resources) == before {
		return nil
	}
	return g.saveStateErr(stateOrgDeletion, orgID, d)
}

// NoteLeftEngines remembers engines that couldn't be deleted, and returns all of them.
func (g *Governance) NoteLeftEngines(orgID string, engines ...string) ([]string, error) {
	d, err := g.orgDeletion(orgID)
	if err != nil || len(engines) == 0 {
		return d.LeftEngines, err
	}
	d.LeftEngines = append(d.LeftEngines, engines...)
	return d.LeftEngines, g.saveStateErr(stateOrgDeletion, orgID, d)
}

func (g *Governance) orgDeletion(orgID string) (d orgDeletion, err error) {
	g.mu.RLock()
	p := g.persist
	g.mu.RUnlock()
	if p == nil {
		return d, nil
	}
	raw, ok, err := p.GetState(stateOrgDeletion, orgID)
	if err != nil || !ok {
		return d, err
	}
	return d, json.Unmarshal(raw, &d)
}

// RemoveAccess removes everyone's access to a workspace that is being deleted: its
// members, invitations, sessions, API keys and webhooks. People who are members of
// another organization keep that.
func (g *Governance) RemoveAccess(orgID, tenant string) error {
	if err := g.reloadState(true); err != nil {
		return err
	}
	var ids []string
	g.mu.RLock()
	for _, m := range g.members {
		if m.TenantID == tenant {
			ids = append(ids, m.ID)
		}
	}
	for _, k := range g.managedKeys {
		if k.TenantID == tenant {
			ids = append(ids, k.ID)
		}
	}
	p := g.persist
	g.mu.RUnlock()
	hooks := g.ListWebhooks(tenant)
	for _, w := range hooks {
		ids = append(ids, w.ID)
	}
	if err := g.NoteDeleted(orgID, ids...); err != nil {
		return err
	}
	for _, w := range hooks {
		if err := g.DeleteWebhook(tenant, w.ID); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	if err := g.deleteApps(tenant); err != nil {
		return err
	}
	if p != nil {
		if err := DeleteStateWhere(p, StateWebhook, "tenantId", tenant); err != nil {
			return err
		}
		if err := DeleteStateWhere(p, StateSandboxEnvironment, "tenantId", tenant); err != nil {
			return err
		}
		if err := DeleteStateWhere(p, StateGitAccess, "tenantId", tenant); err != nil {
			return err
		}
		if err := DeleteStateWhere(p, StateBundle, "tenantId", tenant); err != nil {
			return err
		}
		if err := DeleteStateWhere(p, StateWork, "tenantId", tenant); err != nil {
			return err
		}
		if err := DeleteStateWhere(p, StateKnowledgeSource, "tenantId", tenant); err != nil {
			return err
		}
		if err := DeleteStateWhere(p, StateKnowledgeSync, "tenantId", tenant); err != nil {
			return err
		}
		if err := DeleteStateWhere(p, StateCollection, "tenantId", tenant); err != nil {
			return err
		}
		if err := DeleteStateWhere(p, StateAPIKey, "tenantId", tenant); err != nil {
			return err
		}
		if err := g.deleteSessions(p, orgID, tenant); err != nil {
			return err
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	for id, k := range g.managedKeys {
		if k.TenantID == tenant {
			delete(g.managedKeys, id)
		}
	}
	for id, s := range g.sessions {
		if s.Principal.TenantID == tenant || s.Principal.SSOOrg == orgID {
			delete(g.sessions, id)
		}
	}
	for id, m := range g.members {
		if m.TenantID != tenant {
			continue
		}
		if p != nil {
			// The reservation first: without its member it can't be found again.
			if len(g.membershipsLocked(m.Email)) == 1 {
				if err := p.DeleteState(StateSignupEmail, m.Email); err != nil {
					return err
				}
			}
			if err := p.DeleteState(StateMember, id); err != nil {
				return err
			}
		}
		delete(g.members, id)
	}
	return nil
}

func (g *Governance) deleteSessions(p Persistence, orgID, tenant string) error {
	all, err := p.ListState(StateSession)
	if err != nil {
		return err
	}
	for id, raw := range all {
		var s persistedSession
		if json.Unmarshal(raw, &s) == nil && (s.Principal.TenantID == tenant || s.Principal.SSOOrg == orgID) {
			if err := p.DeleteState(StateSession, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// saveDeleted marks a workspace as deleted, which makes every instance stop storing things
// for it.
func (g *Governance) saveDeleted(d DeletedWorkspace) error {
	if err := g.saveStateErr(StateDeletedWorkspace, d.ID, d); err != nil {
		return err
	}
	g.mu.Lock()
	if g.deletedWorkspaces == nil {
		g.deletedWorkspaces = map[string]DeletedWorkspace{}
	}
	g.deletedWorkspaces[d.ID] = d
	g.mu.Unlock()
	return nil
}

// ForgetOrganization deletes what is left of an organization whose workspaces are all
// deleted: its audit log, its usage and its record.
func (g *Governance) ForgetOrganization(orgID string) error {
	if err := g.reloadState(true); err != nil {
		return err
	}
	g.mu.RLock()
	own := orgID == "" || orgID == DefaultOrgID || orgID == g.workspace.OrgID
	var left string
	for _, ws := range g.workspaces {
		if ws.OrgID == orgID {
			left = ws.ID
		}
	}
	var deleted []DeletedWorkspace
	tenants := []string{}
	for _, d := range g.deletedWorkspaces {
		if d.OrgID == orgID {
			deleted, tenants = append(deleted, d), append(tenants, d.ID)
		}
	}
	p := g.persist
	g.mu.RUnlock()
	if own || left != "" {
		return fmt.Errorf("organization %s can't be forgotten: it is the operator's or still has workspaces", orgID)
	}
	del, err := g.orgDeletion(orgID)
	if err != nil {
		return err
	}
	resources := append(append([]string{orgID}, tenants...), del.Resources...)
	purge := func() error {
		if p == nil {
			return nil
		}
		lp, ok := p.(LedgerPurger)
		if !ok {
			return errors.New("this storage can't delete audit entries and usage")
		}
		return lp.PurgeLedger(orgID, tenants, resources)
	}
	if err := purge(); err != nil {
		return fmt.Errorf("audit log and usage: %w", err)
	}
	now := time.Now().UTC()
	for _, d := range deleted {
		d.ForgottenAt, d.Resources = &now, resources
		if err := g.saveDeleted(d); err != nil {
			return err
		}
	}
	// Again, for what was recorded before the instances knew.
	if err := purge(); err != nil {
		return fmt.Errorf("audit log and usage: %w", err)
	}
	g.mu.Lock()
	g.dropLedgerLocked(orgID, tenants, resources, now)
	g.mu.Unlock()
	g.costMu.Lock()
	delete(g.orgUsage, orgID)
	for _, t := range tenants {
		delete(g.costCache, t)
	}
	g.costMu.Unlock()
	if g.onForget != nil {
		g.onForget(tenants)
	}
	if err := g.deleteStateErr(stateOrgDeletion, orgID); err != nil {
		return err
	}
	if err := g.deleteStateErr(StateOrgSSO, orgID); err != nil {
		return err
	}
	if err := g.deleteStateErr(StateOrganization, orgID); err != nil {
		return err
	}
	g.mu.Lock()
	delete(g.orgSSO, orgID)
	delete(g.organizations, orgID)
	g.mu.Unlock()
	return nil
}

// dropLedgerLocked drops audit entries and usage from memory, in new slices because
// readers may still use the old ones. What others recorded about resources after the
// deletion stays, first of all that it happened.
func (g *Governance) dropLedgerLocked(orgID string, tenants, resources []string, at time.Time) {
	audit := func(e AuditEntry) bool {
		return e.BelongsTo(tenants, nil) || (!e.Timestamp.After(at) && e.BelongsTo(nil, resources))
	}
	if slices.ContainsFunc(g.audit, audit) {
		g.audit = slices.DeleteFunc(slices.Clone(g.audit), audit)
	}
	usage := func(u UsageRecord) bool { return u.BelongsTo(orgID, tenants) }
	if slices.ContainsFunc(g.usage, usage) {
		g.usage = slices.DeleteFunc(slices.Clone(g.usage), usage)
	}
}

// loadDeletedLocked takes over the stored marks. Whatever this instance still holds of a
// workspace that another one deleted goes.
func (g *Governance) loadDeletedLocked(raw map[string][]byte) {
	next := make(map[string]DeletedWorkspace, len(raw))
	var forgotten []string
	for id, b := range raw {
		var d DeletedWorkspace
		if json.Unmarshal(b, &d) != nil || d.ID == "" {
			continue
		}
		if _, exists := g.workspaces[id]; exists {
			continue // its deletion didn't finish, or its organization reused the id
		}
		next[id] = d
		if _, known := g.deletedWorkspaces[id]; !known {
			for eid, e := range g.evals {
				if e.TenantID == id {
					delete(g.evals, eid)
				}
			}
		}
		if d.forgotten() && !g.deletedWorkspaces[id].forgotten() {
			forgotten = append(forgotten, id)
			g.dropLedgerLocked(d.OrgID, []string{id}, d.Resources, *d.ForgottenAt)
			for sid, s := range g.sessions {
				if s.Principal.TenantID == id {
					delete(g.sessions, sid)
				}
			}
		}
	}
	for id, d := range g.deletedWorkspaces {
		if _, exists := g.workspaces[id]; exists {
			continue
		}
		// Marked here while the stored marks were being read.
		if _, ok := next[id]; !ok && time.Since(d.At) < time.Minute {
			next[id] = d
		} else if d.forgotten() && ok && !next[id].forgotten() {
			next[id] = d
		}
	}
	g.deletedWorkspaces = next
	if len(forgotten) > 0 && g.onForget != nil {
		go g.onForget(forgotten)
	}
}

// Forgotten lists the deleted workspaces whose organization was deleted with them.
func (g *Governance) Forgotten() (out []DeletedWorkspace) {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, d := range g.deletedWorkspaces {
		if d.forgotten() {
			out = append(out, d)
		}
	}
	return out
}

// PurgeLate deletes the usage and audit entries that came in after a workspace was deleted.
func (g *Governance) PurgeLate(d DeletedWorkspace) error {
	g.mu.RLock()
	lp, ok := g.persist.(LedgerPurger)
	g.mu.RUnlock()
	if !ok {
		return nil
	}
	return lp.PurgeLedger("", []string{d.ID}, nil)
}

// ExpireDeleted drops the marks of organizations deleted more than a day ago, the last
// thing kept of them. It leaves those in keep, whose late data couldn't be deleted yet.
func (g *Governance) ExpireDeleted(now time.Time, keep map[string]bool) {
	g.refresh()
	g.mu.RLock()
	var old []string
	for id, d := range g.deletedWorkspaces {
		if d.forgotten() && !keep[id] && now.Sub(*d.ForgottenAt) > forgetAfter {
			old = append(old, id)
		}
	}
	g.mu.RUnlock()
	for _, id := range old {
		if err := g.deleteStateErr(StateDeletedWorkspace, id); err != nil {
			log.Printf("governance: forgetting deleted workspace %s: %v", id, err)
			continue
		}
		g.mu.Lock()
		delete(g.deletedWorkspaces, id)
		g.mu.Unlock()
	}
}
