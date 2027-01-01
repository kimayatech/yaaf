package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/triggers"
	"github.com/kimayatech/yaaf/spec"
)

// gitHubEventsPath is where a GitHub App's events go, before the id of its Git access. An app
// has one address for all of its events.
const gitHubEventsPath = "/v1/github-events/"

func (s *Server) gitHubEventRoutes() {
	s.mux.HandleFunc("GET /v1/git-access/{id}/events", s.handleGitHubHook)
	s.mux.HandleFunc("POST /v1/git-access/{id}/events", s.handleGitHubHookSet)
	s.mux.HandleFunc("POST "+gitHubEventsPath+"{id}", s.handleGitHubEvent)
}

const maxEarlierSecrets = 8

// gitHubHook is what yaaf set on a GitHub App so that its events arrive. The vault has it.
type gitHubHook struct {
	AppID  string `json:"appId"`
	Slug   string `json:"slug"`
	URL    string `json:"url"`
	Secret string `json:"secret"`
	// Earlier secrets still count while GitHub may not have the new one: first the last that
	// GitHub is known to have, then those that it didn't confirm.
	Earlier []string `json:"earlier,omitempty"`
}

func gitHubHookName(a enterprise.GitAccess) string {
	return gitAccessSecretName(a.TenantID, a.ID) + ":events"
}

// gitHubHookOf returns nil if events aren't on, or were for another app.
func (s *Server) gitHubHookOf(ctx context.Context, a enterprise.GitAccess) (*gitHubHook, error) {
	raw, found, err := s.Vault.GetWorkspaceSecretStrict(ctx, gitHubHookName(a))
	if err != nil || !found {
		return nil, err
	}
	var h gitHubHook
	if err := json.Unmarshal([]byte(raw), &h); err != nil {
		return nil, fmt.Errorf("reading what was set on the app: %w", err)
	}
	if a.Kind != enterprise.GitAccessGitHubApp || h.AppID != a.AppID {
		return nil, nil
	}
	return &h, nil
}

func (s *Server) saveGitHubHook(a enterprise.GitAccess, h gitHubHook) error {
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return s.Vault.StoreWorkspaceSecret(gitHubHookName(a), string(b), "")
}

// gitHubApp is a GitHub App as GitHub describes it.
type gitHubApp struct {
	Slug        string            `json:"slug"`
	HTMLURL     string            `json:"html_url"`
	Events      []string          `json:"events"`
	Permissions map[string]string `json:"permissions"`
	hookURL     string
}

// askGitHubApp reads the app of an entry, and where its events go.
func (s *Server) askGitHubApp(ctx context.Context, a enterprise.GitAccess) (app gitHubApp, api, token string, err error) {
	key, ok, err := s.Vault.GetWorkspaceSecretStrict(ctx, gitAccessSecretName(a.TenantID, a.ID))
	if err != nil || !ok {
		log.Printf("git access %s: reading its credential: found %v, %v", a.ID, ok, err)
		return app, "", "", errors.New("could not read the app's private key")
	}
	if token, err = signInAsApp(a, key); err != nil {
		return app, "", "", err
	}
	api = s.GitHubAPI(gitHost(a))
	status, msg, err := s.callGitHub(ctx, http.MethodGet, api+"/app", token, nil, &app)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("GitHub answered %d: %s", status, msg)
	}
	if err == nil && app.Slug == "" {
		err = errors.New("GitHub didn't say what the app is called")
	}
	if err != nil {
		return app, "", "", err
	}
	var config struct {
		URL string `json:"url"`
	}
	switch status, msg, err := s.callGitHub(ctx, http.MethodGet, api+"/app/hook/config", token, nil, &config); {
	case err != nil:
		return app, "", "", err
	case status != http.StatusOK && status != http.StatusNotFound: // it has none yet
		return app, "", "", fmt.Errorf("GitHub answered %d: %s", status, msg)
	}
	app.hookURL = config.URL
	return app, api, token, nil
}

// gitHubHookView says whether events arrive, and what is left to do on GitHub.
type gitHubHookView struct {
	// On says that the app sends its events to this server.
	On  bool   `json:"on"`
	URL string `json:"url,omitempty"`
	// OtherURL is where the app sends them instead.
	OtherURL string `json:"otherUrl,omitempty"`
	App      string `json:"app"`
	AppURL   string `json:"appUrl,omitempty"`
	// Events are those that someone ticked in the app's settings. GitHub sends no other ones.
	Events []string `json:"events"`
}

func viewGitHubHook(app gitHubApp, h *gitHubHook, url string) gitHubHookView {
	v := gitHubHookView{URL: url, App: app.Slug, AppURL: app.HTMLURL, Events: app.Events}
	if v.Events == nil {
		v.Events = []string{}
	}
	v.On = h != nil && app.hookURL == h.URL
	if app.hookURL != url && !v.On {
		v.OtherURL = app.hookURL
	}
	return v
}

func (s *Server) gitHubAppFor(w http.ResponseWriter, r *http.Request) (enterprise.GitAccess, enterprise.Principal, bool) {
	a, p, ok := s.gitAccessFor(w, r)
	if ok && a.Kind != enterprise.GitAccessGitHubApp {
		writeErr(w, http.StatusBadRequest, "events need Git access with a GitHub App")
		ok = false
	}
	return a, p, ok
}

func (s *Server) gitHubEventsURL(a enterprise.GitAccess) string {
	if s.PublicURL == "" {
		return ""
	}
	return strings.TrimRight(s.PublicURL, "/") + gitHubEventsPath + a.ID
}

func (s *Server) handleGitHubHook(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.gitHubAppFor(w, r)
	if !ok {
		return
	}
	h, err := s.gitHubHookOf(r.Context(), a)
	if err != nil {
		s.gitAccessError(w, err)
		return
	}
	app, _, _, err := s.askGitHubApp(r.Context(), a)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	// The app's own events are known by its name, which can change on GitHub.
	if h != nil && h.Slug != app.Slug {
		if now, err := s.gitHubHookOf(r.Context(), a); err == nil && now != nil {
			now.Slug = app.Slug
			err = s.saveGitHubHook(a, *now)
			if err != nil {
				log.Printf("git access %s: saving the app's new name: %v", a.ID, err)
			}
		}
	}
	writeJSON(w, http.StatusOK, viewGitHubHook(app, h, s.gitHubEventsURL(a)))
}

// handleGitHubHookSet has a GitHub App send its events here, signed with a new secret.
func (s *Server) handleGitHubHookSet(w http.ResponseWriter, r *http.Request) {
	a, p, ok := s.gitHubAppFor(w, r)
	if !ok {
		return
	}
	var in struct {
		Replace bool `json:"replace"` // another address that the app has
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	url := s.gitHubEventsURL(a)
	if !strings.HasPrefix(url, "https://") {
		writeErr(w, http.StatusBadRequest, "GitHub needs an https address of this server. Set YAAF_PUBLIC_URL to it")
		return
	}
	old, err := s.gitHubHookOf(r.Context(), a)
	if err != nil {
		s.gitAccessError(w, err)
		return
	}
	app, api, token, err := s.askGitHubApp(r.Context(), a)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if app.hookURL != "" && app.hookURL != url && (old == nil || app.hookURL != old.URL) && !in.Replace {
		writeErr(w, http.StatusConflict, "the app sends its events to "+app.hookURL+" already. Use an app of its own for yaaf, or replace that address")
		return
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	h := gitHubHook{AppID: a.AppID, Slug: app.Slug, URL: url, Secret: hex.EncodeToString(b)}
	if old != nil {
		h.Earlier = append(slices.Clone(old.Earlier), old.Secret)
		if len(h.Earlier) > maxEarlierSecrets {
			h.Earlier = slices.Delete(h.Earlier, 1, 2)
		}
	}
	if err := s.saveGitHubHook(a, h); err != nil {
		s.gitAccessError(w, err)
		return
	}
	var set struct{}
	status, msg, err := s.callGitHub(r.Context(), http.MethodPatch, api+"/app/hook/config", token,
		map[string]string{"url": url, "content_type": "json", "insecure_ssl": "0", "secret": h.Secret}, &set)
	switch {
	case err == nil && status == http.StatusNotFound:
		err = errors.New("the app has no webhook. In its settings on GitHub, tick Active under Webhook, enter " + url + " as the address, and try again")
	case err == nil && status != http.StatusOK:
		err = fmt.Errorf("GitHub answered %d: %s", status, msg)
	}
	if err != nil {
		// GitHub may have taken it before the error. So all of them count until a try succeeds.
		writeErr(w, http.StatusBadGateway, "could not set the address on the app: "+err.Error())
		return
	}
	h.Earlier = nil
	if err := s.saveGitHubHook(a, h); err != nil {
		s.gitAccessError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "git_access.events_on", a.ID, map[string]any{"app": app.Slug, "url": url})
	app.hookURL = url
	writeJSON(w, http.StatusOK, viewGitHubHook(app, &h, url))
}

// allowGitHubTrigger checks what a trigger for GitHub's events needs, and answers the request
// if something is missing.
func (s *Server) allowGitHubTrigger(w http.ResponseWriter, r *http.Request, t enterprise.Trigger, rec store.AgentRecord) bool {
	sp := rec.ActiveSpec()
	if in, ok := rec.SpecFor(t.Environment); ok {
		sp = in
	}
	code, msg, err := s.gitHubTriggerProblem(r.Context(), t, sp.Runtime.Harness)
	if err != nil {
		s.gitAccessError(w, err)
		return false
	}
	if msg != "" {
		writeErr(w, code, msg)
		return false
	}
	return true
}

// gitHubTriggerProblem says why a trigger can't take events of GitHub for an agent with
// that harness, or "". err is for a Git access that is missing or can't be read.
func (s *Server) gitHubTriggerProblem(ctx context.Context, t enterprise.Trigger, harness string) (code int, msg string, err error) {
	a, err := s.Governance.GitAccessByID(t.TenantID, t.GitHub.GitAccessID)
	if err != nil {
		return 0, "", err
	}
	h, err := s.gitHubHookOf(ctx, a)
	if err != nil {
		return 0, "", err
	}
	if h == nil {
		return http.StatusConflict, "this Git access doesn't receive events yet. An admin can turn them on", nil
	}
	if t.GitHub.Checkout && harness == spec.HarnessDemo {
		return http.StatusBadRequest, "agents with the " + spec.HarnessDemo + " harness can't work in repositories", nil
	}
	return 0, "", nil
}

func signedByGitHub(h *gitHubHook, header string, body []byte) bool {
	got, err := hex.DecodeString(strings.TrimPrefix(header, "sha256="))
	if err != nil || !strings.HasPrefix(header, "sha256=") {
		return false
	}
	return slices.ContainsFunc(append([]string{h.Secret}, h.Earlier...), func(secret string) bool {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		return hmac.Equal(got, mac.Sum(nil))
	})
}

// handleGitHubEvent takes an event of a GitHub App, and gives it to the workspace's triggers.
func (s *Server) handleGitHubEvent(w http.ResponseWriter, r *http.Request) {
	body, ok := readEvent(w, r)
	if !ok {
		return
	}
	a, err := s.Governance.GitAccessAnywhere(r.PathValue("id"))
	var h *gitHubHook
	if err == nil {
		h, err = s.gitHubHookOf(r.Context(), a)
	}
	if err != nil && !errors.Is(err, enterprise.ErrNotFound) {
		log.Printf("github events: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return
	}
	if h == nil || !signedByGitHub(h, r.Header.Get("X-Hub-Signature-256"), body) {
		writeErr(w, http.StatusUnauthorized, "events don't arrive here, or the signature is wrong")
		return
	}
	event, err := triggers.ParseEvent(body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error()+". In the app's settings, the webhook's content type must be application/json")
		return
	}
	name := r.Header.Get("X-GitHub-Event")
	if err := s.knowledgeHearsPush(a, name, event); err != nil {
		log.Printf("github events: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return
	}
	workID, err := s.workHearsGitHub(r.Context(), a, name, body)
	if err != nil {
		log.Printf("github events: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return
	}
	out, err := s.gitHubEvent(a, h, name, r.Header.Get("X-GitHub-Delivery"), body, event)
	out.Work = workID
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return
	}
	writeJSON(w, http.StatusAccepted, out)
}

// gitHubSource returns the address of the repository that an event is about, or why the event is
// for no trigger at all.
func gitHubSource(a enterprise.GitAccess, h *gitHubHook, event any) (url, ignored string) {
	full, _ := triggers.Text(event, "repository.full_name")
	if full == "" {
		return "", "it has no repository"
	}
	url = "https://" + gitHost(a) + "/" + full
	if !a.Covers(url) {
		return "", "the Git access isn't for " + full
	}
	// Else an agent's own comment, label or branch would start it again.
	if sender, _ := triggers.Text(event, "sender.login"); strings.EqualFold(sender, h.Slug+"[bot]") {
		return "", "the app itself caused it"
	}
	return url, ""
}

const causedByBot = "a bot caused it"

func byBot(event any) bool {
	kind, _ := triggers.Text(event, "sender.type")
	return kind == "Bot"
}

// gitHubWouldIgnore says why an example of an event doesn't count for a trigger, or "". The
// event's name isn't in it, so any that the trigger is for will do.
func (s *Server) gitHubWouldIgnore(ctx context.Context, t enterprise.Trigger, event any) (string, error) {
	a, err := s.Governance.GitAccessByID(t.TenantID, t.GitHub.GitAccessID)
	if errors.Is(err, enterprise.ErrNotFound) {
		return "its Git access is gone", nil
	}
	if err != nil {
		return "", err
	}
	h, err := s.gitHubHookOf(ctx, a)
	if err != nil {
		return "", err
	}
	if h == nil {
		return "events aren't on for its Git access", nil
	}
	url, why := gitHubSource(a, h, event)
	if why != "" {
		return why, nil
	}
	action, _ := triggers.Text(event, "action")
	for _, name := range t.GitHub.Events {
		name, _, _ = strings.Cut(name, ".")
		if why = t.GitHub.Unmet(name, action, url); why == "" {
			break
		}
	}
	if why == "" && byBot(event) && !t.GitHub.Bots {
		why = causedByBot
	}
	return why, nil
}

type gitHubEventAnswer struct {
	// Ignored is why the event is for no trigger at all.
	Ignored  string                                `json:"ignored,omitempty"`
	Triggers map[string]enterprise.TriggerDelivery `json:"triggers,omitempty"`
	// Work is the piece of work that the event says something about.
	Work string `json:"work,omitempty"`
}

func (s *Server) gitHubEvent(a enterprise.GitAccess, h *gitHubHook, name, delivery string, body []byte, event any) (gitHubEventAnswer, error) {
	none := func(why string) (gitHubEventAnswer, error) { return gitHubEventAnswer{Ignored: why}, nil }
	action, _ := triggers.Text(event, "action")
	url, why := gitHubSource(a, h, event)
	if why != "" {
		return none(why)
	}
	all, err := s.Governance.Triggers(func(t enterprise.Trigger) bool {
		return t.TenantID == a.TenantID && t.GitHub != nil && t.GitHub.GitAccessID == a.ID && t.GitHub.Unmet(name, action, url) == ""
	})
	if err != nil {
		log.Printf("github events: %v", err)
		return gitHubEventAnswer{}, errNotSaved
	}
	// GitHub signs neither a time nor the delivery's id. So the event itself says whether it
	// came before.
	id := body
	if name == "repository_dispatch" || name == "workflow_dispatch" {
		// Two of these can be the same to the letter, as nothing in them says when. So the
		// delivery's id has to tell them apart, although GitHub doesn't sign it.
		id = append(append(slices.Clone(body), '\n'), delivery...)
	}
	sum := sha256.Sum256(id)
	out := gitHubEventAnswer{Triggers: map[string]enterprise.TriggerDelivery{}}
	var failed error
	for _, t := range all {
		if byBot(event) && !t.GitHub.Bots {
			d := enterprise.TriggerDelivery{Status: "ignored", Reason: causedByBot}
			s.rememberDelivery(t, d)
			out.Triggers[t.ID] = d
			continue
		}
		repository := ""
		if t.GitHub.Checkout {
			repository = url
		}
		d, _, err := s.fireTrigger(t, hex.EncodeToString(sum[:]), event, repository)
		if err != nil {
			failed = err
			continue
		}
		out.Triggers[t.ID] = d
	}
	if len(all) == 0 {
		return none("no trigger is for it")
	}
	return out, failed
}

// jobRepositories is what a job's thread works in, if not in what its agent does. The agent's
// own settings for the repository count.
func jobRepositories(sp spec.AgentSpec, url string) []spec.Repository {
	if url == "" {
		return nil
	}
	for _, r := range sp.Runtime.Repositories {
		if strings.EqualFold(r.URL, url) {
			return []spec.Repository{r}
		}
	}
	return []spec.Repository{{URL: url}}
}
