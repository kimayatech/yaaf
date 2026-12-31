package vault

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

// EnvelopeCipher abstracts symmetric / Cloud KMS envelope encryption at rest.
type EnvelopeCipher interface {
	Encrypt(plaintext []byte) ([]byte, error)
	Decrypt(ciphertext []byte) ([]byte, error)
}

// ProviderConfig defines an OAuth2 provider registered in the Control Plane.
type ProviderConfig struct {
	Name         string   `json:"name"`
	ClientID     string   `json:"clientId"`
	ClientSecret string   `json:"clientSecret"`
	AuthURL      string   `json:"authUrl"`
	TokenURL     string   `json:"tokenUrl"`
	Scopes       []string `json:"scopes,omitempty"`
	// TokenAuth is how the client signs in at TokenURL: "" sends its id and secret in
	// the body, TokenAuthBasic in an HTTP Basic header.
	TokenAuth string `json:"tokenAuth,omitempty"`
	// Workspace is the workspace the app belongs to; empty for one of the default
	// workspace, which every workspace may use. Set when read from the vault.
	Workspace string `json:"-"`
}

// TokenAuthBasic is ProviderConfig.TokenAuth for HTTP Basic authentication.
const TokenAuthBasic = "basic"

// TokenRecord is encrypted with AES-256-GCM before storage in the Vault.
type TokenRecord struct {
	AccessToken  string    `json:"accessToken"`
	RefreshToken string    `json:"refreshToken,omitempty"`
	TokenType    string    `json:"tokenType,omitempty"`
	Scopes       []string  `json:"scopes,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt,omitempty"`
	// ClientID, TokenURL and Workspace name the OAuth app that issued the token. Only that
	// app can refresh it. Tokens stored before these existed came from a shared app.
	ClientID  string `json:"clientId,omitempty"`
	TokenURL  string `json:"tokenUrl,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	// SignedInAt is when the account was connected. A refresh keeps it.
	SignedInAt time.Time `json:"signedInAt,omitempty"`
}

// ConnectionSummary is the safe, non-secret metadata returned by APIs and Studio UI.
type ConnectionSummary struct {
	EndUserID   string    `json:"endUserId"`
	Provider    string    `json:"provider"`
	Scopes      []string  `json:"scopes,omitempty"`
	ConnectedAt time.Time `json:"connectedAt"`
}

// WorkspaceSecretSummary is safe metadata for an encrypted workspace secret (never includes value).
type WorkspaceSecretSummary struct {
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type encryptedSecret struct {
	Ciphertext  []byte    `json:"ciphertext"`
	Description string    `json:"description,omitempty"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type encryptedRecord struct {
	Ciphertext  []byte    `json:"ciphertext"`
	Scopes      []string  `json:"scopes,omitempty"`
	ConnectedAt time.Time `json:"connectedAt"`
}

type pendingOAuthState struct {
	State     string
	RunID     string
	EndUserID string
	Provider  string
	Scopes    []string
	CreatedAt time.Time
	// Browser is the SHA-256 of the secret held by the browser that confirmed the sign-in.
	Browser []byte
}

// ErrOtherBrowser means that a sign-in wasn't confirmed in the browser that finishes it.
var ErrOtherBrowser = errors.New("this sign-in wasn't confirmed in this browser")

// Vault provides AES-256-GCM (or Cloud KMS) encrypted end-user OAuth token storage,
// automatic refresh on expiry, optional Postgres persistence, and OAuth2 flow orchestration.
type Vault struct {
	// RefreshGrace is how long another instance gets to save a token it is refreshing,
	// before a refused refresh token ends the connection. Longer than a token request may take.
	RefreshGrace time.Duration

	mu            sync.RWMutex
	masterKey     [32]byte
	customCipher  EnvelopeCipher
	localKeys     *VersionedLocalCipher // boot-time keyring from YAAF_VAULT_KEYS; decrypts local-kms envelopes
	db            *sql.DB
	filePath      string // encrypted single-node persistence (AttachFile)
	publicBaseURL string
	tokens        map[string]encryptedRecord // key: endUserID + "|" + provider
	secrets       map[string]encryptedSecret // key: secretRef name
	pendingStates map[string]pendingOAuthState
	waiters       map[string][]chan struct{} // key: endUserID + "|" + provider
	refreshing    map[string]chan struct{}   // refreshes under way, same key; closed when done
	httpClient    *http.Client               // token endpoints of the default workspace's OAuth apps
	guardedClient *http.Client               // those of other workspaces' apps: public addresses only
	allowPrivate  bool                       // see SetAllowPrivateEndpoints
	devKey        bool                       // encrypting with the built-in development key

	// DeletedSince, if set, reports whether an end user's data was deleted at or after a
	// time. A sign-in or refresh from before that must not store a token any more. Set it
	// before use.
	DeletedSince func(scopedUser string, since time.Time) (bool, error)
}

// devMasterSecret is the well-known key used when no secret is configured.
const devMasterSecret = "yaaf-dev-vault-key-change-in-prod"

func New(masterSecret, publicBaseURL string) *Vault {
	devKey := masterSecret == "" || masterSecret == devMasterSecret
	if masterSecret == "" {
		masterSecret = devMasterSecret
	}
	key := sha256.Sum256([]byte(masterSecret))
	return &Vault{
		devKey:        devKey,
		masterKey:     key,
		publicBaseURL: strings.TrimRight(publicBaseURL, "/"),
		tokens:        make(map[string]encryptedRecord),
		secrets:       make(map[string]encryptedSecret),
		pendingStates: make(map[string]pendingOAuthState),
		waiters:       make(map[string][]chan struct{}),
		refreshing:    make(map[string]chan struct{}),
		httpClient:    &http.Client{Timeout: tokenTimeout},
		RefreshGrace:  tokenTimeout + 2*time.Second,
		guardedClient: newProviderClient(),
	}
}

func (v *Vault) SetPublicBaseURL(u string) {
	v.mu.Lock()
	v.publicBaseURL = strings.TrimRight(u, "/")
	v.mu.Unlock()
}

func (v *Vault) SetCipher(c EnvelopeCipher) {
	v.mu.Lock()
	v.customCipher = c
	v.mu.Unlock()
}

// UsesDevKey reports whether secrets are encrypted with the public
// development key (no master secret and no KMS cipher configured).
func (v *Vault) UsesDevKey() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.devKey && v.customCipher == nil
}

// AttachPostgres enables durable Postgres persistence on the oauth_connections table
// and hydrates any previously encrypted records into memory.
func (v *Vault) AttachPostgres(db *sql.DB) error {
	v.mu.Lock()
	v.db = db
	v.mu.Unlock()
	rows, err := db.Query(`SELECT end_user_id, provider, ciphertext, updated_at FROM oauth_connections`)
	if err != nil {
		return err
	}
	defer rows.Close()
	v.mu.Lock()
	defer v.mu.Unlock()
	for rows.Next() {
		var uid, prov string
		var ct []byte
		var ts time.Time
		if rows.Scan(&uid, &prov, &ct, &ts) == nil {
			v.tokens[tokenKey(uid, prov)] = encryptedRecord{Ciphertext: ct, ConnectedAt: ts}
		}
	}
	return v.loadSecretsFromPostgresLocked()
}

// TenantSecretName namespaces a user-facing secret name for a tenant.
// The default tenant keeps bare names for backwards compatibility.
const (
	tenantSecretPrefix = "__tenant:"
	tenantSecretSep    = ":secret:"
)

func TenantSecretName(tenantID, name string) string {
	tenantID = strings.TrimSpace(tenantID)
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if tenantID == "" || tenantID == "default" {
		return name
	}
	return tenantSecretPrefix + tenantID + tenantSecretSep + name
}

// StoreWorkspaceSecretForTenant encrypts a user-facing secret scoped to tenantID.
func (v *Vault) StoreWorkspaceSecretForTenant(tenantID, name, value, description string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("secret name is required")
	}
	return v.StoreWorkspaceSecret(TenantSecretName(tenantID, name), value, description)
}

// GetWorkspaceSecretForTenant reads a user-facing secret scoped to tenantID.
func (v *Vault) GetWorkspaceSecretForTenant(ctx context.Context, tenantID, name string) (string, bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false, nil
	}
	return v.GetWorkspaceSecret(ctx, TenantSecretName(tenantID, name))
}

// DeleteWorkspaceSecretForTenant deletes a user-facing secret scoped to tenantID.
func (v *Vault) DeleteWorkspaceSecretForTenant(tenantID, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	return v.DeleteWorkspaceSecret(TenantSecretName(tenantID, name))
}

// ListWorkspaceSecretsForTenant returns safe metadata for a single tenant's user-facing secrets.
func (v *Vault) ListWorkspaceSecretsForTenant(tenantID string) []WorkspaceSecretSummary {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" || tenantID == "default" {
		return v.ListWorkspaceSecrets()
	}
	v.mu.RLock()
	db := v.db
	v.mu.RUnlock()
	if db != nil {
		if err := v.reloadSecretsFromPostgres(db); err != nil {
			log.Printf("vault: listing secrets from postgres, using cached copies: %v", err)
		}
	}
	prefix := tenantSecretPrefix + tenantID + tenantSecretSep
	v.mu.RLock()
	defer v.mu.RUnlock()
	out := make([]WorkspaceSecretSummary, 0)
	for name, rec := range v.secrets {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		out = append(out, WorkspaceSecretSummary{
			Name:        strings.TrimPrefix(name, prefix),
			Description: rec.Description,
			UpdatedAt:   rec.UpdatedAt,
		})
	}
	return out
}

// StoreWorkspaceSecret encrypts a workspace-level secret (e.g. MCP API key or cluster credential)
// using AES-256-GCM / KMS EnvelopeCipher. Plaintext is never returned by ListWorkspaceSecrets.
func (v *Vault) StoreWorkspaceSecret(name, value, description string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("secret name is required")
	}
	if value == "" {
		return fmt.Errorf("secret value is required")
	}
	ct, err := v.encrypt([]byte(value))
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	desc := strings.TrimSpace(description)
	v.mu.RLock()
	db := v.db
	v.mu.RUnlock()
	// Durability order: with Postgres attached it is the system of record
	// (shared by every replica), so it is written first and, once it has
	// accepted the write, the secret is stored: memory takes the new value
	// and a failing local file copy is only logged, since the next read
	// goes to Postgres anyway. Rolling memory back at that point would make
	// this replica disagree with Postgres and every other replica. Without
	// Postgres the file is the only durable copy, so a failed file write
	// reports the secret as not stored and memory is rolled back.
	// DeleteWorkspaceSecret follows the same rule.
	if db != nil {
		if _, err := db.Exec(
			`INSERT INTO workspace_secrets (name, ciphertext, description, updated_at) VALUES ($1, $2, $3, $4)
			 ON CONFLICT (name) DO UPDATE SET ciphertext=EXCLUDED.ciphertext, description=EXCLUDED.description, updated_at=EXCLUDED.updated_at`,
			name, ct, desc, now,
		); err != nil {
			return fmt.Errorf("persist secret: %w", err)
		}
	}
	v.mu.Lock()
	prev, hadPrev := v.secrets[name]
	v.secrets[name] = encryptedSecret{Ciphertext: ct, Description: desc, UpdatedAt: now}
	err = v.persistFileLocked()
	if err != nil && db != nil {
		log.Printf("vault: secret %s stored in postgres; writing the local file copy failed: %v", name, err)
		err = nil
	}
	if err != nil {
		// Reported as not stored, so it must not be live in memory either.
		if hadPrev {
			v.secrets[name] = prev
		} else {
			delete(v.secrets, name)
		}
	}
	v.mu.Unlock()
	if err != nil {
		return fmt.Errorf("persist secret: %w", err)
	}
	return nil
}

// CreateWorkspaceSecret stores a secret only if none with that name exists
// and reports whether it did. With Postgres attached the check and the write
// are one statement (INSERT ... ON CONFLICT DO NOTHING), so two replicas
// racing to create the same name can't both succeed. Durability follows
// StoreWorkspaceSecret.
func (v *Vault) CreateWorkspaceSecret(name, value, description string) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, fmt.Errorf("secret name is required")
	}
	if value == "" {
		return false, fmt.Errorf("secret value is required")
	}
	ct, err := v.encrypt([]byte(value))
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	desc := strings.TrimSpace(description)
	v.mu.RLock()
	db := v.db
	v.mu.RUnlock()
	if db != nil {
		res, err := db.Exec(
			`INSERT INTO workspace_secrets (name, ciphertext, description, updated_at) VALUES ($1, $2, $3, $4)
			 ON CONFLICT (name) DO NOTHING`,
			name, ct, desc, now,
		)
		if err != nil {
			return false, fmt.Errorf("persist secret: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return false, fmt.Errorf("persist secret: %w", err)
		} else if n == 0 {
			return false, nil
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, exists := v.secrets[name]; exists && db == nil {
		return false, nil
	}
	v.secrets[name] = encryptedSecret{Ciphertext: ct, Description: desc, UpdatedAt: now}
	if err := v.persistFileLocked(); err != nil {
		if db != nil {
			log.Printf("vault: secret %s stored in postgres; writing the local file copy failed: %v", name, err)
			return true, nil
		}
		delete(v.secrets, name)
		return false, fmt.Errorf("persist secret: %w", err)
	}
	return true, nil
}

// GetWorkspaceSecret returns a secret's plaintext. With Postgres attached it
// reads through (so changes made on other replicas apply here), and if
// Postgres can't be read it logs and serves the cached copy. Callers that
// authorize with the secret should use GetWorkspaceSecretStrict instead.
func (v *Vault) GetWorkspaceSecret(ctx context.Context, name string) (string, bool, error) {
	return v.getWorkspaceSecret(ctx, name, false)
}

// GetWorkspaceSecretStrict is GetWorkspaceSecret without the cached
// fallback: when Postgres is attached and can't be read it returns the error,
// so a credential revoked on another replica is never accepted from a stale
// cache.
func (v *Vault) GetWorkspaceSecretStrict(ctx context.Context, name string) (string, bool, error) {
	return v.getWorkspaceSecret(ctx, name, true)
}

func (v *Vault) getWorkspaceSecret(ctx context.Context, name string, strict bool) (string, bool, error) {
	name = strings.TrimSpace(name)
	v.mu.RLock()
	rec, ok := v.secrets[name]
	db := v.db
	v.mu.RUnlock()
	if db != nil {
		// Postgres is shared by every replica: read through so a key saved,
		// rotated or deleted on another replica takes effect here too.
		var ct []byte
		var desc string
		var ts time.Time
		err := db.QueryRowContext(ctx, `SELECT ciphertext, description, updated_at FROM workspace_secrets WHERE name=$1`, name).Scan(&ct, &desc, &ts)
		switch {
		case err == sql.ErrNoRows:
			v.mu.Lock()
			delete(v.secrets, name)
			v.mu.Unlock()
			return "", false, nil
		case err == nil:
			rec, ok = encryptedSecret{Ciphertext: ct, Description: desc, UpdatedAt: ts}, true
			v.mu.Lock()
			v.secrets[name] = rec
			v.mu.Unlock()
		default:
			if strict {
				return "", false, fmt.Errorf("read secret %s: %w", name, err)
			}
			log.Printf("vault: reading secret %s from postgres, using cached copy: %v", name, err)
		}
	}
	if !ok {
		return "", false, nil
	}
	plain, err := v.decrypt(rec.Ciphertext)
	if err != nil {
		v.mu.RLock()
		cc := v.customCipher
		v.mu.RUnlock()
		// A key service can be away for a moment. A key that is held here can't.
		if _, local := cc.(*VersionedLocalCipher); cc == nil || local {
			err = fmt.Errorf("%w: %w", ErrWrongKey, err)
		}
		return "", false, err
	}
	return string(plain), true, nil
}

// ErrWrongKey means that a secret was sealed with a key that this server doesn't have.
var ErrWrongKey = errors.New("the secret can't be decrypted with this server's key")

// ListWorkspaceSecrets returns safe metadata (name, description, updatedAt)
// without values. With Postgres attached it reloads from there first, so
// secrets saved or deleted on another replica are listed correctly.
func (v *Vault) ListWorkspaceSecrets() []WorkspaceSecretSummary {
	v.mu.RLock()
	db := v.db
	v.mu.RUnlock()
	if db != nil {
		if err := v.reloadSecretsFromPostgres(db); err != nil {
			log.Printf("vault: listing secrets from postgres, using cached copies: %v", err)
		}
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	out := make([]WorkspaceSecretSummary, 0, len(v.secrets))
	for name, rec := range v.secrets {
		// Skip internal cluster & model-provider credential entries from user-facing secret list.
		if strings.HasPrefix(name, "__") {
			continue
		}
		out = append(out, WorkspaceSecretSummary{
			Name:        name,
			Description: rec.Description,
			UpdatedAt:   rec.UpdatedAt,
		})
	}
	return out
}

// WorkspaceSecretNames lists the stored secrets whose name starts with
// prefix, internal ones included. With Postgres attached it reads from there,
// and returns an error when it can't.
func (v *Vault) WorkspaceSecretNames(prefix string) ([]string, error) {
	v.mu.RLock()
	db := v.db
	v.mu.RUnlock()
	if db != nil {
		if err := v.reloadSecretsFromPostgres(db); err != nil {
			return nil, err
		}
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	var out []string
	for name := range v.secrets {
		if strings.HasPrefix(name, prefix) {
			out = append(out, name)
		}
	}
	return out, nil
}

// PublicBaseURL is the control plane's public address, without a trailing slash.
func (v *Vault) PublicBaseURL() string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.publicBaseURL
}

// DeleteWorkspaceSecret removes a secret and reports whether one was
// deleted. It reports false, and keeps the secret, when the durable delete
// fails, so a caller never believes a credential is gone while it is not.
// Use RemoveWorkspaceSecret to tell "not found" from a failure.
func (v *Vault) DeleteWorkspaceSecret(name string) bool {
	deleted, err := v.RemoveWorkspaceSecret(name)
	if err != nil {
		log.Printf("vault: %v", err)
		return false
	}
	return deleted
}

// RemoveWorkspaceSecret removes a secret, reporting whether one existed, or
// an error (with the secret kept) when the durable delete fails. As in
// StoreWorkspaceSecret, Postgres (when attached) is the system of record and
// the local file only a copy: once Postgres has deleted the row the secret is
// gone, even if rewriting the file fails.
func (v *Vault) RemoveWorkspaceSecret(name string) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, nil
	}
	v.mu.RLock()
	db := v.db
	v.mu.RUnlock()
	deleted := false
	if db != nil {
		res, err := db.Exec(`DELETE FROM workspace_secrets WHERE name=$1`, name)
		if err != nil {
			return false, fmt.Errorf("deleting secret %s from postgres: %w", name, err)
		}
		n, _ := res.RowsAffected()
		deleted = n > 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	prev, ok := v.secrets[name]
	if !ok {
		return deleted, nil
	}
	delete(v.secrets, name)
	if err := v.persistFileLocked(); err != nil {
		if db == nil {
			v.secrets[name] = prev
			return false, fmt.Errorf("persisting delete of %s: %w", name, err)
		}
		log.Printf("vault: secret %s deleted from postgres; rewriting the local file copy failed: %v", name, err)
	}
	// Another instance may have deleted the row first and left our copy behind.
	return deleted || db == nil, nil
}

// PurgeTenant deletes everything stored for a customer workspace: its secrets, model
// provider keys, cluster credentials, trace export settings, and its end users' connections. It stops at the
// first failure, and is safe to run again.
func (v *Vault) PurgeTenant(tenantID string) error {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" || tenantID == "default" || strings.Contains(tenantID, ":") {
		return fmt.Errorf("cannot purge workspace %q", tenantID)
	}
	for _, prefix := range []string{tenantSecretPrefix + tenantID + ":", "__llm:" + tenantID + ":", "__cluster:" + tenantID + ":", "__otel:" + tenantID + ":"} {
		names, err := v.WorkspaceSecretNames(prefix)
		if err != nil {
			return err
		}
		for _, name := range names {
			if _, err := v.RemoveWorkspaceSecret(name); err != nil {
				return err
			}
		}
	}

	return v.DeleteUsers("tenant:"+tenantID+":", time.Time{})
}

// DeleteUser deletes an end user's connections, those made up to until if it is set. scoped
// is an mcpproxy.ScopedEndUser.
func (v *Vault) DeleteUser(scoped string, until time.Time) error {
	return v.deleteUsers(scoped, false, until)
}

// DeleteUsers is DeleteUser for all end users whose scoped id starts with prefix.
func (v *Vault) DeleteUsers(prefix string, until time.Time) error {
	return v.deleteUsers(prefix, true, until)
}

func (v *Vault) deleteUsers(id string, prefix bool, until time.Time) error {
	if id == "" {
		return errors.New("name an end user")
	}
	match := func(user string, at time.Time) bool {
		return (user == id || (prefix && strings.HasPrefix(user, id))) && (until.IsZero() || !at.After(until))
	}
	if err := v.purgeStates(match); err != nil {
		return fmt.Errorf("deleting pending sign-ins: %w", err)
	}
	v.mu.RLock()
	db := v.db
	v.mu.RUnlock()
	if db != nil {
		if _, err := db.Exec(`DELETE FROM oauth_connections WHERE (end_user_id = $1::text OR ($2 AND left(end_user_id, length($1::text)) = $1::text))
			AND ($3::timestamptz IS NULL OR updated_at <= $3)`, id, prefix, sql.NullTime{Time: until, Valid: !until.IsZero()}); err != nil {
			return fmt.Errorf("deleting connections: %w", err)
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	removed := map[string]encryptedRecord{}
	for k, rec := range v.tokens {
		if match(k[:max(strings.LastIndex(k, "|"), 0)], rec.ConnectedAt) { // see tokenKey
			removed[k] = rec
			delete(v.tokens, k)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	if err := v.persistFileLocked(); err != nil {
		if db == nil {
			for k, rec := range removed {
				v.tokens[k] = rec
			}
			return fmt.Errorf("persisting deleted connections: %w", err)
		}
		log.Printf("vault: connections deleted from postgres; rewriting the local file copy failed: %v", err)
	}
	return nil
}

var errUserDeleted = errors.New("this user's data was deleted; connect again")

// storeTokenFrom is StoreToken for a token that was asked for at since, unless the user's
// data was deleted in the meantime.
func (v *Vault) storeTokenFrom(since time.Time, endUserID, provider string, rec TokenRecord) error {
	_, err := v.storeTokenWith(since, endUserID, provider, func() (bool, error) {
		return true, v.StoreToken(endUserID, provider, rec)
	})
	return err
}

// storeTokenWith stores a token with store, unless its user was deleted since `since`.
// stored is what store reported: false if it found nothing to store into.
func (v *Vault) storeTokenWith(since time.Time, endUserID, provider string, store func() (bool, error)) (stored bool, err error) {
	deleted := func() (bool, error) {
		if v.DeletedSince == nil {
			return false, nil
		}
		return v.DeletedSince(endUserID, since)
	}
	if gone, err := deleted(); err != nil {
		// Go on: the provider may take the old refresh token only once, so without the new
		// one the connection would be lost. It is asked again below.
		log.Printf("vault: was the user of a new token deleted: %v", err)
	} else if gone {
		return false, errUserDeleted
	}
	if stored, err = store(); err != nil || !stored {
		return stored, err
	}
	// A deletion that began after the first look may have been past the connections already.
	gone, err := deleted()
	if err != nil {
		log.Printf("vault: was the user of a new connection deleted: %v", err)
	}
	if !gone {
		return true, nil
	}
	if err := v.DeleteConnection(endUserID, provider); err != nil {
		log.Printf("vault: removing a deleted user's connection: %v", err)
	}
	return false, errUserDeleted
}

// StoreToken encrypts the token record with AES-256-GCM/KMS, persists to Postgres if attached,
// and notifies any paused agent runs.
func (v *Vault) StoreToken(endUserID, provider string, rec TokenRecord) error {
	plain, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	ct, err := v.encrypt(plain)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	k := tokenKey(endUserID, provider)
	if db := v.database(); db != nil {
		// Read back from Postgres on every use, so it must have the connection.
		if _, err := db.Exec(
			`INSERT INTO oauth_connections (end_user_id, provider, ciphertext, updated_at)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (end_user_id, provider) DO UPDATE SET ciphertext=EXCLUDED.ciphertext, updated_at=EXCLUDED.updated_at`,
			endUserID, provider, ct, now,
		); err != nil {
			return fmt.Errorf("persist connection: %w", err)
		}
	}
	v.mu.Lock()
	v.tokens[k] = encryptedRecord{
		Ciphertext:  ct,
		Scopes:      rec.Scopes,
		ConnectedAt: now,
	}
	if err := v.persistFileLocked(); err != nil {
		log.Printf("vault: persisting connection: %v", err)
	}
	v.mu.Unlock()
	v.wakeWaiters(k)
	return nil
}

// GetAccessToken implements mcpproxy.AuthBroker and automatically refreshes expired tokens
// using the stored encrypted refresh_token when available. It reports false when the user
// has to connect, or connect again.
func (v *Vault) GetAccessToken(ctx context.Context, endUserID, provider string) (string, bool, error) {
	for ctx.Err() == nil {
		enc, ok, err := v.connection(ctx, endUserID, provider)
		if err != nil || !ok {
			return "", false, err
		}
		plain, err := v.decrypt(enc.Ciphertext)
		if err != nil {
			return "", false, err
		}
		var rec TokenRecord
		if err := json.Unmarshal(plain, &rec); err != nil {
			return "", false, err
		}
		prov, hasProv, err := v.provider(ctx, endUserID, provider)
		if err != nil {
			return "", false, err
		}

		if rec.Workspace != prov.Workspace || (hasProv && !rec.issuedBy(prov)) {
			// Another app issued this token, so the user has to connect to the current one.
			if replaced, err := v.endConnection(ctx, endUserID, provider, enc); err != nil || !replaced {
				return "", false, err
			}
			continue
		}
		// Refresh within 60s of expiry.
		if rec.ExpiresAt.IsZero() || time.Now().UTC().Before(rec.ExpiresAt.Add(-60*time.Second)) || rec.RefreshToken == "" || !hasProv {
			return rec.AccessToken, true, nil
		}
		tok, replaced, err := v.refreshConnection(ctx, endUserID, provider, enc, rec, prov)
		if err != nil {
			return "", false, fmt.Errorf("oauth refresh failed for %s: %w", provider, err)
		}
		if !replaced {
			return tok, tok != "", nil
		}
	}
	return "", false, ctx.Err()
}

// ErrNotConnected is a workspace that has no connected account at a provider, or whose
// connection has ended: an admin has to connect it (again).
var ErrNotConnected = errors.New("the workspace's account is not connected")

// ConnectionAccessToken returns an access token of the account that an admin connected
// for a workspace at an OAuth provider, and when it expires (zero if the provider didn't
// say). A token close to its expiry is refreshed first. The error is ErrNotConnected when
// there is nothing to use.
func (v *Vault) ConnectionAccessToken(ctx context.Context, tenant, provider string) (string, time.Time, error) {
	owner := mcpproxy.WorkspaceConnection(tenant)
	tok, ok, err := v.GetAccessToken(ctx, owner, provider)
	if err != nil {
		return "", time.Time{}, err
	}
	if !ok {
		return "", time.Time{}, ErrNotConnected
	}
	var rec TokenRecord
	if enc, found, err := v.connection(ctx, owner, provider); err == nil && found {
		if plain, err := v.decrypt(enc.Ciphertext); err == nil {
			_ = json.Unmarshal(plain, &rec)
		}
	}
	if rec.AccessToken != tok {
		return tok, time.Time{}, nil // replaced meanwhile: its expiry isn't this token's
	}
	return tok, rec.ExpiresAt, nil
}

// issuedBy reports whether prov is the app that issued the token. Tokens stored before
// this was recorded are taken to be.
func (r TokenRecord) issuedBy(prov ProviderConfig) bool {
	return (r.ClientID == "" || r.ClientID == prov.ClientID) && (r.TokenURL == "" || r.TokenURL == prov.TokenURL)
}

// refreshConnection refreshes a connection last read as enc and rec, and returns its new
// token, or "" if the grant has ended. replaced reports that the connection isn't enc
// anymore and has to be read again.
func (v *Vault) refreshConnection(ctx context.Context, endUserID, provider string, enc encryptedRecord, rec TokenRecord, prov ProviderConfig) (tok string, replaced bool, err error) {
	// Providers may accept a refresh token only once, so calls on this instance take turns.
	unlock, err := v.lockRefresh(ctx, tokenKey(endUserID, provider))
	if err != nil {
		return "", false, err
	}
	defer unlock()
	changed := func() (bool, error) {
		cur, ok, err := v.connection(ctx, endUserID, provider)
		return err == nil && (!ok || !bytes.Equal(cur.Ciphertext, enc.Ciphertext)), err
	}
	if replaced, err := changed(); err != nil || replaced {
		return "", replaced, err
	}

	// Finish even if the turn is cancelled: the old refresh token may be used up by now.
	refreshed, err := v.refreshToken(context.WithoutCancel(ctx), prov, rec)
	if err == nil {
		stored, err := v.storeTokenWith(enc.ConnectedAt, endUserID, provider, func() (bool, error) {
			return v.replaceToken(enc, rec.RefreshToken, endUserID, provider, refreshed)
		})
		if err != nil {
			return "", false, err
		}
		if !stored {
			return "", true, nil // disconnected or connected anew meanwhile: read it again
		}
		v.wakeWaiters(tokenKey(endUserID, provider))
		return refreshed.AccessToken, false, nil
	}
	if !errors.Is(err, errGrantEnded) {
		return "", false, err
	}
	if v.database() != nil {
		// Another instance may have just used the refresh token, and be about to save its
		// new one.
		for deadline := time.Now().Add(v.RefreshGrace); time.Now().Before(deadline); {
			if replaced, err := changed(); err != nil || replaced {
				return "", replaced, err
			}
			select {
			case <-ctx.Done():
				return "", false, ctx.Err()
			case <-time.After(min(v.RefreshGrace/10, 500*time.Millisecond)):
			}
		}
	}
	replaced, err = v.endConnection(ctx, endUserID, provider, enc)
	return "", replaced, err
}

// lockRefresh waits for its turn to refresh the connection with the given key.
func (v *Vault) lockRefresh(ctx context.Context, key string) (unlock func(), err error) {
	for {
		v.mu.Lock()
		busy := v.refreshing[key]
		if busy == nil {
			done := make(chan struct{})
			v.refreshing[key] = done
			v.mu.Unlock()
			return func() {
				v.mu.Lock()
				delete(v.refreshing, key)
				v.mu.Unlock()
				close(done)
			}, nil
		}
		v.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// endConnection removes a connection that no longer works, so that the user is asked to
// connect again. It keeps, and reports, one that has replaced dead since.
func (v *Vault) endConnection(ctx context.Context, endUserID, provider string, dead encryptedRecord) (replaced bool, err error) {
	if db := v.database(); db != nil {
		res, err := db.ExecContext(ctx, `DELETE FROM oauth_connections WHERE end_user_id=$1 AND provider=$2 AND ciphertext=$3`, endUserID, provider, dead.Ciphertext)
		if err != nil {
			return false, fmt.Errorf("removing an ended connection: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return true, nil
		}
	}
	k := tokenKey(endUserID, provider)
	v.mu.Lock()
	defer v.mu.Unlock()
	if cur, ok := v.tokens[k]; ok && !bytes.Equal(cur.Ciphertext, dead.Ciphertext) {
		return true, nil
	}
	delete(v.tokens, k)
	if err := v.persistFileLocked(); err != nil {
		log.Printf("vault: persisting connection delete: %v", err)
	}
	return false, nil
}

func (v *Vault) refreshToken(ctx context.Context, prov ProviderConfig, cur TokenRecord) (TokenRecord, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", cur.RefreshToken)

	body, status, err := v.postToken(ctx, prov, form)
	if err != nil {
		return TokenRecord{}, err
	}
	// Some providers report an error with status 200.
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	switch e.Error {
	case "invalid_grant", "bad_refresh_token", "invalid_refresh_token", "token_revoked": // the last three are GitHub's and Slack's
		return TokenRecord{}, errGrantEnded
	}
	if status >= 300 || e.Error != "" {
		return TokenRecord{}, fmt.Errorf("refresh endpoint returned %d: %s", status, string(body))
	}
	var tr struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return TokenRecord{}, err
	}
	if tr.AccessToken == "" {
		return TokenRecord{}, fmt.Errorf("empty refreshed access_token")
	}
	next := cur
	next.ClientID, next.TokenURL = prov.ClientID, prov.TokenURL
	next.AccessToken = tr.AccessToken
	if tr.RefreshToken != "" {
		next.RefreshToken = tr.RefreshToken
	}
	if tr.TokenType != "" {
		next.TokenType = tr.TokenType
	}
	if tr.ExpiresIn > 0 {
		next.ExpiresAt = time.Now().UTC().Add(time.Duration(tr.ExpiresIn) * time.Second)
	} else {
		next.ExpiresAt = time.Now().UTC().Add(1 * time.Hour)
	}
	return next, nil
}

// BeginConnectAuth implements mcpproxy.AuthBroker: creates a signed OAuth start URL
// and returns a channel that closes as soon as the user finishes OAuth consent.
func (v *Vault) BeginConnectAuth(ctx context.Context, runID, endUserID, provider string, scopes []string) (string, <-chan struct{}, error) {
	if _, ok, err := v.provider(ctx, endUserID, provider); err != nil {
		return "", nil, err
	} else if !ok {
		return "", nil, fmt.Errorf("oauth provider %q is not registered: an admin adds it in Studio under Integrations", provider)
	}
	state := randomHex(16)
	if err := v.saveState(pendingOAuthState{
		State:     state,
		RunID:     runID,
		EndUserID: endUserID,
		Provider:  provider,
		Scopes:    scopes,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		return "", nil, fmt.Errorf("saving the sign-in: %w", err)
	}
	k := tokenKey(endUserID, provider)
	ch := make(chan struct{})
	v.mu.Lock()
	v.waiters[k] = append(v.waiters[k], ch)
	base, shared := v.publicBaseURL, v.db != nil
	v.mu.Unlock()
	if _, ok, err := v.connection(ctx, endUserID, provider); err == nil && ok {
		v.wakeWaiters(k) // connected since the caller looked
	} else if shared {
		go v.awaitConnection(ctx, endUserID, provider, ch)
	}

	connectURL := fmt.Sprintf("%s/v1/oauth/start?state=%s", base, url.QueryEscape(state))
	return connectURL, ch, nil
}

// SignIn is what to tell a person before they connect an account.
type SignIn struct {
	Provider  string
	EndUserID string // scoped
	// Workspace and Host are set when a workspace chose the sign-in page and it isn't that
	// of a provider yaaf knows: who chose it, and where it is.
	Workspace string
	Host      string
}

// signInProvider returns the OAuth app of a pending sign-in.
func (v *Vault) signInProvider(ctx context.Context, st pendingOAuthState) (ProviderConfig, error) {
	prov, ok, err := v.provider(ctx, st.EndUserID, st.Provider)
	if err == nil && !ok {
		err = fmt.Errorf("unknown oauth provider %q", st.Provider)
	}
	return prov, err
}

// PendingSignIn describes a sign-in that hasn't finished.
func (v *Vault) PendingSignIn(ctx context.Context, state string) (SignIn, error) {
	st, err := v.loadState(ctx, state)
	if err != nil {
		return SignIn{}, err
	}
	prov, err := v.signInProvider(ctx, st)
	if err != nil {
		return SignIn{}, err
	}
	in := SignIn{Provider: st.Provider, EndUserID: st.EndUserID}
	if prov.Workspace != "" && !knownAuthURL(prov.AuthURL) {
		in.Workspace, in.Host = prov.Workspace, prov.AuthURL
		if u, err := url.Parse(prov.AuthURL); err == nil {
			in.Host = u.Host
		}
	}
	return in, nil
}

// ConfirmSignIn ties a sign-in to the browser that holds the secret, and returns the
// provider's OAuth2 authorization URL. Only that browser can finish it.
func (v *Vault) ConfirmSignIn(ctx context.Context, state, browser string) (string, error) {
	if browser == "" {
		return "", ErrOtherBrowser
	}
	st, err := v.loadState(ctx, state)
	if err != nil {
		return "", err
	}
	prov, err := v.signInProvider(ctx, st)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(browser))
	st.Browser = sum[:]
	if err := v.updateState(ctx, st); err != nil {
		return "", fmt.Errorf("saving the sign-in: %w", err)
	}

	scopes := st.Scopes
	if len(scopes) == 0 {
		scopes = prov.Scopes
	}
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", prov.ClientID)
	q.Set("redirect_uri", v.CallbackURL(prov.Workspace))
	q.Set("state", state)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	sep := "?"
	if strings.Contains(prov.AuthURL, "?") {
		sep = "&"
	}
	return prov.AuthURL + sep + q.Encode(), nil
}

// ExchangeCallback exchanges the OAuth2 authorization code at the provider's TokenURL,
// encrypts the resulting token into the Vault, and wakes any waiting agent runs.
// workspace is the one named in the callback's path, empty for a shared app. It must be
// the app's own: otherwise one workspace could have the codes of another's app sent to a
// token endpoint it controls. browser is the secret given to ConfirmSignIn.
func (v *Vault) ExchangeCallback(ctx context.Context, workspace, state, code, browser string) (provider string, endUserID string, err error) {
	st, err := v.loadState(ctx, state)
	if err != nil {
		return "", "", err
	}
	// Checked before the sign-in is used up, so another browser can't end it.
	sum := sha256.Sum256([]byte(browser))
	if browser == "" || subtle.ConstantTimeCompare(sum[:], st.Browser) != 1 {
		return "", "", ErrOtherBrowser
	}
	prov, err := v.signInProvider(ctx, st)
	if err != nil {
		return "", "", err
	}
	if prov.Workspace != workspace {
		return "", "", errors.New("this sign-in was started with a different OAuth app; start it again")
	}
	if st, err = v.takeState(ctx, state); err != nil {
		return "", "", err
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", v.CallbackURL(prov.Workspace))

	body, status, err := v.postToken(ctx, prov, form)
	if err != nil {
		return "", "", fmt.Errorf("oauth token exchange failed: %w", err)
	}
	if status >= 300 {
		return "", "", fmt.Errorf("oauth token endpoint returned %d: %s", status, string(body))
	}

	var tokenResp struct {
		AccessToken  string  `json:"access_token"`
		RefreshToken string  `json:"refresh_token"`
		TokenType    string  `json:"token_type"`
		ExpiresIn    int     `json:"expires_in"`
		Scope        *string `json:"scope"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", "", fmt.Errorf("decode oauth token response: %w", err)
	}
	if tokenResp.AccessToken == "" {
		return "", "", fmt.Errorf("oauth provider returned empty access_token")
	}

	// What the provider says it granted, which may be nothing: a GitHub App's token has no
	// scopes. Only an answer that doesn't say means that all that was asked for was granted.
	granted := st.Scopes
	if len(granted) == 0 {
		granted = prov.Scopes
	}
	if tokenResp.Scope != nil {
		granted = strings.FieldsFunc(*tokenResp.Scope, func(r rune) bool { return r == ' ' || r == ',' })
	}
	rec := TokenRecord{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		TokenType:    tokenResp.TokenType,
		Scopes:       granted,
		ClientID:     prov.ClientID,
		TokenURL:     prov.TokenURL,
		Workspace:    prov.Workspace,
		SignedInAt:   time.Now().UTC(),
	}
	if tokenResp.ExpiresIn > 0 {
		rec.ExpiresAt = time.Now().UTC().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
	}
	if err := v.storeTokenFrom(st.CreatedAt, st.EndUserID, st.Provider, rec); err != nil {
		return "", "", err
	}
	return st.Provider, st.EndUserID, nil
}

func (v *Vault) ListConnections(endUserID string) []ConnectionSummary {
	v.reloadConnections(endUserID)
	v.mu.RLock()
	defer v.mu.RUnlock()
	prefix := endUserID + "|"
	var out []ConnectionSummary
	for k, enc := range v.tokens {
		if strings.HasPrefix(k, prefix) {
			out = append(out, ConnectionSummary{
				EndUserID:   endUserID,
				Provider:    strings.TrimPrefix(k, prefix),
				Scopes:      enc.Scopes,
				ConnectedAt: enc.ConnectedAt,
			})
		}
	}
	return out
}

// ListSignedInConnections is ListConnections with each connection's sign-in time and
// scopes as the token itself records them: ConnectedAt doesn't move when the token is
// refreshed, and the scopes are there on every instance. A token stored before the sign-in
// time was recorded keeps the time it was last stored.
func (v *Vault) ListSignedInConnections(endUserID string) []ConnectionSummary {
	out := v.ListConnections(endUserID)
	for i, c := range out {
		v.mu.RLock()
		enc, ok := v.tokens[tokenKey(endUserID, c.Provider)]
		v.mu.RUnlock()
		if !ok {
			continue
		}
		var rec TokenRecord
		if plain, err := v.decrypt(enc.Ciphertext); err != nil || json.Unmarshal(plain, &rec) != nil {
			continue
		}
		if !rec.SignedInAt.IsZero() {
			out[i].ConnectedAt = rec.SignedInAt
		}
		out[i].Scopes = rec.Scopes // also when it has none: what this instance remembers may be older
	}
	return out
}

// DeleteConnection removes a connection. With an error it may still be there.
func (v *Vault) DeleteConnection(endUserID, provider string) error {
	// Postgres first: it is what every instance reads, so a failure there leaves the
	// connection in use.
	if db := v.database(); db != nil {
		if _, err := db.Exec(`DELETE FROM oauth_connections WHERE end_user_id=$1 AND provider=$2`, endUserID, provider); err != nil {
			return fmt.Errorf("deleting the connection: %w", err)
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.tokens, tokenKey(endUserID, provider))
	if err := v.persistFileLocked(); err != nil {
		return fmt.Errorf("saving the vault without the connection: %w", err)
	}
	return nil
}

// replaceToken stores rec, the result of refreshing with usedRefresh, in place of the
// connection that was read as old. It reports false, and stores nothing, if that connection
// was removed or connected anew meanwhile: a refresh that ends after someone disconnected
// must not connect the account again. A connection that was only encrypted again, by a key
// rotation, is still the same one.
func (v *Vault) replaceToken(old encryptedRecord, usedRefresh, endUserID, provider string, rec TokenRecord) (bool, error) {
	plain, err := json.Marshal(rec)
	if err != nil {
		return false, err
	}
	ct, err := v.encrypt(plain)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	k := tokenKey(endUserID, provider)
	db := v.database()
	expect := old.Ciphertext
	for try := 0; ; try++ {
		swapped := false
		if db != nil {
			res, err := db.Exec(`UPDATE oauth_connections SET ciphertext=$4, updated_at=$5 WHERE end_user_id=$1 AND provider=$2 AND ciphertext=$3`,
				endUserID, provider, expect, ct, now)
			if err != nil {
				return false, fmt.Errorf("persist connection: %w", err)
			}
			n, _ := res.RowsAffected()
			swapped = n > 0
		}
		v.mu.Lock()
		if db == nil {
			cur, ok := v.tokens[k]
			swapped = ok && bytes.Equal(cur.Ciphertext, expect)
		}
		if swapped {
			scopes := rec.Scopes
			if len(scopes) == 0 {
				scopes = old.Scopes
			}
			v.tokens[k] = encryptedRecord{Ciphertext: ct, Scopes: scopes, ConnectedAt: now}
			if err := v.persistFileLocked(); err != nil {
				log.Printf("vault: persisting connection: %v", err)
			}
		}
		v.mu.Unlock()
		if swapped || try > 0 {
			return swapped, nil
		}
		// Not the bytes that were read. If it still holds the refresh token that was just
		// used, it is the same connection under a new key, and the new token belongs in it.
		cur, ok, err := v.connection(context.Background(), endUserID, provider)
		if err != nil || !ok {
			return false, err
		}
		var held TokenRecord
		if curPlain, err := v.decrypt(cur.Ciphertext); err != nil || json.Unmarshal(curPlain, &held) != nil || usedRefresh == "" || held.RefreshToken != usedRefresh {
			return false, nil
		}
		expect = cur.Ciphertext
	}
}

// RawCiphertextForTest exposes encrypted bytes (never plaintext) for verifying encryption-at-rest.
func (v *Vault) HasEncryptedRecord(endUserID, provider string) ([]byte, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	rec, ok := v.tokens[tokenKey(endUserID, provider)]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(rec.Ciphertext))
	copy(cp, rec.Ciphertext)
	return cp, true
}

func (v *Vault) encrypt(plaintext []byte) ([]byte, error) {
	v.mu.RLock()
	cc := v.customCipher
	v.mu.RUnlock()
	if cc != nil {
		return cc.Encrypt(plaintext)
	}
	block, err := aes.NewCipher(v.masterKey[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

func (v *Vault) decrypt(ciphertext []byte) ([]byte, error) {
	v.mu.RLock()
	cc, lk, mk := v.customCipher, v.localKeys, v.masterKey
	v.mu.RUnlock()
	return decryptChain(cc, lk, mk, ciphertext)
}

// decryptChain picks the key that sealed ciphertext: local-kms envelopes go to
// the boot-time keyring, other envelopes to the active cipher, and raw
// (pre-envelope) AES-GCM ciphertexts to the master key. This lets an existing
// deployment turn on KMS, or restart after a rotation, without losing records
// written under the previous key.
func decryptChain(cc EnvelopeCipher, lk *VersionedLocalCipher, masterKey [32]byte, ciphertext []byte) ([]byte, error) {
	env, isEnv, err := parseEnvelope(ciphertext)
	if err != nil {
		return nil, err
	}
	if !isEnv {
		return aesGCMOpen(masterKey[:], ciphertext)
	}
	if env.Provider == "local-kms" && lk != nil {
		if plain, err := lk.Decrypt(ciphertext); err == nil {
			return plain, nil
		}
	}
	if cc == nil {
		return nil, fmt.Errorf("vault record is sealed by %s key %q, which is not configured", env.Provider, env.KeyID)
	}
	return cc.Decrypt(ciphertext)
}

func tokenKey(endUserID, provider string) string {
	return endUserID + "|" + provider
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
