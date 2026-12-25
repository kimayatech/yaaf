package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

type targetFlags []map[string]any

func (t *targetFlags) String() string { return fmt.Sprint(*t) }

// Set parses env:prod, version:3, model:<id>, harness:<name>, combinable
// with "+", for example "version:3+model:claude-haiku-5-5".
func (t *targetFlags) Set(v string) error {
	target := map[string]any{"label": v}
	for _, part := range strings.Split(v, "+") {
		k, val, ok := strings.Cut(part, ":")
		if !ok || val == "" {
			return fmt.Errorf("target %q: use env:prod, version:3, harness:<name> or model:<id>", v)
		}
		switch k {
		case "env", "environment":
			target["environment"] = val
		case "version", "v":
			n, err := strconv.Atoi(strings.TrimPrefix(val, "v"))
			if err != nil || n <= 0 {
				return fmt.Errorf("target %q: version must be a positive number", v)
			}
			target["version"] = n
		case "harness":
			target["harness"] = val
		case "model":
			target["model"] = val
		default:
			return fmt.Errorf("target %q: unknown key %q", v, k)
		}
	}
	*t = append(*t, target)
	return nil
}

type evalSummary struct {
	Label        string  `json:"label"`
	Harness      string  `json:"harness"`
	Model        string  `json:"model"`
	Version      int     `json:"version"`
	Passed       int     `json:"passed"`
	Failed       int     `json:"failed"`
	Errors       int     `json:"errors"`
	PassRate     float64 `json:"passRate"`
	AvgLatencyMs int64   `json:"avgLatencyMs"`
	P95LatencyMs int64   `json:"p95LatencyMs"`
	InputTokens  int64   `json:"inputTokens"`
	OutputTokens int64   `json:"outputTokens"`
	CostUSD      float64 `json:"costUsd"`
}

type evalDoc struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Error   string `json:"error"`
	Results []struct {
		Target   int      `json:"target"`
		Case     int      `json:"case"`
		Status   string   `json:"status"`
		Failures []string `json:"failures"`
		RunID    string   `json:"runId"`
	} `json:"results"`
	Cases []struct {
		Name  string `json:"name"`
		Input string `json:"input"`
	} `json:"cases"`
	Summary []evalSummary `json:"summary"`
}

// runEval runs a test set against one or more targets and prints a comparison.
func runEval(args []string) error {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	var targets targetFlags
	fs.Var(&targets, "target", "target to compare (repeatable): env:prod, version:3, model:<id>, harness:<name>, joined with +")
	minPass := fs.Float64("min-pass", 1.0, "exit non-zero if any target's pass rate is below this (0 to 1)")
	name := fs.String("name", "", "name for this eval")
	timeout := fs.Duration("timeout", 30*time.Minute, "how long to wait")
	agentID, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	rest := fs.Args()
	if agentID == "" || len(rest) < 2 {
		return errors.New("usage: yaaf eval <agentId> <cases.json> [-target env:prod -target model:<id>] [-min-pass 0.9]")
	}
	raw, err := os.ReadFile(rest[1])
	if err != nil {
		return err
	}
	// The file is either {"cases": [...], "targets": [...]} or a bare array of cases.
	var file struct {
		Cases   []map[string]any `json:"cases"`
		Targets []map[string]any `json:"targets"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		if err2 := json.Unmarshal(raw, &file.Cases); err2 != nil {
			return fmt.Errorf("%s: expected {\"cases\": [...]} or an array of cases: %v", rest[1], err)
		}
	}
	body := map[string]any{"agentId": agentID, "cases": file.Cases, "name": *name}
	switch {
	case len(targets) > 0:
		body["targets"] = []map[string]any(targets)
	case len(file.Targets) > 0:
		for i, t := range file.Targets {
			if err := checkTargetVersion(t["version"]); err != nil {
				return fmt.Errorf("%s: targets[%d]: %v", rest[1], i, err)
			}
		}
		body["targets"] = file.Targets
	}
	c := newAPIClient()
	var ev evalDoc
	if err := c.do(http.MethodPost, "/v1/evals", body, &ev); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Eval %s: %d cases on %d target(s) ", ev.ID, len(file.Cases), len(ev.Summary))
	deadline := time.Now().Add(*timeout)
	for ev.Status == "running" {
		if time.Now().After(deadline) {
			return fmt.Errorf("eval %s still running after %s", ev.ID, *timeout)
		}
		time.Sleep(2 * time.Second)
		fmt.Fprint(os.Stderr, ".")
		if err := c.do(http.MethodGet, "/v1/evals/"+url.PathEscape(ev.ID), nil, &ev); err != nil {
			return err
		}
	}
	fmt.Fprintln(os.Stderr)
	printEval(ev)
	return evalOutcome(ev, *minPass)
}

// evalOutcome is the exit status of `yaaf eval`: an eval that failed or
// reported an error fails the command whatever -min-pass says.
func evalOutcome(ev evalDoc, minPass float64) error {
	if ev.Status == "failed" || ev.Error != "" {
		msg := ev.Error
		if msg == "" {
			msg = "eval failed"
		}
		return fmt.Errorf("eval %s %s: %s", ev.ID, ev.Status, msg)
	}
	if ev.Status != "completed" {
		return fmt.Errorf("eval %s ended with unexpected status %q", ev.ID, ev.Status)
	}
	for _, s := range ev.Summary {
		if s.PassRate < minPass {
			return fmt.Errorf("%s passed %.0f%%, below -min-pass %.0f%%", s.Label, s.PassRate*100, minPass*100)
		}
	}
	return nil
}

// checkTargetVersion rejects a version in a cases file that is not a whole
// number of at least 1 (absent is fine: the target uses another selector).
func checkTargetVersion(v any) error {
	if v == nil {
		return nil
	}
	n, ok := v.(float64)
	if !ok || n != float64(int64(n)) || n <= 0 {
		return fmt.Errorf("version must be a positive whole number, got %v", v)
	}
	return nil
}

func printEval(ev evalDoc) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TARGET\tHARNESS\tMODEL\tVER\tPASS\tFAIL\tERR\tPASS RATE\tAVG\tP95\tTOKENS\tCOST")
	for _, s := range ev.Summary {
		fmt.Fprintf(tw, "%s\t%s\t%s\tv%d\t%d\t%d\t%d\t%.0f%%\t%.1fs\t%.1fs\t%d\t$%.4f\n",
			s.Label, s.Harness, s.Model, s.Version, s.Passed, s.Failed, s.Errors, s.PassRate*100,
			float64(s.AvgLatencyMs)/1000, float64(s.P95LatencyMs)/1000, s.InputTokens+s.OutputTokens, s.CostUSD)
	}
	_ = tw.Flush()
	first := true
	for _, r := range ev.Results {
		if r.Status == "passed" {
			continue
		}
		if first {
			fmt.Println("\nNot passing:")
			first = false
		}
		caseName := fmt.Sprintf("case %d", r.Case+1)
		if r.Case < len(ev.Cases) && ev.Cases[r.Case].Name != "" {
			caseName = ev.Cases[r.Case].Name
		}
		label := ""
		if r.Target < len(ev.Summary) {
			label = ev.Summary[r.Target].Label
		}
		fmt.Printf("  [%s] %s (%s, %s): %s\n", label, caseName, r.Status, r.RunID, strings.Join(r.Failures, "; "))
	}
}
