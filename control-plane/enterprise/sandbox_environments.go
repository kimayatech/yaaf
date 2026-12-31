package enterprise

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/spec"
)

// StateSandboxEnvironment is the persistence kind for sandbox environments.
const StateSandboxEnvironment = "sandbox_environment"

const maxSandboxEnvironments = 100 // in a workspace

// ErrConflict marks a change that something else is in the way of.
var ErrConflict = errors.New("conflict")

// SandboxEnvironment is a workspace's description of the machine that its agents work in.
type SandboxEnvironment struct {
	spec.SandboxEnvironment
	TenantID  string    `json:"tenantId"`
	CreatedBy string    `json:"createdBy,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// SandboxEnvironments returns a workspace's environments by name. It reads the shared store
// each time, so that every server instance runs agents with the same ones.
func (g *Governance) SandboxEnvironments(tenant string) ([]SandboxEnvironment, error) {
	g.mu.RLock()
	p := g.persist
	all := maps.Clone(g.sandboxEnvs)
	g.mu.RUnlock()
	if p != nil {
		raw, err := p.ListState(StateSandboxEnvironment)
		if err != nil {
			return nil, fmt.Errorf("reading the sandbox environments: %w", err)
		}
		all = map[string]SandboxEnvironment{}
		for id, b := range raw {
			var e SandboxEnvironment
			if err := json.Unmarshal(b, &e); err != nil {
				return nil, fmt.Errorf("reading the sandbox environment %s: %w", id, err)
			}
			all[id] = e
		}
	}
	out := []SandboxEnvironment{}
	for _, e := range all {
		if e.TenantID == tenant {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b SandboxEnvironment) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out, nil
}

// SandboxEnvironment finds one by its id, or by its name.
func (g *Governance) SandboxEnvironment(tenant, ref string) (SandboxEnvironment, error) {
	all, err := g.SandboxEnvironments(tenant)
	if err != nil {
		return SandboxEnvironment{}, err
	}
	for _, e := range all {
		if e.ID == ref {
			return e, nil
		}
	}
	for _, e := range all {
		if strings.EqualFold(e.Name, ref) {
			return e, nil
		}
	}
	return SandboxEnvironment{}, ErrNotFound
}

// SaveSandboxEnvironment creates an environment, or replaces the one with the same id.
func (g *Governance) SaveSandboxEnvironment(e SandboxEnvironment) (SandboxEnvironment, error) {
	if err := e.Validate(); err != nil {
		return e, err
	}
	all, err := g.SandboxEnvironments(e.TenantID)
	if err != nil {
		return e, err
	}
	for _, other := range all {
		if other.ID != e.ID && (strings.EqualFold(other.Name, e.Name) || other.ID == e.Name) {
			return e, fmt.Errorf("%w: another sandbox environment is called %q", ErrConflict, other.Name)
		}
	}
	e.UpdatedAt = time.Now().UTC()
	if e.ID == "" {
		if len(all) >= maxSandboxEnvironments {
			return e, fmt.Errorf("%w: a workspace can have at most %d sandbox environments", ErrConflict, maxSandboxEnvironments)
		}
		e.ID, e.CreatedAt = newGovID("env"), e.UpdatedAt
	}
	if err := g.saveStateErr(StateSandboxEnvironment, e.ID, e); err != nil {
		return e, fmt.Errorf("saving the sandbox environment: %w", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sandboxEnvs == nil {
		g.sandboxEnvs = map[string]SandboxEnvironment{}
	}
	g.sandboxEnvs[e.ID] = e
	return e, nil
}

// DeleteSandboxEnvironment removes a workspace's environment.
func (g *Governance) DeleteSandboxEnvironment(tenant, id string) error {
	if e, err := g.SandboxEnvironment(tenant, id); err != nil {
		return err
	} else if e.ID != id {
		return ErrNotFound
	}
	if err := g.deleteStateErr(StateSandboxEnvironment, id); err != nil {
		return fmt.Errorf("deleting the sandbox environment: %w", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.sandboxEnvs, id)
	return nil
}
