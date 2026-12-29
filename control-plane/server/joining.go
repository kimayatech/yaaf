package server

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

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
	// They may have got an account in another browser since; then this is a normal answer.
	if id := body.InvitationID; id != "" && res.Member.ID != id {
		p := res.Session.Principal
		p.Email = res.Member.Email
		if _, err := s.Governance.AcceptInvitation(p, id); err != nil {
			s.Governance.EndSession(res.Session.ID)
			writeErr(w, http.StatusNotFound, "this invitation was withdrawn")
			return
		}
	}
	if err := s.Governance.DropJoining(token); err != nil {
		log.Printf("sign-in: %v", err) // it expires by itself
	}
	if body.InvitationID != "" {
		s.Governance.RecordAudit(res.Session.Principal, "member.invitation_accepted", body.InvitationID,
			map[string]any{"email": res.Member.Email})
	}
	s.announceSignup(res)
	s.setJoinCookie(w, r, "", -1)
	s.setSessionCookie(w, r, res.Session)
	writeJSON(w, http.StatusOK, map[string]any{"returnTo": j.ReturnTo})
}

const (
	announceEvery = 24 * time.Hour
	// maxAnnounced is how many invitations of one organization are announced in that time.
	maxAnnounced = 50
)

// announced remembers which invitations were announced lately, by organization and email.
type announced struct {
	mu  sync.Mutex
	org map[string]map[string]time.Time
}

// allow reports whether to announce an invitation, and counts it. Removing and inviting
// someone again doesn't announce them again.
func (a *announced) allow(org, email string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.org == nil {
		a.org = map[string]map[string]time.Time{}
	}
	for id, sent := range a.org {
		for to, at := range sent {
			if now.Sub(at) >= announceEvery {
				delete(sent, to)
			}
		}
		if len(sent) == 0 {
			delete(a.org, id)
		}
	}
	sent := a.org[org]
	if _, again := sent[email]; again || len(sent) >= maxAnnounced {
		return false
	}
	if sent == nil {
		sent = map[string]time.Time{}
		a.org[org] = sent
	}
	sent[email] = now
	return true
}

// announceInvitation tells the operator, who can write to the person: yaaf sends no email.
func (s *Server) announceInvitation(p enterprise.Principal, m enterprise.Member) {
	ws := s.workspaceRecord(m.TenantID)
	if !s.announced.allow(ws.OrgID, m.Email, time.Now()) {
		return
	}
	org, _ := s.Governance.OrganizationByID(ws.OrgID)
	s.emitWebhook(enterprise.WebhookMemberInvited, defaultTenant, map[string]any{
		"memberId": m.ID, "email": m.Email, "role": m.Role, "invitedBy": p.Email,
		"workspaceId": ws.ID, "workspaceName": ws.Name, "orgId": ws.OrgID, "orgName": org.Name,
	})
}
