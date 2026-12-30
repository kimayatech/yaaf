package sandbox

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/filesync"
)

// volumeBox is a thread on a volume. Its turns each have a new agent plane side, as runs do.
type volumeBox struct {
	*box
	t      *testing.T
	agreed string
	got    int64  // bytes that the last turn fetched
	refuse string // the method that is answered with an error
}

func newVolumeBox(t *testing.T) *volumeBox {
	b, e, leave := filesync.MaxBytes, filesync.MaxEntries, filesync.LeaveOut
	t.Cleanup(func() { filesync.MaxBytes, filesync.MaxEntries, filesync.LeaveOut = b, e, leave })
	v := &volumeBox{box: newBox(t, nil), t: t}
	dir := filepath.Dir(v.plane)
	v.agreed = filepath.Join(dir, "agreed-at-plane")
	var side *filesync.Plane
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == v.refuse {
			http.Error(w, "refused", http.StatusTeapot)
			return
		}
		if r.Method == http.MethodGet {
			side = &filesync.Plane{
				Tree:    filesync.Tree{"files": v.plane, "native": filepath.Join(dir, "plane-native")},
				Scratch: filepath.Join(dir, "scratch"), Agreed: v.agreed,
			}
			c := &counting{ResponseWriter: w}
			defer func() { v.got = c.n }()
			w = c
		}
		side.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	v.cmd.FilesURL = srv.URL
	vol := filepath.Join(dir, "vol")
	if err := os.Mkdir(vol, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(protocol.ThreadVolumeVar, vol)
	return v
}

type counting struct {
	http.ResponseWriter
	n int64
}

func (c *counting) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return c.ResponseWriter.Write(p)
}
func (c *counting) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// turn runs a script in the workspace, in a new pod: only the volume is as it was.
func (v *volumeBox) turn(script string) string {
	v.t.Helper()
	os.RemoveAll(filepath.Dir(v.cmd.NativeStatePath))
	code, out := v.run(v.t, `cd "$BOX" && { `+script+"\n}; "+done)
	if code != 0 {
		v.t.Fatalf("exit %d", code)
	}
	return out
}

func (v *volumeBox) put(name, text string) {
	v.t.Helper()
	p := filepath.Join(v.plane, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		v.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		v.t.Fatal(err)
	}
}

func (v *volumeBox) check(where string, want map[string]string) {
	v.t.Helper()
	dir := map[string]string{"plane": v.plane, "volume": v.cmd.WorkspaceDir}[where]
	for name, text := range want {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if text == "" && err == nil {
			v.t.Errorf("%s: %s is there: %q", where, name, b)
		} else if text != "" && strings.TrimSpace(string(b)) != text {
			v.t.Errorf("%s: %s = %q, want %q (%v)", where, name, b, text, err)
		}
	}
}

const random = `head -c 300000 /dev/urandom > `

func TestAVolumeGetsOnlyWhatChanged(t *testing.T) {
	v := newVolumeBox(t)
	v.put("up.txt", "one")
	v.turn(`cat up.txt; ` + random + `big; echo a > gone; echo b > gone2; mkdir -p node_modules/x; echo lib > node_modules/x/lib; ln -s node_modules/x/lib link`)
	v.check("plane", map[string]string{"up.txt": "one", "gone": "a", "node_modules/x/lib": "", "link": ""})

	// Between the turns, the agent plane gets a new file, a change and a deletion.
	v.put("sub/new.txt", "new")
	v.put("up.txt", "two")
	os.Remove(filepath.Join(v.plane, "gone"))
	v.turn(`echo c > made; rm gone2`)
	if v.got > 5000 {
		t.Errorf("it fetched %d bytes", v.got)
	}
	v.check("volume", map[string]string{"up.txt": "two", "sub/new.txt": "new", "gone": "", "gone2": "", "made": "c", "node_modules/x/lib": "lib", "link": "lib"})
	v.check("plane", map[string]string{"made": "c", "gone": "", "gone2": "", "up.txt": "two", "node_modules/x/lib": ""})

	// Deleted there, it isn't taken for something the agent plane lost.
	v.turn(`rm -r node_modules big`)
	v.check("plane", map[string]string{"big": "", "made": "c"})
	v.turn(`true`)
	v.check("volume", map[string]string{"big": "", "made": "c"})
}

// Another agent plane, or one that lost its disk, doesn't know what the volume has.
func TestAVolumeKeepsWhatTheAgentPlaneLost(t *testing.T) {
	v := newVolumeBox(t)
	v.turn(`echo a > a; echo b > b`)
	os.RemoveAll(v.plane)
	os.Remove(v.agreed)
	v.put("c", "c")
	v.turn(`echo b2 > b`)
	want := map[string]string{"a": "a", "b": "b2", "c": "c"}
	v.check("volume", want)
	v.check("plane", want)

	// The agent plane has another version of a file that the volume had long before.
	os.Remove(v.agreed)
	v.put("a", "a2")
	v.turn(`true`)
	v.check("volume", map[string]string{"a": "a2", "a.older": ""})
}

// A sandbox that was killed left changes on the volume that weren't sent.
func TestAVolumeSendsWhatALostSandboxDidnt(t *testing.T) {
	v := newVolumeBox(t)
	v.turn(`echo 1 > both.txt; echo 1 > mine; echo 1 > deleted`)
	v.refuse = http.MethodPost
	out := v.turn(`echo mine > both.txt; echo 2 > mine; rm deleted; echo n > new; mkdir .incoming-1; echo x > .incoming-1/0`)
	if !strings.Contains(out, "are on the thread's volume") {
		t.Errorf("the warning: %s", out)
	}
	v.refuse = ""
	v.put("both.txt", "theirs")
	v.turn(`ls -A`)
	v.check("plane", map[string]string{"both.txt": "theirs", "both.older.txt": "mine", "mine": "2", "deleted": "", "new": "n", ".incoming-1/0": ""})
	v.check("volume", map[string]string{"both.txt": "theirs", "both.older.txt": "mine", "mine": "2", "new": "n", ".incoming-1/0": ""})
}

// An upload during the turn meets the agent's own version of the file.
func TestAVolumeGetsBothVersionsInTheNextTurn(t *testing.T) {
	v := newVolumeBox(t)
	v.put("notes.txt", "one")
	t.Setenv("PLANE", v.plane)
	v.turn(`echo theirs > "$PLANE/notes.txt"; echo up > "$PLANE/up"; sleep 0.1; echo mine > notes.txt`)
	v.check("plane", map[string]string{"notes.txt": "mine", "notes.older.txt": "theirs"})
	v.check("volume", map[string]string{"notes.txt": "mine", "notes.older.txt": ""})
	v.turn(`true`)
	v.check("volume", map[string]string{"notes.txt": "mine", "notes.older.txt": "theirs", "up": "up"})
}

// What the volume holds beyond the limits of the copy must not end the thread.
func TestAVolumeHoldsMoreThanTheCopy(t *testing.T) {
	v := newVolumeBox(t)
	planeLimit := int64(200_000)
	inner := v.cmd.FilesURL
	// Both sides are in this process, so the agent plane's limit is played here.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			if int64(len(b)) > planeLimit {
				http.Error(w, "too many files", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = io.NopCloser(strings.NewReader(string(b)))
		}
		req, _ := http.NewRequest(r.Method, inner, r.Body)
		req.Header = r.Header
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			w.Header()[k] = vs
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	v.cmd.FilesURL = srv.URL
	filesync.MaxBytes = 200_000
	if out := v.turn(random + `big`); !strings.Contains(out, "too many files") {
		t.Errorf("no warning: %s", out)
	}
	v.put("up", "up")
	v.turn(`cat up >/dev/null; rm big; echo ok > small`)
	v.check("plane", map[string]string{"small": "ok", "big": ""})
}
