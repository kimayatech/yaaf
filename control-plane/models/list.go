package models

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Model is one a provider says it serves. Created is zero if it doesn't say.
type Model struct {
	ID      string
	Created time.Time
}

// StatusError is a provider's answer other than 2xx.
type StatusError struct{ Code int }

func (e *StatusError) Error() string {
	if e.Code == http.StatusUnauthorized || e.Code == http.StatusForbidden {
		return fmt.Sprintf("authentication failed (HTTP %d): check your API key", e.Code)
	}
	// Not echoing the body keeps this from reading arbitrary URLs.
	return fmt.Sprintf("provider answered HTTP %d", e.Code)
}

// List asks a provider (anthropic | openai | pi | google) which models the key can use.
func List(ctx context.Context, client *http.Client, provider, baseURL, apiKey string) ([]Model, error) {
	target := strings.TrimRight(baseURL, "/") + "/models"
	if provider == "anthropic" {
		// Its pages hold 20 models unless asked for more.
		target = strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1") + "/v1/models?limit=1000"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if provider == "anthropic" {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	if apiKey != "" {
		switch provider {
		case "anthropic":
			req.Header.Set("x-api-key", apiKey)
		case "google":
			req.Header.Set("x-goog-api-key", apiKey)
			fallthrough
		default:
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &StatusError{resp.StatusCode}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	type entry struct {
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Created   json.RawMessage `json:"created"`    // OpenAI: seconds
		CreatedAt json.RawMessage `json:"created_at"` // Anthropic: RFC 3339
	}
	var body struct {
		Data   []entry `json:"data"`
		Models []entry `json:"models"`
	}
	// An endpoint that answers something else is reachable but has no list.
	_ = json.Unmarshal(raw, &body)
	out := []Model{}
	for _, e := range append(body.Data, body.Models...) {
		id := cmp.Or(e.ID, e.Name)
		if id == "" {
			continue
		}
		m := Model{ID: id}
		var secs int64
		var at time.Time
		if json.Unmarshal(e.Created, &secs) == nil && secs > 0 {
			m.Created = time.Unix(secs, 0)
		} else if json.Unmarshal(e.CreatedAt, &at) == nil {
			m.Created = at
		}
		out = append(out, m)
	}
	return out, nil
}

var (
	chatModel = map[string]*regexp.Regexp{
		"anthropic": regexp.MustCompile(`^claude-`),
		"openai":    regexp.MustCompile(`^(gpt-|chatgpt-|o\d)`),
		"google":    regexp.MustCompile(`^gemini-`),
	}
	// Also left out: variants for one trade or endpoint, and names that move from model to model.
	notChatModel = regexp.MustCompile(`embed|moderation|whisper|tts|audio|realtime|transcribe|translate|speech|image|video|dall-e|sora|imagen|veo|lyria|^gpt-.*-instruct|search|computer-use|robotics|-live\b|rerank|banana|genie|^aqa$|gemini-(omni|decision)|gemini-.*-latest$|^antigravity-|-healthcare$`)
)

const maxSuggestions = 40

// Suggest picks the models an agent can use from what a provider serves, newest first.
// Pinned snapshots of a model that is also served without a date are left out.
func Suggest(provider string, served []Model) []string {
	var chat, all []Model
	ids := map[string]bool{}
	for _, m := range served {
		m.ID = strings.TrimPrefix(m.ID, "models/")
		if ids[m.ID] || notChatModel.MatchString(strings.ToLower(m.ID)) {
			continue
		}
		ids[m.ID] = true
		all = append(all, m)
		if re := chatModel[provider]; re != nil && re.MatchString(m.ID) {
			chat = append(chat, m)
		}
	}
	if len(chat) == 0 {
		chat = all // a gateway with names of its own
	}
	chat = slices.DeleteFunc(chat, func(m Model) bool { u := Undated(m.ID); return u != m.ID && ids[u] })
	slices.SortStableFunc(chat, func(a, b Model) int {
		return cmp.Or(b.Created.Compare(a.Created), cmp.Compare(b.ID, a.ID))
	})
	out := make([]string, 0, min(len(chat), maxSuggestions))
	for _, m := range chat[:min(len(chat), maxSuggestions)] {
		out = append(out, m.ID)
	}
	return out
}
