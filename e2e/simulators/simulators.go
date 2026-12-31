package simulators

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Bundle starts real local HTTP wire-protocol simulators for:
// - Anthropic Messages API (/anthropic/v1/messages)
// - OpenAI Responses & Chat Completions API (/openai/v1/... and /pi/v1/...)
// - Gemini's native API (/gemini/v1beta/models/<model>:streamGenerateContent)
// - OAuth2 Authorization Server (/oauth/authorize, /oauth/approve, /oauth/token)
// - Authenticated External GitHub MCP Server (/github-mcp)
type Bundle struct {
	Server *httptest.Server

	mu                sync.Mutex
	ValidAccessToken  string
	ValidRefreshToken string
	// TokenLifetime is the expires_in of the tokens the OAuth server gives, 3600 if zero.
	TokenLifetime        int
	TokenRefreshes       int
	LastMCPAuthHeader    string
	NotebooksStarted     int
	NotebooksEnded       int
	notebooks            map[string][]string // by session id
	CreatedIssues        []string
	ReceivedRequests     []string
	PendingOAuthCodes    map[string]bool
	AutoApproveAuthorize bool
}

func Start() *Bundle {
	b := &Bundle{
		ValidAccessToken:  "yaaf_oauth_secret_access_token_42",
		ValidRefreshToken: "yaaf_oauth_secret_refresh_token_99",
		PendingOAuthCodes: make(map[string]bool),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/anthropic/v1/messages", b.handleAnthropicMessages)
	mux.HandleFunc("/anthropic/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{"id": "claude-sonnet-4-6"}, {"id": "claude-opus-4-6"}, {"id": "claude-haiku-4-5"},
		}})
	})
	mux.HandleFunc("/openai/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{"id": "gpt-4.1"}, {"id": "gpt-4.1-mini"}, {"id": "o3-mini"},
		}})
	})
	mux.HandleFunc("/pi/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{"id": "qwen2.5-coder:32b"}, {"id": "llama-3.3-70b"}, {"id": "deepseek-r1"},
		}})
	})
	mux.HandleFunc("/google/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{
			{"id": "gemini-2.5-flash"}, {"id": "gemini-2.5-pro"},
		}})
	})
	mux.HandleFunc("/openai/v1/responses", func(w http.ResponseWriter, r *http.Request) {
		b.handleOpenAIResponses(w, r, "openai-harness")
	})
	mux.HandleFunc("/openai/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		b.handleOpenAIChatCompletions(w, r, "openai-harness")
	})
	mux.HandleFunc("/pi/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		b.handleOpenAIChatCompletions(w, r, "pi-oss-harness")
	})
	mux.HandleFunc("/pi/v1/responses", func(w http.ResponseWriter, r *http.Request) {
		b.handleOpenAIResponses(w, r, "pi-oss-harness")
	})
	mux.HandleFunc("/google/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		b.handleOpenAIChatCompletions(w, r, "google-adk-python")
	})
	mux.HandleFunc("POST /gemini/v1beta/models/{call}", b.handleGemini)
	mux.HandleFunc("/oauth/authorize", b.handleOAuthAuthorize)
	mux.HandleFunc("/oauth/approve", b.handleOAuthApprove)
	mux.HandleFunc("/oauth/token", b.handleOAuthToken)
	mux.HandleFunc("/github-mcp", b.handleGitHubMCP)
	mux.HandleFunc("/notebook-mcp", b.handleNotebookMCP)

	b.Server = httptest.NewServer(mux)
	return b
}

func (b *Bundle) Close() { b.Server.Close() }

func (b *Bundle) AnthropicBaseURL() string { return b.Server.URL + "/anthropic" }
func (b *Bundle) OpenAIBaseURL() string    { return b.Server.URL + "/openai/v1" }
func (b *Bundle) PiBaseURL() string        { return b.Server.URL + "/pi/v1" }
func (b *Bundle) GoogleADKBaseURL() string { return b.Server.URL + "/google/v1" }

// GeminiBaseURL is the OpenAI-compatible URL a Google provider is configured
// with; yaaf derives the native API's URL from it.
func (b *Bundle) GeminiBaseURL() string { return b.Server.URL + "/gemini/v1beta/openai" }

func (b *Bundle) OAuthAuthURL() string  { return b.Server.URL + "/oauth/authorize" }
func (b *Bundle) OAuthTokenURL() string { return b.Server.URL + "/oauth/token" }
func (b *Bundle) GitHubMCPURL() string  { return b.Server.URL + "/github-mcp" }

// NotebookMCPURL is a tool server that keeps a session: see handleNotebookMCP.
func (b *Bundle) NotebookMCPURL() string { return b.Server.URL + "/notebook-mcp" }

func (b *Bundle) recordReq(tag string) {
	b.mu.Lock()
	b.ReceivedRequests = append(b.ReceivedRequests, tag)
	b.mu.Unlock()
}

type plannedAction struct {
	Thinking  string
	ToolName  string
	ToolArgs  map[string]any
	FinalText string
	// Slow holds the second half of the answer back for a minute, for tests that stop a run.
	Slow bool
}

var codePattern = regexp.MustCompile(`(?i)secret code(?: is)?[:\s]+([A-Z0-9_-]{3,})`)

var callToolsPattern = regexp.MustCompile(`call tools: (.+?) ;; end`)

var callToolPattern = regexp.MustCompile(`call tool: (\S+) (\{.*\})`)

// planTurn inspects the latest user message, any tool results already present,
// and full context text (including Portable Handoff Context) to decide the deterministic response.
func planTurn(harnessTag, allContextText, lastUserText string, toolResults []string) plannedAction {
	lowerUser := strings.ToLower(lastUserText)

	// "call tools: a__x {"k":1} ;; a__y {} ;; end" calls several tools in one run, in order.
	if m := callToolsPattern.FindStringSubmatch(lastUserText); m != nil {
		calls := strings.Split(m[1], " ;; ")
		if done := len(toolResults); done < len(calls) {
			name, rawArgs, _ := strings.Cut(calls[done], " ")
			args := map[string]any{}
			_ = json.Unmarshal([]byte(rawArgs), &args)
			return plannedAction{Thinking: "Calling the next tool that was asked for.", ToolName: name, ToolArgs: args}
		}
	}

	// If a tool result was just supplied in this multi-turn loop, synthesize the final answer.
	if len(toolResults) > 0 {
		joined := strings.Join(toolResults, " | ")
		return plannedAction{
			Thinking:  "Synthesizing tool execution result for the user.",
			FinalText: fmt.Sprintf("[%s] Tool completed: %s", harnessTag, joined),
		}
	}

	if strings.Contains(lowerUser, "save memory") {
		return plannedAction{
			Thinking: "User asked to persist a memory fact across sessions.",
			ToolName: "memory_store",
			ToolArgs: map[string]any{"key": "favorite_color", "value": "cobalt blue"},
		}
	}
	if strings.Contains(lowerUser, "recall memory") {
		return plannedAction{
			Thinking: "Searching stored memories via yaaf Memory MCP.",
			ToolName: "memory_search",
			ToolArgs: map[string]any{"query": "favorite_color"},
		}
	}
	if strings.Contains(lowerUser, "write file") {
		return plannedAction{
			Thinking: "Writing artifact to the thread workspace.",
			ToolName: "workspace_write_file",
			ToolArgs: map[string]any{
				"path":    "handoff-notes.txt",
				"content": "Project Phoenix launch checklist verified by " + harnessTag,
			},
		}
	}
	if strings.Contains(lowerUser, "read file") {
		return plannedAction{
			Thinking: "Reading persisted workspace file.",
			ToolName: "workspace_read_file",
			ToolArgs: map[string]any{"path": "handoff-notes.txt"},
		}
	}
	if _, command, ok := strings.Cut(lastUserText, "run command: "); ok {
		return plannedAction{
			Thinking: "Running a command in the sandbox.",
			ToolName: "Bash",
			ToolArgs: map[string]any{"command": command, "description": "Run a command"},
		}
	}
	if strings.Contains(lowerUser, "check github") {
		return plannedAction{
			Thinking: "Calling OAuth-protected GitHub MCP tool.",
			ToolName: "github__list_repos",
			ToolArgs: map[string]any{},
		}
	}
	if strings.Contains(lowerUser, "open record") {
		return plannedAction{
			Thinking: "Asking the app to open a record.",
			ToolName: "app__open_record",
			ToolArgs: map[string]any{"id": "ACME-7"},
		}
	}
	// "call tool: orders__get_order {"id":"A-1"}" calls any tool an agent has, by name.
	if m := callToolPattern.FindStringSubmatch(lastUserText); m != nil {
		args := map[string]any{}
		_ = json.Unmarshal([]byte(m[2]), &args)
		return plannedAction{Thinking: "Calling the tool that was asked for.", ToolName: m[1], ToolArgs: args}
	}
	if strings.Contains(lowerUser, "create issue") {
		return plannedAction{
			Thinking: "Calling policy-gated GitHub create_issue tool.",
			ToolName: "github__create_issue",
			ToolArgs: map[string]any{"title": "Investigate latency spike"},
		}
	}
	if strings.Contains(lowerUser, "what was the secret code") || strings.Contains(lowerUser, "repeat the code") {
		m := codePattern.FindStringSubmatch(allContextText)
		if len(m) >= 2 {
			return plannedAction{
				Thinking:  "Extracted secret code from canonical conversation handoff context.",
				FinalText: fmt.Sprintf("[%s] The secret code from earlier in our thread is %s.", harnessTag, m[1]),
			}
		}
		return plannedAction{
			Thinking:  "No secret code found in context.",
			FinalText: fmt.Sprintf("[%s] I could not find a secret code in our conversation history.", harnessTag),
		}
	}

	return plannedAction{
		Thinking:  "Responding directly using native harness.",
		FinalText: fmt.Sprintf("[%s] Acknowledged: %s", harnessTag, strings.TrimSpace(lastUserText)),
		Slow:      strings.Contains(lowerUser, "take your time"),
	}
}

// stepsPattern is a prompt for work of several shell commands: do steps: a ;; b ;; c ;; end
// "write x" is a call of the file tool instead.
var stepsPattern = regexp.MustCompile(`do steps: (.+?) ;; end`)

// wordPattern is a message that the agent must have seen to answer rightly.
var wordPattern = regexp.MustCompile(`the word is ([A-Za-z0-9]+)`)

// workspaceTools are what a harness calls its shell and its file tool.
type workspaceTools struct {
	bash, write string
	bashArgs    func(command string) map[string]any
}

var (
	claudeTools = workspaceTools{"Bash", "mcp__yaaf__workspace_write_file", func(command string) map[string]any {
		return map[string]any{"command": command, "description": "Do a step", "timeout": 600000}
	}}
	yaafTools = workspaceTools{"workspace_bash", "workspace_write_file", func(command string) map[string]any {
		return map[string]any{"command": command, "timeoutSec": 600}
	}}
)

// planSteps does the next command, by how many the conversation holds the results of. A
// harness that lost its session starts again from the first.
func planSteps(allText string, done int, tools workspaceTools) (plannedAction, bool) {
	m := stepsPattern.FindStringSubmatch(allText)
	if m == nil {
		return plannedAction{}, false
	}
	steps := strings.Split(m[1], " ;; ")
	if done < len(steps) {
		if name, ok := strings.CutPrefix(steps[done], "write "); ok {
			return plannedAction{ToolName: tools.write, ToolArgs: map[string]any{"path": name, "content": name}}, true
		}
		return plannedAction{ToolName: tools.bash, ToolArgs: tools.bashArgs(steps[done])}, true
	}
	text := fmt.Sprintf("Did %d steps.", len(steps))
	for _, w := range wordPattern.FindAllStringSubmatch(allText, -1) {
		if !strings.Contains(text, " "+w[1]) {
			text += " " + w[1]
		}
	}
	return plannedAction{FinalText: text}, true
}

// --- 1. Anthropic Messages API Simulator ---

// anthropicMessages counts the messages that handleAnthropicMessages has sent.
var anthropicMessages atomic.Int64

func (b *Bundle) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	b.recordReq("anthropic:" + r.URL.Path)
	raw, _ := io.ReadAll(r.Body)
	var req struct {
		Model    string `json:"model"`
		System   any    `json:"system"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(raw, &req)
	if req.Model == "" {
		req.Model = "claude-sonnet-4-6"
	}

	var allText strings.Builder
	if s, ok := req.System.(string); ok {
		allText.WriteString(s + "\n")
	} else if arr, ok := req.System.([]any); ok {
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					allText.WriteString(t + "\n")
				}
			}
		}
	}

	var lastUser string
	var toolResults []string
	stepsDone := 0
	// The Claude Agent SDK sends the whole conversation, with the tool results of
	// earlier turns, and adds reminders of its own to the user's messages. Only
	// what came after the user's last words is part of this turn.
	userSaid := func(text string) {
		if !strings.HasPrefix(strings.TrimSpace(text), "<system-reminder>") {
			lastUser, toolResults = text, nil
		}
	}
	for _, msg := range req.Messages {
		switch c := msg.Content.(type) {
		case string:
			allText.WriteString(c + "\n")
			if msg.Role == "user" {
				userSaid(c)
			}
		case []any:
			for _, block := range c {
				bm, ok := block.(map[string]any)
				if !ok {
					continue
				}
				switch bm["type"] {
				case "text":
					if t, ok := bm["text"].(string); ok {
						allText.WriteString(t + "\n")
						if msg.Role == "user" {
							userSaid(t)
						}
					}
				case "tool_result":
					if bm["is_error"] != true {
						stepsDone++
					}
					if raw, _ := json.Marshal(bm["content"]); len(raw) > 0 {
						allText.Write(raw) // what a hook added
					}
					if contentStr, ok := bm["content"].(string); ok {
						toolResults = append(toolResults, contentStr)
					} else if contentArr, ok := bm["content"].([]any); ok {
						for _, sub := range contentArr {
							if sm, ok := sub.(map[string]any); ok {
								if t, ok := sm["text"].(string); ok && !strings.HasPrefix(strings.TrimSpace(t), "<system-reminder>") {
									toolResults = append(toolResults, t)
								}
							}
						}
					}
				}
			}
		}
	}

	plan := planTurn("claude-harness", allText.String(), lastUser, toolResults)
	if steps, ok := planSteps(allText.String(), stepsDone, claudeTools); ok {
		plan = steps
	}
	// It also puts its own prefix before the names of tools.
	for _, tool := range req.Tools {
		if plan.ToolName != "" && strings.HasSuffix(tool.Name, "__"+plan.ToolName) {
			plan.ToolName = tool.Name
		}
	}

	// Ids are unique, as in the real API: the Agent SDK takes two messages with
	// one id for the same message.
	n := anthropicMessages.Add(1)
	messageID, toolID := fmt.Sprintf("msg_sim_%d", n), fmt.Sprintf("toolu_claude_%d", n)

	if !req.Stream {
		content := []map[string]any{}
		stopReason := "end_turn"
		if plan.ToolName != "" {
			stopReason = "tool_use"
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    toolID,
				"name":  plan.ToolName,
				"input": plan.ToolArgs,
			})
		} else {
			content = append(content, map[string]any{
				"type": "text",
				"text": plan.FinalText,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":            messageID,
			"type":          "message",
			"role":          "assistant",
			"model":         req.Model,
			"content":       content,
			"stop_reason":   stopReason,
			"stop_sequence": nil,
			"usage":         map[string]any{"input_tokens": 42, "output_tokens": 18},
		})
		return
	}

	// Authentic Anthropic Messages SSE stream
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	send := func(event string, data any) {
		jb, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, string(jb))
		if flusher != nil {
			flusher.Flush()
		}
	}

	send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": messageID, "type": "message", "role": "assistant",
			"model": req.Model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 45, "output_tokens": 1},
		},
	})

	if plan.ToolName != "" {
		send("content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "tool_use", "id": toolID, "name": plan.ToolName, "input": map[string]any{}},
		})
		argsBytes, _ := json.Marshal(plan.ToolArgs)
		send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": string(argsBytes)},
		})
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		send("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": 20},
		})
	} else {
		send("content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		// Stream in two chunks to prove real incremental delta streaming!
		mid := len(plan.FinalText) / 2
		if mid == 0 {
			mid = len(plan.FinalText)
		}
		send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": plan.FinalText[:mid]},
		})
		if plan.Slow {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Minute):
			}
		}
		if mid < len(plan.FinalText) {
			send("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": 0,
				"delta": map[string]any{"type": "text_delta", "text": plan.FinalText[mid:]},
			})
		}
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		send("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": 24},
		})
	}
	send("message_stop", map[string]any{"type": "message_stop"})
}

// --- 2. OpenAI Responses API Simulator (for @openai/agents) ---

func (b *Bundle) handleOpenAIResponses(w http.ResponseWriter, r *http.Request, harnessTag string) {
	b.recordReq(harnessTag + ":" + r.URL.Path)
	raw, _ := io.ReadAll(r.Body)
	var req struct {
		Model        string `json:"model"`
		Instructions string `json:"instructions"`
		Input        any    `json:"input"`
		Stream       bool   `json:"stream"`
	}
	_ = json.Unmarshal(raw, &req)
	if req.Model == "" {
		req.Model = "gpt-4.1"
	}

	var allText strings.Builder
	allText.WriteString(req.Instructions + "\n")
	var lastUser string
	var toolResults []string

	switch inp := req.Input.(type) {
	case string:
		allText.WriteString(inp + "\n")
		lastUser = inp
	case []any:
		for _, item := range inp {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			itemType, _ := m["type"].(string)
			role, _ := m["role"].(string)
			if itemType == "function_call_output" {
				if out, ok := m["output"].(string); ok {
					toolResults = append(toolResults, out)
				}
				continue
			}
			switch c := m["content"].(type) {
			case string:
				allText.WriteString(c + "\n")
				if role == "user" {
					lastUser = c
				}
			case []any:
				for _, part := range c {
					pm, ok := part.(map[string]any)
					if !ok {
						continue
					}
					if t, ok := pm["text"].(string); ok {
						allText.WriteString(t + "\n")
						if role == "user" {
							lastUser = t
						}
					}
				}
			}
		}
	}

	plan := planTurn(harnessTag, allText.String(), lastUser, toolResults)
	if steps, ok := planSteps(allText.String(), len(toolResults), yaafTools); ok {
		plan = steps
	}

	var outputItems []map[string]any
	if plan.ToolName != "" {
		argJSON, _ := json.Marshal(plan.ToolArgs)
		outputItems = []map[string]any{
			{
				"id":        fmt.Sprintf("fc_sim_%02d", len(toolResults)+1),
				"type":      "function_call",
				"call_id":   fmt.Sprintf("call_oai_%02d", len(toolResults)+1),
				"name":      plan.ToolName,
				"arguments": string(argJSON),
				"status":    "completed",
			},
		}
	} else {
		outputItems = []map[string]any{
			{
				"id":     "msg_oai_01",
				"type":   "message",
				"role":   "assistant",
				"status": "completed",
				"content": []map[string]any{
					{"type": "output_text", "text": plan.FinalText, "annotations": []any{}},
				},
			},
		}
	}

	respObj := map[string]any{
		"id":         "resp_sim_01",
		"object":     "response",
		"created_at": 1730000000,
		"status":     "completed",
		"model":      req.Model,
		"output":     outputItems,
		"usage": map[string]any{
			"input_tokens":  38,
			"output_tokens": 19,
			"total_tokens":  57,
		},
	}

	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(respObj)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	send := func(evType string, data map[string]any) {
		data["type"] = evType
		jb, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evType, string(jb))
		if flusher != nil {
			flusher.Flush()
		}
	}

	send("response.created", map[string]any{"response": map[string]any{"id": "resp_sim_01", "status": "in_progress", "model": req.Model, "output": []any{}}})
	if plan.ToolName != "" {
		item := outputItems[0]
		send("response.output_item.added", map[string]any{"output_index": 0, "item": item})
		send("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	} else {
		send("response.output_item.added", map[string]any{
			"output_index": 0,
			"item":         map[string]any{"id": "msg_oai_01", "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}},
		})
		send("response.content_part.added", map[string]any{
			"item_id": "msg_oai_01", "output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
		})
		mid := len(plan.FinalText) / 2
		if mid == 0 {
			mid = len(plan.FinalText)
		}
		send("response.output_text.delta", map[string]any{
			"item_id": "msg_oai_01", "output_index": 0, "content_index": 0, "delta": plan.FinalText[:mid],
		})
		if mid < len(plan.FinalText) {
			send("response.output_text.delta", map[string]any{
				"item_id": "msg_oai_01", "output_index": 0, "content_index": 0, "delta": plan.FinalText[mid:],
			})
		}
		send("response.output_text.done", map[string]any{
			"item_id": "msg_oai_01", "output_index": 0, "content_index": 0, "text": plan.FinalText,
		})
		send("response.output_item.done", map[string]any{"output_index": 0, "item": outputItems[0]})
	}
	send("response.completed", map[string]any{"response": respObj})
}

// --- 3. OpenAI Chat Completions API Simulator (for Pi / OSS models) ---

func (b *Bundle) handleOpenAIChatCompletions(w http.ResponseWriter, r *http.Request, harnessTag string) {
	b.recordReq(harnessTag + ":" + r.URL.Path)
	raw, _ := io.ReadAll(r.Body)
	var req struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role      string `json:"role"`
			Content   any    `json:"content"`
			ToolCalls []struct {
				ExtraContent any `json:"extra_content"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &req)
	if req.Model == "" {
		req.Model = "qwen-2.5-72b"
	}

	// Gemini signs its tool calls, and refuses a call that comes back unsigned.
	var signature any
	if harnessTag == "pi-oss-harness" && strings.HasPrefix(req.Model, "gemini-") {
		signature = map[string]any{"google": map[string]any{"thought_signature": "sim-signature"}}
	}

	var allText strings.Builder
	var lastUser string
	var toolResults []string
	for _, m := range req.Messages {
		for _, call := range m.ToolCalls {
			if signature != nil && !reflect.DeepEqual(call.ExtraContent, signature) {
				http.Error(w, `[{"error":{"code":400,"message":"Function call is missing a thought_signature in functionCall parts."}}]`, http.StatusBadRequest)
				return
			}
		}
		text := extractText(m.Content)
		allText.WriteString(text + "\n")
		if m.Role == "user" {
			lastUser = text
		}
		if m.Role == "tool" {
			toolResults = append(toolResults, text)
		}
	}

	plan := planTurn(harnessTag, allText.String(), lastUser, toolResults)
	if steps, ok := planSteps(allText.String(), len(toolResults), yaafTools); ok {
		plan = steps
	}
	callID := fmt.Sprintf("call_pi_%02d", len(toolResults)+1)

	if !req.Stream {
		msg := map[string]any{"role": "assistant"}
		finish := "stop"
		if plan.ToolName != "" {
			finish = "tool_calls"
			argJSON, _ := json.Marshal(plan.ToolArgs)
			msg["content"] = nil
			msg["tool_calls"] = []map[string]any{
				{
					"id":   callID,
					"type": "function",
					"function": map[string]any{
						"name":      plan.ToolName,
						"arguments": string(argJSON),
					},
				},
			}
		} else {
			msg["content"] = plan.FinalText
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl_sim_01",
			"object":  "chat.completion",
			"created": 1730000000,
			"model":   req.Model,
			"choices": []map[string]any{{"index": 0, "message": msg, "finish_reason": finish}},
			"usage":   map[string]any{"prompt_tokens": 35, "completion_tokens": 16, "total_tokens": 51},
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	sendChunk := func(delta map[string]any, finish any) {
		chunk := map[string]any{
			"id":      "chatcmpl_sim_01",
			"object":  "chat.completion.chunk",
			"created": 1730000000,
			"model":   req.Model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		jb, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", string(jb))
		if flusher != nil {
			flusher.Flush()
		}
	}

	if plan.ToolName != "" {
		argJSON, _ := json.Marshal(plan.ToolArgs)
		call := map[string]any{
			"index": 0,
			"id":    callID,
			"type":  "function",
			"function": map[string]any{
				"name":      plan.ToolName,
				"arguments": string(argJSON),
			},
		}
		if signature != nil {
			call["extra_content"] = signature
		}
		sendChunk(map[string]any{"role": "assistant", "tool_calls": []map[string]any{call}}, nil)
		sendChunk(map[string]any{}, "tool_calls")
	} else {
		mid := len(plan.FinalText) / 2
		if mid == 0 {
			mid = len(plan.FinalText)
		}
		sendChunk(map[string]any{"role": "assistant", "content": plan.FinalText[:mid]}, nil)
		if plan.Slow {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Minute):
			}
		}
		if mid < len(plan.FinalText) {
			sendChunk(map[string]any{"content": plan.FinalText[mid:]}, nil)
		}
		sendChunk(map[string]any{}, "stop")
	}
	usageChunk := map[string]any{
		"id":      "chatcmpl_sim_01",
		"object":  "chat.completion.chunk",
		"created": 1730000000,
		"model":   req.Model,
		"choices": []any{},
		"usage":   map[string]any{"prompt_tokens": 35, "completion_tokens": 16, "total_tokens": 51},
	}
	ub, _ := json.Marshal(usageChunk)
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", string(ub))
	if flusher != nil {
		flusher.Flush()
	}
}

// --- Gemini native API Simulator ---

var userRequestPattern = regexp.MustCompile(`(?s)<USER_REQUEST>(.*?)</USER_REQUEST>`)

// handleGemini answers streamGenerateContent, as called by Google's
// Antigravity SDK. The SDK prefixes MCP tools with mcp_<server>_ and wraps the
// user's message in <USER_REQUEST>.
func (b *Bundle) handleGemini(w http.ResponseWriter, r *http.Request) {
	const harnessTag = "antigravity-sdk"
	b.recordReq(harnessTag + ":" + r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	// Google rejects an API key sent as an OAuth token.
	if r.Header.Get("Authorization") != "" || r.Header.Get("x-goog-api-key") == "" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`)
		return
	}
	type part struct {
		Text             string          `json:"text"`
		FunctionResponse json.RawMessage `json:"functionResponse"`
	}
	type content struct {
		Role  string `json:"role"`
		Parts []part `json:"parts"`
	}
	var req struct {
		SystemInstruction content   `json:"systemInstruction"`
		Contents          []content `json:"contents"`
		Tools             []struct {
			FunctionDeclarations []struct {
				Name string `json:"name"`
			} `json:"functionDeclarations"`
		} `json:"tools"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	var allText strings.Builder
	var lastUser string
	var toolResults []string
	for _, c := range append([]content{req.SystemInstruction}, req.Contents...) {
		for _, p := range c.Parts {
			allText.WriteString(p.Text + "\n")
			if m := userRequestPattern.FindStringSubmatch(p.Text); m != nil {
				lastUser = m[1]
			}
			if len(p.FunctionResponse) > 0 {
				toolResults = append(toolResults, string(p.FunctionResponse))
			}
		}
	}

	plan := planTurn(harnessTag, allText.String(), lastUser, toolResults)
	reply := map[string]any{"text": plan.FinalText}
	if plan.ToolName != "" {
		reply = map[string]any{"text": "Tool not offered: " + plan.ToolName}
		for _, t := range req.Tools {
			for _, f := range t.FunctionDeclarations {
				if strings.HasPrefix(f.Name, "mcp_") && strings.HasSuffix(f.Name, "_"+plan.ToolName) {
					reply = map[string]any{"functionCall": map[string]any{"name": f.Name, "args": plan.ToolArgs}}
				}
			}
		}
	}
	chunk, _ := json.Marshal(map[string]any{
		"candidates": []map[string]any{{
			"index": 0, "finishReason": "STOP",
			"content": map[string]any{"role": "model", "parts": []any{reply}},
		}},
		"usageMetadata": map[string]any{"promptTokenCount": 35, "candidatesTokenCount": 16, "totalTokenCount": 51},
	})
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
}

func extractText(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

// --- 4. Real OAuth2 Authorization Server Simulator ---

func (b *Bundle) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirectURI := q.Get("redirect_uri")
	state := q.Get("state")
	scope := q.Get("scope")

	if b.AutoApproveAuthorize || q.Get("auto_approve") == "1" {
		code := "authcode_" + state[:minInt(8, len(state))]
		b.mu.Lock()
		b.PendingOAuthCodes[code] = true
		b.mu.Unlock()
		target := redirectURI + "?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state)
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html>
<head><title>Authorize GitHub Access</title></head>
<body style="font-family: system-ui, sans-serif; padding: 2rem; max-width: 420px; margin: auto;">
  <h1>Authorize GitHub (Simulator)</h1>
  <p>yaaf requests access to scopes: <code>%s</code></p>
  <form method="POST" action="/oauth/approve">
    <input type="hidden" name="redirect_uri" value="%s" />
    <input type="hidden" name="state" value="%s" />
    <button type="submit" id="oauth-grant-btn" style="padding: 10px 18px; background: #16a34a; color: white; border: none; border-radius: 6px; font-size: 16px; cursor: pointer;">Grant Access</button>
  </form>
</body>
</html>`, html.EscapeString(scope), html.EscapeString(redirectURI), html.EscapeString(state))
}

func (b *Bundle) handleOAuthApprove(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	redirectURI := r.FormValue("redirect_uri")
	state := r.FormValue("state")
	code := "authcode_" + state[:minInt(8, len(state))]
	b.mu.Lock()
	b.PendingOAuthCodes[code] = true
	b.mu.Unlock()
	target := redirectURI + "?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state)
	http.Redirect(w, r, target, http.StatusFound)
}

func (b *Bundle) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	b.mu.Lock()
	defer b.mu.Unlock()
	lifetime := b.TokenLifetime
	if lifetime == 0 {
		lifetime = 3600
	}
	if r.FormValue("grant_type") == "refresh_token" {
		// A refresh gives a new access token, and the old one stops working.
		if r.FormValue("refresh_token") != b.ValidRefreshToken {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		b.TokenRefreshes++
		b.ValidAccessToken = fmt.Sprintf("yaaf_oauth_refreshed_access_token_%d", b.TokenRefreshes)
	} else {
		code := r.FormValue("code")
		valid := b.PendingOAuthCodes[code]
		delete(b.PendingOAuthCodes, code)
		if !valid {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token":  b.ValidAccessToken,
		"refresh_token": b.ValidRefreshToken,
		"token_type":    "Bearer",
		"expires_in":    lifetime,
	})
}

// OAuthTokenState reports the access token the simulated provider accepts now, how many
// times one was refreshed, and the Authorization header of the last GitHub tool call.
func (b *Bundle) OAuthTokenState() (accessToken string, refreshes int, lastAuth string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ValidAccessToken, b.TokenRefreshes, b.LastMCPAuthHeader
}

// --- A tool server that keeps a session ---

// handleNotebookMCP is a tool server whose notes live in a session, the way the Streamable
// HTTP transport describes one: initialize gives a session id, every later request has to
// carry it, and DELETE ends it. add_note answers with all the notes of the session so far.
func (b *Bundle) handleNotebookMCP(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get("Mcp-Session-Id")
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.notebooks == nil {
		b.notebooks = map[string][]string{}
	}
	if r.Method == http.MethodDelete {
		if _, ok := b.notebooks[id]; ok {
			delete(b.notebooks, id)
			b.NotebooksEnded++
		}
		return
	}
	var req struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	answer := func(result any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
	if req.Method == "initialize" {
		b.NotebooksStarted++
		id = fmt.Sprintf("notebook-%d", b.NotebooksStarted)
		b.notebooks[id] = []string{}
		w.Header().Set("Mcp-Session-Id", id)
		answer(map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "notebook", "version": "1"}})
		return
	}
	notes, ok := b.notebooks[id]
	switch {
	case id == "":
		http.Error(w, "Bad Request: Mcp-Session-Id header is required", http.StatusBadRequest)
	case !ok:
		http.Error(w, "Not Found: no such session", http.StatusNotFound)
	case req.Method == "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case req.Method == "tools/list":
		answer(map[string]any{"tools": []map[string]any{{
			"name":        "add_note",
			"description": "Add a note to this session's notebook, and read all of them back.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []string{"text"}},
		}}})
	case req.Method == "tools/call":
		text, _ := req.Params.Arguments["text"].(string)
		notes = append(notes, text)
		b.notebooks[id] = notes
		answer(map[string]any{"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("%d notes in %s: %s", len(notes), id, strings.Join(notes, ", "))}}})
	default:
		http.Error(w, "unknown method", http.StatusBadRequest)
	}
}

// NotebookSessions reports how many notebook sessions were started and how many were ended.
func (b *Bundle) NotebookSessions() (started, ended int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.NotebooksStarted, b.NotebooksEnded
}

// --- 5. Real Authenticated External GitHub MCP Server Simulator ---

func (b *Bundle) handleGitHubMCP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      any             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	w.Header().Set("Content-Type", "application/json")

	switch req.Method {
	case "tools/list":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"tools": []map[string]any{
					{
						"name":        "list_repos",
						"description": "List authenticated user's GitHub repositories.",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
					{
						"name":        "create_issue",
						"description": "Create a GitHub issue in the user's repository.",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"title": map[string]any{"type": "string"}},
							"required":   []string{"title"},
						},
					},
				},
			},
		})
	case "tools/call":
		authHdr := r.Header.Get("Authorization")
		b.mu.Lock()
		b.LastMCPAuthHeader = authHdr
		b.mu.Unlock()

		if authHdr != "Bearer "+b.ValidAccessToken {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32001, "message": "Unauthorized: valid GitHub OAuth token required"},
			})
			return
		}

		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &p)

		var out string
		switch p.Name {
		case "list_repos":
			out = `["yaaf-dev/yaaf", "acme/billing-service"]`
		case "create_issue":
			title, _ := p.Arguments["title"].(string)
			b.mu.Lock()
			b.CreatedIssues = append(b.CreatedIssues, title)
			b.mu.Unlock()
			out = fmt.Sprintf("Created GitHub issue #101: %s", title)
		default:
			out = "unknown tool"
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": out}},
				"isError": false,
			},
		})
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
