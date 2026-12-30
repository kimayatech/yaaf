// Package models knows which models yaaf suggests, what they cost, and how to ask a
// provider what it serves today.
package models

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Price is a model's list price in US dollars per million tokens. Without a cache price,
// cached tokens cost the same as other input.
type Price struct {
	Input      float64  `json:"input"`
	CacheRead  *float64 `json:"cacheRead,omitempty"`
	CacheWrite *float64 `json:"cacheWrite,omitempty"`
	Output     float64  `json:"output"`
}

// Tokens are what a run used. Input counts every input token; CacheRead and CacheWrite
// say how many of them came from, or went into, the provider's prompt cache.
type Tokens struct {
	Input, CacheRead, CacheWrite, Output int64
}

// Estimate prices the models whose id matches a pattern (see path.Match), for a model
// that has no price of its own yet.
type Estimate struct {
	Match string `json:"match"`
	Price
}

// Catalog is the content of catalog.json.
type Catalog struct {
	// Models are the suggested models of each harness, the first one being its default.
	Models map[string][]string `json:"models"`
	// Prices are by model id.
	Prices map[string]Price `json:"prices"`
	// Estimates are tried in order for models without a price.
	Estimates []Estimate `json:"estimates"`
}

//go:embed catalog.json
var builtInJSON []byte

var (
	builtIn = mustParse(builtInJSON)
	current atomic.Pointer[Catalog]
)

// Current is the built-in catalog, with the operator's on top if Follow was called.
func Current() *Catalog {
	if c := current.Load(); c != nil {
		return c
	}
	return builtIn
}

func mustParse(raw []byte) *Catalog {
	c, err := parse(raw)
	if err != nil {
		panic("models: catalog.json: " + err.Error())
	}
	return c
}

func parse(raw []byte) (*Catalog, error) {
	var c Catalog
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if len(c.Models) == 0 && len(c.Prices) == 0 && len(c.Estimates) == 0 {
		return nil, errors.New("it has no models, prices or estimates")
	}
	for harness, ids := range c.Models {
		if len(ids) == 0 || slices.Contains(ids, "") {
			return nil, fmt.Errorf("models of %q: the list or one of its ids is empty", harness)
		}
	}
	// An amount that is missing or misspelled would make its tokens free.
	type amounts struct{ Input, Output *float64 }
	var given struct {
		Prices    map[string]amounts
		Estimates []amounts
	}
	if err := json.Unmarshal(raw, &given); err != nil {
		return nil, err
	}
	for id, p := range given.Prices {
		if p.Input == nil || p.Output == nil {
			return nil, fmt.Errorf("price of %q: input and output are required", id)
		}
	}
	for i, p := range given.Estimates {
		if p.Input == nil || p.Output == nil {
			return nil, fmt.Errorf("estimate %q: input and output are required", c.Estimates[i].Match)
		}
	}
	for id, p := range c.Prices {
		if err := p.check(); err != nil {
			return nil, fmt.Errorf("price of %q: %w", id, err)
		}
	}
	for _, e := range c.Estimates {
		if _, err := path.Match(e.Match, ""); err != nil || e.Match == "" {
			return nil, fmt.Errorf("estimate %q: not a pattern", e.Match)
		}
		if err := e.check(); err != nil {
			return nil, fmt.Errorf("estimate %q: %w", e.Match, err)
		}
	}
	return &c, nil
}

func (p Price) check() error {
	for _, v := range []*float64{&p.Input, p.CacheRead, p.CacheWrite, &p.Output} {
		if v != nil && (*v < 0 || math.IsInf(*v, 0) || math.IsNaN(*v)) {
			return errors.New("must not be negative")
		}
	}
	return nil
}

// over returns base with c's entries on top: c's list replaces a harness's models, its
// prices replace those of the same models, and its estimates are tried first.
func (c *Catalog) over(base *Catalog) *Catalog {
	out := &Catalog{Models: map[string][]string{}, Prices: map[string]Price{}}
	for _, from := range []*Catalog{base, c} {
		for h, ids := range from.Models {
			out.Models[h] = ids
		}
		for id, p := range from.Prices {
			out.Prices[strings.ToLower(id)] = p
		}
	}
	out.Estimates = append(append(out.Estimates, c.Estimates...), base.Estimates...)
	return out
}

// snapshotSuffix is the date at the end of a pinned id: claude-haiku-4-5-20251001,
// gpt-4o-2024-08-06, claude-opus-4-5@20251101.
var snapshotSuffix = regexp.MustCompile(`(-|@)(\d{8}|\d{4}-\d{2}-\d{2})$`)

// Undated drops the snapshot date from a model id.
func Undated(id string) string { return snapshotSuffix.ReplaceAllString(id, "") }

// PriceOf returns a model's price. listed is false when it is an estimate.
func (c *Catalog) PriceOf(model string) (p Price, listed bool) {
	id := strings.ToLower(strings.TrimSpace(model))
	// Gateways and Vertex AI put the maker first: google/gemini-4-neon.
	short := id[strings.LastIndex(id, "/")+1:]
	for _, k := range []string{id, short, Undated(short)} {
		if p, ok := c.Prices[k]; ok {
			return p, true
		}
	}
	for _, e := range c.Estimates {
		if ok, _ := path.Match(e.Match, short); ok {
			return e.Price, false
		}
	}
	return Price{}, false
}

// CostUSD is what the tokens cost on the model, from list prices.
func (c *Catalog) CostUSD(model string, t Tokens) float64 {
	p, _ := c.PriceOf(model)
	or := func(v *float64) float64 {
		if v == nil {
			return p.Input
		}
		return *v
	}
	read := min(max(t.CacheRead, 0), t.Input)
	write := min(max(t.CacheWrite, 0), t.Input-read)
	return (float64(t.Input-read-write)*p.Input + float64(read)*or(p.CacheRead) +
		float64(write)*or(p.CacheWrite) + float64(t.Output)*p.Output) / 1_000_000
}

const maxCatalogBytes = 1 << 20

// Follow puts the catalog at source, a file or an https URL, on top of the built-in one
// and reads it again at every interval until ctx ends. A copy that can't be read or isn't
// valid is logged, and the last good one stays.
func Follow(ctx context.Context, source string, every time.Duration) {
	update := func() {
		c, err := load(ctx, source)
		if err != nil {
			log.Printf("models: reading the catalog at %s: %v", source, err)
			return
		}
		current.Store(c.over(builtIn))
	}
	update()
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				update()
			}
		}
	}()
}

// CheckSource reports a source Follow can't use.
func CheckSource(source string) error {
	if !strings.Contains(source, "://") {
		return nil
	}
	u, err := url.Parse(source)
	if err != nil || u.Host == "" || u.Scheme != "https" {
		return errors.New("must be a file or an https URL")
	}
	if u.User != nil {
		return errors.New("must not contain credentials")
	}
	return nil
}

var catalogClient = &http.Client{Timeout: 5 * time.Second}

func load(ctx context.Context, source string) (*Catalog, error) {
	var r io.ReadCloser
	if strings.Contains(source, "://") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return nil, err
		}
		resp, err := catalogClient.Do(req)
		if err != nil {
			return nil, err
		}
		r = resp.Body
		if resp.StatusCode != http.StatusOK {
			r.Close()
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
	} else {
		f, err := os.Open(source)
		if err != nil {
			return nil, err
		}
		r = f
	}
	defer r.Close()
	raw, err := io.ReadAll(io.LimitReader(r, maxCatalogBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxCatalogBytes {
		return nil, errors.New("it is larger than 1 MB")
	}
	return parse(raw)
}
