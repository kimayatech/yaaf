package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/fleet"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/spec"
)

func (s *Server) gitAccessRoutes() {
	s.mux.HandleFunc("GET /v1/git-access", s.handleGitAccesses)
	s.mux.HandleFunc("POST /v1/git-access", s.handleGitAccessSave)
	s.mux.HandleFunc("PUT /v1/git-access/{id}", s.handleGitAccessSave)
	s.mux.HandleFunc("DELETE /v1/git-access/{id}", s.handleGitAccessDelete)
	s.mux.HandleFunc("POST /v1/git-access/{id}/test", s.handleGitAccessTest)
	s.gitHubEventRoutes()
}

// gitAccessSecretName is under the prefix that Vault.PurgeTenant removes. The API for
// secrets doesn't list it, and tool servers can't name it.
func gitAccessSecretName(tenant, id string) string { return "__tenant:" + tenant + ":git:" + id }

func (s *Server) gitAccessError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, enterprise.ErrNotFound):
		writeErrCode(w, http.StatusNotFound, codeNotFound, "Git access not found")
	case errors.Is(err, enterprise.ErrConflict):
		writeErr(w, http.StatusConflict, strings.TrimPrefix(err.Error(), enterprise.ErrConflict.Error()+": "))
	default:
		log.Printf("git access: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not read or save the Git access; try again")
	}
}

func (s *Server) handleGitAccesses(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	all, err := s.Governance.GitAccesses(s.ownTenant(p))
	if err != nil {
		s.gitAccessError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"gitAccess": all})
}

func (s *Server) gitAccessFor(w http.ResponseWriter, r *http.Request) (enterprise.GitAccess, enterprise.Principal, bool) {
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return enterprise.GitAccess{}, p, false
	}
	a, err := s.Governance.GitAccessByID(s.ownTenant(p), r.PathValue("id"))
	if err != nil {
		s.gitAccessError(w, err)
		return a, p, false
	}
	return a, p, true
}

// gitHost is where an entry's credential goes. All of its repositories are there.
func gitHost(a enterprise.GitAccess) string {
	scheme, rest := "", a.Repositories[0]
	if in, ok := strings.CutPrefix(rest, "http://"); ok {
		scheme, rest = "http://", in
	}
	host, _, _ := strings.Cut(rest, "/")
	return scheme + host
}

// handleGitAccessSave creates an entry or replaces one. The credential is never returned,
// and can be left out to keep the one that is there.
func (s *Server) handleGitAccessSave(w http.ResponseWriter, r *http.Request) {
	var old enterprise.GitAccess
	var p enterprise.Principal
	var ok bool
	if r.Method == http.MethodPut {
		old, p, ok = s.gitAccessFor(w, r)
	} else {
		p, ok = s.authorize(w, r, enterprise.RoleAdmin)
	}
	if !ok {
		return
	}
	var in struct {
		Kind         string   `json:"kind"`
		Repositories []string `json:"repositories"`
		Push         []string `json:"push"`
		PullRequests bool     `json:"pullRequests"`
		AppID        string   `json:"appId"`
		Username     string   `json:"username"`
		PrivateKey   string   `json:"privateKey"`
		Token        string   `json:"token"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 256<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	a := enterprise.GitAccess{
		ID: old.ID, Kind: in.Kind, Repositories: in.Repositories, Push: in.Push, PullRequests: in.PullRequests, AppID: in.AppID, Username: in.Username,
		TenantID: s.ownTenant(p), CreatedBy: p.Subject, CreatedAt: old.CreatedAt,
	}
	if old.ID != "" {
		a.CreatedBy = old.CreatedBy
	}
	if err := a.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	secret, field, other := strings.TrimSpace(in.Token), "token", in.PrivateKey
	if a.Kind == enterprise.GitAccessGitHubApp {
		secret, field, other = strings.TrimSpace(in.PrivateKey), "privateKey", in.Token
	}
	switch {
	case other != "":
		writeErr(w, http.StatusBadRequest, "this kind of Git access takes "+field+" only")
		return
	case secret == "" && old.ID == "":
		writeErr(w, http.StatusBadRequest, field+" is required")
		return
	case secret == "" && (old.Kind != a.Kind || gitHost(old) != gitHost(a) || old.AppID != a.AppID):
		// Else someone could send a credential that they can't read to a host of theirs.
		writeErr(w, http.StatusBadRequest, field+" is required again, because the kind, the app or the host changed")
		return
	case strings.ContainsAny(secret, "\r\n") && a.Kind == enterprise.GitAccessToken:
		writeErr(w, http.StatusBadRequest, "token can't have line breaks")
		return
	}
	if secret != "" && a.Kind == enterprise.GitAccessGitHubApp {
		if _, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(secret)); err != nil {
			writeErr(w, http.StatusBadRequest, "privateKey must be the .pem file that GitHub gave you for the app")
			return
		}
	}
	if s.Vault == nil {
		writeErr(w, http.StatusInternalServerError, "vault not configured: the credential cannot be stored")
		return
	}
	if err := s.Governance.CheckGitAccess(&a); err != nil {
		s.gitAccessError(w, err)
		return
	}
	before, unread := "", false
	if secret != "" {
		if old.ID != "" {
			var err error
			if before, _, err = s.Vault.GetWorkspaceSecretStrict(r.Context(), gitAccessSecretName(a.TenantID, a.ID)); err != nil {
				// The new one may be the repair for this.
				log.Printf("git access %s: reading the credential that is being replaced: %v", a.ID, err)
				unread = !errors.Is(err, vault.ErrWrongKey)
			}
		}
		if err := s.Vault.StoreWorkspaceSecret(gitAccessSecretName(a.TenantID, a.ID), secret, ""); err != nil {
			s.gitAccessError(w, fmt.Errorf("storing the credential: %w", err))
			return
		}
	}
	a, err := s.Governance.SaveGitAccess(a)
	if err != nil {
		// The entry may still name the host from before, which must not get the new credential.
		name := gitAccessSecretName(a.TenantID, a.ID)
		switch {
		case secret == "":
		case before == "":
			s.Vault.DeleteWorkspaceSecret(name)
		default:
			if e := s.Vault.StoreWorkspaceSecret(name, before, ""); e != nil {
				log.Printf("git access %s: putting its credential back: %v", a.ID, e)
				s.Vault.DeleteWorkspaceSecret(name)
				unread = true
			}
		}
		if unread {
			log.Printf("git access: %v", err)
			writeErr(w, http.StatusInternalServerError, "could not save the Git access, and its old credential is gone. Enter the credential again")
			return
		}
		s.gitAccessError(w, err)
		return
	}
	action, code := "git_access.updated", http.StatusOK
	if old.ID == "" {
		action, code = "git_access.created", http.StatusCreated
	}
	s.Governance.RecordAudit(p, action, a.ID, map[string]any{
		"kind": a.Kind, "repositories": a.Repositories, "push": a.Push, "pullRequests": a.PullRequests, "newCredential": secret != "",
	})
	writeJSON(w, code, a)
}

func (s *Server) handleGitAccessDelete(w http.ResponseWriter, r *http.Request) {
	a, p, ok := s.gitAccessFor(w, r)
	if !ok {
		return
	}
	// The credential first: without its entry, nobody would see that it is still there.
	if _, err := s.Vault.RemoveWorkspaceSecret(gitAccessSecretName(a.TenantID, a.ID)); err != nil {
		s.gitAccessError(w, err)
		return
	}
	s.Vault.DeleteWorkspaceSecret(gitHubHookName(a))
	if err := s.Governance.DeleteGitAccess(a.ID); err != nil {
		s.gitAccessError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "git_access.deleted", a.ID, map[string]any{"repositories": a.Repositories})
	w.WriteHeader(http.StatusNoContent)
}

// handleGitAccessTest tries an entry's credential on one repository.
func (s *Server) handleGitAccessTest(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.gitAccessFor(w, r)
	if !ok {
		return
	}
	var in struct {
		Repository string `json:"repository"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	repo := spec.Repository{URL: strings.TrimSpace(in.Repository), Push: a.Push}
	if !strings.Contains(repo.URL, "://") {
		repo.URL = "https://" + repo.URL
	}
	if err := repo.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, covers := enterprise.GitAccessFor([]enterprise.GitAccess{a}, repo.URL); !covers {
		writeErr(w, http.StatusBadRequest, "this entry isn't for "+repo.URL)
		return
	}
	out := map[string]any{"ok": true}
	if err := s.tryGitAccess(r.Context(), a, repo); err != nil {
		out = map[string]any{"ok": false, "error": err.Error()}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) tryGitAccess(ctx context.Context, a enterprise.GitAccess, repo spec.Repository) error {
	c, err := s.credentialOf(ctx, a, repo, false)
	if err != nil {
		return err
	}
	if a.PullRequests {
		if _, err := s.credentialOf(ctx, a, repo, true); err != nil {
			return err
		}
	}
	service := "git-upload-pack"
	if len(repo.Push) > 0 {
		service = "git-receive-pack"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, repo.URL+"/info/refs?service="+service, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "git/yaaf")
	req.SetBasicAuth(c.User(), c.Token)
	resp, err := s.probeClient(false).Do(req)
	if err != nil {
		return fmt.Errorf("the Git host can't be reached: %w", withoutURL(err))
	}
	defer resp.Body.Close()
	may := "read"
	if len(repo.Push) > 0 {
		may = "push to"
	}
	switch {
	case resp.StatusCode == http.StatusOK && strings.Contains(resp.Header.Get("Content-Type"), service):
		return nil
	case resp.StatusCode == http.StatusOK:
		return errors.New("there is no Git repository at this address")
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return errors.New("the repository has moved. Use its new address")
	}
	return fmt.Errorf("the credential can't %s this repository, or it doesn't exist (the Git host answered %d)", may, resp.StatusCode)
}

/* ---- Runs ---- */

// repositoriesRefused is why a run can't have its repositories. Asking again won't change it.
type repositoriesRefused string

func (e repositoriesRefused) Error() string      { return string(e) }
func (repositoriesRefused) Is(target error) bool { return target == errRepositoriesRefused }

var errRepositoriesRefused = errors.New("repositories refused")

// checkRepositories refuses to save repositories that a run couldn't have: with branches
// that the workspace's Git access doesn't let agents push.
func (s *Server) checkRepositories(tenant string, repos []spec.Repository) error {
	_, err := s.withPushBranches(tenant, repos)
	return err
}

// allowRepositories checks the repositories that a new thread is to have, and answers the
// request if it can't have them.
func (s *Server) allowRepositories(w http.ResponseWriter, tenant string, sp spec.AgentSpec, repos []spec.Repository, isEndUser bool) bool {
	switch {
	case len(repos) == 0:
		return true
	case isEndUser:
		writeErr(w, http.StatusForbidden, "only a developer key can set a thread's repositories")
		return false
	case sp.Runtime.Harness == spec.HarnessDemo:
		writeErr(w, http.StatusBadRequest, "agents with the "+spec.HarnessDemo+" harness can't work in repositories")
		return false
	}
	if err := s.checkRepositories(tenant, repos); err != nil {
		code := http.StatusBadRequest
		if !errors.Is(err, errRepositoriesRefused) {
			code = http.StatusInternalServerError
		}
		writeErr(w, code, err.Error())
		return false
	}
	return true
}

// withPushBranches returns the repositories with the branches that the agent may push.
func (s *Server) withPushBranches(tenant string, repos []spec.Repository) ([]spec.Repository, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	repos = slices.Clone(repos)
	if err := spec.ValidateRepositories(repos); err != nil {
		return nil, repositoriesRefused(err.Error())
	}
	all, err := s.Governance.GitAccesses(tenant)
	if err != nil {
		log.Printf("git access: %v", err)
		return nil, errors.New("could not read the workspace's Git access; try again")
	}
	for i := range repos {
		// A repository without an entry can only be read, if it is public.
		access, _ := enterprise.GitAccessFor(all, repos[i].URL)
		push, err := repos[i].NarrowPush(access.Push)
		if err != nil {
			return nil, repositoriesRefused(err.Error())
		}
		// One that the agent may only read gets the tools for pull requests if it asks for them.
		repos[i].PullRequests = access.PullRequests && (!repos[i].ReadOnly || repos[i].PullRequests)
		repos[i].Push, repos[i].ReadOnly = push, false
	}
	return repos, nil
}

// repositoriesForRun returns what a run that is about to start works in: its thread's
// repositories, or else its agent's.
func (s *Server) repositoriesForRun(sp spec.AgentSpec, ofThread []spec.Repository, onBuiltIn bool) ([]spec.Repository, error) {
	repos := sp.Runtime.Repositories
	if len(ofThread) > 0 {
		repos = ofThread
	}
	if len(repos) == 0 {
		return nil, nil
	}
	if onBuiltIn && s.Governance.AuthEnforced() && !s.inOperatorOrg(runTenant(sp)) {
		return nil, repositoriesRefused("agents with Git repositories can't run on the shared cluster. Connect a cluster of your own under Fleet and select it for this agent, or remove the repositories")
	}
	return s.withPushBranches(runTenant(sp), repos)
}

// gitRun is what the built-in agent plane's runs may ask credentials for.
type gitRun struct {
	tenant string
	repos  []spec.Repository
}

// RepositoryCredential implements gitproxy.Broker for the built-in agent plane.
func (s *Server) RepositoryCredential(ctx context.Context, runID, url string, _ bool) (gitproxy.Credential, error) {
	v, _ := s.gitRuns.Load(runID)
	run, _ := v.(gitRun)
	return s.credentialForRun(ctx, run.tenant, run.repos, url, false)
}

// PullRequestCredential implements gitproxy.Broker for the built-in agent plane.
func (s *Server) PullRequestCredential(ctx context.Context, runID, url string) (gitproxy.Credential, error) {
	v, _ := s.gitRuns.Load(runID)
	run, _ := v.(gitRun)
	return s.credentialForRun(ctx, run.tenant, run.repos, url, true)
}

// credentialForRun returns the credential for one of a run's repositories, or for its pull
// requests.
func (s *Server) credentialForRun(ctx context.Context, tenant string, repos []spec.Repository, url string, pulls bool) (gitproxy.Credential, error) {
	i := slices.IndexFunc(repos, func(r spec.Repository) bool { return r.URL == url })
	if i < 0 {
		return gitproxy.Credential{}, errors.New("it isn't one of the run's repositories")
	}
	all, err := s.Governance.GitAccesses(tenant)
	if err != nil {
		log.Printf("git access: %v", err)
		return gitproxy.Credential{}, mayPass(errors.New("could not read the workspace's Git access"))
	}
	a, ok := enterprise.GitAccessFor(all, url)
	if pulls && (!repos[i].PullRequests || !a.PullRequests) {
		return gitproxy.Credential{}, errors.New("the workspace's Git access doesn't let agents work with its pull requests")
	}
	if !ok {
		return gitproxy.Credential{Expires: time.Now().Add(credentialsFor)}, nil
	}
	return s.credentialOf(ctx, a, repos[i], pulls)
}

// mayPass marks an error that can be over in a moment, so that a cluster asks again.
func mayPass(err error) error { return passing{err} }

type passing struct{ error }

func (passing) Is(target error) bool { return target == fleet.ErrMayPass }
func (p passing) Unwrap() error      { return p.error }

// credentialsFor is how long an agent plane uses a credential that doesn't end by itself.
// After that it asks again, and gets none if an admin has removed the access.
const credentialsFor = 30 * time.Minute

func (s *Server) credentialOf(ctx context.Context, a enterprise.GitAccess, repo spec.Repository, pulls bool) (gitproxy.Credential, error) {
	secret, ok, err := s.Vault.GetWorkspaceSecretStrict(ctx, gitAccessSecretName(a.TenantID, a.ID))
	if err != nil || !ok {
		log.Printf("git access %s: reading its credential: found %v, %v", a.ID, ok, err)
		failed := errors.New("could not read the credential of the workspace's Git access")
		if err != nil && !errors.Is(err, vault.ErrWrongKey) {
			failed = mayPass(failed)
		}
		return gitproxy.Credential{}, failed
	}
	if a.Kind == enterprise.GitAccessToken {
		return gitproxy.Credential{Username: a.Username, Token: secret, Expires: time.Now().Add(credentialsFor)}, nil
	}
	return s.gitHubToken(ctx, a, secret, repo, pulls)
}
