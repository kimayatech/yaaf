package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"html/template"
	"log"
	"net/http"
	"strings"

	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

// A connect link works for whoever opens it, and end users have no session with yaaf that
// could tell who that is. So the link opens a page that says whose agent gets the account,
// (or that it is for a whole workspace), and only the browser in which a person agreed can finish the sign-in.

const connectCookieAge = 60 * 60 // seconds

// connectCookie names the cookie of one sign-in, so that several can be open at once.
func (s *Server) connectCookie(r *http.Request, state string) string {
	sum := sha256.Sum256([]byte(state))
	name := "yaaf_connect_" + hex.EncodeToString(sum[:8])
	if s.isSecure(r) {
		name = "__Host-" + name // a neighbouring subdomain can't set it
	}
	return name
}

func (s *Server) setConnectCookie(w http.ResponseWriter, r *http.Request, state, secret string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: s.connectCookie(r, state), Value: secret, Path: "/", HttpOnly: true,
		// Lax, because the provider sends the browser back from its own site.
		Secure: s.isSecure(r), SameSite: http.SameSiteLaxMode, MaxAge: maxAge,
	})
}

// connectSecret returns what this browser holds for a sign-in, or "".
func (s *Server) connectSecret(r *http.Request, state string) string {
	c, err := r.Cookie(s.connectCookie(r, state))
	if err != nil {
		return ""
	}
	return c.Value
}

// GET  /v1/oauth/start?state= — asks the person whether to connect their account.
// POST /v1/oauth/start — they agreed: goes on to the provider.
func (s *Server) handleOAuthStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		state := r.URL.Query().Get("state")
		in, err := s.Vault.PendingSignIn(r.Context(), state)
		if err != nil {
			connectLinkError(w, err)
			return
		}
		secret := s.connectSecret(r, state)
		if secret == "" { // else the page is open in another tab, which should keep working
			secret = rand.Text()
		}
		s.setConnectCookie(w, r, state, secret, connectCookieAge)
		tenant, _, endUserID, _ := mcpproxy.SplitScopedEndUser(in.EndUserID)
		chat, member := chatUser(endUserID)
		page := map[string]string{
			"Provider": in.Provider, "Chat": chat, "User": member, "State": state, "Secret": secret,
			"Host": in.Host, "ChosenBy": s.workspaceName(in.Workspace),
		}
		if mcpproxy.IsWorkspaceConnection(in.EndUserID) {
			page["Everyone"] = s.workspaceName(tenant)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// No form-action: browsers would apply it to the redirect to the provider too.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		_ = connectPage.Execute(w, page)
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		state := r.PostFormValue("state")
		secret := s.connectSecret(r, state)
		// Another site can post here, but can't read the page to learn the secret.
		if secret == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(r.PostFormValue("secret"))) != 1 {
			authorizeError(w, http.StatusForbidden, "yaaf couldn't confirm that you agreed on its own page. The page may have been open for over an hour, or your browser may block cookies for this site. Go back to where you started and connect again.")
			return
		}
		to, err := s.Vault.ConfirmSignIn(r.Context(), state, secret)
		if err != nil {
			connectLinkError(w, err)
			return
		}
		s.setConnectCookie(w, r, state, secret, connectCookieAge) // the time at the provider starts now
		http.Redirect(w, r, to, http.StatusSeeOther)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// workspaceName is a workspace's name, or its id if it has none.
func (s *Server) workspaceName(id string) string {
	if ws, ok := s.Governance.WorkspaceByID(id); ok && ws.Name != "" {
		return ws.Name
	}
	return id
}

// chatUser splits the id that a channel gives its users into the chat app's name and the
// id there. For other users the name is "".
func chatUser(endUserID string) (chat, id string) {
	if id, ok := strings.CutPrefix(endUserID, "slack:"); ok {
		return "Slack", id
	}
	if id, ok := strings.CutPrefix(endUserID, "teams:"); ok {
		return "Microsoft Teams", id
	}
	return "", endUserID
}

func connectLinkError(w http.ResponseWriter, err error) {
	if errors.Is(err, vault.ErrUnknownState) {
		authorizeError(w, http.StatusBadRequest, "This link has expired or was already used. Go back to where you started and connect again.")
		return
	}
	log.Printf("connecting an account: %v", err)
	authorizeError(w, http.StatusInternalServerError, "yaaf couldn't start this sign-in. Try again.")
}

var connectPage = template.Must(template.New("").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width"><meta name="robots" content="noindex">
<title>Connect {{if .Everyone}}a{{else}}your{{end}} {{.Provider}} account</title>
<style>
  body { font: 16px/1.5 system-ui, sans-serif; color: #17153b; max-width: 26rem; margin: 0 auto; padding: 2.5rem 1.25rem; }
  h1 { font-size: 1.4rem; line-height: 1.25; margin: 0 0 1rem; }
  code { overflow-wrap: anywhere; background: #eef0ff; border-radius: 4px; padding: 0.1em 0.35em; }
  .warn { border-left: 3px solid #c2410c; padding-left: 0.9rem; }
  button { font: inherit; font-weight: 600; color: #fff; background: #4338ca; border: 0; border-radius: 8px; padding: 0.7rem 1.2rem; cursor: pointer; }
  button:focus-visible { outline: 3px solid #a5b4fc; outline-offset: 2px; }
</style>
</head>
<body>
<h1>Connect {{if .Everyone}}a{{else}}your{{end}} {{.Provider}} account{{if .Everyone}} for the workspace{{end}}?</h1>
{{if .Everyone}}<p>It will be linked to the workspace <strong>{{.Everyone}}</strong>. Its agents will be able to use this {{.Provider}} account for everyone who talks to them.</p>
<p class="warn"><strong>Continue only if you just chose to connect it in {{.Everyone}}.</strong> If someone sent you this link, close this page.</p>
{{else if .Chat}}<p>It will be linked to the {{.Chat}} user with the ID <code>{{.User}}</code>. The agent will be able to use your {{.Provider}} account when that person asks it something in {{.Chat}}.{{if eq .Chat "Slack"}} To check your ID, open your Slack profile and choose Copy member ID.{{end}}</p>
<p class="warn"><strong>Continue only if you just asked the agent for this in {{.Chat}}.</strong> If someone else asked, or sent you this link, close this page.</p>
{{else}}<p>It will be linked to the chat user <code>{{.User}}</code>. The agent in that user's chats will be able to use your {{.Provider}} account.</p>
<p class="warn"><strong>Continue only if you just asked for this in your own chat.</strong> If someone sent you this link, close this page.</p>
{{end}}{{if .Host}}<p class="warn">You'll sign in at <strong>{{.Host}}</strong>, an address chosen by <strong>{{.ChosenBy}}</strong>. Continue only if you know them and recognize the address.</p>
{{end}}<form method="post" action="start">
<input type="hidden" name="state" value="{{.State}}">
<input type="hidden" name="secret" value="{{.Secret}}">
<button type="submit">Continue to {{if .Host}}{{.Host}}{{else}}{{.Provider}}{{end}}</button>
</form>
</body>
</html>
`))
