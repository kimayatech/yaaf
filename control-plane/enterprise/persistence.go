package enterprise

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// Persistence backs Governance's identity state (members, managed keys, sessions,
// workspace and SSO settings, pending OIDC logins) and its append-only ledgers (audit
// log and usage metering). Without one, Governance keeps everything in memory, which
// is only suitable for local development: a restart signs everyone out, drops managed
// keys and wipes the audit log.
//
// Implementations must be safe for concurrent use. Several control-plane replicas may
// share one Persistence; Governance reads through to it on a local miss, so a session
// opened on one replica is honoured by the others.
type Persistence interface {
	SaveState(kind, id string, data []byte) error
	DeleteState(kind, id string) error
	// TakeState deletes an entry and reports whether it was there. Of several callers,
	// on any instance, one gets true.
	TakeState(kind, id string) (bool, error)
	GetState(kind, id string) ([]byte, bool, error)
	ListState(kind string) (map[string][]byte, error)

	AppendAudit(e AuditEntry) error
	AppendUsage(u UsageRecord) error
	// LoadAudit and LoadUsage return entries at or after since, oldest first, at most limit.
	LoadAudit(since time.Time, limit int) ([]AuditEntry, error)
	LoadUsage(since time.Time, limit int) ([]UsageRecord, error)
}

// StateCreator is an optional Persistence extension for atomic create-if-absent
// writes (INSERT ... ON CONFLICT DO NOTHING in Postgres, O_EXCL in File), used
// to deduplicate concurrent first-time SSO signups across control-plane replicas.
type StateCreator interface {
	CreateState(kind, id string, data []byte) (created bool, err error)
	// ReplaceState writes data only if the entry still holds old, as GetState
	// returned it. Of several callers, on any replica, one gets true.
	ReplaceState(kind, id string, old, data []byte) (replaced bool, err error)
}

// State kinds used with Persistence.
const (
	StateOrganization = "organization"
	StateMember       = "member"
	StateSignupEmail  = "signup_email"
	StateAPIKey       = "api_key"
	StateSession      = "session"
	StateWorkspace    = "workspace"
	StateSSO          = "sso"
	StateOrgSSO       = "org_sso"
	StateOIDCPending  = "oidc_pending"
)

// Bounds on what Governance keeps in memory. Older ledger entries stay in the
// Persistence; Studio's dashboards read the in-memory window.
const (
	maxAuditInMemory = 100_000
	maxUsageInMemory = 100_000
	ledgerWindow     = 90 * 24 * time.Hour
	stateRefresh     = 5 * time.Second
)

// persistedAPIKey is an APIKey with its hash, which APIKey keeps unexported.
type persistedAPIKey struct {
	APIKey
	Hash []byte `json:"hash"`
}

type persistedSession struct {
	ID        string    `json:"id"`
	Principal Principal `json:"principal"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// persistState is a best-effort write; failures are logged, never fatal to a request.
func (g *Governance) persistState(kind, id string, v any) {
	if g.persist == nil {
		return
	}
	b, err := json.Marshal(v)
	if err == nil {
		err = g.persist.SaveState(kind, id, b)
	}
	if err != nil {
		log.Printf("governance: persisting %s %s: %v", kind, id, err)
	}
}

// saveStateErr is persistState that returns the error, for callers that must
// not report success when the shared store didn't take the write.
func (g *Governance) saveStateErr(kind, id string, v any) error {
	g.mu.RLock()
	p := g.persist
	g.mu.RUnlock()
	if p == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return p.SaveState(kind, id, b)
}

// saveMemberLocked is saveStateErr for a member, for callers that hold the lock.
func (g *Governance) saveMemberLocked(m Member) error {
	if g.persist == nil {
		return nil
	}
	b, err := json.Marshal(m)
	if err == nil {
		err = g.persist.SaveState(StateMember, m.ID, b)
	}
	if err != nil {
		log.Printf("governance: persisting member %s: %v", m.ID, err)
		return ErrMemberNotSaved
	}
	return nil
}

func (g *Governance) deleteStateErr(kind, id string) error {
	g.mu.RLock()
	p := g.persist
	g.mu.RUnlock()
	if p == nil {
		return nil
	}
	return p.DeleteState(kind, id)
}

func (g *Governance) deleteState(kind, id string) {
	if g.persist == nil {
		return
	}
	if err := g.persist.DeleteState(kind, id); err != nil {
		log.Printf("governance: deleting %s %s: %v", kind, id, err)
	}
}

// UsePersistence attaches a Persistence and loads the saved state into memory.
// Call it once at startup, before serving requests.
func (g *Governance) UsePersistence(p Persistence) error {
	g.mu.Lock()
	g.persist = p
	g.mu.Unlock()
	if err := g.reloadState(true); err != nil {
		return err
	}
	started := time.Now()
	since := started.Add(-ledgerWindow)
	audit, err := p.LoadAudit(since, maxAuditInMemory)
	if err != nil {
		return err
	}
	usage, err := p.LoadUsage(since, maxUsageInMemory)
	if err != nil {
		return err
	}
	g.mu.Lock()
	g.audit = append(audit, g.audit...)
	g.usage = append(usage, g.usage...)
	g.mu.Unlock()
	g.ledgerMu.Lock()
	g.ledgerRead = started
	g.ledgerMu.Unlock()
	return nil
}

// Reload reads the saved state now, for a decision that must not miss what another
// instance just saved.
func (g *Governance) Reload() error { return g.reloadState(true) }

// ledgerOverlap is how far back refreshLedger looks behind its last read, for entries
// that were saved late or by an instance whose clock is behind.
const ledgerOverlap = 5 * time.Minute

// refreshLedger adds the audit entries and usage that other instances recorded.
func (g *Governance) refreshLedger() {
	g.ledgerMu.Lock()
	defer g.ledgerMu.Unlock()
	g.mu.RLock()
	p := g.persist
	g.mu.RUnlock()
	// Only a store that several instances use can total their spend.
	if _, shared := p.(CostSummer); !shared || time.Since(g.ledgerRead) < stateRefresh {
		return
	}
	now := time.Now()
	since := g.ledgerRead.Add(-ledgerOverlap)
	if g.ledgerRead.IsZero() {
		since = now.Add(-ledgerWindow)
	}
	audit, err := p.LoadAudit(since, maxAuditInMemory)
	var usage []UsageRecord
	if err == nil {
		usage, err = p.LoadUsage(since, maxUsageInMemory)
	}
	if err != nil {
		log.Printf("governance: refreshing the audit log and usage: %v", err)
		return
	}
	g.ledgerRead = now

	g.mu.Lock()
	defer g.mu.Unlock()
	g.audit = mergeLedger(g.audit, audit, maxAuditInMemory,
		func(e AuditEntry) time.Time { return e.Timestamp }, func(e AuditEntry) string { return e.ID })
	g.usage = mergeLedger(g.usage, usage, maxUsageInMemory,
		func(u UsageRecord) time.Time { return u.Timestamp },
		func(u UsageRecord) string { return u.RunID + u.Timestamp.UTC().Format(time.RFC3339Nano) })
	// What was just read may be older than a deletion.
	for _, d := range g.deletedWorkspaces {
		if d.forgotten() {
			g.dropLedgerLocked(d.OrgID, []string{d.ID}, d.Resources, *d.ForgottenAt)
		}
	}
}

// mergeLedger adds the entries of more that have lacks, in order of time. more is sorted.
func mergeLedger[T any](have, more []T, limit int, at func(T) time.Time, id func(T) string) []T {
	if len(more) == 0 {
		return have
	}
	known := map[string]bool{}
	for i := len(have) - 1; i >= 0; i-- {
		// Entries recorded here are appended a little out of order.
		if at(have[i]).Before(at(more[0]).Add(-time.Minute)) {
			break
		}
		known[id(have[i])] = true
	}
	// A new slice, because readers may still use the old one.
	out := append(make([]T, 0, len(have)+len(more)), have...)
	for _, e := range more {
		if !known[id(e)] {
			out = append(out, e)
		}
	}
	if len(out) == len(have) {
		return have
	}
	sort.SliceStable(out, func(i, j int) bool { return at(out[i]).Before(at(out[j])) })
	if over := len(out) - limit; over > 0 {
		out = out[over:]
	}
	return out
}

// reloadState refreshes members, keys, workspace and SSO from the Persistence, at most
// every stateRefresh unless force is set. It keeps local state if the read fails.
func (g *Governance) reloadState(force bool) error {
	g.mu.RLock()
	p := g.persist
	fresh := time.Since(g.loadedAt) < stateRefresh
	g.mu.RUnlock()
	if p == nil || (fresh && !force) {
		return nil
	}
	members, err := p.ListState(StateMember)
	if err != nil {
		return err
	}
	keys, err := p.ListState(StateAPIKey)
	if err != nil {
		return err
	}
	orgList, err := p.ListState(StateOrganization)
	if err != nil {
		return err
	}
	wsList, err := p.ListState(StateWorkspace)
	if err != nil {
		return err
	}
	wsRaw, wsOK := wsList["current"]
	ssoRaw, ssoOK, err := p.GetState(StateSSO, "current")
	if err != nil {
		return err
	}
	orgSSORaw, err := p.ListState(StateOrgSSO)
	if err != nil {
		return err
	}
	mcpRaw, err := p.ListState(StateMCPServer)
	if err != nil {
		return err
	}
	tpList, err := p.ListState(StateToolGovernance)
	if err != nil {
		return err
	}
	mpRaw, err := p.ListState(StateModelProvider)
	if err != nil {
		return err
	}

	deletedRaw, err := p.ListState(StateDeletedWorkspace)
	if err != nil {
		return err
	}

	nextMembers := make(map[string]*Member, len(members))
	for id, raw := range members {
		var m Member
		if json.Unmarshal(raw, &m) == nil {
			nextMembers[id] = &m
		}
	}
	nextKeys := make(map[string]*APIKey, len(keys))
	for id, raw := range keys {
		var pk persistedAPIKey
		if json.Unmarshal(raw, &pk) == nil && len(pk.Hash) == 32 {
			k := pk.APIKey
			copy(k.hash[:], pk.Hash)
			nextKeys[id] = &k
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	g.members = nextMembers
	// Keep LastUsedAt seen locally, which is only persisted occasionally.
	for id, k := range nextKeys {
		if old, ok := g.managedKeys[id]; ok && old.LastUsedAt.After(k.LastUsedAt) {
			k.LastUsedAt = old.LastUsedAt
		}
	}
	g.managedKeys = nextKeys
	nextOrgs := map[string]Organization{
		DefaultOrgID: {ID: DefaultOrgID, Name: "Default organization"},
	}
	if curDef, ok := g.organizations[DefaultOrgID]; ok {
		nextOrgs[DefaultOrgID] = curDef
	}
	for _, raw := range orgList {
		var o Organization
		if json.Unmarshal(raw, &o) == nil && o.ID != "" {
			nextOrgs[o.ID] = o
		}
	}
	g.organizations = nextOrgs
	if wsOK {
		var ws Workspace
		if json.Unmarshal(wsRaw, &ws) == nil && ws.ID != "" {
			if ws.OrgID == "" {
				ws.OrgID = DefaultOrgID
			}
			g.workspace = withRetention(ws)
		}
	}
	nextWorkspaces := map[string]Workspace{g.workspace.ID: g.workspace}
	for k, raw := range wsList {
		if k == "current" {
			continue
		}
		var ws Workspace
		if json.Unmarshal(raw, &ws) == nil && ws.ID != "" {
			if ws.OrgID == "" {
				ws.OrgID = DefaultOrgID
			}
			nextWorkspaces[ws.ID] = withRetention(ws)
		}
	}
	g.workspaces = nextWorkspaces
	if ssoOK {
		var c SSOConfig
		if json.Unmarshal(ssoRaw, &c) == nil {
			g.sso = c
			if c.Enabled && c.EnforceSSO {
				g.EnforceAuth = true
			}
		}
	}
	nextOrgSSO := make(map[string]OrgSSO, len(orgSSORaw))
	for id, raw := range orgSSORaw {
		var c OrgSSO
		// Settings can outlive their organization when deleting them failed.
		if _, ok := nextOrgs[id]; ok && json.Unmarshal(raw, &c) == nil {
			c.Org = id
			nextOrgSSO[id] = c
		}
	}
	g.orgSSO = nextOrgSSO
	nextMCP := make(map[string]*MCPServerRecord, len(mcpRaw))
	for id, raw := range mcpRaw {
		var r MCPServerRecord
		if json.Unmarshal(raw, &r) == nil && r.ID != "" {
			nextMCP[id] = &r
		}
	}
	// The store is the source of truth: an empty list means every server was
	// deleted (possibly by another replica), so it replaces the cache too.
	g.mcpServers = nextMCP
	nextTPs := make(map[string]WorkspaceToolGovernance)
	for k, raw := range tpList {
		var tp WorkspaceToolGovernance
		if json.Unmarshal(raw, &tp) != nil {
			continue
		}
		if k == "current" || k == "default" {
			g.toolPolicy = tp
		} else {
			nextTPs[k] = tp
		}
	}
	g.toolPolicies = nextTPs
	nextTenantMP := make(map[string]map[string]*ModelProviderConfig)
	if len(mpRaw) > 0 {
		if g.modelProviders == nil {
			g.modelProviders = defaultModelProviders()
		}
		for k, raw := range mpRaw {
			var mp ModelProviderConfig
			if json.Unmarshal(raw, &mp) == nil && mp.Provider != "" {
				if def, ok := defaultModelProviders()[mp.Provider]; ok {
					// Not editable: records saved by an older release get
					// this release's harness and name.
					mp.Harness, mp.DisplayName = def.Harness, def.DisplayName
				}
				if tenantID, prov, hasSep := strings.Cut(k, ":"); hasSep && tenantID != "" && tenantID != "default" {
					if nextTenantMP[tenantID] == nil {
						nextTenantMP[tenantID] = defaultModelProvidersForTenant(tenantID)
					}
					mp.SecretRef = ModelProviderSecretRef(tenantID, prov)
					nextTenantMP[tenantID][prov] = &mp
				} else {
					mp.SecretRef = ModelProviderSecretRef("default", mp.Provider)
					g.modelProviders[k] = &mp
				}
			}
		}
	}
	g.tenantModelProviders = nextTenantMP
	g.loadDeletedLocked(deletedRaw)
	g.loadedAt = time.Now()
	return nil
}

// PurgeTenant deletes the settings and evals stored for a customer workspace: tool
// policy, model providers, MCP servers. Members, keys, webhooks and the workspace
// record are removed separately.
func (g *Governance) PurgeTenant(tenantID string) error {
	if tenantID == "" || tenantID == "default" || tenantID == g.Workspace().ID {
		return fmt.Errorf("cannot purge the default workspace")
	}
	if err := g.deleteStateErr(StateToolGovernance, tenantID); err != nil {
		return err
	}
	for provider := range defaultModelProviders() {
		if err := g.deleteStateErr(StateModelProvider, modelProviderStateKey(tenantID, provider)); err != nil {
			return err
		}
	}
	for _, srv := range g.ListMCPServersForTenant(tenantID) {
		if err := g.deleteStateErr(StateMCPServer, srv.ID); err != nil {
			return err
		}
		g.DeleteMCPServerForTenant(tenantID, srv.ID)
	}
	if err := g.DeleteEvals("tenantId", tenantID); err != nil {
		return err
	}
	if err := g.deleteApps(tenantID); err != nil {
		return err
	}
	for _, kind := range []string{StateAccount, StateUserDeletion} {
		if err := DeleteStateWhere(g.appStore(), kind, "tenantId", tenantID); err != nil {
			return err
		}
	}
	g.mu.Lock()
	delete(g.toolPolicies, tenantID)
	delete(g.tenantModelProviders, tenantID)
	g.mu.Unlock()
	return nil
}

// refresh is reloadState for read paths: errors are logged and local state is used.
func (g *Governance) refresh() {
	if err := g.reloadState(false); err != nil {
		log.Printf("governance: refreshing state: %v", err)
		g.mu.Lock()
		g.loadedAt = time.Now() // back off instead of hammering a failing store
		g.mu.Unlock()
	}
}

// MemoryPersistence is an in-process Persistence, used by tests and as a reference.
type MemoryPersistence struct {
	mu    sync.Mutex
	state map[string]map[string][]byte
	audit []AuditEntry
	usage []UsageRecord
}

func NewMemoryPersistence() *MemoryPersistence {
	return &MemoryPersistence{state: make(map[string]map[string][]byte)}
}

func (m *MemoryPersistence) SaveState(kind, id string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state[kind] == nil {
		m.state[kind] = make(map[string][]byte)
	}
	m.state[kind][id] = append([]byte(nil), data...)
	return nil
}

func (m *MemoryPersistence) TakeState(kind, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.state[kind][id]
	delete(m.state[kind], id)
	return ok, nil
}

func (m *MemoryPersistence) CreateState(kind, id string, data []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state[kind] == nil {
		m.state[kind] = make(map[string][]byte)
	}
	if _, exists := m.state[kind][id]; exists {
		return false, nil
	}
	m.state[kind][id] = append([]byte(nil), data...)
	return true, nil
}

func (m *MemoryPersistence) ReplaceState(kind, id string, old, data []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.state[kind][id]; !ok || !bytes.Equal(cur, old) {
		return false, nil
	}
	m.state[kind][id] = append([]byte(nil), data...)
	return true, nil
}

func (m *MemoryPersistence) DeleteState(kind, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.state[kind], id)
	return nil
}

func (m *MemoryPersistence) GetState(kind, id string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.state[kind][id]
	return append([]byte(nil), b...), ok, nil
}

func (m *MemoryPersistence) ListState(kind string) (map[string][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string][]byte, len(m.state[kind]))
	for k, v := range m.state[kind] {
		out[k] = append([]byte(nil), v...)
	}
	return out, nil
}

func (m *MemoryPersistence) AppendAudit(e AuditEntry) error {
	m.mu.Lock()
	m.audit = append(m.audit, e)
	m.mu.Unlock()
	return nil
}

func (m *MemoryPersistence) AppendUsage(u UsageRecord) error {
	m.mu.Lock()
	m.usage = append(m.usage, u)
	m.mu.Unlock()
	return nil
}

func (m *MemoryPersistence) LoadAudit(since time.Time, limit int) ([]AuditEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]AuditEntry, 0)
	for _, e := range m.audit {
		if !e.Timestamp.Before(since) {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func (m *MemoryPersistence) LoadUsage(since time.Time, limit int) ([]UsageRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]UsageRecord, 0)
	for _, u := range m.usage {
		if !u.Timestamp.Before(since) {
			out = append(out, u)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// StateRun is the state kind for run records, which the server persists through the
// same Persistence so run history survives restarts and is shared by replicas.
const StateRun = "run"

// Persistence returns the configured Persistence, or nil when Governance is in memory.
func (g *Governance) Persistence() Persistence {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.persist
}

// withRetention fills in the default retention for workspaces saved before it
// was recorded, so reads always report a value.
func withRetention(ws Workspace) Workspace {
	if ws.RetentionDays == nil {
		ws.RetentionDays = intPtr(DefaultRetentionDays)
	}
	return ws
}
