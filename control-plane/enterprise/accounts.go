package enterprise

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	StateAccount = "customer_account" // accountKey -> Account
	// StateUserDeletion marks end users whose data is being or was just deleted.
	StateUserDeletion = "end_user_deletion"
)

// Account is a customer of a workspace, whose end users belong together: someone who
// embeds an agent in their product names the customer that each user is from. Users of one
// account never share conversations, memory or connections with another's, and the account
// can have limits of its own.
type Account struct {
	ID       string `json:"id"` // the workspace's own id for its customer
	TenantID string `json:"tenantId"`
	Name     string `json:"name,omitempty"`
	// Limits replace the workspace's AccountLimits, field by field.
	Limits    *AccountLimits `json:"limits,omitempty"`
	CreatedAt time.Time      `json:"createdAt"`
}

// AccountLimits cap what the users of one customer account can use together. A nil field
// inherits the workspace's; 0 is no limit.
type AccountLimits struct {
	RunsPerMinute *int `json:"runsPerMinute,omitempty"`
	RunsPerDay    *int `json:"runsPerDay,omitempty"`
	// MonthlyBudgetUSD stops new runs once the account's estimated model spend this
	// calendar month (UTC) reaches it.
	MonthlyBudgetUSD *float64 `json:"monthlyBudgetUsd,omitempty"`
}

// Validate rejects values that mean nothing.
func (l *AccountLimits) Validate() error {
	if l == nil {
		return nil
	}
	if (l.RunsPerMinute != nil && *l.RunsPerMinute < 0) || (l.RunsPerDay != nil && *l.RunsPerDay < 0) {
		return errors.New("an account's run limits must be 0 (no limit) or more")
	}
	if b := l.MonthlyBudgetUSD; b != nil && (*b < 0 || math.IsNaN(*b) || math.IsInf(*b, 0)) {
		return errors.New("an account's monthlyBudgetUsd must be 0 (no budget) or more")
	}
	return nil
}

// Over returns l with the fields it leaves out taken from base. Either may be nil.
func (l *AccountLimits) Over(base *AccountLimits) AccountLimits {
	var out AccountLimits
	for _, from := range []*AccountLimits{base, l} {
		if from == nil {
			continue
		}
		if from.RunsPerMinute != nil {
			out.RunsPerMinute = from.RunsPerMinute
		}
		if from.RunsPerDay != nil {
			out.RunsPerDay = from.RunsPerDay
		}
		if from.MonthlyBudgetUSD != nil {
			out.MonthlyBudgetUSD = from.MonthlyBudgetUSD
		}
	}
	return out
}

// accountIDPattern leaves out ":" and "/", which scopes and paths are built with.
var accountIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// CheckAccountID says what is wrong with an account id.
func CheckAccountID(id string) error {
	if !accountIDPattern.MatchString(id) {
		return errors.New("accountId must be 1 to 128 letters, digits, dots, dashes and underscores, and start with a letter or digit")
	}
	return nil
}

func accountKey(tenant, id string) string { return tenant + "/" + id }

// SharedState is where state lives that every instance reads directly: the Persistence, or
// this process's memory without one.
func (g *Governance) SharedState() Persistence { return g.appStore() }

// Account reads one customer account of a workspace.
func (g *Governance) Account(tenant, id string) (a Account, found bool, err error) {
	raw, found, err := g.appStore().GetState(StateAccount, accountKey(tenant, id))
	if err != nil || !found {
		return a, false, err
	}
	return a, true, json.Unmarshal(raw, &a)
}

// StatePrefixLister is an optional Persistence extension that lists the entries whose id
// starts with prefix without reading the others.
type StatePrefixLister interface {
	ListStatePrefix(kind, prefix string) (map[string][]byte, error)
}

// Accounts lists a workspace's customer accounts by id.
func (g *Governance) Accounts(tenant string) ([]Account, error) {
	var all map[string][]byte
	var err error
	if l, ok := g.appStore().(StatePrefixLister); ok {
		all, err = l.ListStatePrefix(StateAccount, tenant+"/")
	} else {
		all, err = g.appStore().ListState(StateAccount)
	}
	if err != nil {
		return nil, err
	}
	out := []Account{}
	for key, raw := range all {
		if !strings.HasPrefix(key, tenant+"/") {
			continue
		}
		var a Account
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// EnsureAccount records an account that is named for the first time.
func (g *Governance) EnsureAccount(tenant, id string) error {
	if err := CheckAccountID(id); err != nil {
		return err
	}
	if _, found, err := g.Account(tenant, id); err != nil || found {
		return err
	}
	b, err := json.Marshal(Account{ID: id, TenantID: tenant, CreatedAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	sc, ok := g.appStore().(StateCreator)
	if !ok {
		return g.appStore().SaveState(StateAccount, accountKey(tenant, id), b)
	}
	_, err = sc.CreateState(StateAccount, accountKey(tenant, id), b)
	return err
}

// MaxAccountNameLength is the most characters an account's name may have.
const MaxAccountNameLength = 200

// ErrInvalidAccount is returned (wrapped) for settings an account can't have.
var ErrInvalidAccount = errors.New("invalid account")

// UpdateAccount changes an account, or creates it. Nil leaves the name or the limits as
// they are.
func (g *Governance) UpdateAccount(tenant, id string, name *string, limits *AccountLimits) (Account, error) {
	for _, err := range []error{CheckAccountID(id), limits.Validate()} {
		if err != nil {
			return Account{}, fmt.Errorf("%w: %v", ErrInvalidAccount, err)
		}
	}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if err := checkLabel("name", trimmed, MaxAccountNameLength); err != nil {
			return Account{}, fmt.Errorf("%w: %v", ErrInvalidAccount, err)
		}
		name = &trimmed
	}
	store := g.appStore()
	for try := 0; try < 10; try++ {
		if err := g.EnsureAccount(tenant, id); err != nil {
			return Account{}, err
		}
		old, found, err := store.GetState(StateAccount, accountKey(tenant, id))
		if err != nil {
			return Account{}, err
		}
		if !found {
			continue // deleted just now
		}
		var a Account
		if err := json.Unmarshal(old, &a); err != nil {
			return Account{}, err
		}
		if name != nil {
			a.Name = *name
		}
		if limits != nil {
			a.Limits = limits
		}
		b, err := json.Marshal(a)
		if err != nil {
			return Account{}, err
		}
		sc, ok := store.(StateCreator)
		if !ok {
			return a, store.SaveState(StateAccount, accountKey(tenant, id), b)
		}
		if replaced, err := sc.ReplaceState(StateAccount, accountKey(tenant, id), old, b); err != nil {
			return Account{}, err
		} else if replaced {
			return a, nil
		}
	}
	return Account{}, errors.New("the account keeps changing; try again")
}

// DeleteAccount deletes an account's record. Its users' data is the caller's to delete.
func (g *Governance) DeleteAccount(tenant, id string) error {
	return g.appStore().DeleteState(StateAccount, accountKey(tenant, id))
}

// AccountUsageSummer is implemented by a Persistence that can total accounts' usage across
// every replica (Postgres).
type AccountUsageSummer interface {
	AccountUsage(tenant, account string, since time.Time) (map[string]HarnessUsage, error)
}

// AccountUsage totals what a workspace's customer accounts used since a time, by account;
// account "" is all of them. Without a shared store it counts the records this replica
// holds.
func (g *Governance) AccountUsage(tenant, account string, since time.Time) map[string]HarnessUsage {
	g.mu.RLock()
	store, shared := g.persist.(AccountUsageSummer)
	g.mu.RUnlock()
	if shared {
		out, err := store.AccountUsage(tenant, account, since)
		if err == nil {
			return out
		}
		log.Printf("governance: totalling the usage of %s's accounts from the shared store, using local usage: %v", tenant, err)
	}
	out := map[string]HarnessUsage{}
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, u := range g.usage {
		if u.AccountID == "" || u.TenantID != tenant || (account != "" && u.AccountID != account) || u.Timestamp.Before(since) {
			continue
		}
		sum := out[u.AccountID]
		sum.Runs++
		sum.InputTokens += u.InputTokens
		sum.OutputTokens += u.OutputTokens
		sum.EstimatedCostUSD += u.EstimatedCostUSD
		out[u.AccountID] = sum
	}
	return out
}

// AccountCostSince is an account's estimated model spend since t. Like CostSince it may be
// a few seconds old.
func (g *Governance) AccountCostSince(tenant, account string, t time.Time) float64 {
	key := accountKey(tenant, account)
	g.costMu.Lock()
	c, ok := g.accountCost[key]
	g.costMu.Unlock()
	if ok && c.since.Equal(t) && time.Since(c.fetched) < costCacheTTL {
		return c.sum
	}
	started := time.Now()
	sum := g.AccountUsage(tenant, account, t)[account].EstimatedCostUSD
	g.costMu.Lock()
	defer g.costMu.Unlock()
	if g.accountCost == nil || len(g.accountCost) > 10_000 {
		g.accountCost = map[string]costCacheEntry{}
	}
	g.accountCost[key] = costCacheEntry{since: t, sum: sum, fetched: started}
	return sum
}
