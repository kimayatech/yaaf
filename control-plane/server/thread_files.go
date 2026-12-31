package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/runtime/workspace"
)

// With several instances, a thread's files are in the shared snapshot between turns and
// on the disk of the instance running its turn during one. A request for them may reach
// any instance: during a turn it is passed to the one running it, and otherwise the
// instance takes the thread's lock and works on the latest snapshot.

const (
	forwardedFiles = "thread-files"

	// maxForwardedFile bounds a download that another instance answers.
	maxForwardedFile = 20 << 20
	// fileWait is how long a request waits for a thread that is changing hands.
	fileWait = 15 * time.Second
)

func filesKey(threadID string) string { return "yaaf:files:" + threadID }

// openFiles are the files of a thread with a turn on this instance.
type openFiles struct {
	mu      sync.Mutex // one request at a time
	changed bool       // since the turn started
	closed  bool
}

type fileRequest struct {
	ThreadID string `json:"threadId"`
	Op       string `json:"op"` // list | read | write
	Name     string `json:"name,omitempty"`
	Data     []byte `json:"data,omitempty"`
}

type fileAnswer struct {
	Files  []ArtifactInfo `json:"files,omitempty"`
	Data   []byte         `json:"data,omitempty"`
	Status int            `json:"status,omitempty"` // an HTTP status, when it failed
	Error  string         `json:"error,omitempty"`
}

func (s *Server) sharesFiles() bool {
	return s.DataPlane != nil && s.DataPlane.SharesFiles() && s.peers() != nil
}

// openThreadFiles makes this instance answer for a thread's files until closeFiles, which
// must be called before the thread's lock is released. The caller has that lock.
func (s *Server) openThreadFiles(ctx context.Context, threadID string) (closeFiles func(), err error) {
	if !s.sharesFiles() {
		return func() {}, nil
	}
	// Now, because files uploaded from here on must not be replaced by a snapshot.
	if err := s.DataPlane.LoadFiles(threadID); err != nil {
		return nil, err
	}
	f := &openFiles{}
	s.files.Store(threadID, f)
	release, err := s.peers().Lease(ctx, filesKey(threadID), s.peers().ID)
	if err != nil {
		// Requests elsewhere wait for the end of the turn, then.
		log.Printf("files: announcing thread %s: %v", threadID, err)
		release = func() {}
	}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.changed {
			// The turn's own snapshot may have been taken before the last upload.
			if err := s.DataPlane.SaveFiles(threadID); err != nil {
				log.Printf("files: saving thread %s: %v", threadID, err)
			}
		}
		f.closed = true
		s.files.Delete(threadID)
		release()
	}, nil
}

// threadFiles performs a request on whichever instance has the thread's files.
func (s *Server) threadFiles(ctx context.Context, req fileRequest) fileAnswer {
	if !s.sharesFiles() {
		return s.useFiles(req)
	}
	ctx, cancel := context.WithTimeout(ctx, fileWait)
	defer cancel()
	for ctx.Err() == nil {
		if ans, ok := s.useOpenFiles(req); ok {
			return ans
		}
		owner, running, err := s.peers().Leased(ctx, filesKey(req.ThreadID))
		if err != nil {
			log.Printf("files: thread %s: %v", req.ThreadID, err)
			break
		}
		if running && owner != s.peers().ID {
			ans, ok, err := s.askForFiles(ctx, owner, req)
			if err != nil {
				log.Printf("files: thread %s: %v", req.ThreadID, err)
				break
			}
			if ok {
				return ans
			}
		}
		// The lock is taken while a turn runs, so don't wait for it long: look again
		// who has the files.
		lctx, stop := context.WithTimeout(ctx, time.Second)
		unlock, err := s.Broker.LockThread(lctx, req.ThreadID)
		stop()
		if err != nil {
			continue
		}
		ans := s.useSnapshot(req)
		unlock()
		return ans
	}
	return fileAnswer{Status: http.StatusServiceUnavailable, Error: "the thread's files can't be reached right now; try again"}
}

func (s *Server) useSnapshot(req fileRequest) fileAnswer {
	if err := s.DataPlane.LoadFiles(req.ThreadID); err != nil {
		log.Printf("files: thread %s: %v", req.ThreadID, err)
		return fileAnswer{Status: http.StatusServiceUnavailable, Error: "the thread's files can't be loaded right now; try again"}
	}
	ans := s.useFiles(req)
	if req.Op == "write" && ans.Status == 0 {
		if err := s.DataPlane.SaveFiles(req.ThreadID); err != nil {
			log.Printf("files: saving thread %s: %v", req.ThreadID, err)
			return fileAnswer{Status: http.StatusServiceUnavailable, Error: "the file could not be stored; try again"}
		}
	}
	return ans
}

// useOpenFiles performs a request if a turn of the thread runs here.
func (s *Server) useOpenFiles(req fileRequest) (fileAnswer, bool) {
	v, ok := s.files.Load(req.ThreadID)
	if !ok {
		return fileAnswer{}, false
	}
	f := v.(*openFiles)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return fileAnswer{}, false
	}
	if req.Op == "write" {
		f.changed = true
	}
	return s.useFiles(req), true
}

// askForFiles passes a request to owner. ok is false when the turn there has ended.
func (s *Server) askForFiles(ctx context.Context, owner string, req fileRequest) (ans fileAnswer, ok bool, err error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return ans, false, err
	}
	raw, err := s.peers().Call(ctx, owner, forwardedFiles, payload)
	if errors.Is(err, broker.ErrPeerGone) {
		return ans, false, nil
	}
	if err != nil {
		return ans, false, err
	}
	if string(raw) == "null" {
		return ans, false, nil
	}
	return ans, true, json.Unmarshal(raw, &ans)
}

// answerFiles is askForFiles' other end.
func (s *Server) answerFiles(_ context.Context, payload []byte) ([]byte, error) {
	var req fileRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, err
	}
	ans, ok := s.useOpenFiles(req)
	if !ok {
		return []byte("null"), nil
	}
	if len(ans.Data) > maxForwardedFile {
		ans = fileAnswer{Status: http.StatusConflict, Error: fmt.Sprintf("files over %d MB can't be downloaded while the agent is working in this thread; try again when it has finished", maxForwardedFile>>20)}
	}
	return json.Marshal(ans)
}

// useFiles performs a request on this instance's copy of the files.
func (s *Server) useFiles(req fileRequest) fileAnswer {
	dir, err := s.threadArtifactsDir(req.ThreadID)
	if err != nil {
		if req.Op == "list" {
			return fileAnswer{}
		}
		return fileAnswer{Status: http.StatusInternalServerError, Error: "workspace unavailable"}
	}
	if req.Op == "list" {
		return fileAnswer{Files: listArtifacts(dir)}
	}
	if _, err := workspace.SafePath(dir, req.Name); err != nil {
		return fileAnswer{Status: http.StatusBadRequest, Error: err.Error()}
	}
	if req.Op == "write" {
		if gone, err := s.threadGone(req.ThreadID); err != nil {
			log.Printf("files: thread %s: %v", req.ThreadID, err)
			return fileAnswer{Status: http.StatusServiceUnavailable, Error: "the file could not be stored; try again"}
		} else if gone { // while the upload came in
			return fileAnswer{Status: http.StatusNotFound, Error: "thread not found"}
		}
		if err := workspace.WriteFileNoSymlinks(dir, req.Name, req.Data); err != nil {
			return fileAnswer{Status: http.StatusBadRequest, Error: "could not store attachment: " + err.Error()}
		}
		return fileAnswer{}
	}
	data, err := workspace.ReadFileNoSymlinks(dir, req.Name, 0)
	if err != nil {
		return fileAnswer{Status: http.StatusNotFound, Error: "artifact not found"}
	}
	return fileAnswer{Data: data}
}
