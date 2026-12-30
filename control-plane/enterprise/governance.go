package enterprise

import (
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"log"
	"maps"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Role string

const (
	RoleAdmin     Role = "admin"
	RoleDeveloper Role = "developer"
	RoleViewer    Role = "viewer"
	// RoleMetering is for API keys of the operator's workspace only. It can read
	// organizations' usage and set their limits, and has no other access.
	RoleMetering Role = "metering"
)

type Principal struct {
	TenantID string `json:"tenantId"`
	Subject  string `json:"subject"`
	Role     Role   `json:"role"`
	// Email is set only for a person's browser session, whose other workspaces are
	// looked up by it. API keys never carry one: they work in their workspace alone.
	Email string `json:"-"`
	// SSOOrg is the organization whose own identity provider opened the session. Such
	// a session works only in that organization, because its admins control the
	// provider and could sign in as anyone on their domains.
	SSOOrg string `json:"ssoOrg,omitempty"`
	// SSORev is OrgSSO.ProviderRev when the session was opened.
	SSORev string `json:"ssoRev,omitempty"`
	// App names the connected app that acts for the person, or the MCP client using a key.
	// Such a principal works only in TenantID, also when that is the operator's workspace.
	App string `json:"app,omitempty"`
	// AppID is the connection, and AppHost the host of the app's metadata document: an app
	// chooses its own name. Both are empty for an API key.
	AppID   string `json:"appId,omitempty"`
	AppHost string `json:"appHost,omitempty"`
}

type AuditEntry struct {
	ID         string         `json:"id"`
	Timestamp  time.Time      `json:"timestamp"`
	TenantID   string         `json:"tenantId"`
	Actor      string         `json:"actor"`
	Role       Role           `json:"role"`
	Action     string         `json:"action"`
	ResourceID string         `json:"resourceId"`
	Details    map[string]any `json:"details,omitempty"`
}

type UsageRecord struct {
	RunID            string    `json:"runId"`
	TenantID         string    `json:"tenantId"`
	AgentID          string    `json:"agentId"`
	Harness          string    `json:"harness"`
	Model            string    `json:"model"`
	ClusterID        string    `json:"clusterId"`
	InputTokens      int64     `json:"inputTokens"`
	OutputTokens     int64     `json:"outputTokens"`
	DurationMs       int64     `json:"durationMs"`
	EstimatedCostUSD float64   `json:"estimatedCostUsd"`
	Timestamp        time.Time `json:"timestamp"`
	// OrgID is the organization of the workspace at the time, "" for a tenant without one.
	OrgID string `json:"orgId,omitempty"`
	// AccountID is the customer account of the workspace that the run was for.
	AccountID string `json:"accountId,omitempty"`
	// IdleMs is the part of DurationMs in which the run waited for a person's approval, or
	// ran inside another run's turn, whose time is already counted.
	IdleMs int64 `json:"idleMs,omitempty"`
}

type HarnessUsage struct {
	Runs             int64   `json:"runs"`
	InputTokens      int64   `json:"inputTokens"`
	OutputTokens     int64   `json:"outputTokens"`
	EstimatedCostUSD float64 `json:"estimatedCostUsd"`
}

type MeteringSummary struct {
	TotalRuns         int64                   `json:"totalRuns"`
	TotalInputTokens  int64                   `json:"totalInputTokens"`
	TotalOutputTokens int64                   `json:"totalOutputTokens"`
	TotalCostUSD      float64                 `json:"totalCostUsd"`
	ByHarness         map[string]HarnessUsage `json:"byHarness"`
	ByAgent           map[string]HarnessUsage `json:"byAgent"`
	ByModel           map[string]HarnessUsage `json:"byModel"`
	ByCluster         map[string]HarnessUsage `json:"byCluster"`
	Recent            []UsageRecord           `json:"recent"`
}

// Governance provides Multi-Tenant API-Key RBAC, Immutable Audit Logging, and Usage Metering.
type Governance struct {
	joining        Persistence  // first sign-ins that wait for a choice, when persist is nil
	reloadedSoonAt atomic.Int64 // when reloadSoon last ran, in Unix nanoseconds
	mu             sync.RWMutex
	EnforceAuth    bool
	apiKeys        map[string]Principal
	ledgerMu       sync.Mutex // guards ledgerRead, and lets one refreshLedger run
	ledgerRead     time.Time
	costMu         sync.Mutex
	costCache      map[string]costCacheEntry // tenant -> shared-store spend total
	orgUsage       map[string]orgUsageEntry  // organization -> shared-store usage; guarded by costMu
	accountCost    map[string]costCacheEntry // customer account -> shared-store spend total; guarded by costMu
	audit          []AuditEntry
	usage          []UsageRecord

	// Identity: members, managed API keys, SSO sessions, workspace + SSO settings.
	members              map[string]*Member
	managedKeys          map[string]*APIKey
	sessions             map[string]*Session
	organizations        map[string]Organization
	workspace            Workspace
	workspaces           map[string]Workspace
	sso                  SSOConfig
	orgSSO               map[string]OrgSSO // by organization
	mcpServers           map[string]*MCPServerRecord
	toolPolicy           WorkspaceToolGovernance
	toolPolicies         map[string]WorkspaceToolGovernance
	modelProviders       map[string]*ModelProviderConfig
	tenantModelProviders map[string]map[string]*ModelProviderConfig
	webhooks             map[string]Webhook // memory-only fallback; Persistence is read through
	evals                map[string]Eval    // memory copy; Persistence is read through

	deletedWorkspaces map[string]DeletedWorkspace
	onForget          func(workspaces []string)

	persist     Persistence        // nil: memory only
	appMemory   *MemoryPersistence // connected apps, without a persist
	loadedAt    time.Time          // last reload from persist
	staticAdmin bool               // an admin key for the workspace was registered at startup

	samlKeyMu sync.Mutex // guards samlKey and samlCert
	samlKey   crypto.Signer
	samlCert  *x509.Certificate
}

func NewGovernance() *Governance {
	g := &Governance{
		apiKeys:   make(map[string]Principal),
		appMemory: NewMemoryPersistence(),
	}
	g.initIdentity()
	g.initMCPGovernance()
	g.initModelProviders()
	return g
}

// Auth methods reported by AuthenticateMethod.
const (
	AuthMethodAPIKey  = "api-key"
	AuthMethodSession = "session"
	AuthMethodLocal   = "local"
	AuthMethodApp     = "app"
)

func (g *Governance) RegisterAPIKey(key string, p Principal) {
	if p.TenantID == "" {
		p.TenantID = "default"
	}
	g.mu.Lock()
	g.apiKeys[key] = p
	if p.Role == RoleAdmin && p.TenantID == g.workspace.ID {
		g.staticAdmin = true
	}
	g.mu.Unlock()
}

// AuthEnforced reports whether callers must authenticate. Read it through this method
// rather than the EnforceAuth field once the server is running: UpdateSSO can turn
// enforcement on concurrently.
func (g *Governance) AuthEnforced() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.EnforceAuth
}

// SetEnforceAuth turns authentication enforcement on or off.
func (g *Governance) SetEnforceAuth(on bool) {
	g.mu.Lock()
	g.EnforceAuth = on
	g.mu.Unlock()
}

// Authenticate resolves the caller Principal from Authorization / X-Yaaf-API-Key or
// the Studio session cookie. When EnforceAuth is false (local dev), unauthenticated
// callers default to local admin.
func (g *Governance) Authenticate(r *http.Request) (Principal, bool) {
	p, _, ok := g.AuthenticateMethod(r)
	return p, ok
}

// AuthenticateMethod is Authenticate plus how the caller was identified.
func (g *Governance) AuthenticateMethod(r *http.Request) (Principal, string, bool) {
	if p, ok := appPrincipal(r.Context()); ok {
		return p, AuthMethodApp, true
	}
	tok := strings.TrimSpace(r.Header.Get("X-Yaaf-API-Key"))
	if tok == "" {
		tok = strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	}

	if tok != "" {
		if strings.HasPrefix(tok, "yaaf_sk_") {
			// Pick up keys minted or revoked on other replicas (at most every few seconds).
			g.refresh()
		}
		g.mu.Lock()
		p, ok := g.apiKeys[tok]
		if !ok {
			p, ok = g.managedKeyPrincipalLocked(tok)
		}
		g.mu.Unlock()
		if ok {
			return p, AuthMethodAPIKey, true
		}
	}

	if s, ok := g.SessionFromRequest(r); ok {
		p := s.Principal
		p.Email = s.Email
		return p, AuthMethodSession, true
	}

	g.mu.RLock()
	enforce := g.EnforceAuth
	g.mu.RUnlock()
	if !enforce {
		return Principal{TenantID: "default", Subject: "local-studio", Role: RoleAdmin}, AuthMethodLocal, true
	}
	return Principal{}, "", false
}

// RequireRole checks whether the principal has at least the required RBAC role.
func (g *Governance) RequireRole(p Principal, minRole Role) bool {
	rank := map[Role]int{
		RoleViewer:    1,
		RoleDeveloper: 2,
		RoleAdmin:     3,
	}
	return rank[p.Role] >= rank[minRole]
}

func (g *Governance) RecordAudit(p Principal, action, resourceID string, details map[string]any) {
	if p.App != "" {
		details = maps.Clone(details)
		if details == nil {
			details = map[string]any{}
		}
		details["app"] = p.App
		if p.AppID != "" {
			details["appId"], details["appHost"] = p.AppID, p.AppHost
		}
	}
	entry := AuditEntry{
		ID:         newGovID("aud"),
		Timestamp:  time.Now().UTC(),
		TenantID:   p.TenantID,
		Actor:      p.Subject,
		Role:       p.Role,
		Action:     action,
		ResourceID: resourceID,
		Details:    details,
	}
	g.appendAudit(entry)
}

// appendAudit stores an entry in memory (bounded) and in the Persistence.
func (g *Governance) appendAudit(entry AuditEntry) {
	g.mu.Lock()
	if g.deletedWorkspaces[entry.TenantID].forgotten() {
		g.mu.Unlock()
		return
	}
	g.audit = append(g.audit, entry)
	if over := len(g.audit) - maxAuditInMemory; over > 0 {
		g.audit = append([]AuditEntry(nil), g.audit[over:]...)
	}
	p := g.persist
	g.mu.Unlock()
	if p != nil {
		if err := p.AppendAudit(entry); err != nil {
			log.Printf("governance: persisting audit entry %s: %v", entry.ID, err)
		}
	}
}

func (g *Governance) ListAudit(limit int) []AuditEntry {
	entries, _ := g.QueryAudit(AuditQuery{Limit: limit})
	return entries
}

// AuditQuery filters the audit log. Empty fields match everything.
type AuditQuery struct {
	Tenant   string // restrict to one tenant; "" = all
	Role     Role
	Actor    string
	Action   string // exact, or a prefix ending in "." / "*" (e.g. "agent.")
	Resource string
	Since    time.Time
	Until    time.Time
	Limit    int
	Offset   int
}

// QueryAudit returns matching entries newest first, plus the total number of matches.
func (g *Governance) QueryAudit(q AuditQuery) ([]AuditEntry, int) {
	g.refreshLedger()
	g.mu.RLock()
	defer g.mu.RUnlock()
	actor := strings.ToLower(q.Actor)
	resource := strings.ToLower(q.Resource)
	action := strings.TrimSuffix(q.Action, "*")
	matches := make([]AuditEntry, 0)
	for i := len(g.audit) - 1; i >= 0; i-- {
		e := g.audit[i]
		if q.Tenant != "" && e.TenantID != q.Tenant {
			continue
		}
		if q.Role != "" && e.Role != q.Role {
			continue
		}
		if actor != "" && !strings.Contains(strings.ToLower(e.Actor), actor) {
			continue
		}
		if action != "" {
			if strings.HasSuffix(action, ".") || strings.HasSuffix(q.Action, "*") {
				if !strings.HasPrefix(e.Action, action) {
					continue
				}
			} else if e.Action != action {
				continue
			}
		}
		if resource != "" && !strings.Contains(strings.ToLower(e.ResourceID), resource) {
			continue
		}
		if !q.Since.IsZero() && e.Timestamp.Before(q.Since) {
			continue
		}
		if !q.Until.IsZero() && e.Timestamp.After(q.Until) {
			continue
		}
		matches = append(matches, e)
	}
	total := len(matches)
	if q.Offset > 0 {
		if q.Offset >= len(matches) {
			return []AuditEntry{}, total
		}
		matches = matches[q.Offset:]
	}
	if q.Limit > 0 && q.Limit < len(matches) {
		matches = matches[:q.Limit]
	}
	return matches, total
}

func (g *Governance) RecordUsage(rec UsageRecord) {
	if rec.TenantID == "" {
		rec.TenantID = "default"
	}
	if rec.ClusterID == "" {
		rec.ClusterID = "local"
	}
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	}
	rec.Timestamp = rec.Timestamp.Truncate(time.Microsecond) // as Postgres stores it
	if rec.EstimatedCostUSD == 0 {
		rec.EstimatedCostUSD = estimateCostUSD(rec.Model, rec.InputTokens, rec.OutputTokens)
	}
	g.mu.Lock()
	if g.deletedWorkspaces[rec.TenantID].forgotten() {
		g.mu.Unlock()
		return
	}
	if ws, ok := g.workspaces[rec.TenantID]; ok && rec.OrgID == "" {
		rec.OrgID = ws.OrgID
	}
	g.usage = append(g.usage, rec)
	if over := len(g.usage) - maxUsageInMemory; over > 0 {
		g.usage = append([]UsageRecord(nil), g.usage[over:]...)
	}
	p := g.persist
	g.mu.Unlock()
	if p != nil {
		if err := p.AppendUsage(rec); err != nil {
			log.Printf("governance: persisting usage for run %s: %v", rec.RunID, err)
		}
	}
	// This replica's own spend shows up in the next budget check at once.
	g.costMu.Lock()
	delete(g.costCache, rec.TenantID)
	delete(g.orgUsage, rec.OrgID)
	delete(g.accountCost, accountKey(rec.TenantID, rec.AccountID))
	g.costMu.Unlock()
}

// CostSummer is implemented by a Persistence that can total spend across
// every replica (Postgres). Governance uses it for budget checks.
type CostSummer interface {
	CostSince(tenant string, since time.Time) (float64, error)
}

// costCacheTTL bounds how stale a shared-store spend total may be.
const costCacheTTL = 5 * time.Second

type costCacheEntry struct {
	since   time.Time
	sum     float64
	fetched time.Time
}

// CostSince returns a tenant's estimated model spend since t. With a shared
// store that can sum usage (Postgres), the total covers every replica and is
// cached for a few seconds; otherwise it comes from the usage this replica
// holds in memory (the most recent records, loaded from storage at startup).
func (g *Governance) CostSince(tenant string, t time.Time) float64 {
	if tenant == "" {
		tenant = "default"
	}
	g.mu.RLock()
	cs, shared := g.persist.(CostSummer)
	g.mu.RUnlock()
	if shared {
		g.costMu.Lock()
		c, ok := g.costCache[tenant]
		g.costMu.Unlock()
		if ok && c.since.Equal(t) && time.Since(c.fetched) < costCacheTTL {
			return c.sum
		}
		sum, err := cs.CostSince(tenant, t)
		if err == nil {
			g.costMu.Lock()
			if g.costCache == nil {
				g.costCache = map[string]costCacheEntry{}
			}
			g.costCache[tenant] = costCacheEntry{since: t, sum: sum, fetched: time.Now()}
			g.costMu.Unlock()
			return sum
		}
		log.Printf("governance: summing spend for %s from the shared store, using local usage: %v", tenant, err)
	}
	return g.localCostSince(tenant, t)
}

func (g *Governance) localCostSince(tenant string, t time.Time) float64 {
	g.mu.RLock()
	defer g.mu.RUnlock()
	var sum float64
	for i := len(g.usage) - 1; i >= 0; i-- {
		u := g.usage[i]
		if u.Timestamp.Before(t) {
			continue
		}
		if u.TenantID == tenant {
			sum += u.EstimatedCostUSD
		}
	}
	return sum
}

// MeteringSummary summarises usage across all tenants.
func (g *Governance) MeteringSummary() MeteringSummary {
	return g.MeteringSummaryFor("")
}

// MeteringSummaryFor summarises one tenant's usage ("" = all tenants).
func (g *Governance) MeteringSummaryFor(tenant string) MeteringSummary {
	return g.MeteringSummaryOf(tenant, "")
}

// MeteringSummaryOf summarises the usage of one of a tenant's customer accounts ("" = all
// of the tenant's usage).
func (g *Governance) MeteringSummaryOf(tenant, account string) MeteringSummary {
	g.refreshLedger()
	g.mu.RLock()
	defer g.mu.RUnlock()
	sum := MeteringSummary{
		ByHarness: make(map[string]HarnessUsage),
		ByAgent:   make(map[string]HarnessUsage),
		ByModel:   make(map[string]HarnessUsage),
		ByCluster: make(map[string]HarnessUsage),
	}
	add := func(m map[string]HarnessUsage, key string, u UsageRecord) {
		hu := m[key]
		hu.Runs++
		hu.InputTokens += u.InputTokens
		hu.OutputTokens += u.OutputTokens
		hu.EstimatedCostUSD += u.EstimatedCostUSD
		m[key] = hu
	}
	usage := g.usage
	if tenant != "" || account != "" {
		usage = make([]UsageRecord, 0)
		for _, u := range g.usage {
			if (tenant == "" || u.TenantID == tenant) && (account == "" || u.AccountID == account) {
				usage = append(usage, u)
			}
		}
	}
	for _, u := range usage {
		sum.TotalRuns++
		sum.TotalInputTokens += u.InputTokens
		sum.TotalOutputTokens += u.OutputTokens
		sum.TotalCostUSD += u.EstimatedCostUSD
		add(sum.ByHarness, u.Harness, u)
		add(sum.ByAgent, u.AgentID, u)
		add(sum.ByModel, u.Model, u)
		add(sum.ByCluster, u.ClusterID, u)
	}
	start := len(usage) - 20
	if start < 0 {
		start = 0
	}
	sum.Recent = make([]UsageRecord, 0, len(usage)-start)
	for i := len(usage) - 1; i >= start; i-- {
		sum.Recent = append(sum.Recent, usage[i])
	}
	return sum
}

// UsagePoint is one bucket of a usage time series for one group key.
type UsagePoint struct {
	Bucket           time.Time `json:"bucket"`
	Key              string    `json:"key"`
	Runs             int64     `json:"runs"`
	InputTokens      int64     `json:"inputTokens"`
	OutputTokens     int64     `json:"outputTokens"`
	EstimatedCostUSD float64   `json:"estimatedCostUsd"`
}

// UsageQuery selects a usage time series.
type UsageQuery struct {
	GroupBy string        // agent | harness | model | cluster | account | "" (total)
	Bucket  time.Duration // bucket width; defaults to 1h
	Since   time.Time
	AgentID string
	Account string // customer account; "" = all, with the runs that have none
	Tenant  string // "" = all tenants
}

// UsageTimeseries aggregates usage into fixed-width buckets per group key, oldest first.
func (g *Governance) UsageTimeseries(q UsageQuery) []UsagePoint {
	g.refreshLedger()
	if q.Bucket <= 0 {
		q.Bucket = time.Hour
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	type k struct {
		b   int64
		key string
	}
	agg := make(map[k]*UsagePoint)
	for _, u := range g.usage {
		if !q.Since.IsZero() && u.Timestamp.Before(q.Since) {
			continue
		}
		if q.AgentID != "" && u.AgentID != q.AgentID {
			continue
		}
		if (q.Tenant != "" && u.TenantID != q.Tenant) || (q.Account != "" && u.AccountID != q.Account) {
			continue
		}
		key := "total"
		switch q.GroupBy {
		case "agent":
			key = u.AgentID
		case "harness":
			key = u.Harness
		case "model":
			key = u.Model
		case "cluster":
			key = u.ClusterID
		case "account":
			key = u.AccountID
		}
		b := u.Timestamp.Truncate(q.Bucket)
		id := k{b.Unix(), key}
		p, ok := agg[id]
		if !ok {
			p = &UsagePoint{Bucket: b, Key: key}
			agg[id] = p
		}
		p.Runs++
		p.InputTokens += u.InputTokens
		p.OutputTokens += u.OutputTokens
		p.EstimatedCostUSD += u.EstimatedCostUSD
	}
	out := make([]UsagePoint, 0, len(agg))
	for _, p := range agg {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bucket.Equal(out[j].Bucket) {
			return out[i].Key < out[j].Key
		}
		return out[i].Bucket.Before(out[j].Bucket)
	})
	return out
}

// EstimateCostUSD exposes the representative pricing table used for metering.
func EstimateCostUSD(model string, inTok, outTok int64) float64 {
	return estimateCostUSD(model, inTok, outTok)
}

func estimateCostUSD(model string, inTok, outTok int64) float64 {
	// Representative per-1M token pricing table for metering dashboards.
	inRate, outRate := 3.0, 15.0 // default frontier tier
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "haiku") || strings.Contains(m, "flash") || strings.Contains(m, "mini"):
		inRate, outRate = 0.5, 2.0
	case strings.Contains(m, "qwen") || strings.Contains(m, "llama") || strings.Contains(m, "deepseek"):
		inRate, outRate = 0.3, 0.9
	}
	return (float64(inTok)*inRate + float64(outTok)*outRate) / 1_000_000.0
}

func newGovID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// StaticKeyCount reports how many keys registered at startup (from the
// environment or flags, not managed in Studio) belong to tenant.
func (g *Governance) StaticKeyCount(tenant string) int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	n := 0
	for _, p := range g.apiKeys {
		if p.TenantID == tenant {
			n++
		}
	}
	return n
}

// TenantIDs lists the tenants that hold an API key or a member, sorted. The Studio
// workspace is included.
func (g *Governance) TenantIDs() []string {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	set := map[string]bool{g.workspace.ID: true}
	for _, p := range g.apiKeys {
		if p.TenantID != "" {
			set[p.TenantID] = true
		}
	}
	for _, k := range g.managedKeys {
		if k.TenantID != "" {
			set[k.TenantID] = true
		}
	}
	for _, m := range g.members {
		if m.TenantID != "" {
			set[m.TenantID] = true
		}
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
