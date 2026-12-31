package sandbox

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/filesync"
)

// volumeBox is a thread on a volume. Its turns each have a new agent plane side, as runs do.
type volumeBox struct {
	*box
	t      *testing.T
	agreed string
	got    int64 // bytes that the last turn fetched
	newRun bool
	refuse string // the method that is answered with an error
}

func newVolumeBox(t *testing.T) *volumeBox {
	b, e, n, leave := filesync.MaxBytes, filesync.MaxEntries, filesync.MaxNames, filesync.LeaveOut
	t.Cleanup(func() {
		filesync.MaxBytes, filesync.MaxEntries, filesync.MaxNames, filesync.LeaveOut = b, e, n, leave
	})
	v := &volumeBox{box: newBox(t, nil), t: t}
	dir := filepath.Dir(v.plane)
	v.agreed = filepath.Join(dir, "agreed-at-plane")
	var side *filesync.Plane
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == v.refuse {
			http.Error(w, "refused", http.StatusTeapot)
			return
		}
		if side == nil || v.newRun {
			v.newRun = false
			side = &filesync.Plane{
				Tree:    filesync.Tree{"files": v.plane, "native": filepath.Join(dir, "plane-native")},
				Scratch: filepath.Join(dir, "scratch"), Agreed: v.agreed,
			}
		}
		if r.Method == http.MethodGet {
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
	v.newRun = true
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

// The same with a checkpoint after it, whose agreement must not hide the other version.
func TestAVolumeGetsBothVersionsAfterACheckpoint(t *testing.T) {
	v := newVolumeBox(t)
	v.cmd.CheckpointSec = 1
	v.put("notes.txt", "one")
	t.Setenv("PLANE", v.plane)
	v.turn(`echo mine > notes.txt; sleep 0.1; echo theirs > "$PLANE/notes.txt"; sleep 1.5; echo x > other; sleep 1.5; echo y > other`)
	want := map[string]string{"notes.txt": "theirs", "notes.older.txt": "mine", "other": "y"}
	v.check("plane", want)
	v.turn(`true`)
	v.check("volume", want)
	v.check("plane", want)
}

// The same file is new on both sides, and the volume's version keeps the name. What the
// agent then does to it reaches the agent plane.
func TestAVolumeRemovesAFileThatWasNewOnBothSides(t *testing.T) {
	limit := maxCopied
	maxCopied = 1000
	t.Cleanup(func() { maxCopied = limit })
	for _, script := range []string{`rm report`, `head -c 5000 /dev/zero | tr '\0' x > report`} {
		for _, forget := range []bool{false, true} {
			v := newVolumeBox(t)
			v.turn(`echo a > a`)
			v.refuse = http.MethodPost
			v.turn(`echo mine > report`)
			v.refuse = ""
			v.put("report", "theirs")
			before := time.Now().Add(-time.Hour)
			if err := os.Chtimes(filepath.Join(v.plane, "report"), before, before); err != nil {
				t.Fatal(err)
			}
			if forget {
				os.Remove(v.agreed)
			}
			v.turn(script)
			v.check("plane", map[string]string{"report": "", "report.older": "theirs", "a": "a"})
			v.turn(`true`)
			v.check("plane", map[string]string{"report": "", "report.older": "theirs", "a": "a"})
			v.check("volume", map[string]string{"report.older": "theirs", "a": "a"})
		}
	}
}

// The agent plane must not show the version from before a file got too large to copy.
func TestAFileOutgrowsTheCopy(t *testing.T) {
	limit := maxCopied
	maxCopied = 1000
	t.Cleanup(func() { maxCopied = limit })
	v := newVolumeBox(t)
	v.turn(`echo small > data; echo a > a`)
	v.check("plane", map[string]string{"data": "small"})
	v.turn(`head -c 5000 /dev/zero | tr '\0' x > data`)
	v.check("plane", map[string]string{"data": "", "a": "a"})
	big := map[string]string{"data": strings.Repeat("x", 5000), "data.older": ""}
	v.check("volume", big)
	v.turn(`true`)
	os.Remove(v.agreed)
	v.turn(`true`)
	v.check("volume", big)
	v.turn(`echo small again > data`)
	v.check("plane", map[string]string{"data": "small again"})
}

// smallDisk mounts one of 4 MB for the thread's volume.
func smallDisk(t *testing.T, v *volumeBox) {
	dir := v.cmd.WorkspaceDir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sudo := []string{}
	if os.Getuid() != 0 {
		if os.Getenv("CI") == "" {
			t.Skip("mounting a small disk needs root")
		}
		sudo = []string{"sudo", "-n"}
	}
	run := func(args ...string) error {
		args = append(append([]string{}, sudo...), args...)
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		if err != nil {
			t.Logf("%v: %s", args, out)
		}
		return err
	}
	if run("mount", "-t", "tmpfs", "-o", "size=4m,mode=0777", "tmpfs", dir) != nil {
		t.Skip("can't mount a small disk here")
	}
	t.Cleanup(func() { _ = run("umount", "-l", dir) })
}

func TestAFullVolume(t *testing.T) {
	const fullWarning = "volume is full"
	v := newVolumeBox(t)
	smallDisk(t, v)
	os.MkdirAll(filepath.Join(filepath.Dir(v.plane), "plane-native"), 0o755)
	os.WriteFile(filepath.Join(filepath.Dir(v.plane), "plane-native", "session"), []byte("s"), 0o644)
	session := `[ -e ` + filepath.Join(filepath.Dir(v.cmd.NativeStatePath), "session") + ` ] && echo has the session`
	v.turn(`head -c 2300000 /dev/urandom > data; mkdir node_modules; head -c 700000 /dev/zero > node_modules/lib; echo old > note`)
	v.put("upload", strings.Repeat("u", 1_500_000))
	v.put("note", "theirs")
	for range 3 {
		if out := v.turn(session); !strings.Contains(out, fullWarning) || !strings.Contains(out, "has the session") {
			t.Fatalf("%s", out)
		}
	}
	// The agent's change of a file that has a newer version it never got.
	v.turn(`sleep 0.1; echo mine > note; rm -r node_modules`)
	v.check("plane", map[string]string{"note": "mine", "note.older": "theirs"})
	if out := v.turn(session); strings.Contains(out, fullWarning) {
		t.Fatalf("there is room now: %s", out)
	}
	v.check("volume", map[string]string{"note": "mine", "note.older": "theirs", "upload": strings.Repeat("u", 1_500_000)})

	// Another agent plane takes the thread. Its copy is what the volume has, and it has no
	// room for that twice.
	os.Remove(v.agreed)
	if out := v.turn(session); strings.Contains(out, fullWarning) {
		t.Fatalf("nothing is new: %s", out)
	}
	// Then one with more than fits.
	os.Remove(v.agreed)
	v.put("more", strings.Repeat("m", 1_000_000))
	if out := v.turn(session); !strings.Contains(out, fullWarning) || !strings.Contains(out, "has the session") {
		t.Fatalf("%s", out)
	}
	v.turn(`rm upload`)
	v.turn(`true`)
	v.check("volume", map[string]string{"more": strings.Repeat("m", 1_000_000), "upload": "", "data.older": ""})
	v.check("plane", map[string]string{"upload": "", "data.older": "", "note": "mine"})
}

// Many names on the volume are no reason to refuse the thread's next turn.
func TestAVolumeWithManyNames(t *testing.T) {
	v := newVolumeBox(t)
	v.turn(`for i in 1 2 3 4 5 6 7 8 9; do echo x > a-rather-long-name-$i; done`)
	filesync.MaxNames = 100
	v.turn(`echo ok > ok`)
	v.check("plane", map[string]string{"ok": "ok"})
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
