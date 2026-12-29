package enterprise

// Connected apps: MCP clients a person let act for them in one workspace.
//
// A connection is one stored record. Its tokens carry the record's id and are kept only
// as hashes, so deleting the record ends every token of the connection at once, on every
// instance. The person's role isn't stored: it is looked up on each call.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

// State kinds of connected apps.
const (
	StateConnectedApp = "connected_app"
	StateAppCode      = "connected_app_code"
)

// Permissions a person can give a connected app. None of them raises the person's role.
const (
	AppPermissionRead  = "read"
	AppPermissionBuild = "build"
	// AppPermissionPublish covers what reaches other people: putting a version in prod.
	AppPermissionPublish = "publish"
)

const (
	AppAccessTokenTTL = time.Hour
	// AppIdleTTL is how long a connection lasts without being used.
	AppIdleTTL = 30 * 24 * time.Hour

	appCodeTTL = 2 * time.Minute
	// appRefreshRetry is how long a used refresh token still answers, with the same
	// successor, for clients that lost the first answer or refresh twice at once.
	appRefreshRetry = time.Minute

	appAccessPrefix  = "yaaf_at_"
	appRefreshPrefix = "yaaf_rt_"
	appCodePrefix    = "yaaf_ac_"

	maxLiveAccessTokens = 8
	maxRetiredRefresh   = 32
	appUseInterval      = 5 * time.Minute
)

// ErrAppGrant means a code or token is unknown, used, expired or revoked.
var ErrAppGrant = errors.New("this connection has expired or was removed; connect the app again")

// ConnectedApp is a connection as people see it.
type ConnectedApp struct {
	ID       string `json:"id"`
	TenantID string `json:"tenantId"`
	// ClientID is the URL of the app's client metadata document. Its host is the only
	// part of an app's identity that was checked; Name is what the app calls itself.
	ClientID    string    `json:"clientId"`
	Name        string    `json:"name"`
	RedirectURI string    `json:"redirectUri"`
	Permissions []string  `json:"permissions"`
	Email       string    `json:"email"`
	CreatedAt   time.Time `json:"createdAt"`
	LastUsedAt  time.Time `json:"lastUsedAt"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

// Can reports whether the person gave the app permission.
func (a ConnectedApp) Can(permission string) bool { return slices.Contains(a.Permissions, permission) }

type appAccessToken struct {
	Hash      string    `json:"hash"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type retiredRefresh struct {
	Hash string    `json:"hash"`
	At   time.Time `json:"at"`
}

// storedApp is a ConnectedApp with what authenticates it.
type storedApp struct {
	ConnectedApp
	Subject string `json:"subject"`
	SSOOrg  string `json:"ssoOrg,omitempty"`
	SSORev  string `json:"ssoRev,omitempty"`

	CodeHash string           `json:"codeHash"`
	Access   []appAccessToken `json:"access"`
	Refresh  string           `json:"refresh"`
	Retired  []retiredRefresh `json:"retired,omitempty"`
	// RotationKey derives each refresh token from the one before, so that a retry gets
	// the same answer without the token being stored.
	RotationKey string `json:"rotationKey"`
}

// AppCode is what an authorization code was issued for.
type AppCode struct {
	App       ConnectedApp `json:"app"`
	Hash      string       `json:"hash"`
	Subject   string       `json:"subject"`
	SSOOrg    string       `json:"ssoOrg,omitempty"`
	SSORev    string       `json:"ssoRev,omitempty"`
	Challenge string       `json:"challenge"` // PKCE, S256
	ExpiresAt time.Time    `json:"expiresAt"`
}

// AppTokens is a successful token response.
type AppTokens struct {
	Access, Refresh string
	App             ConnectedApp
}

func (a *storedApp) principal() Principal {
	host := ""
	if u, err := url.Parse(a.ClientID); err == nil {
		host = u.Host
	}
	return Principal{TenantID: a.TenantID, Subject: a.Subject, Email: a.Email, SSOOrg: a.SSOOrg, SSORev: a.SSORev, App: a.Name, AppID: a.ID, AppHost: host}
}

func (g *Governance) appStore() Persistence {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.appStoreLocked()
}

func (g *Governance) appStoreLocked() Persistence {
	if g.persist != nil {
		return g.persist
	}
	return g.appMemory
}

func hashAppSecret(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func sameHash(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// appIDOf returns the connection a code or token names: <prefix><id>.<secret>.
func appIDOf(prefix, tok string) (string, bool) {
	rest, ok := strings.CutPrefix(tok, prefix)
	if !ok {
		return "", false
	}
	id, secret, ok := strings.Cut(rest, ".")
	return id, ok && strings.HasPrefix(id, "app_") && len(id) < 64 && secret != ""
}

// IsAppToken reports whether tok looks like a connected app's access token.
func IsAppToken(tok string) bool { return strings.HasPrefix(tok, appAccessPrefix) }

// appRole is the role the person behind a connection holds now, if they still have
// access to its workspace the way they signed in.
func (g *Governance) appRole(p Principal) (Role, bool) {
	role, ok := g.knownAppRole(p)
	if !ok && g.reloadSoon() { // they may have just signed up on another instance
		role, ok = g.knownAppRole(p)
	}
	return role, ok
}

// reloadSoon reloads the shared state for a request that this instance would refuse. It
// does so at most once a second, so refused requests can't keep the database busy.
func (g *Governance) reloadSoon() bool {
	now, last := time.Now().UnixNano(), g.reloadedSoonAt.Load()
	return now-last >= int64(time.Second) && g.reloadedSoonAt.CompareAndSwap(last, now) && g.Reload() == nil
}

func (g *Governance) knownAppRole(p Principal) (Role, bool) {
	if !g.orgSessionValid(&Session{Principal: p, Email: p.Email}) {
		return "", false
	}
	return g.RoleInTenant(p.TenantID, p)
}

// IssueAppCode records that p, signed in to Studio, let app act for them in app.TenantID,
// and returns the code the app exchanges for tokens.
func (g *Governance) IssueAppCode(p Principal, app ConnectedApp, challenge string) (string, error) {
	p.TenantID = app.TenantID
	if _, ok := g.appRole(p); !ok {
		return "", errors.New("you don't have access to this workspace")
	}
	app.ID = newGovID("app") + randomToken(8)
	app.Email = p.Email
	code := appCodePrefix + app.ID + "." + randomToken(24)
	b, err := json.Marshal(AppCode{
		App: app, Hash: hashAppSecret(code), Subject: p.Subject, SSOOrg: p.SSOOrg, SSORev: p.SSORev,
		Challenge: challenge, ExpiresAt: time.Now().Add(appCodeTTL),
	})
	if err != nil {
		return "", err
	}
	store := g.appStore()
	g.pruneApps(store)
	return code, store.SaveState(StateAppCode, app.ID, b)
}

// RedeemAppCode exchanges a code for tokens. A code works once: using it again ends the
// connection it opened, because someone else has seen it.
func (g *Governance) RedeemAppCode(code string, check func(AppCode) error) (AppTokens, error) {
	id, ok := appIDOf(appCodePrefix, code)
	if !ok {
		return AppTokens{}, ErrAppGrant
	}
	store := g.appStore()
	raw, found, err := store.GetState(StateAppCode, id)
	if err != nil {
		return AppTokens{}, err
	}
	if !found {
		if a, _, err := g.loadApp(store, id); err == nil && sameHash(a.CodeHash, hashAppSecret(code)) {
			g.RevokeConnectedApp(id)
		}
		return AppTokens{}, ErrAppGrant
	}
	var c AppCode
	if json.Unmarshal(raw, &c) != nil || !sameHash(c.Hash, hashAppSecret(code)) {
		return AppTokens{}, ErrAppGrant
	}
	if won, err := store.TakeState(StateAppCode, id); err != nil {
		return AppTokens{}, err
	} else if !won {
		return AppTokens{}, ErrAppGrant
	}
	if time.Now().After(c.ExpiresAt) {
		return AppTokens{}, ErrAppGrant
	}
	if err := check(c); err != nil {
		return AppTokens{}, err
	}
	now := time.Now().UTC()
	a := storedApp{ConnectedApp: c.App, Subject: c.Subject, SSOOrg: c.SSOOrg, SSORev: c.SSORev, CodeHash: c.Hash, RotationKey: randomToken(32)}
	a.CreatedAt, a.LastUsedAt, a.ExpiresAt = now, now, now.Add(AppIdleTTL)
	if _, ok := g.appRole(a.principal()); !ok {
		return AppTokens{}, ErrAppGrant
	}
	refresh := appRefreshPrefix + a.ID + "." + randomToken(32)
	a.Refresh = hashAppSecret(refresh)
	access := a.newAccess(now)
	b, err := json.Marshal(a)
	if err != nil {
		return AppTokens{}, err
	}
	if err := store.SaveState(StateConnectedApp, a.ID, b); err != nil {
		return AppTokens{}, err
	}
	return AppTokens{Access: access, Refresh: refresh, App: a.ConnectedApp}, nil
}

// newAccess adds an access token, dropping expired ones and the oldest beyond the limit.
func (a *storedApp) newAccess(now time.Time) string {
	tok := appAccessPrefix + a.ID + "." + randomToken(32)
	a.Access = slices.DeleteFunc(a.Access, func(t appAccessToken) bool { return now.After(t.ExpiresAt) })
	a.Access = append(a.Access, appAccessToken{Hash: hashAppSecret(tok), ExpiresAt: now.Add(AppAccessTokenTTL)})
	if over := len(a.Access) - maxLiveAccessTokens; over > 0 {
		a.Access = a.Access[over:]
	}
	return tok
}

// RefreshApp exchanges a refresh token for new tokens. Each refresh token works once,
// apart from quick retries: a used one coming back later ends the connection.
func (g *Governance) RefreshApp(refresh, clientID string) (AppTokens, error) {
	id, ok := appIDOf(appRefreshPrefix, refresh)
	if !ok {
		return AppTokens{}, ErrAppGrant
	}
	store := g.appStore()
	for range 5 { // another refresh, or a use, may write in between
		a, raw, err := g.loadApp(store, id)
		if err != nil {
			return AppTokens{}, err
		}
		if a.ClientID != clientID {
			return AppTokens{}, ErrAppGrant
		}
		now, hash := time.Now().UTC(), hashAppSecret(refresh)
		mac := hmac.New(sha256.New, []byte(a.RotationKey))
		mac.Write([]byte(refresh))
		next := appRefreshPrefix + a.ID + "." + hex.EncodeToString(mac.Sum(nil))
		if !sameHash(hash, a.Refresh) {
			i := slices.IndexFunc(a.Retired, func(r retiredRefresh) bool { return sameHash(r.Hash, hash) })
			if i < 0 {
				return AppTokens{}, ErrAppGrant
			}
			if now.Sub(a.Retired[i].At) > appRefreshRetry {
				log.Printf("connected apps: a used refresh token of %s came back; ending the connection", id)
				g.RevokeConnectedApp(id)
				return AppTokens{}, ErrAppGrant
			}
			if !sameHash(hashAppSecret(next), a.Refresh) {
				return AppTokens{}, ErrAppGrant // its successor was used too
			}
		} else {
			a.Retired = append(a.Retired, retiredRefresh{Hash: a.Refresh, At: now})
			if over := len(a.Retired) - maxRetiredRefresh; over > 0 {
				a.Retired = a.Retired[over:]
			}
			a.Refresh = hashAppSecret(next)
		}
		if _, ok := g.appRole(a.principal()); !ok {
			return AppTokens{}, ErrAppGrant
		}
		access := a.newAccess(now)
		a.LastUsedAt, a.ExpiresAt = now, now.Add(AppIdleTTL)
		if saved, err := replaceApp(store, raw, a); err != nil {
			return AppTokens{}, err
		} else if saved {
			return AppTokens{Access: access, Refresh: next, App: a.ConnectedApp}, nil
		}
	}
	return AppTokens{}, errors.New("the connection is busy; try again")
}

// AuthenticateApp resolves an access token to the person it acts for, with the role they
// have in the connection's workspace right now.
func (g *Governance) AuthenticateApp(token string) (Principal, ConnectedApp, error) {
	id, ok := appIDOf(appAccessPrefix, token)
	if !ok {
		return Principal{}, ConnectedApp{}, ErrAppGrant
	}
	store := g.appStore()
	a, raw, err := g.loadApp(store, id)
	if err != nil {
		return Principal{}, ConnectedApp{}, err
	}
	now, hash := time.Now().UTC(), hashAppSecret(token)
	if !slices.ContainsFunc(a.Access, func(t appAccessToken) bool { return sameHash(t.Hash, hash) && now.Before(t.ExpiresAt) }) {
		return Principal{}, ConnectedApp{}, ErrAppGrant
	}
	p := a.principal()
	if p.Role, ok = g.appRole(p); !ok {
		return Principal{}, ConnectedApp{}, ErrAppGrant
	}
	if now.Sub(a.LastUsedAt) > appUseInterval {
		a.LastUsedAt = now
		if _, err := replaceApp(store, raw, a); err != nil { // losing to a refresh is fine
			log.Printf("connected apps: noting use of %s: %v", id, err)
		}
	}
	return p, a.ConnectedApp, nil
}

// loadApp reads a live connection and the bytes it is stored as.
func (g *Governance) loadApp(store Persistence, id string) (storedApp, []byte, error) {
	raw, found, err := store.GetState(StateConnectedApp, id)
	if err != nil {
		return storedApp{}, nil, err
	}
	var a storedApp
	if !found || json.Unmarshal(raw, &a) != nil || time.Now().After(a.ExpiresAt) {
		return storedApp{}, nil, ErrAppGrant
	}
	return a, raw, nil
}

// replaceApp saves a unless its record changed or was deleted since raw was read.
func replaceApp(store Persistence, raw []byte, a storedApp) (bool, error) {
	c, ok := store.(StateCreator)
	if !ok {
		return false, errors.New("the configured storage can't keep connected apps")
	}
	b, err := json.Marshal(a)
	if err != nil {
		return false, err
	}
	return c.ReplaceState(StateConnectedApp, a.ID, raw, b)
}

// ListConnectedApps returns the connections to a workspace, newest first; with an email,
// only that person's.
func (g *Governance) ListConnectedApps(tenantID, email string) ([]ConnectedApp, error) {
	all, err := g.appStore().ListState(StateConnectedApp)
	if err != nil {
		return nil, err
	}
	out := []ConnectedApp{}
	for _, raw := range all {
		var a storedApp
		if json.Unmarshal(raw, &a) != nil || a.TenantID != tenantID || time.Now().After(a.ExpiresAt) || (email != "" && a.Email != email) {
			continue
		}
		out = append(out, a.ConnectedApp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// ConnectedApp returns one connection.
func (g *Governance) ConnectedApp(id string) (ConnectedApp, bool) {
	a, _, err := g.loadApp(g.appStore(), id)
	return a.ConnectedApp, err == nil
}

// RevokeConnectedApp ends a connection and all its tokens.
func (g *Governance) RevokeConnectedApp(id string) error {
	return g.appStore().DeleteState(StateConnectedApp, id)
}

// RevokeAppToken ends the connection an access or refresh token of clientID belongs to.
// It reports the connection it ended, if any.
func (g *Governance) RevokeAppToken(token, clientID string) (ConnectedApp, bool, error) {
	id, ok := appIDOf(appRefreshPrefix, token)
	if !ok {
		if id, ok = appIDOf(appAccessPrefix, token); !ok {
			return ConnectedApp{}, false, nil
		}
	}
	a, _, err := g.loadApp(g.appStore(), id)
	if errors.Is(err, ErrAppGrant) {
		return ConnectedApp{}, false, nil
	}
	if err != nil {
		return ConnectedApp{}, false, err
	}
	hash := hashAppSecret(token)
	known := sameHash(a.Refresh, hash) || slices.ContainsFunc(a.Access, func(t appAccessToken) bool { return sameHash(t.Hash, hash) })
	if !known || a.ClientID != clientID {
		return ConnectedApp{}, false, nil
	}
	return a.ConnectedApp, true, g.RevokeConnectedApp(id)
}

// endAppsLocked ends email's connections to tenantID, and what endDerivedAppsLocked ends.
func (g *Governance) endAppsLocked(tenantID, email string) {
	g.endAppsWhereLocked(func(a storedApp) bool { return a.TenantID == tenantID && a.Email == email })
	g.endDerivedAppsLocked(tenantID, email)
}

// endDerivedAppsLocked ends email's connections to the other workspaces of an organization
// that they could open only as an admin of tenantID, its first workspace, and no longer
// are. Giving the access back later doesn't bring the connections back.
func (g *Governance) endDerivedAppsLocked(tenantID, email string) {
	g.endAppsWhereLocked(func(a storedApp) bool {
		if a.Email != email || a.TenantID == tenantID || g.primaryWorkspaceLocked(a.TenantID) != tenantID {
			return false
		}
		_, still := g.roleInTenantLocked(a.TenantID, email)
		return !still
	})
}

func (g *Governance) endAppsWhereLocked(match func(storedApp) bool) {
	store := g.appStoreLocked()
	all, err := store.ListState(StateConnectedApp)
	if err != nil {
		log.Printf("connected apps: listing: %v", err)
		return
	}
	for id, raw := range all {
		var a storedApp
		if json.Unmarshal(raw, &a) == nil && match(a) {
			if err := store.DeleteState(StateConnectedApp, id); err != nil {
				log.Printf("connected apps: ending %s: %v", id, err)
			}
		}
	}
}

// deleteApps ends every connection to a workspace that is being deleted.
func (g *Governance) deleteApps(tenant string) error {
	store := g.appStore()
	if err := DeleteStateWhere(store, StateConnectedApp, "tenantId", tenant); err != nil {
		return err
	}
	return deleteAppCodes(store, func(c AppCode) bool { return c.App.TenantID == tenant })
}

func deleteAppCodes(store Persistence, match func(AppCode) bool) error {
	codes, err := store.ListState(StateAppCode)
	if err != nil {
		return err
	}
	for id, raw := range codes {
		var c AppCode
		if json.Unmarshal(raw, &c) != nil || match(c) {
			if err := store.DeleteState(StateAppCode, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// pruneApps drops expired codes and connections.
func (g *Governance) pruneApps(store Persistence) {
	now := time.Now()
	if err := deleteAppCodes(store, func(c AppCode) bool { return now.After(c.ExpiresAt) }); err != nil {
		log.Printf("connected apps: pruning codes: %v", err)
	}
	all, err := store.ListState(StateConnectedApp)
	if err != nil {
		log.Printf("connected apps: pruning: %v", err)
		return
	}
	for id, raw := range all {
		var a storedApp
		if json.Unmarshal(raw, &a) == nil && now.After(a.ExpiresAt) {
			_ = store.DeleteState(StateConnectedApp, id)
		}
	}
}

type appPrincipalKey struct{}

// WithAppPrincipal returns a context whose requests act as p, which the caller has
// authenticated. MCP tools use it to call the API's own handlers.
func WithAppPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, appPrincipalKey{}, p)
}

func appPrincipal(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(appPrincipalKey{}).(Principal)
	return p, ok
}
