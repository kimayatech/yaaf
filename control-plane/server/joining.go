package server

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// joinCookie holds the token of a first sign-in that waits for a choice between an
// invitation and an organization of one's own (see enterprise.Joining).
const joinCookie = "yaaf_join"

func (s *Server) setJoinCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: joinCookie, Value: token, Path: "/v1/auth/join", HttpOnly: true,
		Secure: s.isSecure(r), SameSite: http.SameSiteStrictMode, MaxAge: maxAge,
	})
}

func (s *Server) askToJoin(w http.ResponseWriter, r *http.Request, ident enterprise.SSOIdentity, returnTo string) {
	token, err := s.Governance.SaveJoining(ident, returnTo)
	if err != nil {
		log.Printf("sign-in: %v", err)
		signInErrorRedirect(w, r, "Couldn't finish signing you in. Try again.")
		return
	}
	s.setJoinCookie(w, r, token, int(enterprise.JoiningTTL.Seconds()))
	http.Redirect(w, r, "/join", http.StatusFound)
}

// joiningFrom returns the sign-in that waits for this browser's choice.
func (s *Server) joiningFrom(w http.ResponseWriter, r *http.Request) (string, enterprise.Joining, bool) {
	c, err := r.Cookie(joinCookie)
	if err != nil {
		writeErr(w, http.StatusNotFound, "sign in again to see your invitations")
		return "", enterprise.Joining{}, false
	}
	j, ok, err := s.Governance.JoiningByToken(c.Value)
	if err != nil {
		log.Printf("sign-in: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return "", j, false
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "sign in again to see your invitations")
		return "", j, false
	}
	return c.Value, j, true
}

// handleJoining serves GET /v1/auth/join.
func (s *Server) handleJoining(w http.ResponseWriter, r *http.Request) {
	_, j, ok := s.joiningFrom(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"email": j.Identity.Email, "invitations": s.Governance.InvitationsFor(j.Identity.Email),
	})
}

// handleJoin serves POST /v1/auth/join: it finishes the sign-in as the person chose.
func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.requestOrigin(r) {
		writeErr(w, http.StatusForbidden, "cross-site request refused")
		return
	}
	token, j, ok := s.joiningFrom(w, r)
	if !ok {
		return
	}
	var body struct {
		InvitationID string `json:"invitationId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	ident := j.Identity
	if ident.Join = body.InvitationID; ident.Join == "" {
		ident.Join = enterprise.JoinNone
	}
	res, err := s.Governance.SignInSSOIdentityWithMeta(ident)
	if errors.Is(err, enterprise.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "this invitation was withdrawn")
		return
	}
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err := s.Governance.DropJoining(token); err != nil {
		log.Printf("sign-in: %v", err) // it expires by itself
	}
	if body.InvitationID != "" {
		s.Governance.RecordAudit(res.Session.Principal, "member.invitation_accepted", res.Member.ID,
			map[string]any{"email": res.Member.Email, "role": res.Member.Role})
	}
	s.announceSignup(res)
	s.setJoinCookie(w, r, "", -1)
	s.setSessionCookie(w, r, res.Session)
	writeJSON(w, http.StatusOK, map[string]any{"returnTo": j.ReturnTo})
}

// announceInvitation tells the operator, who can write to the person: yaaf sends no email.
func (s *Server) announceInvitation(p enterprise.Principal, m enterprise.Member) {
	ws := s.workspaceRecord(m.TenantID)
	org, _ := s.Governance.OrganizationByID(ws.OrgID)
	s.emitWebhook(enterprise.WebhookMemberInvited, defaultTenant, map[string]any{
		"memberId": m.ID, "email": m.Email, "role": m.Role, "invitedBy": p.Subject,
		"workspaceId": ws.ID, "workspaceName": ws.Name, "orgId": ws.OrgID, "orgName": org.Name,
	})
}
