package models

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestCostUSD(t *testing.T) {
	const m = 1_000_000
	for _, c := range []struct {
		model  string
		tokens Tokens
		want   float64
		listed bool
	}{
		{"claude-opus-5-6", Tokens{Input: m, Output: m}, 24, true},
		{"claude-opus-5-6", Tokens{Input: m, CacheRead: 800_000, CacheWrite: 100_000, Output: 0}, 0.4 + 0.16 + 0.5, true},
		{"claude-haiku-4-5-20251001", Tokens{Input: m, Output: m}, 6, true},
		{"claude-opus-4-5@20251101", Tokens{Input: m}, 5, true},
		{"google/gemini-4-neon", Tokens{Input: m, CacheRead: m}, 0.15, true},
		{"gpt-4o-2024-08-06", Tokens{Input: m}, 2.5, true},
		// No cache price: cached tokens cost what other input does.
		{"gpt-5.4-pro", Tokens{Input: m, CacheRead: m}, 30, true},
		// Not released yet: priced like the latest of its family.
		{"claude-opus-7", Tokens{Input: m, Output: m}, 24, false},
		{"gemini-5-flash-lite", Tokens{Input: m}, 0.3, false},
		{"qwen2.5-coder:32b", Tokens{Input: m, Output: m}, 1.2, false},
		// Never free, or a budget would not stop it.
		{"something-else", Tokens{Input: m, Output: m}, 18, false},
		// More cached tokens than input can't make a run cost less than nothing.
		{"claude-opus-5-6", Tokens{Input: 10, CacheRead: m, CacheWrite: m}, 10 * 0.2 / m, true},
	} {
		if got := builtIn.CostUSD(c.model, c.tokens); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("CostUSD(%q, %+v) = %v, want %v", c.model, c.tokens, got, c.want)
		}
		if _, listed := builtIn.PriceOf(c.model); listed != c.listed {
			t.Errorf("PriceOf(%q) listed = %v, want %v", c.model, listed, c.listed)
		}
	}
}

func TestFollowPutsAFileOnTop(t *testing.T) {
	t.Cleanup(func() { current.Store(nil) })
	file := filepath.Join(t.TempDir(), "models.json")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"prices": {"claude-opus-7": {"input": 6, "output": 30}}, "models": {"claude-agent-sdk": ["claude-opus-7"]}}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	Follow(ctx, file, 10*time.Millisecond)

	if p, listed := Current().PriceOf("claude-opus-7"); !listed || p.Input != 6 {
		t.Fatalf("price from the file: %+v, listed %v", p, listed)
	}
	if got := Current().Models["claude-agent-sdk"]; !slices.Equal(got, []string{"claude-opus-7"}) {
		t.Fatalf("models from the file: %v", got)
	}
	if _, listed := Current().PriceOf("gpt-6-luna"); !listed || len(Current().Models["openai-agents-sdk"]) == 0 {
		t.Fatal("what the file leaves out must stay built in")
	}

	write(`{"prices": {"claude-opus-7": {"input": -1, "output": 30}}}`)
	time.Sleep(50 * time.Millisecond)
	if p, _ := Current().PriceOf("claude-opus-7"); p.Input != 6 {
		t.Fatalf("an invalid file replaced the last good one: %+v", p)
	}

	write(`{"prices": {"claude-opus-7": {"input": 7, "output": 30}}}`)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if p, _ := Current().PriceOf("claude-opus-7"); p.Input == 7 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a new price in the file was not picked up")
		}
	}
}

func TestParseNeedsInputAndOutput(t *testing.T) {
	for raw, ok := range map[string]bool{
		`{"prices": {"m": {"input": 6, "output": 0}}}`:               true,
		`{"prices": {"m": {"input": 6}}}`:                            false,
		`{"prices": {"m": {"input": 6, "ouput": 30}}}`:               false,
		`{"estimates": [{"match": "m-*", "input": 1, "output": 2}]}`: true,
		`{"estimates": [{"match": "m-*", "output": 2}]}`:             false,
	} {
		if _, err := parse([]byte(raw)); (err == nil) != ok {
			t.Errorf("parse(%s) = %v", raw, err)
		}
	}
}

func TestCheckSource(t *testing.T) {
	for src, ok := range map[string]bool{
		"/etc/yaaf/models.json": true, "https://example.com/models.json": true,
		"http://example.com/models.json": false, "ftp://example.com/a": false, "https://u:p@example.com/a": false,
	} {
		if err := CheckSource(src); (err == nil) != ok {
			t.Errorf("CheckSource(%q) = %v", src, err)
		}
	}
}

func TestListAndSuggest(t *testing.T) {
	for _, c := range []struct {
		provider, path, body string
		want                 []string
	}{
		{"anthropic", "/v1/models", `{"data":[
			{"id":"claude-haiku-4-5-20251001","created_at":"2025-10-15T00:00:00Z"},
			{"id":"claude-opus-7","created_at":"2027-02-01T00:00:00Z"}]}`,
			[]string{"claude-opus-7", "claude-haiku-4-5-20251001"}},
		{"openai", "/models", `{"data":[
			{"id":"gpt-4o-2024-08-06","created":1722814719},{"id":"gpt-4o","created":1715367049},
			{"id":"gpt-7-sol","created":1800000000},{"id":"text-embedding-3-small","created":1705948997},
			{"id":"gpt-image-2","created":1800000001},{"id":"gpt-realtime","created":1800000002},
			{"id":"gpt-7-sol-healthcare","created":1800000003}]}`,
			[]string{"gpt-7-sol", "gpt-4o"}},
		{"google", "/models", `{"data":[{"id":"models/gemini-3.8-flash"},{"id":"models/gemini-5-neon"},
			{"id":"models/gemini-embedding-2"},{"id":"models/gemma-4"},{"id":"models/gemini-4-flash-tts"},
			{"id":"models/gemini-nano-banana-3"},{"id":"models/gemini-omni-1.2-flash"},{"id":"models/gemini-decision-2"},
			{"id":"models/gemini-flash-latest"}]}`,
			[]string{"gemini-5-neon", "gemini-3.8-flash"}},
		// Pi can point at Google's list too.
		{"pi", "/models", `{"data":[{"id":"models/aqa"},{"id":"models/genie-4"},{"id":"models/antigravity-preview-latest"},
			{"id":"models/gemma-4-31b-it"},{"id":"models/gemini-helium"}]}`, []string{"gemma-4-31b-it", "gemini-helium"}},
		// "Instruct" is the chat version of an open model, and a completion model of OpenAI's.
		{"pi", "/models", `{"data":[{"id":"meta-llama/Llama-3.3-70B-Instruct"}]}`, []string{"meta-llama/Llama-3.3-70B-Instruct"}},
		{"openai", "/models", `{"data":[{"id":"gpt-3.5-turbo-instruct"},{"id":"gpt-7-sol"}]}`, []string{"gpt-7-sol"}},
		// A gateway with names of its own keeps them.
		{"openai", "/models", `{"data":[{"id":"team-default"}]}`, []string{"team-default"}},
		{"pi", "/models", `{"models":[{"name":"qwen4:32b"}]}`, []string{"qwen4:32b"}},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != c.path || (c.provider == "anthropic") != (r.Header.Get("x-api-key") == "k") {
				t.Errorf("%s: asked %s with %v", c.provider, r.URL.Path, r.Header)
			}
			_, _ = w.Write([]byte(c.body))
		}))
		served, err := List(context.Background(), srv.Client(), c.provider, srv.URL, "k")
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got := Suggest(c.provider, served); !slices.Equal(got, c.want) {
			t.Errorf("%s: suggested %v, want %v", c.provider, got, c.want)
		}
	}
}
