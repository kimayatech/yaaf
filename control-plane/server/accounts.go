package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

// Customer accounts: a workspace whose agents serve several customers of its own names the
// customer each end user belongs to. The same user id in two accounts is two people, and
// an account has its own limits, usage and deletion. See enterprise.Account.

// settingsTenant is the tenant of the workspace that authorizeSelected returned.
func (s *Server) settingsTenant(ws string) string {
	if ws == "" || ws == s.Governance.Workspace().ID {
		return defaultTenant
	}
	return ws
}

func (s *Server) accountLimits(tenant string, a enterprise.Account) enterprise.AccountLimits {
	var base *enterprise.AccountLimits
	if ws, ok := s.Governance.WorkspaceByID(tenant); ok {
		base = ws.AccountLimits
	} else if tenant == defaultTenant {
		base = s.Governance.Workspace().AccountLimits
	}
	return a.Limits.Over(base)
}

// errAccountBudget says no amounts, because the account's users may read it.
var errAccountBudget = errors.New("this account has used its budget for this month")

var errUserDeleted = errors.New("this user's data is being deleted")

// userError reports why nothing may run for an end user: their account is over its budget,
// or their data is being deleted.
func (s *Server) userError(tenant string, u store.EndUser) error {
	if gone, err := s.userGone(tenant, u, time.Now()); err != nil {
		log.Printf("deletions: looking up a user: %v", err)
		return errors.New("could not read the user's state; try again")
	} else if gone {
		return errUserDeleted
	}
	return s.accountBudgetError(tenant, u.AccountID, 0)
}

// accountBudgetError reports whether an account has spent its budget. more is a cost that
// isn't recorded yet.
func (s *Server) accountBudgetError(tenant, accountID string, more float64) error {
	if accountID == "" {
		return nil
	}
	a, _, err := s.Governance.Account(tenant, accountID)
	if err != nil {
		log.Printf("accounts: reading %s of %s: %v", accountID, tenant, err)
		return errors.New("could not read the account; try again")
	}
	budget := s.accountLimits(tenant, a).MonthlyBudgetUSD
	if budget == nil || *budget <= 0 || s.Governance.AccountCostSince(tenant, accountID, monthStart(time.Now()))+more < *budget {
		return nil
	}
	return errAccountBudget
}

// Whose limit a 402 or 429 is about, in its "scope".
const (
	scopeUser      = "user"
	scopeAccount   = "account"
	scopeWorkspace = "workspace"
)

// allowUserRun checks the limits of an end user and of their account before a run, and
// writes the error if there is one. perUser is false for a run that the workspace's own
// backend starts, which counts toward the account's limits only.
func (s *Server) allowUserRun(w http.ResponseWriter, tenant string, u store.EndUser, perUser bool) bool {
	switch err := s.userError(tenant, u); {
	case errors.Is(err, errAccountBudget):
		writeJSON(w, http.StatusPaymentRequired, map[string]any{"error": err.Error(), "code": codeBudgetReached, "scope": scopeAccount})
		return false
	case errors.Is(err, errUserDeleted):
		writeErr(w, http.StatusConflict, err.Error())
		return false
	case err != nil:
		w.Header().Set("Retry-After", "1")
		writeErrCode(w, http.StatusServiceUnavailable, codeBusy, err.Error())
		return false
	}
	scope, ok, wait := s.userRunAllowed(tenant, u, perUser)
	if ok {
		return true
	}
	secs := retryAfterSeconds(wait)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"error": fmt.Sprintf("run limit reached for this %s; retry in %ds", scope, secs), "code": codeRunLimit, "scope": scope,
	})
	return false
}

// userRunAllowed counts one run toward the limits of an end user and of their account.
// Over one of them it counts toward neither, and says whose limit it is and how long
// until a run would be allowed.
func (s *Server) userRunAllowed(tenant string, u store.EndUser, perUser bool) (scope string, ok bool, wait time.Duration) {
	giveBack := func() {}
	if perUser {
		if ok, wait, giveBack = s.endUserRunAllowed(tenant, u); !ok {
			return scopeUser, false, wait
		}
	}
	if u.AccountID == "" {
		return "", true, 0
	}
	a, _, err := s.Governance.Account(tenant, u.AccountID)
	if err != nil {
		log.Printf("accounts: reading %s of %s: %v", u.AccountID, tenant, err) // the workspace's limits hold
	}
	l := s.accountLimits(tenant, a)
	num := func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	}
	if ok, wait, _ = s.limiter.take("account\x00"+tenant+"\x00"+u.AccountID, num(l.RunsPerMinute), num(l.RunsPerDay)); !ok {
		giveBack()
		return scopeAccount, false, wait
	}
	return "", true, 0
}

// namedUser is the end user that a request with an API key names. A new account is
// recorded. It writes the error if there is one.
func (s *Server) namedUser(w http.ResponseWriter, tenant, accountID, endUserID string) (store.EndUser, bool) {
	u := store.EndUser{AccountID: accountID, ID: endUserID}
	if accountID != "" {
		if err := enterprise.CheckAccountID(accountID); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return u, false
		}
		if endUserID == "" {
			writeErr(w, http.StatusBadRequest, "endUserId is required with accountId")
			return u, false
		}
	}
	// First, or an account that is being deleted would be recorded again.
	gone, err := s.userGone(tenant, u, time.Now())
	if err == nil && gone {
		writeErr(w, http.StatusConflict, errUserDeleted.Error()+"; try again when that is done")
		return u, false
	}
	if err == nil && accountID != "" {
		err = s.Governance.EnsureAccount(tenant, accountID)
	}
	if err != nil {
		log.Printf("accounts: %s of %s: %v", accountID, tenant, err)
		w.Header().Set("Retry-After", "1")
		writeErrCode(w, http.StatusServiceUnavailable, codeBusy, "could not look up the user; try again")
		return u, false
	}
	return u, true
}

// endUser verifies an end-user token and that the user's data wasn't deleted since it was
// issued. It writes the error if there is one.
func (s *Server) endUser(w http.ResponseWriter, token string) (endUserClaims, bool) {
	claims, ok := s.VerifyEndUserJWT(token)
	if !ok {
		writeErrCode(w, http.StatusUnauthorized, codeTokenInvalid, "invalid or expired end-user JWT")
		return claims, false
	}
	if claims.Tenant == "" { // issued before tokens named it
		if claims.Tenant, ok = s.agentsTenant(claims.AgentIDs); !ok {
			return claims, true // for agents that are gone too
		}
	}
	gone, err := s.userGone(claims.Tenant, claims.user(), time.UnixMicro(int64(claims.Iat*1e6)))
	if err != nil {
		log.Printf("deletions: looking up a token's user: %v", err)
		w.Header().Set("Retry-After", "1")
		writeErrCode(w, http.StatusServiceUnavailable, codeBusy, "could not check the token; try again")
		return claims, false
	}
	if gone {
		writeErrCode(w, http.StatusUnauthorized, codeTokenInvalid, "this user's data was deleted after the token was issued")
		return claims, false
	}
	return claims, true
}

// accountView is an account as the API shows it.
type accountView struct {
	enterprise.Account
	EffectiveLimits enterprise.AccountLimits `json:"effectiveLimits"` // with the workspace's filled in
	Usage           enterprise.HarnessUsage  `json:"usage"`           // since monthStart
	MonthStart      time.Time                `json:"monthStart"`
}

// handleAccounts serves GET /v1/accounts?q=&limit=&offset=: the workspace's customer
// accounts with this month's usage, those that spent most first.
func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	_, ws, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	tenant := s.settingsTenant(ws)
	accounts, err := s.Governance.Accounts(tenant)
	if err != nil {
		log.Printf("accounts: listing those of %s: %v", tenant, err)
		writeErr(w, http.StatusInternalServerError, "could not read the accounts; try again")
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	start := monthStart(time.Now())
	var usage map[string]enterprise.HarnessUsage
	if len(accounts) > 0 {
		usage = s.Governance.AccountUsage(tenant, "", start)
	}
	out := []accountView{}
	for _, a := range accounts {
		if q == "" || strings.Contains(strings.ToLower(a.ID), q) || strings.Contains(strings.ToLower(a.Name), q) {
			out = append(out, accountView{Account: a, EffectiveLimits: s.accountLimits(tenant, a), Usage: usage[a.ID], MonthStart: start})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Usage.EstimatedCostUSD != out[j].Usage.EstimatedCostUSD {
			return out[i].Usage.EstimatedCostUSD > out[j].Usage.EstimatedCostUSD
		}
		return out[i].Usage.Runs > out[j].Usage.Runs
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": paginate(out, queryInt(r, "offset", 0, 0), queryInt(r, "limit", 100, 500)), "total": len(out),
	})
}

// handleAccountByID serves GET, PUT and DELETE /v1/accounts/{accountId}.
func (s *Server) handleAccountByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/accounts/")
	role := enterprise.RoleViewer
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		role = enterprise.RoleDeveloper
	case http.MethodDelete:
		role = enterprise.RoleAdmin
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ws, ok := s.authorizeSelected(w, r, role)
	if !ok {
		return
	}
	p.TenantID = s.settingsTenant(ws) // whose audit log it belongs in
	tenant := p.TenantID
	if err := enterprise.CheckAccountID(id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	switch r.Method {
	case http.MethodDelete:
		s.serveUserDeletion(w, r, p, store.EndUser{AccountID: id})
		return
	case http.MethodPut:
		var body struct {
			Name   *string                   `json:"name"`
			Limits *enterprise.AccountLimits `json:"limits"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		if gone, err := s.userGone(tenant, store.EndUser{AccountID: id}, time.Now()); err == nil && gone {
			writeErr(w, http.StatusConflict, "this account is being deleted; try again when that is done")
			return
		}
		a, err := s.Governance.UpdateAccount(tenant, id, body.Name, body.Limits)
		if errors.Is(err, enterprise.ErrInvalidAccount) {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err != nil {
			log.Printf("accounts: saving %s of %s: %v", id, tenant, err)
			writeErr(w, http.StatusInternalServerError, "could not save the account; try again")
			return
		}
		s.Governance.RecordAudit(p, "account.updated", id, map[string]any{"name": a.Name, "limits": a.Limits})
	}
	a, found, err := s.Governance.Account(tenant, id)
	if err != nil {
		log.Printf("accounts: reading %s of %s: %v", id, tenant, err)
		writeErr(w, http.StatusInternalServerError, "could not read the account; try again")
		return
	}
	if !found {
		writeErrCode(w, http.StatusNotFound, codeNotFound, "account not found")
		return
	}
	start := monthStart(time.Now())
	writeJSON(w, http.StatusOK, accountView{
		Account: a, EffectiveLimits: s.accountLimits(tenant, a), Usage: s.Governance.AccountUsage(tenant, id, start)[id], MonthStart: start,
	})
}

// pathParts splits what follows prefix in the request's path. An id in it may contain an
// encoded slash.
func pathParts(r *http.Request, prefix string) ([]string, bool) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.EscapedPath(), prefix), "/"), "/")
	for i, p := range parts {
		v, err := url.PathUnescape(p)
		if err != nil || v == "" {
			return nil, false
		}
		parts[i] = v
	}
	return parts, true
}

// ---------------------------------------------------------------------------
// Deleting an end user's data, or that of everyone in an account
// ---------------------------------------------------------------------------

// userDeletion marks an end user, or with no UserID everyone in an account, whose data is
// deleted. Until DoneAt nothing starts for them; after it, what is older stays out: tokens
// issued before, and what a request that was already past its checks still stored.
type userDeletion struct {
	TenantID  string     `json:"tenantId"`
	AccountID string     `json:"accountId,omitempty"`
	UserID    string     `json:"userId,omitempty"`
	DoneAt    *time.Time `json:"doneAt,omitempty"`
	Swept     bool       `json:"swept,omitempty"`
	// By asked for it, and Threads is how many conversations are deleted so far: for the
	// audit log, also when the deletion is finished later.
	By      enterprise.Principal `json:"by,omitzero"`
	Threads int                  `json:"threads,omitempty"`
}

func (d userDeletion) user() store.EndUser {
	return store.EndUser{AccountID: d.AccountID, ID: d.UserID}
}

func (d userDeletion) covers(tenant string, u store.EndUser) bool {
	if tenant == "" {
		tenant = defaultTenant
	}
	return tenant == d.TenantID && u.AccountID == d.AccountID && (d.UserID == "" || u.ID == d.UserID)
}

// userKey names an end user, or with no ID an account, across workspaces.
func userKey(tenant string, u store.EndUser) string {
	if u.ID == "" && u.AccountID != "" {
		return mcpproxy.AccountScope(tenant, u.AccountID)
	}
	return mcpproxy.ScopedEndUser(tenant, u.AccountID, u.ID)
}

func (s *Server) userDeletion(key string) (d userDeletion, found bool, err error) {
	if key == "" {
		return d, false, nil
	}
	raw, found, err := s.Governance.SharedState().GetState(enterprise.StateUserDeletion, key)
	if err != nil || !found {
		return d, false, err
	}
	return d, true, json.Unmarshal(raw, &d)
}

func (s *Server) saveUserDeletion(d userDeletion) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return s.Governance.SharedState().SaveState(enterprise.StateUserDeletion, userKey(d.TenantID, d.user()), b)
}

// userGone reports whether something of an end user that dates from since must not be used
// any more, because their data, or that of their whole account, was deleted later or is
// being deleted now.
func (s *Server) userGone(tenant string, u store.EndUser, since time.Time) (bool, error) {
	keys := []string{userKey(tenant, u)}
	if u.AccountID != "" && u.ID != "" {
		keys = append(keys, userKey(tenant, store.EndUser{AccountID: u.AccountID}))
	}
	for _, key := range keys {
		d, found, err := s.userDeletion(key)
		if err != nil {
			return false, err
		}
		if found && (d.DoneAt == nil || !since.After(*d.DoneAt)) {
			return true, nil
		}
	}
	return false, nil
}

// runUserGone is userGone for a run that is under way.
func (s *Server) runUserGone(runID string) bool {
	rec, ok := s.getRun(runID)
	if !ok {
		return false
	}
	gone, err := s.userGone(rec.TenantID, rec.user(), rec.CreatedAt)
	return err == nil && gone
}

// serveUserDeletion deletes the data of u and answers the request.
func (s *Server) serveUserDeletion(w http.ResponseWriter, r *http.Request, p enterprise.Principal, u store.EndUser) {
	// A deletion that was started goes on, even if the caller hangs up.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), agentDataTimeout)
	defer cancel()
	defer context.AfterFunc(s.life.ctx, cancel)()
	id := u.ID
	if id == "" {
		id = u.AccountID
	}
	threads, err := s.deleteUser(ctx, p.TenantID, u, &p)
	if err != nil {
		log.Printf("deletions: data of a user of %s: %v", p.TenantID, err)
		w.Header().Set("Retry-After", "60")
		writeErr(w, http.StatusServiceUnavailable, "not everything is deleted yet; it goes on by itself, and the audit log says when it is done")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id, "threads": threads})
}

// deleteUser deletes what is stored for an end user, or with no ID for a whole account:
// conversations with their files and runs, memories, connected accounts, jobs and
// schedules. Usage stays, which names the account but not the user, and so does the audit
// log, where it is recorded once it is done. It can be repeated, and returns how many
// conversations were deleted, those of earlier attempts included. by asked for it; nil only
// goes on with a deletion that isn't done yet.
func (s *Server) deleteUser(ctx context.Context, tenant string, u store.EndUser, by *enterprise.Principal) (threads int, err error) {
	if tenant == "" || (u.ID == "" && u.AccountID == "") {
		return 0, errors.New("name an end user or an account")
	}
	unlock, err := s.lockDeletion(ctx, "user:"+userKey(tenant, u))
	if err != nil {
		return 0, err
	}
	defer unlock()
	before, found, err := s.userDeletion(userKey(tenant, u))
	if err != nil {
		return 0, err
	}
	pending := found && before.DoneAt == nil
	d := userDeletion{TenantID: tenant, AccountID: u.AccountID, UserID: u.ID}
	if pending {
		d.By, d.Threads = before.By, before.Threads
	}
	if by != nil {
		d.By = *by
	} else if !pending {
		// It was finished while this waited for the lock, and the user may have new data.
		return 0, nil
	}
	if err := s.saveUserDeletion(d); err != nil {
		return 0, err
	}
	if err := s.deleteUserJobs(d, time.Time{}); err != nil {
		return 0, err
	}
	s.recheckOwners()
	if err := s.awaitStopped(ctx, func(rec RunRecord) bool { return d.covers(rec.TenantID, rec.user()) }); err != nil {
		return 0, err
	}
	n, err := s.deleteUserThreads(ctx, d, time.Time{})
	if n > 0 {
		d.Threads += n
		err = errors.Join(err, s.saveUserDeletion(d))
	}
	threads = d.Threads
	if err != nil {
		return threads, err
	}
	fields := map[string]string{"tenantId": tenant, "accountId": u.AccountID}
	if u.ID != "" {
		fields["endUserId"] = u.ID
	}
	s.dropRuns(func(rec *RunRecord) bool { return d.covers(rec.TenantID, rec.user()) })
	if p := s.runPersistence(); p != nil {
		if err := enterprise.DeleteStateMatching(p, enterprise.StateRun, fields); err != nil {
			return threads, fmt.Errorf("runs: %w", err)
		}
	}
	if err := s.deleteUserMemory(d, time.Time{}); err != nil {
		return threads, err
	}
	if u.ID == "" {
		if err := s.Governance.DeleteAccount(tenant, u.AccountID); err != nil {
			return threads, fmt.Errorf("the account: %w", err)
		}
	}
	now := time.Now().UTC()
	d.DoneAt = &now
	if err := s.saveUserDeletion(d); err != nil {
		return threads, err
	}
	action, id := "end_user.deleted", u.ID
	details := map[string]any{"threads": threads}
	if u.ID == "" {
		action, id = "account.deleted", u.AccountID
	} else if u.AccountID != "" {
		details["accountId"] = u.AccountID
	}
	d.By.TenantID = tenant
	s.Governance.RecordAudit(d.By, action, id, details)
	return threads, nil
}

// deleteUserJobs deletes the user's schedules, triggers and jobs, those from up to until if it is set.
func (s *Server) deleteUserJobs(d userDeletion, until time.Time) error {
	who := jobs.User{TenantID: d.TenantID, AccountID: d.AccountID, ID: d.UserID}
	if err := s.Scheduler.DeleteUser(who, until); err != nil {
		return fmt.Errorf("schedules: %w", err)
	}
	if err := s.deleteTriggers(func(t enterprise.Trigger) bool {
		return t.TenantID == d.TenantID && t.AccountID == d.AccountID && (d.UserID == "" || t.EndUserID == d.UserID) && (until.IsZero() || !t.ForUserSince().After(until))
	}); err != nil {
		return err
	}
	fields := map[string]string{"tenantId": d.TenantID, "accountId": d.AccountID}
	if d.UserID != "" {
		fields["endUserId"] = d.UserID
	}
	if err := s.Governance.DeleteWork(fields, until); err != nil {
		return err
	}
	if err := s.Jobs.DeleteUser(who, until); err != nil {
		return fmt.Errorf("jobs: %w", err)
	}
	return nil
}

// deleteUserMemory deletes the user's memories and connected accounts, those from up to
// until if it is set.
func (s *Server) deleteUserMemory(d userDeletion, until time.Time) (err error) {
	if d.UserID == "" {
		if err := s.deleteAccountKnowledge(d.TenantID, d.AccountID, until); err != nil {
			return err
		}
		err = s.Store.DeleteMemories(mcpproxy.AccountScope(d.TenantID, d.AccountID), until)
	} else {
		err = s.Store.DeleteMemoryScope(mcpproxy.MemoryScope(d.TenantID, d.AccountID, d.UserID), until)
	}
	if err != nil {
		return fmt.Errorf("memories: %w", err)
	}
	if s.Vault == nil {
		return nil
	}
	if d.UserID == "" {
		err = s.Vault.DeleteUsers(mcpproxy.AccountScope(d.TenantID, d.AccountID), until)
	} else {
		err = s.Vault.DeleteUser(mcpproxy.ScopedEndUser(d.TenantID, d.AccountID, d.UserID), until)
	}
	if err != nil {
		return fmt.Errorf("connections: %w", err)
	}
	return nil
}

// deleteUserThreads deletes the user's conversations, those from up to until if it is set.
func (s *Server) deleteUserThreads(ctx context.Context, d userDeletion, until time.Time) (int, error) {
	tenants, err := s.Store.AgentTenants()
	if err != nil {
		return 0, fmt.Errorf("agents: %w", err)
	}
	all, err := s.Store.UserThreads(d.user())
	if err != nil {
		return 0, fmt.Errorf("conversations: %w", err)
	}
	n := 0
	var failed error // the first one; the rest is deleted all the same
	fail := func(err error) {
		if failed == nil {
			failed = err
		}
	}
	// In batches, so that an attempt that runs out of time leaves less for the next one.
	for batch := range slices.Chunk(all, userThreadBatch) {
		var ids []string
		for _, t := range batch {
			tenant, exists := tenants[t.AgentID]
			if !exists || !d.covers(tenant, t.User()) || (!until.IsZero() && t.CreatedAt.After(until)) {
				continue
			}
			// This also waits for the end of a turn that is still storing its outcome.
			tctx, cancel := context.WithTimeout(ctx, threadFilesWait)
			err := s.deleteThreadFiles(tctx, t.ID)
			cancel()
			if err != nil {
				fail(fmt.Errorf("files of thread %s: %w", t.ID, err))
				continue
			}
			ids = append(ids, t.ID)
		}
		if s.Channels != nil {
			if err := s.Channels.ForgetThreads(ids); err != nil {
				fail(fmt.Errorf("channel conversations: %w", err))
				continue
			}
		}
		if err := s.Store.DeleteThreads(ids); err != nil {
			fail(fmt.Errorf("conversations: %w", err))
			continue
		}
		n += len(ids)
	}
	return n, failed
}

// userThreadBatch is how many of a user's conversations are deleted together.
const userThreadBatch = 100

// threadFilesWait is how long the deletion of a user waits for one conversation before it
// goes on with the others. It is a variable for tests.
var threadFilesWait = 45 * time.Second

// threadGone reports whether a conversation was deleted or is being deleted with its user.
func (s *Server) threadGone(id string) (bool, error) {
	tr, ok := s.Store.GetThread(id)
	if !ok {
		return true, nil
	}
	rec, ok := s.Store.GetAgent(tr.AgentID)
	if !ok {
		return true, nil
	}
	return s.userGone(agentTenant(rec), tr.User(), time.Now())
}

// sweepAfter is how long after a deletion requests that were past their checks may still
// have stored something.
const sweepAfter = 2 * time.Minute

// finishUserDeletions goes on with deletions that were interrupted, deletes what came in
// late, and drops the marks once no token from before can be valid.
func (s *Server) finishUserDeletions(ctx context.Context) {
	p := s.Governance.SharedState()
	all, err := p.ListState(enterprise.StateUserDeletion)
	if err != nil {
		log.Printf("deletions: listing those of users: %v", err)
		return
	}
	for _, raw := range all {
		var d userDeletion
		if json.Unmarshal(raw, &d) != nil {
			continue
		}
		func() {
			ctx, cancel := context.WithTimeout(ctx, agentDataTimeout)
			defer cancel()
			var err error
			switch {
			case d.DoneAt == nil:
				_, err = s.deleteUser(ctx, d.TenantID, d.user(), nil)
			case !d.Swept && time.Since(*d.DoneAt) > sweepAfter:
				err = s.sweepUser(ctx, d)
			case d.Swept && time.Since(*d.DoneAt) > endUserTokenLife+deletionRetry:
				err = s.ifUnchanged(ctx, d, func() error {
					return p.DeleteState(enterprise.StateUserDeletion, userKey(d.TenantID, d.user()))
				})
			}
			if err != nil {
				log.Printf("deletions: data of a user of %s, to be tried again: %v", d.TenantID, err)
			}
		}()
	}
}

// ifUnchanged calls f, unless the user is being or was deleted once more since d.
func (s *Server) ifUnchanged(ctx context.Context, d userDeletion, f func() error) error {
	unlock, err := s.lockDeletion(ctx, "user:"+userKey(d.TenantID, d.user()))
	if err != nil {
		return err
	}
	defer unlock()
	now, found, err := s.userDeletion(userKey(d.TenantID, d.user()))
	if err != nil || !found || now.DoneAt == nil || !now.DoneAt.Equal(*d.DoneAt) {
		return err
	}
	return f()
}

// sweepUser deletes what requests that were past their checks stored too late.
func (s *Server) sweepUser(ctx context.Context, d userDeletion) error {
	return s.ifUnchanged(ctx, d, func() error { return s.sweepUserLocked(ctx, d) })
}

func (s *Server) sweepUserLocked(ctx context.Context, d userDeletion) error {
	// Schedules first, which would start more.
	if err := s.deleteUserJobs(d, *d.DoneAt); err != nil {
		return err
	}
	if _, err := s.deleteUserThreads(ctx, d, *d.DoneAt); err != nil {
		return err
	}
	if err := s.deleteUserMemory(d, *d.DoneAt); err != nil {
		return err
	}
	late := func(rec *RunRecord) bool {
		return d.covers(rec.TenantID, rec.user()) && !rec.CreatedAt.After(*d.DoneAt)
	}
	for _, rec := range s.listRuns() {
		if !late(&rec) {
			continue
		}
		if p := s.runPersistence(); p != nil {
			if err := p.DeleteState(enterprise.StateRun, rec.ID); err != nil {
				return err
			}
		}
	}
	s.dropRuns(late)
	d.Swept = true
	return s.saveUserDeletion(d)
}
