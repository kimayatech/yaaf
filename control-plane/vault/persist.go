package vault

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// fileState is the on-disk form of the vault: ciphertext only, never
// plaintext. The file is written 0600 and replaced atomically.
type fileState struct {
	Secrets map[string]encryptedSecret `json:"secrets"`
	Tokens  map[string]encryptedRecord `json:"tokens"`
}

// AttachFile persists workspace secrets and end-user connections (encrypted)
// to path, for single-node installs without Postgres, and loads what is there.
func (v *Vault) AttachFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.filePath = path
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var st fileState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("read vault state %s: %w", path, err)
	}
	for k, rec := range st.Secrets {
		v.secrets[k] = rec
	}
	for k, rec := range st.Tokens {
		v.tokens[k] = rec
	}
	return nil
}

// persistFileLocked writes the vault file. Callers hold v.mu.
func (v *Vault) persistFileLocked() error {
	if v.filePath == "" {
		return nil
	}
	b, err := json.Marshal(fileState{Secrets: v.secrets, Tokens: v.tokens})
	if err != nil {
		return err
	}
	tmp := v.filePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, v.filePath)
}

// loadSecretsFromPostgres hydrates workspace secrets. Callers hold v.mu.
func (v *Vault) loadSecretsFromPostgresLocked() error {
	rows, err := v.db.Query(`SELECT name, ciphertext, description, updated_at FROM workspace_secrets`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, desc string
		var ct []byte
		var ts time.Time
		if rows.Scan(&name, &ct, &desc, &ts) == nil {
			v.secrets[name] = encryptedSecret{Ciphertext: ct, Description: desc, UpdatedAt: ts}
		}
	}
	return rows.Err()
}

// reloadSecretsFromPostgres replaces the cached workspace secrets with the
// table's contents: Postgres is shared by every replica and is the source of
// truth, so secrets deleted elsewhere disappear here too.
func (v *Vault) reloadSecretsFromPostgres(db *sql.DB) error {
	rows, err := db.Query(`SELECT name, ciphertext, description, updated_at FROM workspace_secrets`)
	if err != nil {
		return err
	}
	defer rows.Close()
	next := make(map[string]encryptedSecret)
	for rows.Next() {
		var name, desc string
		var ct []byte
		var ts time.Time
		if err := rows.Scan(&name, &ct, &desc, &ts); err != nil {
			return err
		}
		next[name] = encryptedSecret{Ciphertext: ct, Description: desc, UpdatedAt: ts}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	v.mu.Lock()
	v.secrets = next
	v.mu.Unlock()
	return nil
}
