package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// loadBundle reads a bundle from a folder that holds bundle.json, or from one JSON file.
// An agent may name a file with its spec, and a file with its instructions; an eval may
// name a file with its cases. Those files are read from the bundle's folder only.
func loadBundle(path string) (map[string]any, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	dir, file := filepath.Dir(path), path
	if st.IsDir() {
		dir, file = path, filepath.Join(path, "bundle.json")
	}
	var b map[string]any
	if err := readJSONFile(file, &b); err != nil {
		return nil, err
	}
	agents, _ := b["agents"].([]any)
	for i, raw := range agents {
		a, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: agents[%d] is not an object", file, i)
		}
		if name, ok := a["file"].(string); ok {
			if _, both := a["spec"]; both {
				return nil, fmt.Errorf("%s: agents[%d] has both spec and file", file, i)
			}
			var sp map[string]any
			if err := readBundleFile(dir, name, &sp); err != nil {
				return nil, err
			}
			a["spec"] = sp
			delete(a, "file")
		}
		if name, ok := a["instructionsFile"].(string); ok {
			var text string
			if err := readBundleFile(dir, name, &text); err != nil {
				return nil, err
			}
			sp, _ := a["spec"].(map[string]any)
			if sp == nil {
				sp = map[string]any{}
				a["spec"] = sp
			}
			ins, _ := sp["instructions"].(map[string]any)
			if ins == nil {
				ins = map[string]any{}
				sp["instructions"] = ins
			}
			ins["system"] = strings.TrimSpace(text)
			delete(a, "instructionsFile")
		}
	}
	evals, _ := b["evals"].([]any)
	for i, raw := range evals {
		e, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: evals[%d] is not an object", file, i)
		}
		name, ok := e["file"].(string)
		if !ok {
			continue
		}
		// The file is {"cases": [...]} or a bare array of cases, as for yaaf eval.
		var rawCases json.RawMessage
		if err := readBundleFile(dir, name, &rawCases); err != nil {
			return nil, err
		}
		var wrapped struct {
			Cases []any `json:"cases"`
		}
		var cases []any
		if json.Unmarshal(rawCases, &cases) != nil {
			if err := json.Unmarshal(rawCases, &wrapped); err != nil || wrapped.Cases == nil {
				return nil, fmt.Errorf("%s: expected {\"cases\": [...]} or an array of cases", filepath.Join(dir, name))
			}
			cases = wrapped.Cases
		}
		e["cases"] = cases
		delete(e, "file")
	}
	return b, nil
}

func readJSONFile(path string, out any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// readBundleFile reads a file a bundle names. A bundle may come from someone else, so the
// name has to stay inside the bundle's folder, links included: otherwise a bundle could
// send any file of this machine to the control plane.
func readBundleFile(dir, name string, out any) error {
	if !filepath.IsLocal(name) {
		return fmt.Errorf("%s: a bundle reads files from its own folder only", name)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	full, err := filepath.EvalSymlinks(filepath.Join(root, name))
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(root, full); err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("%s: a bundle reads files from its own folder only", name)
	}
	if text, ok := out.(*string); ok {
		raw, err := os.ReadFile(full)
		*text = string(raw)
		return err
	}
	return readJSONFile(full, out)
}

type answerFlags map[string]string

func (a answerFlags) String() string { return "" }
func (a answerFlags) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		return errors.New("write it as key=value")
	}
	a[k] = val
	return nil
}

type bundleStep struct {
	Kind    string   `json:"kind"`
	Name    string   `json:"name"`
	Action  string   `json:"action"`
	ID      string   `json:"id"`
	Changes []string `json:"changes"`
	Detail  string   `json:"detail"`
}

type bundleResult struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Applied  bool   `json:"applied"`
	Previous string `json:"previous"`
	// Incomplete says the last apply stopped halfway; Attempted is the version it wrote.
	Incomplete bool         `json:"incomplete"`
	Attempted  string       `json:"attempted"`
	Steps      []bundleStep `json:"steps"`
	Needs      []struct {
		Kind       string `json:"kind"`
		Name       string `json:"name"`
		ToolServer string `json:"toolServer"`
	} `json:"needs"`
}

// isTerminal says whether a person can type into f. The null device is a character device
// too, and it is what a command gets when nobody is there.
func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(st, null)
}

// bundleAnswers collects the answers to a bundle's questions: those given on the command
// line, then the ones the workspace applied the bundle with before, then what the person
// types. A question left without one goes to the control plane, which uses the default.
func bundleAnswers(b map[string]any, given, before map[string]string, reader *bufio.Reader, out io.Writer, ask bool) map[string]string {
	answers := map[string]string{}
	questions, _ := b["questions"].([]any)
	for _, raw := range questions {
		q, _ := raw.(map[string]any)
		key, _ := q["key"].(string)
		if key == "" {
			continue
		}
		if v, ok := given[key]; ok {
			answers[key] = v
			continue
		}
		if v, ok := before[key]; ok {
			answers[key] = v
			continue
		}
		if !ask {
			continue
		}
		prompt, _ := q["prompt"].(string)
		def, _ := q["default"].(string)
		if def != "" {
			fmt.Fprintf(out, "%s [%s] ", prompt, def)
		} else {
			fmt.Fprintf(out, "%s ", prompt)
		}
		line, _ := reader.ReadString('\n')
		if line = strings.TrimSpace(line); line != "" {
			answers[key] = line
		}
	}
	// An answer to no question is sent too, so that the control plane can say so.
	for k, v := range given {
		answers[k] = v
	}
	return answers
}

func printBundleSteps(out io.Writer, res bundleResult, planned bool) {
	verb := map[string]string{"create": "created", "update": "updated", "unchanged": "unchanged", "delete": "deleted"}
	if planned {
		verb = map[string]string{"create": "create", "update": "update", "unchanged": "unchanged", "delete": "delete"}
	}
	kind := map[string]string{"toolServer": "tool server", "agent": "agent", "schedule": "schedule", "trigger": "trigger", "access": "access", "evals": "evals"}
	for _, s := range res.Steps {
		line := fmt.Sprintf("  %-9s  %-11s  %s", verb[s.Action], kind[s.Kind], s.Name)
		if s.ID != "" && !planned {
			line += "  " + s.ID
		}
		if len(s.Changes) > 0 {
			line += "  (" + strings.Join(s.Changes, ", ") + ")"
		}
		fmt.Fprintln(out, line)
		if s.Detail != "" {
			fmt.Fprintln(out, "             "+s.Detail)
		}
	}
}

func bundleChanges(res bundleResult) int {
	n := 0
	for _, s := range res.Steps {
		if s.Action != "unchanged" {
			n++
		}
	}
	return n
}

func runApply(args []string) error {
	fs := flag.NewFlagSet("apply", flag.ContinueOnError)
	given := answerFlags{}
	fs.Var(given, "answer", "an answer to one of the bundle's questions, as key=value (repeatable)")
	answersFile := fs.String("answers", "", "a JSON file of answers, by question key")
	harness := fs.String("harness", "", "harness for agents whose spec names none (with -model)")
	model := fs.String("model", "", "model for agents whose spec names none (with -harness)")
	dryRun := fs.Bool("dry-run", false, "show what would change and stop")
	yes := fs.Bool("yes", false, "apply without asking")
	path, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	if path == "" {
		return errors.New("usage: yaaf apply <bundle folder or file> [-answer key=value] [-answers file.json] [-dry-run] [-yes]")
	}
	b, err := loadBundle(path)
	if err != nil {
		return err
	}
	if *answersFile != "" {
		fromFile := map[string]string{}
		if err := readJSONFile(*answersFile, &fromFile); err != nil {
			return err
		}
		for k, v := range fromFile {
			if _, ok := given[k]; !ok {
				given[k] = v
			}
		}
	}
	if (*harness == "") != (*model == "") {
		return errors.New("give -harness and -model together")
	}
	if *harness != "" {
		b = map[string]any{"bundle": b, "runtime": map[string]string{"harness": *harness, "model": *model}}
	} else {
		b = map[string]any{"bundle": b}
	}
	c := newAPIClient()
	return applyBundle(c, b, given, *dryRun, *yes, os.Stdin, os.Stdout, isTerminal(os.Stdin))
}

// applyBundle sends req, which holds the bundle and what goes beside it, first as a dry run.
func applyBundle(c *apiClient, req map[string]any, given map[string]string, dryRun, yes bool, in io.Reader, out io.Writer, interactive bool) error {
	b, _ := req["bundle"].(map[string]any)
	name, _ := b["name"].(string)
	body := func(answers map[string]string, dry bool) map[string]any {
		out := map[string]any{"answers": answers, "dryRun": dry}
		for k, v := range req {
			out[k] = v
		}
		return out
	}
	// The answers of the last apply stand for an upgrade, unless others are given.
	var applied struct {
		Bundles []struct {
			Name    string            `json:"name"`
			Answers map[string]string `json:"answers"`
		} `json:"bundles"`
	}
	before := map[string]string{}
	if err := c.do("GET", "/v1/bundles", nil, &applied); err != nil {
		return err
	}
	for _, a := range applied.Bundles {
		if a.Name == name {
			before = a.Answers
		}
	}
	reader := bufio.NewReader(in)
	answers := bundleAnswers(b, given, before, reader, out, interactive)

	var plan bundleResult
	if err := c.do("POST", "/v1/bundles/apply", body(answers, true), &plan); err != nil {
		return bundleError(err, b)
	}
	switch {
	case plan.Previous == "":
		fmt.Fprintf(out, "%s %s\n", plan.Name, plan.Version)
	case plan.Previous == plan.Version:
		fmt.Fprintf(out, "%s %s (applied before)\n", plan.Name, plan.Version)
	default:
		fmt.Fprintf(out, "%s %s, now at %s\n", plan.Name, plan.Version, plan.Previous)
	}
	if plan.Incomplete {
		fmt.Fprintf(out, "The last apply, of %s, stopped halfway. This one goes on from what it made.\n", plan.Attempted)
	}
	printBundleSteps(out, plan, true)
	if bundleChanges(plan) == 0 && plan.Previous == plan.Version && !plan.Incomplete {
		fmt.Fprintln(out, "Nothing to change.")
		printBundleNeeds(out, plan)
		return nil
	}
	if dryRun {
		printBundleNeeds(out, plan)
		return nil
	}
	if !yes {
		if !interactive {
			return errors.New("add -yes to apply without being asked")
		}
		fmt.Fprint(out, "Apply? [y/N] ")
		line, _ := reader.ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			return errors.New("not applied")
		}
	}
	var res bundleResult
	if err := c.do("POST", "/v1/bundles/apply", body(answers, false), &res); err != nil {
		return bundleError(err, b)
	}
	fmt.Fprintln(out, "Applied to dev:")
	printBundleSteps(out, res, false)
	printBundleNeeds(out, res)
	return nil
}

func printBundleNeeds(out io.Writer, res bundleResult) {
	if len(res.Needs) == 0 {
		return
	}
	what := map[string]string{
		"oauthApp": "an OAuth app for %s",
		"account":  "a connected %s account",
		"secret":   "the workspace secret %s",
	}
	fmt.Fprintln(out, "Still to set up in Studio, under Integrations:")
	for _, n := range res.Needs {
		fmt.Fprintf(out, "  "+what[n.Kind]+" (for the tool server %s)\n", n.Name, n.ToolServer)
	}
}

// bundleError adds the questions to an error about missing answers.
func bundleError(err error, b map[string]any) error {
	var api *apiError
	if !errors.As(err, &api) || !strings.Contains(api.Message, "answer") {
		return err
	}
	var keys []string
	questions, _ := b["questions"].([]any)
	for _, raw := range questions {
		if q, _ := raw.(map[string]any); q != nil {
			if k, _ := q["key"].(string); k != "" {
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return err
	}
	return fmt.Errorf("%w (give answers with -answer key=value; the bundle asks for: %s)", err, strings.Join(keys, ", "))
}
