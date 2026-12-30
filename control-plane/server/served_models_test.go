package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/models"
	"github.com/kimayatech/yaaf/spec"
)

func TestServedListsKeepTheLastAnswer(t *testing.T) {
	var c servedLists
	key := servedKey{tenant: "t1", provider: "anthropic"}
	reads := 0
	var answer []models.Model
	var fail error
	ask := func() *servedList {
		l := c.get(key, func(context.Context) ([]models.Model, error) { reads++; return answer, fail })
		c.mu.Lock()
		reading := l.reading
		c.mu.Unlock()
		if reading != nil {
			<-reading
		}
		return l
	}
	expire := func(l *servedList) { c.mu.Lock(); l.until = time.Time{}; c.mu.Unlock() }

	answer = []models.Model{{ID: "claude-opus-6"}}
	l := ask()
	ask()
	if reads != 1 || !slices.Equal(l.models, []string{"claude-opus-6"}) {
		t.Fatalf("%d reads, models %v", reads, l.models)
	}
	// The provider is down: its models stay, and it is asked again soon.
	fail = errors.New("down")
	expire(l)
	if ask(); reads != 2 || len(l.models) != 1 || time.Until(l.until) > servedModelsRetry {
		t.Fatalf("after a failure: %d reads, models %v, next in %s", reads, l.models, time.Until(l.until))
	}
	// Release day.
	answer, fail = []models.Model{{ID: "claude-opus-6"}, {ID: "claude-opus-7"}}, nil
	expire(l)
	if ask(); !slices.Equal(l.models, []string{"claude-opus-7", "claude-opus-6"}) {
		t.Fatalf("a new model is missing: %v", l.models)
	}
	// Another workspace, or another key, has a list of its own.
	key.tenant = "t2"
	if ask(); reads != 4 {
		t.Fatalf("%d reads, want one for the other workspace", reads)
	}
}

func TestCheckModelAcceptsWhatTheHarnessLists(t *testing.T) {
	gemini := models.Current().Models[spec.HarnessAntigravitySDK][0]
	if err := checkModel(HarnessCatalogEntry{Harness: spec.HarnessPi}, gemini); err == nil {
		t.Errorf("Pi took %s without serving it", gemini)
	}
	if err := checkModel(HarnessCatalogEntry{Harness: spec.HarnessPi, Models: []string{gemini}}, gemini); err != nil {
		t.Error(err)
	}
}

func TestAddServed(t *testing.T) {
	got := addServed([]string{"claude-haiku-4-5", "claude-opus-6"}, []string{"claude-opus-7", "claude-opus-6", "claude-haiku-4-5-20251001"})
	if want := []string{"claude-haiku-4-5", "claude-opus-6", "claude-opus-7"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
