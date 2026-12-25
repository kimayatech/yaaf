package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/vault"
)

func (s *Server) handleOAuthTemplates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := s.authorizeUnscoped(w, r, enterprise.RoleViewer); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": vault.StarterOAuthTemplates()})
}

// handleVaultRotate re-encrypts every stored workspace secret and end-user OAuth
// token onto a key version from YAAF_VAULT_KEYS. Keys are never accepted in the
// request: a key that lives only in this process's memory would make the vault
// unreadable after a restart and on every other replica.
func (s *Server) handleVaultRotate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorizeWorkspace(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	var req struct {
		KeyVersion string `json:"keyVersion"`
		NewSecret  string `json:"newSecret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if strings.TrimSpace(req.NewSecret) != "" {
		writeErr(w, http.StatusBadRequest, "newSecret is not accepted: add the key to YAAF_VAULT_KEYS on every replica, restart, then rotate by keyVersion")
		return
	}
	req.KeyVersion = strings.TrimSpace(req.KeyVersion)
	if req.KeyVersion == "" {
		writeErr(w, http.StatusBadRequest, "keyVersion is required")
		return
	}
	if !s.Vault.HasLocalKeyVersion(req.KeyVersion) {
		writeErr(w, http.StatusBadRequest, "key version "+req.KeyVersion+" is not configured in YAAF_VAULT_KEYS")
		return
	}
	summary, err := s.Vault.RotateToLocalKey(req.KeyVersion)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "vault rotation failed: "+err.Error())
		return
	}
	s.Governance.RecordAudit(p, "vault.rotate", req.KeyVersion, map[string]any{
		"secretsRotated": summary.SecretsRotated,
		"tokensRotated":  summary.TokensRotated,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"rotated":        true,
		"keyVersion":     req.KeyVersion,
		"secretsRotated": summary.SecretsRotated,
		"tokensRotated":  summary.TokensRotated,
		"note":           "set YAAF_VAULT_ACTIVE_KEY=" + req.KeyVersion + " on every replica so new writes use this key after a restart",
	})
}
