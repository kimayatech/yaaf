package enterprise

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/knowledge"
)

// Persistence kinds for what agents can search. The documents are in a knowledge.Index.
const (
	StateCollection      = "knowledge_collection"
	StateKnowledgeSource = "knowledge_source"
)

// Collections lists a workspace's collections by name.
func (g *Governance) Collections(tenant string) ([]knowledge.Collection, error) {
	out, err := listKnowledge[knowledge.Collection](g, StateCollection, "tenantId", tenant)
	slices.SortFunc(out, func(a, b knowledge.Collection) int {
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, err
}

// KnowledgeSources lists the sources of a collection, the oldest first.
func (g *Governance) KnowledgeSources(collection string) ([]knowledge.Source, error) {
	out, err := listKnowledge[knowledge.Source](g, StateKnowledgeSource, "collectionId", collection)
	sortSources(out)
	return out, err
}

// AccountSources lists the sources that are limited to a customer account.
func (g *Governance) AccountSources(tenant, account string) ([]knowledge.Source, error) {
	all, err := listKnowledge[knowledge.Source](g, StateKnowledgeSource, "accountId", account)
	return slices.DeleteFunc(all, func(s knowledge.Source) bool { return s.TenantID != tenant }), err
}

func sortSources(all []knowledge.Source) {
	slices.SortFunc(all, func(a, b knowledge.Source) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// ErrStore is for a request that failed because the store did.
var ErrStore = errors.New("the store failed")

func listKnowledge[T any](g *Governance, kind, field, value string) ([]T, error) {
	all, err := ListStateWhere(g.appStore(), kind, field, value)
	if err != nil {
		return nil, fmt.Errorf("%w: reading the knowledge: %w", ErrStore, err)
	}
	out := make([]T, 0, len(all))
	for id, raw := range all {
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("reading %s: %w", id, err)
		}
		out = append(out, v)
	}
	return out, nil
}

func readKnowledge[T any](g *Governance, kind, id string) (v T, err error) {
	raw, found, err := g.appStore().GetState(kind, id)
	if err != nil {
		return v, fmt.Errorf("reading %s: %w", id, err)
	}
	if !found {
		return v, ErrNotFound
	}
	return v, json.Unmarshal(raw, &v)
}

func (g *Governance) CollectionByID(id string) (knowledge.Collection, error) {
	return readKnowledge[knowledge.Collection](g, StateCollection, id)
}

func (g *Governance) KnowledgeSourceByID(id string) (knowledge.Source, error) {
	return readKnowledge[knowledge.Source](g, StateKnowledgeSource, id)
}

func checkLength(what, s string, most int) error {
	if len([]rune(s)) > most || strings.ContainsRune(s, 0) {
		return fmt.Errorf("the %s can have at most %d characters", what, most)
	}
	return nil
}

// SaveCollection creates a collection, or changes the one with its id.
func (g *Governance) SaveCollection(c *knowledge.Collection) error {
	c.Name, c.Description = strings.TrimSpace(c.Name), strings.TrimSpace(c.Description)
	if c.Name == "" {
		return errors.New("a collection needs a name")
	}
	if err := errors.Join(checkLength("name", c.Name, 100), checkLength("description", c.Description, 500)); err != nil {
		return err
	}
	all, err := g.Collections(c.TenantID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(all, func(o knowledge.Collection) bool { return o.ID != c.ID && strings.EqualFold(o.Name, c.Name) }) {
		return fmt.Errorf("%w: there is a collection with this name already", ErrConflict)
	}
	c.UpdatedAt = time.Now().UTC()
	if c.ID == "" {
		if len(all) >= knowledge.MaxCollections {
			return fmt.Errorf("%w: a workspace can have at most %d collections", ErrConflict, knowledge.MaxCollections)
		}
		c.ID, c.CreatedAt = newGovID("kn"), c.UpdatedAt
	}
	return g.saveKnowledge(StateCollection, c.ID, c)
}

// AddSource checks and saves a new source of a collection.
func (g *Governance) AddSource(s *knowledge.Source) error {
	s.Name = strings.TrimSpace(s.Name)
	if s.Name == "" {
		return errors.New("a source needs a name")
	}
	if err := checkLength("name", s.Name, 100); err != nil {
		return err
	}
	if s.AccountID != "" {
		if err := CheckAccountID(s.AccountID); err != nil {
			return err
		}
	}
	if s.Repository != "" {
		p, err := parseRepositoryPattern(s.Repository)
		if err != nil {
			return err
		}
		s.Repository = strings.TrimPrefix(p, "https://")
	}
	all, err := g.KnowledgeSources(s.CollectionID)
	if err != nil {
		return err
	}
	if len(all) >= knowledge.MaxSources {
		return fmt.Errorf("%w: a collection can have at most %d sources", ErrConflict, knowledge.MaxSources)
	}
	s.ID, s.CreatedAt = newGovID("ks"), time.Now().UTC()
	s.UpdatedAt = s.CreatedAt
	return g.saveKnowledge(StateKnowledgeSource, s.ID, s)
}

func (g *Governance) saveKnowledge(kind, id string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := g.appStore().SaveState(kind, id, b); err != nil {
		return fmt.Errorf("%w: saving %s: %w", ErrStore, id, err)
	}
	return nil
}

func (g *Governance) DeleteCollection(id string) error {
	return g.appStore().DeleteState(StateCollection, id)
}

func (g *Governance) DeleteKnowledgeSource(id string) error {
	return g.appStore().DeleteState(StateKnowledgeSource, id)
}

// VisibleSources returns the sources of some collections that a run may search: those
// without a limit, and those limited to its customer account and its repositories.
func (g *Governance) VisibleSources(tenant string, collections []string, account string, repositories []string) ([]knowledge.Source, error) {
	var out []knowledge.Source
	for i, id := range collections {
		if slices.Contains(collections[:i], id) {
			continue
		}
		all, err := g.KnowledgeSources(id)
		if err != nil {
			return nil, err
		}
		for _, s := range all {
			if s.TenantID != tenant || (s.AccountID != "" && s.AccountID != account) {
				continue
			}
			if s.Repository != "" && !slices.ContainsFunc(repositories, GitAccess{Repositories: []string{s.Repository}}.Covers) {
				continue
			}
			out = append(out, s)
		}
	}
	return out, nil
}
