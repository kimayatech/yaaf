package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kimayatech/yaaf/spec"
)

// apiClient talks to the control plane in YAAF_URL with the key in YAAF_API_KEY,
// else to the one saved by `yaaf login`, else to http://127.0.0.1:8080.
type apiClient struct {
	base string
	key  string
	http *http.Client
}

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("%d: %s", e.Status, e.Message) }

func newAPIClient() *apiClient {
	base, key := strings.TrimRight(os.Getenv("YAAF_URL"), "/"), os.Getenv("YAAF_API_KEY")
	saved := readLogin()
	if base == "" {
		base = saved.URL
	}
	if base == "" {
		base = "http://127.0.0.1:8080"
	}
	if key == "" && base == saved.URL {
		key = saved.APIKey // never sent to another control plane
	}
	return &apiClient{base: base, key: key, http: newHTTPClient(60 * time.Second)}
}

// redirectError is a control plane address that redirects.
type redirectError struct{ from, to string }

func (e *redirectError) Error() string {
	return fmt.Sprintf("%s redirects to %s; if you trust that address, use it instead (`yaaf login %s`, or YAAF_URL)", e.from, e.to, e.to)
}

// newHTTPClient returns a client that doesn't follow redirects. Go would send the API
// key's header on to another host, and would turn a POST into a GET.
func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		origin := func(u *url.URL) string { return u.Scheme + "://" + u.Host }
		return &redirectError{from: origin(via[0].URL), to: origin(req.URL)}
	}}
}

func (c *apiClient) newRequest(method, path string, body any) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.key != "" {
		req.Header.Set("X-Yaaf-API-Key", c.key)
	}
	return req, nil
}

func (c *apiClient) do(method, path string, body, out any) error {
	req, err := c.newRequest(method, path, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	var redirect *redirectError
	if errors.As(err, &redirect) {
		return redirect
	}
	if err != nil {
		return fmt.Errorf("can't reach the control plane at %s (set YAAF_URL, or start one with `yaaf dev`): %w", c.base, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(raw))
		}
		if resp.StatusCode == http.StatusUnauthorized && c.key == "" {
			e.Error += " (run `yaaf login`, or set YAAF_API_KEY)"
		}
		return &apiError{Status: resp.StatusCode, Message: e.Error}
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

type agentRecord struct {
	ID            string                 `json:"id"`
	LatestVersion int                    `json:"latestVersion"`
	Environments  map[string]int         `json:"environments"`
	Versions      map[int]spec.AgentSpec `json:"versions"`
	Archived      bool                   `json:"archived"`
	Warnings      []string               `json:"warnings,omitempty"` // only when promoting
}

type runRecord struct {
	ID           string    `json:"id"`
	ThreadID     string    `json:"threadId"`
	AgentID      string    `json:"agentId"`
	Version      int       `json:"version"`
	EndUserID    string    `json:"endUserId"`
	Harness      string    `json:"harness"`
	Model        string    `json:"model"`
	Status       string    `json:"status"`
	FinalText    string    `json:"finalText"`
	Error        string    `json:"error"`
	InputTokens  int64     `json:"inputTokens"`
	OutputTokens int64     `json:"outputTokens"`
	CostUSD      float64   `json:"costUsd"`
	DurationMs   int64     `json:"durationMs"`
	CreatedAt    time.Time `json:"createdAt"`
}

// runInit writes a starter agent spec.
func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	harness := fs.String("harness", spec.HarnessDemo, "harness: demo, claude-agent-sdk, openai-agents-sdk, pi, antigravity-sdk, google-adk")
	model := fs.String("model", "", "model id (default depends on the harness)")
	out := fs.String("o", "agent.json", "file to write")
	force := fs.Bool("force", false, "overwrite an existing file")
	arg, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("unexpected arguments %q; usage: yaaf init [name] [-harness h] [-model m] [-o file] [-force]", fs.Args()[1:])
	}
	name := "my-agent"
	if arg != "" {
		name = arg
	}
	if *model == "" {
		*model = map[string]string{
			spec.HarnessDemo:           "demo",
			spec.HarnessClaudeAgentSDK: "claude-sonnet-5-5",
			spec.HarnessOpenAIAgents:   "gpt-6.2-sol",
			spec.HarnessPi:             "qwen2.5-coder:32b",
			spec.HarnessGoogleADK:      "gemini-3.8-flash",
			spec.HarnessAntigravitySDK: "gemini-4-neon",
		}[*harness]
	}
	a := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: name, Description: "Created with yaaf init"},
		Instructions: spec.InstructionsSpec{System: "You are a helpful assistant. Answer briefly and say when you are unsure."},
		Runtime:      spec.RuntimeSpec{Harness: *harness, Model: *model},
	}
	if err := a.Validate(); err != nil {
		return err
	}
	if _, err := os.Stat(*out); err == nil && !*force {
		return fmt.Errorf("%s exists (use -force to overwrite)", *out)
	}
	b, _ := json.MarshalIndent(a, "", "  ")
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("Wrote %s (%s on %s). Next: yaaf push %s\n", *out, *model, *harness, *out)
	return nil
}

func readSpec(path string) (spec.AgentSpec, error) {
	var a spec.AgentSpec
	data, err := os.ReadFile(path)
	if err != nil {
		return a, err
	}
	if err := json.Unmarshal(data, &a); err != nil {
		return a, fmt.Errorf("invalid spec JSON: %w", err)
	}
	return a, a.Validate()
}

// runPush creates the agent, or publishes a new version of it. The new
// version goes to dev; prod changes only with `yaaf promote`.
func runPush(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: yaaf push <agent.json>")
	}
	path := args[0]
	a, err := readSpec(path)
	if err != nil {
		return err
	}
	c := newAPIClient()
	var rec agentRecord
	if a.Metadata.ID != "" {
		err = c.do(http.MethodGet, "/v1/agents/"+url.PathEscape(a.Metadata.ID), nil, &rec)
		var ae *apiError
		switch {
		case err == nil:
			if err := c.do(http.MethodPut, "/v1/agents/"+url.PathEscape(a.Metadata.ID), a, &rec); err != nil {
				return err
			}
			fmt.Printf("Published %s v%d to dev (prod: %s)\n", rec.ID, rec.LatestVersion, envVersion(rec, "prod"))
			return nil
		case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
			// Create it with this id below.
		default:
			return err
		}
	}
	chosenID := a.Metadata.ID
	err = c.do(http.MethodPost, "/v1/agents", a, &rec)
	var ae *apiError
	if err != nil && chosenID != "" && errors.As(err, &ae) && ae.Status == http.StatusBadRequest && strings.Contains(ae.Error(), "metadata.id") {
		// Keys outside the operator workspace can't choose ids: create the
		// agent with a generated one and record it in the file instead.
		fmt.Fprintf(os.Stderr, "note: this key can't choose agent ids; creating %q with a generated id\n", chosenID)
		a.Metadata.ID = ""
		err = c.do(http.MethodPost, "/v1/agents", a, &rec)
	}
	if err != nil {
		return err
	}
	if a.Metadata.ID == "" {
		// Record the id so the next push publishes a version instead.
		if err := writeSpecID(path, rec.ID); err != nil {
			fmt.Fprintf(os.Stderr, "note: couldn't save the id to %s: %v\n", path, err)
		}
	}
	fmt.Printf("Created %s v1 in dev. Try it: yaaf chat %s\n", rec.ID, rec.ID)
	return nil
}

// writeSpecID sets metadata.id in the file, keeping its other fields as written.
func writeSpecID(path, id string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return err
	}
	meta, _ := doc["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["id"] = id
	doc["metadata"] = meta
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func envVersion(rec agentRecord, env string) string {
	if v, ok := rec.Environments[env]; ok && v > 0 {
		return fmt.Sprintf("v%d", v)
	}
	return "not deployed"
}

func runPromote(args []string) error {
	fs := flag.NewFlagSet("promote", flag.ContinueOnError)
	version := fs.Int("version", 0, "version to promote (default: the version in dev)")
	env := fs.String("env", "prod", "environment: dev or prod")
	note := fs.String("note", "", "deployment note")
	agentID, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	if agentID == "" {
		return errors.New("usage: yaaf promote <agentId> [-version N] [-env prod]")
	}
	c := newAPIClient()
	if *version == 0 {
		var rec agentRecord
		if err := c.do(http.MethodGet, "/v1/agents/"+url.PathEscape(agentID), nil, &rec); err != nil {
			return err
		}
		*version = rec.Environments["dev"]
		if *version == 0 {
			*version = rec.LatestVersion
		}
	}
	var rec agentRecord
	if err := c.do(http.MethodPost, "/v1/agents/"+url.PathEscape(agentID)+"/promote", map[string]any{
		"environment": *env, "version": *version, "note": *note,
	}, &rec); err != nil {
		return err
	}
	fmt.Printf("%s %s is now v%d\n", rec.ID, *env, *version)
	for _, w := range rec.Warnings {
		fmt.Fprintln(os.Stderr, "warning:", w)
	}
	return nil
}

// parseWithLeadingArg parses flags wherever they appear (before, between or
// after positional arguments) and returns the first positional argument. The
// remaining positional arguments are left in fs.Args().
func parseWithLeadingArg(fs *flag.FlagSet, args []string) (string, error) {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			positional = append(positional, a)
			continue
		}
		flags = append(flags, a)
		name := strings.TrimLeft(a, "-")
		if strings.Contains(name, "=") {
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			continue // fs.Parse reports it
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 >= len(args) {
			// Without this, the "--" appended below would become the value.
			return "", fmt.Errorf("flag needs an argument: %s", a)
		}
		flags = append(flags, args[i+1])
		i++
	}
	if err := fs.Parse(append(flags, append([]string{"--"}, positional...)...)); err != nil {
		return "", err
	}
	if fs.NArg() == 0 {
		return "", nil
	}
	return fs.Arg(0), nil
}

func runAgents(args []string) error {
	var out struct {
		Agents []agentRecord `json:"agents"`
	}
	if err := newAPIClient().do(http.MethodGet, "/v1/agents", nil, &out); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tHARNESS\tMODEL\tDEV\tPROD")
	for _, a := range out.Agents {
		sp := a.Versions[a.LatestVersion]
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", a.ID, sp.Metadata.Name, sp.Runtime.Harness, sp.Runtime.Model, envVersion(a, "dev"), envVersion(a, "prod"))
	}
	return tw.Flush()
}

// runChat sends one message, or reads messages from stdin, streaming replies.
func runChat(args []string) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	env := fs.String("env", "", "environment to run (dev or prod; default: latest version)")
	threadID := fs.String("thread", "", "continue this thread")
	agentID, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	if agentID == "" {
		return errors.New("usage: yaaf chat <agentId> [message] [-env prod] [-thread thr_...]")
	}
	rest := fs.Args()[1:]
	c := newAPIClient()
	if *threadID == "" {
		var tr struct {
			ID string `json:"id"`
		}
		if err := c.do(http.MethodPost, "/v1/threads", map[string]any{"agentId": agentID, "endUserId": "cli"}, &tr); err != nil {
			return err
		}
		*threadID = tr.ID
	}
	send := func(msg string) error {
		var res struct {
			RunID string `json:"runId"`
		}
		var events struct {
			Events []struct {
				Seq int64 `json:"seq"`
			} `json:"events"`
		}
		_ = c.do(http.MethodGet, "/v1/threads/"+url.PathEscape(*threadID)+"/events", nil, &events)
		var after int64
		for _, e := range events.Events {
			if e.Seq > after {
				after = e.Seq
			}
		}
		body := map[string]any{"content": msg}
		if *env != "" {
			body["environment"] = *env
		}
		if err := c.do(http.MethodPost, "/v1/threads/"+url.PathEscape(*threadID)+"/messages", body, &res); err != nil {
			return err
		}
		return c.streamRun(*threadID, res.RunID, after, os.Stdout)
	}
	if len(rest) > 0 {
		return send(strings.Join(rest, " "))
	}
	fmt.Fprintf(os.Stderr, "Chatting with %s on thread %s. Ctrl-D to quit.\n", agentID, *threadID)
	sc := bufio.NewScanner(os.Stdin)
	for {
		fmt.Fprint(os.Stderr, "> ")
		if !sc.Scan() {
			fmt.Fprintln(os.Stderr)
			return sc.Err()
		}
		if line := strings.TrimSpace(sc.Text()); line != "" {
			if err := send(line); err != nil {
				return err
			}
		}
	}
}

// streamRun prints a run's text as it streams, and tool calls and approvals
// on stderr, until the run ends.
func (c *apiClient) streamRun(threadID, runID string, afterSeq int64, w io.Writer) error {
	req, err := c.newRequest(http.MethodGet, fmt.Sprintf("/v1/threads/%s/stream?afterSeq=%d", url.PathEscape(threadID), afterSeq), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := newHTTPClient(0).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return &apiError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	rd := bufio.NewReader(resp.Body)
	printed := false
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				return errors.New("stream ended before the run finished")
			}
			return err
		}
		data, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data:")
		if !ok {
			continue
		}
		var ev struct {
			RunID   string         `json:"runId"`
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(data)), &ev) != nil || ev.RunID != runID {
			continue
		}
		switch ev.Type {
		case "message.delta":
			if s, _ := ev.Payload["delta"].(string); s != "" {
				fmt.Fprint(w, s)
				printed = true
			}
		case "tool.call.started":
			fmt.Fprintf(os.Stderr, "\n[tool] %v\n", ev.Payload["toolName"])
		case "interrupt.auth_required":
			fmt.Fprintf(os.Stderr, "\n[sign-in needed] %v needs %v access: open %v\n", ev.Payload["toolName"], ev.Payload["provider"], ev.Payload["connectUrl"])
		case "interrupt.approval_required":
			fmt.Fprintf(os.Stderr, "\n[approval needed] %v: approve with POST /v1/runs/%s/approvals/%v\n", ev.Payload["toolName"], runID, ev.Payload["callId"])
		case "policy.warning", "policy.blocked":
			fmt.Fprintf(os.Stderr, "\n[%s] %v\n", ev.Type, ev.Payload["reason"])
		case "run.completed":
			if !printed {
				if s, _ := ev.Payload["finalText"].(string); s != "" {
					fmt.Fprint(w, s)
				}
			}
			fmt.Fprintln(w)
			return nil
		case "run.cancelled":
			fmt.Fprintln(w)
			fmt.Fprintln(os.Stderr, "[the run was stopped]")
			return nil
		case "run.failed":
			fmt.Fprintln(w)
			msg, _ := ev.Payload["error"].(string)
			if msg == "" {
				msg = "no reason given"
			}
			if hint, _ := ev.Payload["hint"].(string); hint != "" {
				return fmt.Errorf("run failed: %s (%s)", msg, hint)
			}
			return fmt.Errorf("run failed: %s", msg)
		}
	}
}

// runLogs lists recent runs, optionally for one agent.
func runLogs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	limit := fs.Int("n", 20, "number of runs")
	status := fs.String("status", "", "running, completed, failed or cancelled")
	agentID, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("limit", fmt.Sprint(*limit))
	if agentID != "" {
		q.Set("agentId", agentID)
	}
	if *status != "" {
		q.Set("status", *status)
	}
	var out struct {
		Runs []runRecord `json:"runs"`
	}
	if err := newAPIClient().do(http.MethodGet, "/v1/runs?"+q.Encode(), nil, &out); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "RUN\tSTARTED\tAGENT\tVER\tHARNESS\tSTATUS\tTOKENS\tCOST\tTIME\tRESULT")
	for _, r := range out.Runs {
		result := r.FinalText
		if r.Status == "failed" {
			result = r.Error
		}
		result = strings.Join(strings.Fields(result), " ")
		if len([]rune(result)) > 60 {
			result = string([]rune(result)[:60]) + "…"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\tv%d\t%s\t%s\t%d\t$%.4f\t%.1fs\t%s\n",
			r.ID, r.CreatedAt.Local().Format("Jan 2 15:04:05"), r.AgentID, r.Version, r.Harness, r.Status,
			r.InputTokens+r.OutputTokens, r.CostUSD, float64(r.DurationMs)/1000, result)
	}
	return tw.Flush()
}
