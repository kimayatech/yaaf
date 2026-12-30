package vault

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// ErrUnknownState means that a sign-in never existed, has expired or is finished.
var ErrUnknownState = errors.New("unknown or expired oauth state")

// With Postgres attached, several control-plane instances share the vault: one starts a
// sign-in, another gets the user's browser, and the run that waits for it may be on a
// third. Pending sign-ins, OAuth providers and connections are therefore read from
// Postgres. Pending sign-ins and providers are kept there as internal secrets.

const (
	oauthStatePrefix    = "__oauth:state:"
	oauthProviderPrefix = "__oauth:provider:"

	// oauthStateTTL is how long a user has to finish signing in to a provider.
	oauthStateTTL = 24 * time.Hour
)

// connectionPoll is how often a waiting run looks for a connection made on another instance.
var connectionPoll = 1500 * time.Millisecond

func (v *Vault) database() *sql.DB {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.db
}

func (v *Vault) dropExpiredStates(db *sql.DB) error {
	_, err := db.Exec(`DELETE FROM workspace_secrets WHERE left(name, length($1::text)) = $1::text AND updated_at < $2`,
		oauthStatePrefix, time.Now().UTC().Add(-oauthStateTTL))
	return err
}

func (v *Vault) saveState(st pendingOAuthState) error {
	db := v.database()
	if db == nil {
		v.mu.Lock()
		v.pendingStates[st.State] = st
		v.mu.Unlock()
		return nil
	}
	if err := v.dropExpiredStates(db); err != nil {
		log.Printf("vault: dropping expired sign-ins: %v", err)
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return v.StoreWorkspaceSecret(oauthStatePrefix+st.State, string(b), "Pending sign-in to "+st.Provider)
}

func (v *Vault) loadState(ctx context.Context, state string) (pendingOAuthState, error) {
	if v.database() == nil {
		v.mu.RLock()
		defer v.mu.RUnlock()
		st, ok := v.pendingStates[state]
		if !ok {
			return st, ErrUnknownState
		}
		return st, nil
	}
	var st pendingOAuthState
	raw, ok, err := v.GetWorkspaceSecretStrict(ctx, oauthStatePrefix+state)
	if err != nil {
		return st, err
	}
	if !ok || json.Unmarshal([]byte(raw), &st) != nil || time.Since(st.CreatedAt) > oauthStateTTL {
		return st, ErrUnknownState
	}
	return st, nil
}

// takeState returns a pending sign-in and ends it: only one caller gets it.
func (v *Vault) takeState(ctx context.Context, state string) (pendingOAuthState, error) {
	st, err := v.loadState(ctx, state)
	if err != nil {
		return st, err
	}
	if v.database() == nil {
		v.mu.Lock()
		defer v.mu.Unlock()
		if _, ok := v.pendingStates[state]; !ok {
			return st, ErrUnknownState
		}
		delete(v.pendingStates, state)
		return st, nil
	}
	ok, err := v.RemoveWorkspaceSecret(oauthStatePrefix + state)
	if err == nil && !ok {
		err = ErrUnknownState
	}
	return st, err
}

// purgeStates ends the pending sign-ins of end users whose scoped id has the prefix.
func (v *Vault) purgeStates(userPrefix string) error {
	if v.database() == nil {
		v.mu.Lock()
		defer v.mu.Unlock()
		for state, st := range v.pendingStates {
			if strings.HasPrefix(st.EndUserID, userPrefix) {
				delete(v.pendingStates, state)
			}
		}
		return nil
	}
	names, err := v.WorkspaceSecretNames(oauthStatePrefix)
	if err != nil {
		return err
	}
	for _, name := range names {
		st, err := v.loadState(context.Background(), strings.TrimPrefix(name, oauthStatePrefix))
		if err != nil && !errors.Is(err, ErrUnknownState) {
			return err
		}
		if err == nil && !strings.HasPrefix(st.EndUserID, userPrefix) {
			continue
		}
		// Expired ones go too, whoever they were for.
		if _, err := v.RemoveWorkspaceSecret(name); err != nil {
			return err
		}
	}
	return nil
}

// provider finds an OAuth provider, registered on any instance.
func (v *Vault) provider(ctx context.Context, name string) (ProviderConfig, bool) {
	if v.database() != nil {
		if raw, ok, err := v.GetWorkspaceSecret(ctx, oauthProviderPrefix+name); err != nil {
			log.Printf("vault: reading OAuth provider %s: %v", name, err)
		} else if ok {
			var cfg ProviderConfig
			if json.Unmarshal([]byte(raw), &cfg) == nil {
				return cfg, true
			}
		}
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	cfg, ok := v.providers[name]
	return cfg, ok
}

// connection reads a stored connection, made on any instance.
func (v *Vault) connection(ctx context.Context, endUserID, provider string) (encryptedRecord, bool, error) {
	k := tokenKey(endUserID, provider)
	db := v.database()
	if db == nil {
		v.mu.RLock()
		defer v.mu.RUnlock()
		rec, ok := v.tokens[k]
		return rec, ok, nil
	}
	var rec encryptedRecord
	err := db.QueryRowContext(ctx, `SELECT ciphertext, updated_at FROM oauth_connections WHERE end_user_id=$1 AND provider=$2`,
		endUserID, provider).Scan(&rec.Ciphertext, &rec.ConnectedAt)
	v.mu.Lock()
	defer v.mu.Unlock()
	switch err {
	case nil:
		rec.Scopes = v.tokens[k].Scopes // not a column; known where the user signed in
		v.tokens[k] = rec
		return rec, true, nil
	case sql.ErrNoRows:
		delete(v.tokens, k)
		return rec, false, nil
	}
	return rec, false, fmt.Errorf("read connection: %w", err)
}

// reloadConnections refreshes the cached connections of one end user from Postgres.
func (v *Vault) reloadConnections(endUserID string) {
	db := v.database()
	if db == nil {
		return
	}
	fresh := map[string]encryptedRecord{}
	rows, err := db.Query(`SELECT provider, ciphertext, updated_at FROM oauth_connections WHERE end_user_id=$1`, endUserID)
	if err == nil {
		defer rows.Close()
		for rows.Next() && err == nil {
			var provider string
			var rec encryptedRecord
			if err = rows.Scan(&provider, &rec.Ciphertext, &rec.ConnectedAt); err == nil {
				fresh[tokenKey(endUserID, provider)] = rec
			}
		}
		if err == nil {
			err = rows.Err()
		}
	}
	if err != nil {
		log.Printf("vault: listing connections from postgres, using cached copies: %v", err)
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for k := range v.tokens {
		if _, ok := fresh[k]; !ok && strings.HasPrefix(k, endUserID+"|") {
			delete(v.tokens, k)
		}
	}
	for k, rec := range fresh {
		rec.Scopes = v.tokens[k].Scopes
		v.tokens[k] = rec
	}
}

// awaitConnection wakes local waiters once the user has connected on another instance.
func (v *Vault) awaitConnection(ctx context.Context, endUserID, provider string, done <-chan struct{}) {
	t := time.NewTicker(connectionPoll)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, ok, err := v.connection(ctx, endUserID, provider); err == nil && ok {
			v.wakeWaiters(tokenKey(endUserID, provider))
		}
	}
}

func (v *Vault) wakeWaiters(key string) {
	v.mu.Lock()
	waiters := v.waiters[key]
	delete(v.waiters, key)
	v.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
}
