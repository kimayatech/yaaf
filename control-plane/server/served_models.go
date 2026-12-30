package server

import (
	"context"
	"crypto/sha256"
	"slices"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/models"
	"github.com/kimayatech/yaaf/runtime/dataplane"
)

const (
	servedModelsTTL      = 10 * time.Minute
	servedModelsRetry    = time.Minute     // after a provider didn't answer
	servedModelsWait     = 2 * time.Second // most a request waits for lists nobody has read yet
	maxServedModelsLists = 2000
)

// servedLists remembers which models each provider said it serves, so that a model shows
// up in Studio when its maker releases it, without a new yaaf.
type servedLists struct {
	mu    sync.Mutex
	lists map[servedKey]*servedList
}

// servedKey is by key and endpoint, so a new key gets its own list at once.
type servedKey struct {
	tenant, provider string
	endpoint         [sha256.Size]byte
}

type servedList struct {
	models  []string
	until   time.Time     // read again after this
	reading chan struct{} // closed when the read under way ends; nil if there is none
	read    bool          // models holds an answer, though maybe an old one
}

// servedModels returns the models each configured provider serves for a workspace, by
// provider. One that hasn't answered in time is left out; its answer is there next time.
func (s *Server) servedModels(ctx context.Context, tenantID string) map[string][]string {
	out := map[string][]string{}
	if s.DataPlane == nil {
		return out // this control plane doesn't call providers itself
	}
	ctx, cancel := context.WithTimeout(ctx, servedModelsWait)
	defer cancel()
	lists := map[string]*servedList{}
	for _, provider := range []string{"anthropic", "openai", "pi", "google"} {
		if target, ok := s.DataPlane.ProviderEndpoint(dataplane.WithTenant(ctx, tenantID), provider); ok {
			key := servedKey{tenantID, provider, sha256.Sum256([]byte(target.BaseURL + "\x00" + target.APIKey))}
			client := s.probeClient(!target.BlockPrivateNetworks)
			lists[provider] = s.served.get(key, func(ctx context.Context) ([]models.Model, error) {
				return models.List(ctx, client, provider, target.BaseURL, target.APIKey)
			})
		}
	}
	for provider, l := range lists {
		s.served.mu.Lock()
		wait := l.reading
		if l.read {
			wait = nil
		}
		s.served.mu.Unlock()
		if wait != nil {
			select {
			case <-wait:
			case <-ctx.Done():
			}
		}
		s.served.mu.Lock()
		out[provider] = l.models
		s.served.mu.Unlock()
	}
	return out
}

// get returns the list for key and starts reading it if it is missing or old.
func (c *servedLists) get(key servedKey, read func(context.Context) ([]models.Model, error)) *servedList {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	l := c.lists[key]
	if l == nil {
		if c.lists == nil || len(c.lists) >= maxServedModelsLists {
			c.lists = map[servedKey]*servedList{}
		}
		l = &servedList{}
		c.lists[key] = l
	}
	if l.reading != nil || now.Before(l.until) {
		return l
	}
	done := make(chan struct{})
	l.reading = done
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		served, err := read(ctx)
		c.mu.Lock()
		defer c.mu.Unlock()
		l.reading, l.until = nil, time.Now().Add(servedModelsTTL)
		if err != nil {
			// Keep the last answer. The provider's connection test says what is wrong.
			l.until = time.Now().Add(servedModelsRetry)
		} else {
			l.models, l.read = models.Suggest(key.provider, served), true
		}
		close(done)
	}()
	return l
}

// addServed puts the served models that aren't suggested yet after the suggested ones.
func addServed(suggested, served []string) []string {
	known := map[string]bool{}
	for _, id := range suggested {
		known[models.Undated(id)] = true
	}
	return append(suggested, slices.DeleteFunc(slices.Clone(served), func(id string) bool { return known[models.Undated(id)] })...)
}
