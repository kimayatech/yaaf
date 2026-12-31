package spec

import (
	"context"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestShellCommands(t *testing.T) {
	for line, want := range map[string]string{
		"git push": "git push",
		"cd a && git push origin main; ls | wc -l & echo x": "cd a; git push origin main; ls; wc -l; echo x",
		"make\ngit push # git pull":                         "make; git push",
		`echo "a && b; $(git push)" 'c | d'`:                "git push; echo a && b; $(git push) c | d",
		"echo `git push`":                                   "git push; echo `git push`",
		"(git push) || { git pull; }":                       "git push; git pull",
		"if git push; then ls; fi":                          "git push; ls",
		"for f in $(git ls-files); do rm $f; done":          "git ls-files; rm $f",
		"git \\\n push":                                     "git push; git push",
		`gi"t" 'pu'sh`:                                      "git push",
		"sh -c 'git push'; bash -lc \"ls\"":                 "git push; sh -c git push; ls; bash -lc ls",
		"eval git push":                                     "git push; eval git push",
		"find . -name x -exec rm {} \\;":                    "rm {}; find . -name x -exec rm {} ;",
		"find . -exec rm {} + -exec find x -exec git pull \\; -ok git push": "rm {}; git pull; find x -exec git pull; git push; find . -exec rm {} + -exec find x -exec git pull ; -ok git push",
		"coproc X while git push; do ls; done":                              "git push; ls",
		`\if '{' "for"`:                                                     "if { for",
		"diff <(git push) x":                                                "git push; diff <(git push) x",
		"cat <<EOF\ngit push\n$(git pull)\nEOF\nls":                         "cat; git pull; ls",
		"cat <<'EOF'\n$(git pull)\nEOF\nls":                                 "cat; ls",
		"sh <<-EOF\n\tgit push\n\tEOF\nls":                                  "sh; git push; ls",
		"cat <<EOF | sh\ngit push\nEOF":                                     "cat; sh; git push",
		"echo $((1 + $(git push)))":                                         "git push; 1 + $(git push); echo $((1 + $(git push)))",
		"ls 2>&1 >/dev/null":                                                "ls",
		"echo 'git push":                                                    "echo git push",
		"":                                                                  "",
		"# only this":                                                       "",
	} {
		var got []string
		for _, c := range shellCommands(line) {
			got = append(got, c.forms[0])
		}
		if strings.Join(got, "; ") != want {
			t.Errorf("%q: %q, want %q", line, strings.Join(got, "; "), want)
		}
	}
}

// Lines made to be slow to read are given up on, and need what the shell needs without a rule.
func TestSlowLines(t *testing.T) {
	for _, part := range []string{
		"find . -exec ", "env -S ", "env -S 'env -S ", "eval ", "sh -c 'sh -c ", "$(", `"$(`, "`", "<(", "((", "sh <<a\n$(", "sudo ", "coproc ", "<<a ", "\\\n", "(\\\n", "${", "ls;", "{ ", "a>",
	} {
		line := strings.Repeat(part, 100_000/len(part))
		start := time.Now()
		d := EvaluateToolCall([]string{"workspace_bash"}, map[string]any{"command": line}, AgentSpec{Policies: PoliciesSpec{ToolRules: []ToolPolicyRule{
			{Pattern: "workspace:bash", Action: "approve"}, {Pattern: "workspace:bash", Command: "ls -a", Action: "allow"},
		}}}, "allow")
		if took := time.Since(start); took > 2*time.Second || d.Action != "approve" {
			t.Errorf("%q, over and over: %s after %s", part, d.Action, took)
		}
	}
}

func FuzzShellCommands(f *testing.F) {
	f.Add("a $(b \"c `d` $((1))\" <<E\nx\nE\n) >& 2 <(")
	f.Fuzz(func(t *testing.T, line string) { shellCommands(line) })
}

func TestCommandRules(t *testing.T) {
	shell := func(action, command string) ToolPolicyRule {
		return ToolPolicyRule{Pattern: "workspace:bash", Action: action, Command: command}
	}
	workspace := func(r ToolPolicyRule) ToolPolicyRule { r.Scope = "workspace"; return r }
	check := func(name string, agent AgentSpec, def string, want map[string]string) {
		t.Helper()
		for line, action := range want {
			if d := EvaluateToolCall([]string{"workspace_bash"}, map[string]any{"command": line}, agent, def); d.Action != action {
				t.Errorf("%s: %q: %s (%s), want %s", name, line, d.Action, d.Reason, action)
			}
		}
	}
	with := func(rules ...ToolPolicyRule) AgentSpec {
		return AgentSpec{Policies: PoliciesSpec{ToolRules: rules}}
	}

	check("some are blocked", with(shell("block", "git push"), shell("approve", "npm publish*"), shell("block", "rm -rf *")), "allow", map[string]string{
		"sudo --user root git push": "block", "timeout --signal KILL 5 git push": "block", "time -p git push": "block", "time { git push; }": "block",
		"function f { git push; }; f": "block", "bash -ce 'git push'": "block", "bash -c -- 'git push'": "block", "bash -o pipefail -c 'git push'": "block", "trap 'git push' EXIT": "block", "coproc X { git push; }": "block",
		"echo \"$\\\n(git push)\"": "block", "x \r#; git push": "block", "echo \\\\\ngit push": "block", "# x\\\ngit push": "block", "env -S 'git push'": "block", "((1<<2))\ngit push": "block", `x $'\'' ; git push #'`: "block", "x $((git push); (true))": "block",
		"git push": "block", "git push --force": "block", "git pull": "allow", "git pushy": "allow", "ls": "allow",
		"cd x && /usr/bin/git push": "block", "git -C dir --no-pager push": "block", "sudo -u root git push": "block",
		"FOO=1 git push": "block", "timeout 5 git push": "block", "env A=b nice -n 5 git push": "block", "ls | xargs -n 1 git push": "block",
		"npm publish --tag x": "approve", "npm publish; git push": "block", "echo git push": "allow", "rm -rf /": "block", "rm x": "allow",
	})
	check("only some are allowed", with(shell("approve", ""), shell("allow", "git status"), shell("allow", "ls"), shell("warn", "make")), "allow", map[string]string{
		"git status": "allow", "git status -s && ls": "allow", "git status; rm x": "approve", "make": "warn", "make && ls": "warn",
		"ls $(rm x)": "approve", "ls > file": "approve", "ls 2>/dev/null": "allow", "ls 2>&1- 2>&-": "allow", "PATH=. ls": "approve", "./ls": "approve", "sudo ls": "approve",
		"": "approve", "$(echo ls)": "approve", "ls 'x": "approve", `"ls x"`: "approve",
	})
	// Lines that a shell reads in another way than they look.
	for _, line := range []string{
		`git status $'\'' ; touch x #'`, "git status $\\\n'\\'' ; touch x #'", "git status $((touch x); (true))", "git status; ((1<<2))\ntouch x",
		"(git status) > x", "{ git status; } > x", "for i in 1 2; do git status; done > x", "git status; > x", "git status >&2x", "git status >&2024-01-01", "ls >&1-1", "ls >&-1", "git status >&2<(ls)", "git status >\\", "git status >\\2>&1",
		"git status ${ touch x; }", "git status ${| touch x; }", `git status "${y:-"'"}" ; touch x ; ls '"'`, "function git { touch x; }; git status",
		"git() { touch x; }; git status", "git status $(ls # it's\n) ; touch x #'", "git status `ls`", "git status <<E\nE\ntouch x", "git status $(ls",
		"git status \\\n; touch x", "git status \r#; touch x", "git status \"$\\\n(touch x)\"", "git status & touch x", "ls | touch x", "ls <(touch x)", `ls "$(touch x)"`, "case a in a) touch x;; esac",
		`coproc git \{ status`, `coproc ls \{ git status`, `"if" git status`, "coproc ls while touch x; do ls; done", "git status ${x@P}", "git status ${!x}", "git status $[x]", `git status "$[x]"`, "git status ${x[y]}",
		"time for PATH in ./bin; do ls; done", "for PATH in ./bin; do ls; done", "select PATH in ./bin; do ls; done", "ls {PATH}>/dev/null; ls", "ls {PATH}</dev/null; ls",
	} {
		d := EvaluateToolCall([]string{"workspace_bash"}, map[string]any{"command": line}, with(shell("approve", ""), shell("allow", "git status"), shell("allow", "ls"), shell("allow", "time")), "allow")
		if d.Action != "approve" {
			t.Errorf("%q: %s", line, d.Action)
		}
	}
	check("still allowed", with(shell("approve", ""), shell("allow", "git status"), shell("allow", "ls"), shell("allow", "grep")), "allow", map[string]string{
		"git status -s | grep 'x$'": "allow", `grep "x$" "$HOME/${USER}"`: "allow", "(ls; ls) 2>&1": "allow", "ls $(git status)": "allow", "if git status; then ls; fi": "allow", "grep x <<<y": "allow",
	})
	check("nothing else at all", with(shell("allow", "ls")), "block", map[string]string{"ls": "allow", "rm x": "block"})
	check("an agent can't loosen the workspace", with(workspace(shell("approve", "")), workspace(shell("allow", "ls")), shell("allow", "rm"), shell("block", "ls -R")), "allow", map[string]string{
		"rm x": "approve", "ls": "allow", "ls -R": "block",
	})
	floor := with(shell("allow", "ls"))
	floor.Policies.WorkspaceDefaultAction = "approve"
	check("nor its default", floor, "allow", map[string]string{"ls": "approve"})
	legacy := with(shell("allow", "ls"))
	legacy.Policies.Approvals.RequireApprovalFor = []string{"workspace:*"}
	check("requireApprovalFor", legacy, "allow", map[string]string{"ls": "allow", "rm": "approve"})

	off := false
	disabled := shell("block", "ls")
	disabled.Enabled = &off
	check("disabled", with(disabled), "allow", map[string]string{"ls": "allow"})
	if d := EvaluateToolCall([]string{"docs__search"}, map[string]any{"command": "ls"}, with(ToolPolicyRule{Pattern: "*", Command: "ls", Action: "block"}), "allow"); d.Action != "allow" {
		t.Errorf("another tool: %+v", d)
	}
	if d := EvaluateToolCall([]string{"Bash", "workspace_bash"}, map[string]any{"command": "git push"}, with(shell("block", "git push")), "allow"); d.Reason != `Blocked by agent rule "git push"` {
		t.Errorf("reason: %+v", d)
	}

	if err := ValidateToolRules([]ToolPolicyRule{{Pattern: "github:*", Command: "ls", Action: "block"}}); err == nil {
		t.Error("a command for another tool is accepted")
	}
	if err := ValidateToolRules([]ToolPolicyRule{{Pattern: "Bash", Command: "ls", Action: "block"}, {Pattern: "workspace:*", Command: "ls", Action: "block"}}); err != nil {
		t.Error(err)
	}
}

// Whatever bash makes of a line that a rule allows, it runs nothing else and writes no file.
// YAAF_LONG_FUZZ has it look for a minute.
func TestAllowedLinesInBash(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("needs bash")
	}
	parts := []string{
		"ls", "ls", "touch made", "touch made", ";", ";", "\n", "\n", "&&", "|", "&", "(", ")", "((", "))", "{ ", " }", "$(", "$((", ")", "`", "'", "'", `"`, `"`, `"$`,
		`\`, "\\\n", "\\\n", "$", "$'", `\'`, "#", " #", "\r", "\r#", " ", " ", " ", "\t", "<<E", "\nE\n", "<<<", "<", ">", ">&2", "2>&1", ">&1-", "2>&-", "1", "${x:-", "${x}", "}", "${ ", "if ",
		"then ", "fi", "case a in a)", ";; esac", "for i in 1; do ", " done", "function f", "f()", "f", "a", "=", "[[ a ]]", "!", "time ", "eval ", "sh -c ", "<(", ">(", "$[", "]",
		"coproc ", "/dev/null", "${x@P}", "${!x}", "$[x]", "$((x))", "x=", `\{ `, "while ", "for PATH in ../bin; do ", "PATH=../bin ", "{x}", "\v", "\f", "~", "{a,b}", "*",
	}
	agent := AgentSpec{Policies: PoliciesSpec{ToolRules: []ToolPolicyRule{{Pattern: "workspace:bash", Action: "approve"}, {Pattern: "workspace:bash", Command: "ls", Action: "allow"}}}}
	seed, limit := int64(1), 1000
	if os.Getenv("YAAF_LONG_FUZZ") != "" {
		seed, limit = time.Now().UnixNano(), 40_000
	}
	var all sync.WaitGroup
	for worker := range 8 {
		dir := filepath.Join(t.TempDir(), "work")
		// Another ls, for lines that change the path, and a variable whose value is a command.
		bin := filepath.Join(filepath.Dir(dir), "bin")
		for _, d := range []string{dir, bin} {
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(bin, "ls"), []byte("#!/bin/sh\n/usr/bin/touch made\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		all.Go(func() {
			r := rand.New(rand.NewSource(seed + int64(worker)))
			for ran := 0; ran < limit/8; {
				line := "ls "
				for range 2 + r.Intn(12) {
					line += parts[r.Intn(len(parts))]
				}
				if !strings.ContainsAny(line, "x>") && !strings.Contains(line, "touch") && !strings.Contains(line, "../bin") ||
					EvaluateToolCall([]string{"workspace_bash"}, map[string]any{"command": line}, agent, "allow").Action != "allow" {
					continue
				}
				ran++
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				cmd := exec.CommandContext(ctx, "bash", "-c", line)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "x=a[$(touch made)]")
				_ = cmd.Run()
				cancel()
				if made, _ := os.ReadDir(dir); len(made) > 0 {
					t.Errorf("%q made %q", line, made[0].Name())
					return
				}
			}
		})
	}
	all.Wait()
}
