package server

// SCIM 2.0 provisioning (RFC 7643/7644), the subset IdPs use for users: list with a
// userName filter, create, read, replace, PATCH active/name/userName, and delete
// (which suspends, so the audit trail keeps the member). Authenticated with the
// SCIM token that an admin mints at POST /v1/auth/sso/scim-token, or for their own
// organization at POST /v1/organizations/{org}/sso/scim-token.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

const (
	scimUserSchema  = "urn:ietf:params:scim:schemas:core:2.0:User"
	scimListSchema  = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	scimErrorSchema = "urn:ietf:params:scim:api:messages:2.0:Error"
	scimPatchSchema = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
	scimRoleExt     = "urn:yaaf:params:scim:schemas:extension:2.0:User"
)

// scimPrincipal is how SCIM changes appear in the audit log.
func scimPrincipal(sc enterprise.SCIMScope) enterprise.Principal {
	p := enterprise.Principal{Subject: "scim", Role: enterprise.RoleAdmin}
	if sc.Org != "" {
		p.TenantID = sc.Tenant()
	}
	return p
}

func scimErr(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"schemas": []string{scimErrorSchema}, "status": strconv.Itoa(status), "detail": detail,
	})
}

func scimJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) scimAuthorized(w http.ResponseWriter, r *http.Request) (enterprise.SCIMScope, bool) {
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	sc, ok := s.Governance.SCIMForToken(tok)
	if !ok {
		scimErr(w, http.StatusUnauthorized, "a valid SCIM bearer token is required")
	}
	return sc, ok
}

type scimUserResource struct {
	Schemas    []string          `json:"schemas"`
	ID         string            `json:"id,omitempty"`
	ExternalID string            `json:"externalId,omitempty"`
	UserName   string            `json:"userName"`
	Name       *scimName         `json:"name,omitempty"`
	Display    string            `json:"displayName,omitempty"`
	Active     *bool             `json:"active,omitempty"`
	Emails     []scimEmail       `json:"emails,omitempty"`
	Meta       map[string]string `json:"meta,omitempty"`
	Yaaf       *scimYaafExt      `json:"urn:yaaf:params:scim:schemas:extension:2.0:User,omitempty"`
}

type scimName struct {
	Formatted  string `json:"formatted,omitempty"`
	GivenName  string `json:"givenName,omitempty"`
	FamilyName string `json:"familyName,omitempty"`
}

type scimEmail struct {
	Value   string `json:"value"`
	Primary bool   `json:"primary,omitempty"`
}

type scimYaafExt struct {
	Role string `json:"role,omitempty"`
}

func (u scimUserResource) displayName() string {
	if u.Display != "" {
		return u.Display
	}
	if u.Name != nil {
		if u.Name.Formatted != "" {
			return u.Name.Formatted
		}
		return strings.TrimSpace(u.Name.GivenName + " " + u.Name.FamilyName)
	}
	return ""
}

func memberToSCIM(m enterprise.Member) scimUserResource {
	active := m.Status != "suspended"
	return scimUserResource{
		Schemas:  []string{scimUserSchema, scimRoleExt},
		ID:       m.ID,
		UserName: m.Email,
		Display:  m.Name,
		Name:     &scimName{Formatted: m.Name},
		Active:   &active,
		Emails:   []scimEmail{{Value: m.Email, Primary: true}},
		Meta: map[string]string{
			"resourceType": "User",
			"created":      m.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
			"location":     "/scim/v2/Users/" + m.ID,
		},
		Yaaf: &scimYaafExt{Role: string(m.Role)},
	}
}

func scimStatusFor(err error) int {
	switch {
	case errors.Is(err, enterprise.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, enterprise.ErrLastAdmin), errors.Is(err, enterprise.ErrMemberLimit):
		return http.StatusConflict
	}
	if errors.Is(err, enterprise.ErrMemberNotSaved) {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadRequest
}

// GET /scim/v2/ServiceProviderConfig
func (s *Server) handleSCIMConfig(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.scimAuthorized(w, r); !ok {
		return
	}
	scimJSON(w, http.StatusOK, map[string]any{
		"schemas":        []string{"urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"},
		"patch":          map[string]bool{"supported": true},
		"bulk":           map[string]any{"supported": false},
		"filter":         map[string]any{"supported": true, "maxResults": 200},
		"changePassword": map[string]bool{"supported": false},
		"sort":           map[string]bool{"supported": false},
		"etag":           map[string]bool{"supported": false},
		"authenticationSchemes": []map[string]string{{
			"type": "oauthbearertoken", "name": "Bearer token", "description": "Workspace SCIM token",
		}},
	})
}

// /scim/v2/Users and /scim/v2/Users/{id}
func (s *Server) handleSCIMUsers(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	sc, ok := s.scimAuthorized(w, r)
	if !ok {
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/scim/v2/Users"), "/")
	if id == "" {
		switch r.Method {
		case http.MethodGet:
			s.scimList(w, r, sc)
		case http.MethodPost:
			s.scimWrite(w, r, sc, "")
		default:
			scimErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	switch r.Method {
	case http.MethodGet:
		m, ok := sc.Member(id)
		if !ok {
			scimErr(w, http.StatusNotFound, "user not found")
			return
		}
		scimJSON(w, http.StatusOK, memberToSCIM(m))
	case http.MethodPut:
		s.scimWrite(w, r, sc, id)
	case http.MethodPatch:
		s.scimPatch(w, r, sc, id)
	case http.MethodDelete:
		m, ok := sc.Member(id)
		if !ok {
			scimErr(w, http.StatusNotFound, "user not found")
			return
		}
		if _, _, err := sc.Upsert(id, enterprise.SCIMUser{UserName: m.Email, Active: false}); err != nil {
			scimErr(w, scimStatusFor(err), err.Error())
			return
		}
		s.Governance.RecordAudit(scimPrincipal(sc), "member.deprovisioned", m.Email, nil)
		w.WriteHeader(http.StatusNoContent)
	default:
		scimErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) scimList(w http.ResponseWriter, r *http.Request, sc enterprise.SCIMScope) {
	members := sc.List()
	if f := strings.TrimSpace(r.URL.Query().Get("filter")); f != "" {
		// Only `userName eq "x"` is supported, which is what IdPs send.
		attr, rest, _ := strings.Cut(f, " ")
		op, val, _ := strings.Cut(strings.TrimSpace(rest), " ")
		if !strings.EqualFold(attr, "userName") || !strings.EqualFold(op, "eq") {
			scimErr(w, http.StatusBadRequest, `only filter=userName eq "..." is supported`)
			return
		}
		val = strings.Trim(strings.TrimSpace(val), `"`)
		members = nil
		if m, ok := sc.FindByUserName(val); ok {
			members = []enterprise.Member{m}
		}
	}
	total := len(members)
	start := queryInt(r, "startIndex", 1, 0)
	if start < 1 {
		start = 1
	}
	count := queryInt(r, "count", 100, 200)
	page := paginate(members, start-1, count)
	res := make([]scimUserResource, 0, len(page))
	for _, m := range page {
		res = append(res, memberToSCIM(m))
	}
	scimJSON(w, http.StatusOK, map[string]any{
		"schemas": []string{scimListSchema}, "totalResults": total,
		"startIndex": start, "itemsPerPage": len(res), "Resources": res,
	})
}

func (s *Server) scimWrite(w http.ResponseWriter, r *http.Request, sc enterprise.SCIMScope, id string) {
	var u scimUserResource
	if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
		scimErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if u.UserName == "" && len(u.Emails) > 0 {
		u.UserName = u.Emails[0].Value
	}
	in := enterprise.SCIMUser{UserName: u.UserName, Name: u.displayName(), ExternalID: u.ExternalID, Active: u.Active == nil || *u.Active}
	if u.Yaaf != nil {
		in.Role = enterprise.Role(u.Yaaf.Role)
	}
	if id == "" {
		if _, exists := sc.FindByUserName(u.UserName); exists {
			scimErr(w, http.StatusConflict, "a user with that userName already exists")
			return
		}
	}
	maxPeople := enterprise.Unlimited
	if id == "" {
		limit, unlock, err := s.addingPeople(r.Context(), sc.Tenant())
		if err != nil {
			scimErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		defer unlock()
		maxPeople = limit
	}
	m, created, err := sc.UpsertWithLimit(id, in, maxPeople)
	if err != nil {
		scimErr(w, scimStatusFor(err), err.Error())
		return
	}
	action := "member.provisioned"
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	} else {
		action = "member.updated"
	}
	s.Governance.RecordAudit(scimPrincipal(sc), action, m.Email, map[string]any{"role": m.Role, "status": m.Status, "source": "scim"})
	scimJSON(w, status, memberToSCIM(m))
}

func (s *Server) scimPatch(w http.ResponseWriter, r *http.Request, sc enterprise.SCIMScope, id string) {
	m, ok := sc.Member(id)
	if !ok {
		scimErr(w, http.StatusNotFound, "user not found")
		return
	}
	var body struct {
		Operations []struct {
			Op    string          `json:"op"`
			Path  string          `json:"path"`
			Value json.RawMessage `json:"value"`
		} `json:"Operations"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		scimErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	in := enterprise.SCIMUser{UserName: m.Email, Name: m.Name, Active: m.Status != "suspended"}
	apply := func(path string, raw json.RawMessage) error {
		switch strings.ToLower(path) {
		case "active":
			var b bool
			if err := json.Unmarshal(raw, &b); err != nil {
				// Entra ID sends "True"/"False" strings.
				var str string
				if json.Unmarshal(raw, &str) != nil {
					return errors.New("active must be a boolean")
				}
				b = strings.EqualFold(str, "true")
			}
			in.Active = b
		case "username":
			if err := json.Unmarshal(raw, &in.UserName); err != nil {
				return errors.New("userName must be a string")
			}
		case "displayname", "name.formatted":
			if err := json.Unmarshal(raw, &in.Name); err != nil {
				return errors.New("displayName must be a string")
			}
		case "externalid":
			_ = json.Unmarshal(raw, &in.ExternalID)
		case strings.ToLower(scimRoleExt + ":role"):
			var role string
			if err := json.Unmarshal(raw, &role); err != nil {
				return errors.New("role must be a string")
			}
			in.Role = enterprise.Role(role)
		default:
			// Unknown attributes are ignored, as RFC 7644 allows for ones we don't store.
		}
		return nil
	}
	for _, op := range body.Operations {
		switch strings.ToLower(op.Op) {
		case "replace", "add":
		default:
			scimErr(w, http.StatusBadRequest, "only add and replace operations are supported")
			return
		}
		if op.Path == "" {
			// A value object with attribute names as keys (Okta and Entra both send this).
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(op.Value, &obj); err != nil {
				scimErr(w, http.StatusBadRequest, "value must be an object when path is omitted")
				return
			}
			for k, v := range obj {
				if err := apply(k, v); err != nil {
					scimErr(w, http.StatusBadRequest, err.Error())
					return
				}
			}
			continue
		}
		if err := apply(op.Path, op.Value); err != nil {
			scimErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	updated, _, err := sc.Upsert(id, in)
	if err != nil {
		scimErr(w, scimStatusFor(err), err.Error())
		return
	}
	action := "member.updated"
	if !in.Active && m.Status != "suspended" {
		action = "member.deprovisioned"
	}
	s.Governance.RecordAudit(scimPrincipal(sc), action, updated.Email, map[string]any{"role": updated.Role, "status": updated.Status, "source": "scim"})
	scimJSON(w, http.StatusOK, memberToSCIM(updated))
}

// POST /v1/auth/sso/scim-token — admin: mint (or rotate) the SCIM token, shown once.
// DELETE /v1/auth/sso/scim-token — admin: turn SCIM provisioning off.
func (s *Server) handleSCIMToken(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		p, ok := s.authorizeWorkspace(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		tok, err := s.Governance.SCIM("").RotateToken()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "scim.token_rotated", "sso", nil)
		writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "baseUrl": s.requestOrigin(r) + "/scim/v2"})
	case http.MethodDelete:
		p, ok := s.authorizeWorkspace(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		if err := s.Governance.SCIM("").RevokeToken(); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "scim.token_revoked", "sso", nil)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
