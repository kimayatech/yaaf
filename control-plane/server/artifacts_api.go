package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/protocol"
)

const maxAttachmentBytes = 5 << 20 // 5 MiB

// ArtifactInfo describes an uploaded attachment or agent-generated file in a thread workspace.
type ArtifactInfo struct {
	Name        string    `json:"name"`
	SizeBytes   int64     `json:"sizeBytes"`
	ContentType string    `json:"contentType"`
	Source      string    `json:"source"` // upload | agent
	UpdatedAt   time.Time `json:"updatedAt"`
}

func (s *Server) threadArtifactsDir(threadID string) (string, error) {
	if s.DataPlane != nil {
		if dir := s.DataPlane.WorkspaceDir(threadID); dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return "", err
			}
			return dir, nil
		}
	}
	dir := filepath.Join(os.TempDir(), "yaaf-thread-artifacts", sanitizeFilename(threadID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

func sanitizeFilename(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimLeft(name, "/")
	if name == "" || strings.Contains(name, "..") {
		return ""
	}
	return name
}

func detectArtifactContentType(name string, sample []byte) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".md", ".markdown":
		return "text/markdown; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".ts", ".tsx", ".js", ".jsx", ".go", ".py", ".sh", ".yaml", ".yml", ".toml", ".sql", ".css", ".html", ".csv", ".txt", ".log":
		return "text/plain; charset=utf-8"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	if len(sample) > 0 {
		return http.DetectContentType(sample)
	}
	return "application/octet-stream"
}

// inlineSafeContentType reports whether a type can be shown inline from the
// control-plane origin. Anything that can carry script (HTML, SVG, XHTML, XML,
// PDF, ...) is served as an attachment instead.
func inlineSafeContentType(ct string) bool {
	base := strings.ToLower(strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]))
	switch base {
	case "text/plain", "text/markdown", "text/csv", "application/json",
		"image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp":
		return true
	}
	return false
}

func (s *Server) handleThreadAttachmentUpload(w http.ResponseWriter, r *http.Request, threadID string) {
	tr, _, ok := s.authorizeThread(w, r, threadID, enterprise.RoleDeveloper, false)
	if !ok {
		return
	}
	var req struct {
		Name          string `json:"name"`
		ContentType   string `json:"contentType"`
		ContentBase64 string `json:"contentBase64"`
		Content       string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAttachmentBytes*2)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid attachment payload: "+err.Error())
		return
	}
	rel := sanitizeFilename(req.Name)
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "valid file name is required")
		return
	}
	var data []byte
	if req.ContentBase64 != "" {
		var err error
		data, err = base64.StdEncoding.DecodeString(req.ContentBase64)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid base64 content")
			return
		}
	} else {
		data = []byte(req.Content)
	}
	if len(data) > maxAttachmentBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "attachment exceeds 5 MiB limit")
		return
	}

	if ans := s.threadFiles(r.Context(), fileRequest{ThreadID: threadID, Op: "write", Name: rel, Data: data}); ans.Status != 0 {
		writeErr(w, ans.Status, ans.Error)
		return
	}

	ct := strings.TrimSpace(req.ContentType)
	if ct == "" {
		ct = detectArtifactContentType(rel, data)
	}
	now := time.Now().UTC()
	ev := s.Store.AppendEvent(protocol.CanonicalEvent{
		ThreadID:  threadID,
		AgentID:   tr.AgentID,
		Type:      protocol.EventArtifactCreated,
		Timestamp: now,
		Payload: map[string]any{
			"name":        rel,
			"sizeBytes":   len(data),
			"contentType": ct,
			"source":      "upload",
		},
	})
	s.Broker.Publish(ev)

	writeJSON(w, http.StatusCreated, ArtifactInfo{
		Name:        rel,
		SizeBytes:   int64(len(data)),
		ContentType: ct,
		Source:      "upload",
		UpdatedAt:   now,
	})
}

func (s *Server) handleThreadArtifactsList(w http.ResponseWriter, r *http.Request, threadID string) {
	if _, _, ok := s.authorizeThread(w, r, threadID, enterprise.RoleViewer, false); !ok {
		return
	}
	ans := s.threadFiles(r.Context(), fileRequest{ThreadID: threadID, Op: "list"})
	if ans.Status != 0 {
		writeErr(w, ans.Status, ans.Error)
		return
	}
	if ans.Files == nil {
		ans.Files = []ArtifactInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifacts": ans.Files})
}

func listArtifacts(wsDir string) []ArtifactInfo {
	out := []ArtifactInfo{}
	_ = filepath.WalkDir(wsDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(wsDir, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, ".yaaf-") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		var sample []byte
		if f, err := os.Open(p); err == nil {
			sample, _ = io.ReadAll(io.LimitReader(f, 512))
			_ = f.Close()
		}
		out = append(out, ArtifactInfo{
			Name:        rel,
			SizeBytes:   info.Size(),
			ContentType: detectArtifactContentType(rel, sample),
			Source:      "workspace",
			UpdatedAt:   info.ModTime().UTC(),
		})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

func (s *Server) handleThreadArtifactDownload(w http.ResponseWriter, r *http.Request, threadID, artifactName string) {
	if _, _, ok := s.authorizeThread(w, r, threadID, enterprise.RoleViewer, true); !ok {
		return
	}
	rel := sanitizeFilename(artifactName)
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "invalid artifact name")
		return
	}
	ans := s.threadFiles(r.Context(), fileRequest{ThreadID: threadID, Op: "read", Name: rel})
	if ans.Status != 0 {
		writeErr(w, ans.Status, ans.Error)
		return
	}
	data := ans.Data
	ct := detectArtifactContentType(rel, data)
	disposition := "inline"
	if !inlineSafeContentType(ct) {
		ct = "application/octet-stream"
		disposition = "attachment"
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", disposition+`; filename="`+strings.ReplaceAll(filepath.Base(rel), `"`, "")+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
