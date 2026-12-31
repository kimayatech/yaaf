package sandboxtools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

type args = map[string]any

func newBox(t *testing.T) *Box {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("sandboxes run Linux")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := New(dir, []string{"PATH=" + os.Getenv("PATH")}, nil)
	t.Cleanup(b.Close)
	return b
}

func (b *Box) want(t *testing.T, name string, a args, failed bool, want string) string {
	t.Helper()
	got, bad := b.Call(context.Background(), name, a)
	if bad != failed || !strings.Contains(got, want) {
		t.Fatalf("%s %v: failed %v, %q; want %v with %q", name, a, bad, got, failed, want)
	}
	return got
}

func TestShell(t *testing.T) {
	b := newBox(t)
	b.want(t, Bash, args{"command": "echo out; echo err >&2"}, false, "out\nerr\n")
	b.want(t, Bash, args{"command": "true"}, false, "[no output]")
	b.want(t, Bash, args{"command": "printf half; exit 3"}, true, "half\n[exit code 3]")
	b.want(t, Bash, args{"command": "kill -9 $$"}, true, "killed")
	b.want(t, Bash, args{"command": "cat; tty"}, true, "not a tty") // no input to wait for
	b.want(t, Bash, args{"command": " "}, true, "empty")
	b.want(t, Bash, args{}, true, "command is missing")
	b.want(t, Bash, args{"command": "echo " + strings.Repeat("x", 200<<10)}, true, "too long")
	b.want(t, Bash, args{"command": "cat <<'E' # odd ends\none\nE\n# a comment"}, false, "one\n")

	t.Run("the folder carries over, and variables don't", func(t *testing.T) {
		b.want(t, Bash, args{"command": "mkdir -p a/b && cd a/b && X=1"}, false, "")
		b.want(t, Bash, args{"command": `echo "$PWD [$X]"`}, false, filepath.Join(b.dir, "a/b")+" []\n")
		b.want(t, Bash, args{"command": "cd ..; exit 1"}, true, "")
		b.want(t, Bash, args{"command": "pwd"}, false, b.dir+"/a\n")
		b.want(t, Bash, args{"command": "rm -r ../a"}, false, "")
		if got := b.want(t, Bash, args{"command": "pwd"}, false, ""); got != b.dir+"\n" {
			t.Errorf("after the folder is gone: %q", got)
		}
	})
	t.Run("long output loses its middle", func(t *testing.T) {
		got := b.want(t, Bash, args{"command": "echo first; seq 100000; echo last"}, false, "characters left out here")
		if len(got) > maxOutput+100 || !strings.HasPrefix(got, "first\n1\n") || !strings.HasSuffix(got, "100000\nlast\n") {
			t.Errorf("%d characters: %.40q ... %q", len(got), got, got[len(got)-40:])
		}
	})
	t.Run("limits", func(t *testing.T) {
		start := time.Now()
		b.want(t, Bash, args{"command": "echo begun; sleep 60 & sleep 60", "timeoutSec": 1.0}, true, "begun\n[stopped after 1 seconds")
		b.want(t, Bash, args{"command": "trap '' TERM; while :; do sleep 0.1; done", "timeoutSec": 1.0}, true, "stopped after 1 seconds")
		defer func(n int64) { maxWritten = n }(maxWritten)
		maxWritten = 1 << 20
		b.want(t, Bash, args{"command": "yes"}, true, "stopped after it printed 1 MB")
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if got, failed := b.Call(ctx, Bash, args{"command": "sleep 60"}); !failed || !strings.Contains(got, "the run was stopped") {
			t.Errorf("%v %q", failed, got)
		}
		if d := time.Since(start); d > 20*time.Second {
			t.Errorf("took %v", d)
		}
	})
	t.Run("a server goes on until the run ends", func(t *testing.T) {
		start := time.Now()
		b.want(t, Bash, args{"command": `sh -c 'trap "" HUP; while :; do sleep 0.1; done' & echo $! > pid`}, false, "[no output]")
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("waited %v for it", d)
		}
		b.want(t, Bash, args{"command": "kill -0 $(cat pid) && echo alive"}, false, "alive")
		b.Close()
		time.Sleep(50 * time.Millisecond)
		// A zombie that nobody waits for counts as gone.
		b.want(t, Bash, args{"command": "ps -o stat= -p $(cat pid) 2>/dev/null | grep -v Z || echo gone"}, false, "gone")
	})
}

func TestEnv(t *testing.T) {
	got := Env([]string{"PATH=/bin", "HOME=/h", "LANG=C", "OPENAI_API_KEY=sess", "OPENAI_BASE_URL=http://x", "COPY=a sess b", "ODD"},
		map[string]string{"HOME": "/h", "OPENAI_API_KEY": "sess", "OPENAI_BASE_URL": "http://x"}, "sess")
	if want := []string{"PATH=/bin", "HOME=/h", "LANG=C", "ODD"}; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}

func TestFiles(t *testing.T) {
	b := newBox(t)
	var wrote []string
	b.wrote = func(name string, size int) { wrote = append(wrote, fmt.Sprint(name, " ", size)) }
	b.want(t, Write, args{"path": "src/a.go", "content": "one\ntwo\ntwo\n"}, false, "Wrote 12 bytes to src/a.go")
	b.want(t, Read, args{"path": "src/a.go"}, false, "one\ntwo\ntwo\n")
	b.want(t, Read, args{"path": filepath.Join(b.dir, "src/a.go")}, false, "one\n")
	if got := b.want(t, Read, args{"path": "src/a.go", "offset": 2.0, "limit": 1.0}, false, "two\n[lines 2 to 2 are shown. Go on with offset 3]"); strings.Contains(got, "one") {
		t.Errorf("%q", got)
	}
	b.want(t, Read, args{"path": "src/a.go", "offset": 9.0}, true, "only 3 lines")
	b.want(t, Read, args{"path": "src"}, true, "is a folder")
	b.want(t, Read, args{"path": "none"}, true, "no such file")

	b.want(t, Edit, args{"path": "src/a.go", "oldText": "two", "newText": "2"}, true, "2 times")
	b.want(t, Edit, args{"path": "src/a.go", "oldText": "three", "newText": "2"}, true, "isn't in")
	b.want(t, Edit, args{"path": "src/a.go", "oldText": "one", "newText": "1"}, false, "Replaced it in src/a.go")
	b.want(t, Edit, args{"path": "src/a.go", "oldText": "two", "newText": "2", "replaceAll": true}, false, "2 times")
	b.want(t, Edit, args{"path": "src/a.go", "oldText": "", "newText": "2"}, true, "empty")
	b.want(t, Bash, args{"command": "cat src/a.go; chmod +x src/a.go"}, false, "1\n2\n2\n")
	b.want(t, Write, args{"path": "src/a.go", "content": "x"}, false, "")
	b.want(t, Bash, args{"command": "test -x src/a.go && stat -c %s src/a.go"}, false, "1\n") // the mode stays
	if want := []string{"src/a.go 12", "src/a.go 1"}; !slices.Equal(wrote, want) {
		t.Errorf("wrote %q", wrote)
	}

	b.want(t, Bash, args{"command": `
ln -s /etc/passwd out; ln -s src in; ln -s /etc etc; mkfifo pipe
mkdir -p node_modules/x .git src/deep .yaaf; echo needle > node_modules/x/i.js; echo needle > .git/config; echo needle > .yaaf/s
printf 'a\0needle' > bin; echo 'The Needle: 1' > src/deep/n.ts; seq 30000 > big; : > empty
printf '%060000d\nnext\n' 0 > wide`}, false, "")
	for _, p := range []string{"out", "etc/passwd", "../x", "/etc/passwd", "src/../../x"} {
		b.want(t, Read, args{"path": p}, true, "")
		b.want(t, Write, args{"path": p, "content": "x"}, true, "")
	}
	b.want(t, Read, args{"path": "in/a.go"}, false, "x")
	b.want(t, Read, args{"path": "pipe"}, true, "is not a file")
	b.want(t, Write, args{"path": "pipe", "content": "x"}, true, "")
	b.want(t, Read, args{"path": "bin"}, true, "binary file of 8 bytes")
	b.want(t, Read, args{"path": "empty"}, false, "[the file is empty]")
	if got := b.want(t, Read, args{"path": "big"}, false, "Go on with offset"); len(got) > maxRead+100 {
		t.Errorf("%d characters", len(got))
	}
	b.want(t, Read, args{"path": "wide"}, false, "[line 1 is longer: only its first 48000 characters are shown]\n[lines 1 to 1 are shown. Go on with offset 2]")

	if got := b.want(t, List, nil, false, ""); got != ".git/\nbig\nbin\nempty\netc\nin\nnode_modules/\nout\npipe\nsrc/a.go\nsrc/deep/n.ts\nwide\n" {
		t.Errorf("%q", got)
	}
	b.want(t, List, args{"glob": "*.ts"}, false, "src/deep/n.ts\n")
	b.want(t, List, args{"path": "src", "glob": "src/*.ts"}, false, "[no files]")
	b.want(t, List, args{"path": "node_modules"}, false, "node_modules/x/i.js\n")
	b.want(t, List, args{"path": "none"}, true, "no such file")
	b.want(t, List, args{"glob": "[a"}, true, "glob")
	if got := b.want(t, Search, args{"pattern": "needle", "ignoreCase": true}, false, ""); got != "src/deep/n.ts:1: The Needle: 1\n" {
		t.Errorf("%q", got)
	}
	b.want(t, Search, args{"pattern": "needle"}, false, "[no matches]")
	b.want(t, Search, args{"pattern": "0", "glob": "**/big"}, false, "more than 200 matches")
	b.want(t, Search, args{"pattern": "^2$", "path": "big"}, false, "big:2: 2\n")
	b.want(t, Search, args{"pattern": "("}, true, "missing closing")
}

func TestMatches(t *testing.T) {
	for _, tc := range []struct {
		glob, name string
		want       bool
	}{
		{"*.go", "a/b.go", true}, {"a/*.go", "a/b.go", true}, {"a/*.go", "a/b/c.go", false},
		{"a/**/*.go", "a/b.go", true}, {"a/**/*.go", "a/b/c/d.go", true}, {"**/c/*", "a/b/c/d", true},
		{"a/**", "a/b/c", true}, {"a/**", "b/c", false}, {"./a/*", "a/b", true}, {"**/**/x/y", "x/y", true},
	} {
		if matches(tc.glob, tc.name) != tc.want {
			t.Errorf("%s matches %s: want %v", tc.glob, tc.name, tc.want)
		}
	}
}

func TestRelay(t *testing.T) {
	b := newBox(t)
	verdict := protocol.Verdict{Allowed: true}
	var asked []protocol.ToolCheck
	var passed []string
	status := http.StatusOK
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("%s without the token", r.URL)
		}
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(status)
		if r.URL.Path == protocol.AuthorizePath {
			var c protocol.ToolCheck
			_ = json.Unmarshal(body, &c)
			asked = append(asked, c)
			_ = json.NewEncoder(w).Encode(verdict)
			return
		}
		passed = append(passed, string(body))
		if strings.Contains(string(body), "tools/list") {
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"docs__search","annotations":{"x":1}},{"name":"workspace_read_file","description":"old"}]}}`)
			return
		}
		fmt.Fprint(w, `  {"result":"from the plane"}`)
	}))
	defer plane.Close()
	relay := httptest.NewServer(Relay(b, plane.URL+"/mcp", "tok"))
	defer relay.Close()
	post := func(token, body string) string {
		req, _ := http.NewRequest("POST", relay.URL+"/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return fmt.Sprint(resp.StatusCode, " ", string(out))
	}
	call := func(name string, a args) string {
		p, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "x7", "method": "tools/call", "params": map[string]any{"name": name, "arguments": a}})
		return post("tok", string(p))
	}

	if got := post("wrong", `{"method":"tools/list"}`); !strings.HasPrefix(got, "401") {
		t.Error(got)
	}
	got := post("tok", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	for _, want := range []string{`"annotations":{"x":1}`, Bash, Edit, Search, `"id":1`} {
		if !strings.Contains(got, want) {
			t.Errorf("tools/list: no %s in %s", want, got)
		}
	}
	if strings.Contains(got, `"old"`) || strings.Count(got, `"`+Read+`"`) != 1 {
		t.Errorf("tools/list: %s", got)
	}
	if got := call("docs__search", args{"q": "x"}); got != `200   {"result":"from the plane"}` {
		t.Errorf("passed on: %s", got)
	}
	if len(asked) != 0 || len(passed) != 2 {
		t.Errorf("asked %v, passed %v", asked, passed)
	}
	if got := call(Bash, args{"command": "echo hi"}); !strings.Contains(got, `"id":"x7"`) || !strings.Contains(got, `"text":"hi\n"`) || !strings.Contains(got, `"isError":false`) {
		t.Error(got)
	}
	if len(passed) != 2 || len(asked) != 1 || asked[0].Tools[0] != Bash || asked[0].Args["command"] != "echo hi" {
		t.Errorf("asked %v, passed %v", asked, passed)
	}
	verdict = protocol.Verdict{Allowed: true, Args: args{"command": "echo changed"}}
	if got := call(Bash, args{"command": "echo hi"}); !strings.Contains(got, `"text":"changed\n"`) {
		t.Error(got)
	}
	verdict = protocol.Verdict{Message: "not allowed"}
	if got := call(Bash, args{"command": "touch made"}); !strings.Contains(got, `"text":"not allowed"`) || !strings.Contains(got, `"isError":true`) {
		t.Error(got)
	}
	verdict, status = protocol.Verdict{Allowed: true}, http.StatusBadGateway
	if got := call(Bash, args{"command": "touch made"}); !strings.Contains(got, "rules could not be checked") {
		t.Error(got)
	}
	plane.Close()
	if got := call(Bash, args{"command": "touch made"}); !strings.Contains(got, "rules could not be checked") {
		t.Error(got)
	}
	if _, err := os.Stat(filepath.Join(b.dir, "made")); err == nil {
		t.Error("a refused command ran")
	}
}
