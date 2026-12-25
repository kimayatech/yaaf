package main

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseWithLeadingArgAnyOrder(t *testing.T) {
	for _, args := range [][]string{
		{"agt_1", "hello", "world", "-env", "prod"},
		{"-env", "prod", "agt_1", "hello", "world"},
		{"agt_1", "-env=prod", "hello", "world"},
	} {
		fs := flag.NewFlagSet("chat", flag.ContinueOnError)
		env := fs.String("env", "", "")
		id, err := parseWithLeadingArg(fs, args)
		if err != nil || id != "agt_1" || *env != "prod" {
			t.Fatalf("%v: id=%q env=%q err=%v", args, id, *env, err)
		}
		if rest := fs.Args()[1:]; len(rest) != 2 || rest[0] != "hello" || rest[1] != "world" {
			t.Fatalf("%v: rest=%v", args, fs.Args())
		}
	}
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	if id, err := parseWithLeadingArg(fs, nil); err != nil || id != "" {
		t.Fatalf("empty: %q %v", id, err)
	}
}

func TestParseWithLeadingArgMissingValue(t *testing.T) {
	fs := flag.NewFlagSet("promote", flag.ContinueOnError)
	note := fs.String("note", "", "")
	if _, err := parseWithLeadingArg(fs, []string{"agt_1", "-note"}); err == nil {
		t.Fatalf("missing value accepted, note=%q", *note)
	}
	if *note == "--" {
		t.Fatal("note became --")
	}
	// A bool flag at the end needs no value.
	fs = flag.NewFlagSet("init", flag.ContinueOnError)
	force := fs.Bool("force", false, "")
	if id, err := parseWithLeadingArg(fs, []string{"bot", "-force"}); err != nil || id != "bot" || !*force {
		t.Fatalf("bool flag: id=%q force=%v err=%v", id, *force, err)
	}
}

func TestInitFlagsAfterName(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "support.json")
	if err := runInit([]string{"support-bot", "-harness", "claude-agent-sdk", "-o", out}); err != nil {
		t.Fatal(err)
	}
	a, err := readSpec(out)
	if err != nil {
		t.Fatal(err)
	}
	if a.Metadata.Name != "support-bot" || a.Runtime.Harness != "claude-agent-sdk" || a.Runtime.Model != "claude-sonnet-5-5" {
		t.Fatalf("spec = %+v", a)
	}
	// -force after the name overwrites.
	if err := runInit([]string{"support-bot", "-o", out}); err == nil {
		t.Fatal("overwrote without -force")
	}
	if err := runInit([]string{"support-bot", "-o", out, "-force", "-harness", "pi"}); err != nil {
		t.Fatal(err)
	}
	if a, _ = readSpec(out); a.Runtime.Harness != "pi" || a.Runtime.Model != "qwen2.5-coder:32b" {
		t.Fatalf("pi spec = %+v", a.Runtime)
	}
	if err := runInit([]string{"a", "b", "-o", filepath.Join(dir, "x.json")}); err == nil || !strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("extra positional args: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "x.json")); err == nil {
		t.Fatal("wrote a file despite extra args")
	}
}

func TestEvalTargetVersion(t *testing.T) {
	var tf targetFlags
	for _, bad := range []string{"version:0", "version:-1", "v:v0", "version:x"} {
		if err := tf.Set(bad); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	if err := tf.Set("version:3+model:m"); err != nil || tf[0]["version"] != 3 {
		t.Fatalf("version:3: %v %v", err, tf)
	}
	for _, bad := range []any{0.0, -2.0, 1.5, "3"} {
		if checkTargetVersion(bad) == nil {
			t.Fatalf("file version %v accepted", bad)
		}
	}
	if checkTargetVersion(nil) != nil || checkTargetVersion(2.0) != nil {
		t.Fatal("valid file versions rejected")
	}
}

func TestEvalOutcome(t *testing.T) {
	ok := evalDoc{ID: "ev_1", Status: "completed", Summary: []evalSummary{{Label: "a", PassRate: 1}}}
	if err := evalOutcome(ok, 1); err != nil {
		t.Fatal(err)
	}
	if err := evalOutcome(evalDoc{ID: "ev_2", Status: "failed"}, 0); err == nil {
		t.Fatal("failed eval exited zero")
	}
	if err := evalOutcome(evalDoc{ID: "ev_3", Status: "completed", Error: "worker panic"}, 0); err == nil || !strings.Contains(err.Error(), "worker panic") {
		t.Fatalf("eval error: %v", err)
	}
	low := evalDoc{ID: "ev_4", Status: "completed", Summary: []evalSummary{{Label: "a", PassRate: 0.5}}}
	if evalOutcome(low, 0.9) == nil || evalOutcome(low, 0) != nil {
		t.Fatal("min-pass not applied")
	}
}
