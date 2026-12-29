package enterprise

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Unlimited is the OrgLimits value for no limit.
const Unlimited = -1

// ErrMemberLimit is returned for adding someone past the organization's member limit.
var ErrMemberLimit = errors.New("the organization has as many members as it may have")

// ErrInvalidLabel is returned for a name or status that is missing, too long or not text.
var ErrInvalidLabel = errors.New("invalid value")

// OrgLimits caps what a customer organization can use. A nil field inherits the
// server's default; Unlimited turns that limit off.
type OrgLimits struct {
	MaxWorkspaces *int `json:"maxWorkspaces,omitempty"`
	MaxMembers    *int `json:"maxMembers,omitempty"` // people, counted once, invited ones included
	MaxClusters   *int `json:"maxClusters,omitempty"`
	// MaxConcurrentTurns is how many turns the whole organization runs at once on the
	// built-in cluster.
	MaxConcurrentTurns *int `json:"maxConcurrentTurns,omitempty"`
	// MonthlyClusterRuns caps runs on clusters the organization connected, and
	// MonthlyBuiltInMinutes its run time on the built-in cluster.
	MonthlyClusterRuns    *int `json:"monthlyClusterRuns,omitempty"`
	MonthlyBuiltInMinutes *int `json:"monthlyBuiltInMinutes,omitempty"`
	// PeriodAnchor sets when the monthly limits start over: each month at this day and
	// time. Without it they follow the calendar month in UTC.
	PeriodAnchor *time.Time `json:"periodAnchor,omitempty"`
}

// Validate rejects values that mean nothing.
func (l OrgLimits) Validate() error {
	for name, v := range map[string]*int{
		"maxWorkspaces": l.MaxWorkspaces, "maxMembers": l.MaxMembers, "maxClusters": l.MaxClusters,
		"maxConcurrentTurns": l.MaxConcurrentTurns, "monthlyClusterRuns": l.MonthlyClusterRuns,
		"monthlyBuiltInMinutes": l.MonthlyBuiltInMinutes,
	} {
		if v != nil && *v < Unlimited {
			return fmt.Errorf("%s must be -1 (unlimited), 0 or more", name)
		}
	}
	// Turns would wait forever; monthlyBuiltInMinutes 0 refuses them at once.
	if v := l.MaxConcurrentTurns; v != nil && *v == 0 {
		return errors.New("maxConcurrentTurns must be -1 (unlimited) or at least 1; set monthlyBuiltInMinutes to 0 to stop turns")
	}
	if l.PeriodAnchor != nil && l.PeriodAnchor.IsZero() {
		return errors.New("periodAnchor must be a date")
	}
	return nil
}

// Over returns l with the fields it leaves out taken from base.
func (l OrgLimits) Over(base OrgLimits) OrgLimits {
	for _, f := range []struct{ to, from **int }{
		{&l.MaxWorkspaces, &base.MaxWorkspaces}, {&l.MaxMembers, &base.MaxMembers}, {&l.MaxClusters, &base.MaxClusters},
		{&l.MaxConcurrentTurns, &base.MaxConcurrentTurns}, {&l.MonthlyClusterRuns, &base.MonthlyClusterRuns},
		{&l.MonthlyBuiltInMinutes, &base.MonthlyBuiltInMinutes},
	} {
		if *f.to == nil {
			*f.to = *f.from
		}
	}
	if l.PeriodAnchor == nil {
		l.PeriodAnchor = base.PeriodAnchor
	}
	return l
}

// Period returns the month now falls in, by PeriodAnchor.
func (l OrgLimits) Period(now time.Time) (start, end time.Time) {
	anchor := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if l.PeriodAnchor != nil {
		anchor = l.PeriodAnchor.UTC()
	}
	now = now.UTC()
	// The anchor's day in the month n months after now's, or that month's last day.
	at := func(n int) time.Time {
		first := time.Date(now.Year(), now.Month()+time.Month(n), 1, anchor.Hour(), anchor.Minute(), anchor.Second(), 0, time.UTC)
		return first.AddDate(0, 0, min(anchor.Day(), first.AddDate(0, 1, -1).Day())-1)
	}
	if start = at(0); start.After(now) {
		return at(-1), start
	}
	return start, at(1)
}

// ListOrganizations returns every organization, oldest first.
func (g *Governance) ListOrganizations() []Organization {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]Organization, 0, len(g.organizations))
	for _, o := range g.organizations {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// SetOrganizationLimits replaces an organization's own limits.
func (g *Governance) SetOrganizationLimits(orgID string, l OrgLimits) (Organization, error) {
	if err := l.Validate(); err != nil {
		return Organization{}, err
	}
	return g.updateOrganization(orgID, func(o *Organization) { o.Limits = &l })
}

// MaxOrgNameLength is the most characters an organization's name may have.
const MaxOrgNameLength = 80

// RenameOrganization gives an organization the name its people chose.
func (g *Governance) RenameOrganization(orgID, name string) (Organization, error) {
	name = strings.TrimSpace(name)
	if err := checkLabel("name", name, MaxOrgNameLength); err != nil {
		return Organization{}, err
	}
	if name == "" {
		return Organization{}, fmt.Errorf("%w: name is required", ErrInvalidLabel)
	}
	return g.updateOrganization(orgID, func(o *Organization) { o.Name, o.NamePending = name, false })
}

// AccountStatus is a short note about an organization's account with the operator, such
// as "Active", and the day it holds until, if there is one.
type AccountStatus struct {
	Status string     `json:"status"`
	Until  *time.Time `json:"until,omitempty"`
}

// SetOrganizationAccount replaces the note; an empty status removes it.
func (g *Governance) SetOrganizationAccount(orgID string, a AccountStatus) (Organization, error) {
	a.Status = strings.TrimSpace(a.Status)
	if err := checkLabel("status", a.Status, 40); err != nil {
		return Organization{}, err
	}
	return g.updateOrganization(orgID, func(o *Organization) {
		o.Account = &a
		if a.Status == "" {
			o.Account = nil
		}
	})
}

// hidden reports characters that show nothing or reorder the text around them. Some
// scripts and emoji need the two joiners.
func hidden(r rune) bool {
	return r != '\u200c' && r != '\u200d' && (unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp))
}

func visible(r rune) bool { return unicode.IsGraphic(r) && !unicode.IsSpace(r) }

func checkLabel(field, v string, most int) error {
	if utf8.RuneCountInString(v) > most {
		return fmt.Errorf("%w: %s can have at most %d characters", ErrInvalidLabel, field, most)
	}
	if !utf8.ValidString(v) || strings.ContainsFunc(v, hidden) || (v != "" && !strings.ContainsFunc(v, visible)) {
		return fmt.Errorf("%w: %s has characters that can't be shown", ErrInvalidLabel, field)
	}
	return nil
}

// updateOrganization changes an organization's record. Callers hold a lock on it across
// instances, because the whole record is saved.
func (g *Governance) updateOrganization(orgID string, change func(*Organization)) (Organization, error) {
	// Not from memory: another instance may have begun to delete it.
	if err := g.reloadState(true); err != nil {
		return Organization{}, err
	}
	g.mu.RLock()
	org, ok := g.organizations[orgID]
	g.mu.RUnlock()
	if !ok || org.DeletingAt != nil {
		return Organization{}, ErrNotFound
	}
	change(&org)
	if err := g.saveStateErr(StateOrganization, orgID, org); err != nil {
		return Organization{}, err
	}
	g.mu.Lock()
	g.organizations[orgID] = org
	g.mu.Unlock()
	return org, nil
}

// OrgMemberCount returns how many people belong to an organization's workspaces.
func (g *Governance) OrgMemberCount(orgID string) int {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.orgPeopleLocked(orgID))
}

// roomForLocked refuses someone new once the organization has maxPeople.
func (g *Governance) roomForLocked(orgID, email string, maxPeople int) error {
	if maxPeople < 0 {
		return nil
	}
	if people := g.orgPeopleLocked(orgID); !people[email] && len(people) >= maxPeople {
		return fmt.Errorf("%w (%d)", ErrMemberLimit, maxPeople)
	}
	return nil
}

func (g *Governance) orgPeopleLocked(orgID string) map[string]bool {
	people := map[string]bool{}
	for _, m := range g.members {
		if ws, ok := g.workspaces[m.TenantID]; ok && ws.OrgID == orgID {
			people[m.Email] = true
		}
	}
	return people
}

// UsageTotals is what runs used on one kind of cluster.
type UsageTotals struct {
	Runs int64 `json:"runs"`
	// ActiveMs is run time without the parts spent waiting for a person's approval, or
	// inside another run's turn.
	ActiveMs         int64   `json:"activeMs"`
	InputTokens      int64   `json:"inputTokens"`
	OutputTokens     int64   `json:"outputTokens"`
	EstimatedCostUSD float64 `json:"estimatedCostUsd"`
}

// OrgUsage splits an organization's usage by where its agents ran.
type OrgUsage struct {
	BuiltIn   UsageTotals `json:"builtIn"`   // the server's built-in cluster
	Connected UsageTotals `json:"connected"` // clusters the organization connected
}

// OrgUsageSummer is implemented by a Persistence that can total an organization's usage
// across every replica (Postgres).
type OrgUsageSummer interface {
	// OrgUsage totals records from since up to until. Records saved without an
	// organization count when they belong to one of tenants.
	OrgUsage(orgID string, tenants []string, since, until time.Time) (OrgUsage, error)
}

type orgUsageEntry struct {
	since, until time.Time
	usage        OrgUsage
	fetched      time.Time
}

// OrgUsageBetween totals an organization's usage from since up to until. With a shared
// store the total covers every replica and may be a few seconds old; otherwise it comes
// from the records this replica holds. tenants names the workspaces to count, for usage
// recorded without an organization.
func (g *Governance) OrgUsageBetween(orgID string, tenants []string, since, until time.Time) OrgUsage {
	g.mu.RLock()
	store, shared := g.persist.(OrgUsageSummer)
	g.mu.RUnlock()
	if shared {
		g.costMu.Lock()
		c, ok := g.orgUsage[orgID]
		g.costMu.Unlock()
		if ok && c.since.Equal(since) && c.until.Equal(until) && time.Since(c.fetched) < costCacheTTL {
			return c.usage
		}
		u, err := store.OrgUsage(orgID, tenants, since, until)
		if err == nil {
			g.costMu.Lock()
			if g.orgUsage == nil {
				g.orgUsage = map[string]orgUsageEntry{}
			}
			g.orgUsage[orgID] = orgUsageEntry{since: since, until: until, usage: u, fetched: time.Now()}
			g.costMu.Unlock()
			return u
		}
		log.Printf("governance: totalling usage for organization %s: %v", orgID, err)
	}
	mine := map[string]bool{}
	for _, t := range tenants {
		mine[t] = true
	}
	var out OrgUsage
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, u := range g.usage {
		if u.Timestamp.Before(since) || !u.Timestamp.Before(until) ||
			(u.OrgID == "" && !mine[u.TenantID]) || (u.OrgID != "" && u.OrgID != orgID) {
			continue
		}
		to := &out.Connected
		if u.ClusterID == "" || u.ClusterID == "local" {
			to = &out.BuiltIn
		}
		to.Runs++
		to.ActiveMs += u.DurationMs - u.IdleMs
		to.InputTokens += u.InputTokens
		to.OutputTokens += u.OutputTokens
		to.EstimatedCostUSD += u.EstimatedCostUSD
	}
	return out
}
