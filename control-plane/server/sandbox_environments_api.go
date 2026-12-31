package server

import (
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
	"github.com/kimayatech/yaaf/spec"
)

func (s *Server) sandboxEnvironmentRoutes() {
	s.mux.HandleFunc("GET /v1/sandbox-environments", s.handleSandboxEnvironments)
	s.mux.HandleFunc("POST /v1/sandbox-environments", s.handleSandboxEnvironmentSave)
	s.mux.HandleFunc("GET /v1/sandbox-environments/{id}", s.handleSandboxEnvironment)
	s.mux.HandleFunc("PUT /v1/sandbox-environments/{id}", s.handleSandboxEnvironmentSave)
	s.mux.HandleFunc("DELETE /v1/sandbox-environments/{id}", s.handleSandboxEnvironmentDelete)
	s.mux.HandleFunc("POST /v1/sandbox-environments/{id}/rebuild", s.handleSandboxEnvironmentRebuild)
}

// sandboxEnvironmentView is an environment with the agents that use it.
type sandboxEnvironmentView struct {
	enterprise.SandboxEnvironment
	Agents []agentRef `json:"agents"`
}

type agentRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// agentsWith lists those of all agents in the environment's workspace that use an environment in their latest version,
// or in one that is deployed.
func agentsWith(all []store.AgentRecord, e enterprise.SandboxEnvironment) []agentRef {
	out := []agentRef{}
	uses := func(sp spec.AgentSpec) bool {
		ref := sp.Runtime.SandboxEnvironment
		return ref != "" && (ref == e.ID || strings.EqualFold(ref, e.Name))
	}
	for _, rec := range all {
		if rec.Archived || agentTenant(rec) != e.TenantID {
			continue
		}
		used := uses(rec.ActiveSpec())
		for _, version := range rec.Environments {
			used = used || uses(rec.Versions[version])
		}
		if used {
			out = append(out, agentRef{ID: rec.ID, Name: rec.ActiveSpec().Metadata.Name})
		}
	}
	slices.SortFunc(out, func(a, b agentRef) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (s *Server) handleSandboxEnvironments(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	all, err := s.Governance.SandboxEnvironments(s.ownTenant(p))
	if err != nil {
		s.sandboxEnvironmentError(w, err)
		return
	}
	out := make([]sandboxEnvironmentView, len(all))
	var agents []store.AgentRecord
	if len(all) > 0 {
		agents = s.Store.ListAgents() // once: it can be a lot to read
	}
	for i, e := range all {
		out[i] = sandboxEnvironmentView{e, agentsWith(agents, e)}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sandboxEnvironments": out, "packageRegistryHosts": spec.RegistryHosts})
}

// sandboxEnvironmentFor authorizes the caller and finds the environment in the path.
func (s *Server) sandboxEnvironmentFor(w http.ResponseWriter, r *http.Request, minRole enterprise.Role) (enterprise.SandboxEnvironment, enterprise.Principal, bool) {
	p, ok := s.authorize(w, r, minRole)
	if !ok {
		return enterprise.SandboxEnvironment{}, p, false
	}
	e, err := s.Governance.SandboxEnvironment(s.ownTenant(p), r.PathValue("id"))
	if err != nil {
		s.sandboxEnvironmentError(w, err)
		return e, p, false
	}
	return e, p, true
}

func (s *Server) sandboxEnvironmentError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, enterprise.ErrNotFound):
		writeErrCode(w, http.StatusNotFound, codeNotFound, "sandbox environment not found")
	case errors.Is(err, enterprise.ErrConflict):
		writeErr(w, http.StatusConflict, strings.TrimPrefix(err.Error(), enterprise.ErrConflict.Error()+": "))
	default:
		log.Printf("sandbox environments: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not read or save the sandbox environment; try again")
	}
}

func (s *Server) handleSandboxEnvironment(w http.ResponseWriter, r *http.Request) {
	if e, _, ok := s.sandboxEnvironmentFor(w, r, enterprise.RoleViewer); ok {
		writeJSON(w, http.StatusOK, sandboxEnvironmentView{e, agentsWith(s.Store.ListAgents(), e)})
	}
}

// handleSandboxEnvironmentSave creates an environment, or replaces one. The next run of an
// agent gets the change.
func (s *Server) handleSandboxEnvironmentSave(w http.ResponseWriter, r *http.Request) {
	var old enterprise.SandboxEnvironment
	var p enterprise.Principal
	var ok bool
	if r.Method == http.MethodPut {
		old, p, ok = s.sandboxEnvironmentFor(w, r, enterprise.RoleAdmin)
	} else {
		p, ok = s.authorize(w, r, enterprise.RoleAdmin)
	}
	if !ok {
		return
	}
	var in spec.SandboxEnvironment
	dec := json.NewDecoder(io.LimitReader(r.Body, 256<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	in.ID, in.Revision = old.ID, old.Revision
	if err := in.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	e := enterprise.SandboxEnvironment{SandboxEnvironment: in, TenantID: s.ownTenant(p), CreatedBy: p.Subject}
	action := "sandbox_environment.created"
	if old.ID != "" {
		action, e.CreatedBy, e.CreatedAt = "sandbox_environment.updated", old.CreatedBy, old.CreatedAt
		if !strings.EqualFold(in.Name, old.Name) {
			if by := s.agentsByName(old); len(by) > 0 {
				writeErr(w, http.StatusConflict, fmt.Sprintf("agents name this environment %q in runtime.sandboxEnvironment, so it can't be renamed: %s. Use its id %s there first", old.Name, strings.Join(by, ", "), old.ID))
				return
			}
		}
	}
	e, err := s.Governance.SaveSandboxEnvironment(e)
	if err != nil {
		s.sandboxEnvironmentError(w, err)
		return
	}
	s.Governance.RecordAudit(p, action, e.ID, map[string]any{
		"name": e.Name, "image": e.Image, "network": e.Network, "resources": e.Resources, "packages": e.Packages, "setupScript": e.SetupScript != "",
	})
	code := http.StatusOK
	if old.ID == "" {
		code = http.StatusCreated
	}
	writeJSON(w, code, sandboxEnvironmentView{e, agentsWith(s.Store.ListAgents(), e)})
}

// agentsByName are the agents that would lose the environment if it had another name.
func (s *Server) agentsByName(e enterprise.SandboxEnvironment) []string {
	e.ID = ""
	var out []string
	for _, a := range agentsWith(s.Store.ListAgents(), e) {
		out = append(out, a.Name)
	}
	return out
}

func (s *Server) handleSandboxEnvironmentDelete(w http.ResponseWriter, r *http.Request) {
	e, p, ok := s.sandboxEnvironmentFor(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	if agents := agentsWith(s.Store.ListAgents(), e); len(agents) > 0 {
		names := make([]string, len(agents))
		for i, a := range agents {
			names[i] = a.Name
		}
		writeErr(w, http.StatusConflict, "agents still use this sandbox environment: "+strings.Join(names, ", "))
		return
	}
	if err := s.Governance.DeleteSandboxEnvironment(e.TenantID, e.ID); err != nil {
		s.sandboxEnvironmentError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "sandbox_environment.deleted", e.ID, map[string]any{"name": e.Name})
	w.WriteHeader(http.StatusNoContent)
}

// handleSandboxEnvironmentRebuild makes the next run install the packages and run the setup
// script again, for example to get newer versions.
func (s *Server) handleSandboxEnvironmentRebuild(w http.ResponseWriter, r *http.Request) {
	e, p, ok := s.sandboxEnvironmentFor(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	e.Revision++
	e, err := s.Governance.SaveSandboxEnvironment(e)
	if err != nil {
		s.sandboxEnvironmentError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "sandbox_environment.rebuilt", e.ID, map[string]any{"name": e.Name})
	writeJSON(w, http.StatusOK, sandboxEnvironmentView{e, agentsWith(s.Store.ListAgents(), e)})
}

// environmentRefused is why a run can't have its environment. Asking again won't change it.
type environmentRefused string

func (e environmentRefused) Error() string      { return string(e) }
func (environmentRefused) Is(target error) bool { return target == errEnvironmentRefused }

var errEnvironmentRefused = errors.New("sandbox environment refused")

// checkSandboxEnvironment refuses to save an agent whose environment doesn't exist.
func (s *Server) checkSandboxEnvironment(sp spec.AgentSpec) error {
	_, err := s.sandboxEnvironmentOf(sp)
	return err
}

// sandboxEnvironmentOf returns the environment that an agent works in, or nil.
func (s *Server) sandboxEnvironmentOf(sp spec.AgentSpec) (*spec.SandboxEnvironment, error) {
	ref := sp.Runtime.SandboxEnvironment
	if ref == "" {
		return nil, nil
	}
	e, err := s.Governance.SandboxEnvironment(runTenant(sp), ref)
	if errors.Is(err, enterprise.ErrNotFound) {
		return nil, environmentRefused(fmt.Sprintf("sandbox environment %q not found in this workspace", ref))
	}
	if err != nil {
		log.Printf("sandbox environments: %v", err)
		return nil, errors.New("could not read the agent's sandbox environment; try again")
	}
	return &e.SandboxEnvironment, nil
}

// sandboxEnvironmentForRun is sandboxEnvironmentOf for a run that is about to start.
func (s *Server) sandboxEnvironmentForRun(sp spec.AgentSpec, onBuiltIn bool) (*spec.SandboxEnvironment, error) {
	if sp.Runtime.SandboxEnvironment == "" {
		return nil, nil
	}
	if onBuiltIn && s.Governance.AuthEnforced() && !s.inOperatorOrg(runTenant(sp)) {
		return nil, environmentRefused("agents with a sandbox environment can't run on the shared cluster. Connect a cluster of your own under Fleet and select it for this agent, or remove runtime.sandboxEnvironment")
	}
	return s.sandboxEnvironmentOf(sp)
}
