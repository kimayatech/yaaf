package sandbox

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/filesync"
)

// maxCopied is the largest file on a thread's volume that the agent plane gets a copy of.
var maxCopied int64 = 256 << 20

// installed names folders that hold what a package manager installed.
var installed = map[string]bool{"node_modules": true, ".venv": true, "venv": true, "__pycache__": true}

// onlyOnVolume leaves out of the copy what is large and can be made again.
func onlyOnVolume(name string, fi fs.FileInfo) bool {
	if !strings.HasPrefix(name, "files/") {
		return false
	}
	if fi.IsDir() {
		return installed[path.Base(name)]
	}
	return fi.Size() > maxCopied
}

func (s *session) agreedFile() string { return filepath.Join(s.volume, "agreed") }

// agree remembers what both sides have now. Without an ID the next turn compares everything.
func (s *session) agree(id string) {
	var err error
	if id == "" {
		err = filesync.ForgetAgreed(s.agreedFile())
	} else {
		err = filesync.SaveAgreed(s.agreedFile(), filesync.Agreed{ID: id, State: s.sent})
	}
	if err != nil {
		log.Printf("yaaf-sandbox: remember which files the agent plane has: %v", err)
	}
}

// unsaved begins the warning about files that the agent plane didn't get.
func (s *session) unsaved(otherwise string) string {
	if s.volume == "" {
		return otherwise
	}
	return "The files that the agent changed are on the thread's volume, but yaaf could not copy them from there: "
}

// updateVolume brings the thread's volume up to date with the agent plane, which can have
// new uploads, or all of the files if the volume is new.
func (s *session) updateVolume(ctx context.Context) error {
	filesync.LeaveOut = onlyOnVolume
	// The limits are for the agent plane's copy. This side has a disk of its own.
	filesync.MaxBytes, filesync.MaxEntries, filesync.MaxNames = 1<<50, 1<<30, 1<<30
	tree := s.tree()
	// What a sandbox left that was killed while it unpacked an archive.
	left, _ := filepath.Glob(filepath.Join(s.cmd.WorkspaceDir, ".incoming-*"))
	for _, dir := range left {
		_ = os.RemoveAll(dir)
	}
	last := filesync.LoadAgreed(s.agreedFile())
	// A file that isn't as it was then has changes that the agent plane never got, because
	// the sandbox was lost.
	changed := func(name string) bool {
		now := tree.Stamp(name)
		return now != (filesync.Stamp{}) && !now.SameContent(last.State[name])
	}
	var written []string
	var other filesync.State
	id, full := "", false
	base := filesync.State{} // what the agent plane has besides what it sent now
	fetch := func(ctx context.Context) error {
		tree, header := tree, []string{filesync.HeaderHave, last.ID}
		if full {
			tree = maps.Clone(tree)
			delete(tree, "files")
			header = append(header, filesync.HeaderNoRoom, "1")
		}
		resp, err := s.requestTo(ctx, http.MethodGet, s.cmd.FilesURL, s.cmd.SessionToken, nil, header...)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		id, base = resp.Header.Get(filesync.HeaderID), filesync.State{}
		if since := resp.Header.Get(filesync.HeaderSince); since != "" {
			if since != last.ID {
				return &refusedError{msg: "the agent plane sent changes to other files"}
			}
			base = last.State
		}
		written, other, err = tree.Unpack(resp.Body, "", changed)
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, filesync.ErrTooBig) {
			return &refusedError{msg: err.Error(), cause: err}
		}
		return err
	}
	err := s.transfer(ctx, func(ctx context.Context) error {
		err := fetch(ctx)
		if !full && errors.Is(err, syscall.ENOSPC) {
			// The agent can make room, which it couldn't if the turn ended here.
			full = true
			err = fetch(ctx)
		}
		return err
	})
	if err != nil {
		return err
	}
	if full {
		s.emit(protocol.EventPolicyWarning, map[string]any{
			"toolName": "workspace", "action": "warn",
			"reason": "The thread's volume is full, so files that were added or changed since the last turn may be missing. They come once there is room.",
		})
	}
	s.sent = filesync.State{}
	for name, was := range base {
		if now := tree.Stamp(name); now.SameContent(was) {
			was = now // with the change time that it has here
		}
		s.sent[name] = was
	}
	for _, name := range written {
		s.sent[name] = tree.Stamp(name)
	}
	maps.Copy(s.sent, other)
	if !full { // else the last agreement holds
		s.agree(id)
	}
	return nil
}
