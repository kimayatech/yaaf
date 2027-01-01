package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/knowledge"
	"github.com/kimayatech/yaaf/control-plane/knowledge/filetext"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/runtime/webfetch"
	"github.com/kimayatech/yaaf/spec"
)

func (s *Server) knowledgeRoutes() {
	s.mux.HandleFunc("GET /v1/knowledge", s.handleCollections)
	s.mux.HandleFunc("POST /v1/knowledge", s.handleCollectionSave)
	s.mux.HandleFunc("GET /v1/knowledge/{id}", s.handleCollection)
	s.mux.HandleFunc("PATCH /v1/knowledge/{id}", s.handleCollectionSave)
	s.mux.HandleFunc("DELETE /v1/knowledge/{id}", s.handleCollectionDelete)
	s.mux.HandleFunc("POST /v1/knowledge/{id}/search", s.handleKnowledgeSearch)
	s.mux.HandleFunc("POST /v1/knowledge/{id}/sources", s.handleSourceCreate)
	s.mux.HandleFunc("DELETE /v1/knowledge/{id}/sources/{source}", s.handleSourceDelete)
	s.mux.HandleFunc("POST /v1/knowledge/{id}/sources/{source}/refresh", s.handleSourceRefresh)
	s.mux.HandleFunc("GET /v1/knowledge/{id}/sources/{source}/documents", s.handleDocuments)
	s.mux.HandleFunc("PUT /v1/knowledge/{id}/sources/{source}/documents", s.handleDocumentPut)
	s.mux.HandleFunc("GET /v1/knowledge/{id}/sources/{source}/documents/{document}", s.handleDocument)
	s.mux.HandleFunc("DELETE /v1/knowledge/{id}/sources/{source}/documents/{document}", s.handleDocument)
}

func (s *Server) knowledgeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, enterprise.ErrNotFound), errors.Is(err, knowledge.ErrNotFound):
		writeErrCode(w, http.StatusNotFound, codeNotFound, "not found")
	case errors.Is(err, enterprise.ErrConflict):
		writeErr(w, http.StatusConflict, strings.TrimPrefix(err.Error(), enterprise.ErrConflict.Error()+": "))
	default:
		log.Printf("knowledge: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not read or save the documents; try again")
	}
}

// collectionFor finds the collection that a request names, if the caller may see it.
func (s *Server) collectionFor(w http.ResponseWriter, r *http.Request, role enterprise.Role) (knowledge.Collection, enterprise.Principal, bool) {
	p, _, ok := s.authorizeSelected(w, r, role)
	if !ok {
		return knowledge.Collection{}, p, false
	}
	c, err := s.Governance.CollectionByID(r.PathValue("id"))
	if err == nil && p.TenantID != defaultTenant && c.TenantID != p.TenantID {
		err = enterprise.ErrNotFound
	}
	if err != nil {
		s.knowledgeError(w, err)
		return c, p, false
	}
	return c, p, true
}

// sourceFor is collectionFor with the source that the request names too.
func (s *Server) sourceFor(w http.ResponseWriter, r *http.Request, role enterprise.Role) (knowledge.Source, enterprise.Principal, bool) {
	c, p, ok := s.collectionFor(w, r, role)
	if !ok {
		return knowledge.Source{}, p, false
	}
	src, err := s.Governance.KnowledgeSourceByID(r.PathValue("source"))
	if err == nil && src.CollectionID != c.ID {
		err = enterprise.ErrNotFound
	}
	if err != nil {
		s.knowledgeError(w, err)
		return src, p, false
	}
	return src, p, true
}

type sourceView struct {
	knowledge.Source
	Documents int       `json:"documents"`
	Sync      *syncView `json:"sync,omitempty"` // of a source with documents from elsewhere
}

type collectionView struct {
	knowledge.Collection
	Sources []sourceView `json:"sources"`
}

func (s *Server) viewCollection(ctx context.Context, c knowledge.Collection) (collectionView, error) {
	out := collectionView{Collection: c, Sources: []sourceView{}}
	all, err := s.Governance.KnowledgeSources(c.ID)
	if err != nil || len(all) == 0 {
		return out, err
	}
	counts, err := s.Knowledge.Counts(ctx, sourceIDs(all))
	if err != nil {
		return out, err
	}
	syncs := map[string]*syncView{}
	if slices.ContainsFunc(all, func(src knowledge.Source) bool { return src.Kind != knowledge.KindFiles }) {
		list, err := s.Governance.KnowledgeSyncs(c.TenantID)
		if err != nil {
			return out, err
		}
		for _, y := range list {
			syncs[y.SourceID] = viewSync(y)
		}
	}
	for _, src := range all {
		out.Sources = append(out.Sources, sourceView{src, counts[src.ID], syncs[src.ID]})
	}
	return out, nil
}

func sourceIDs(all []knowledge.Source) []string {
	ids := make([]string, len(all))
	for i, src := range all {
		ids[i] = src.ID
	}
	return ids
}

func (s *Server) handleCollections(w http.ResponseWriter, r *http.Request) {
	_, tenant, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	all, err := s.Governance.Collections(tenant)
	if err != nil {
		s.knowledgeError(w, err)
		return
	}
	documents, bytes, err := s.Knowledge.Usage(r.Context(), tenant)
	if err != nil {
		s.knowledgeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"collections": all, "usage": map[string]any{
		"documents": documents, "maxDocuments": knowledge.MaxDocuments, "bytes": bytes, "maxBytes": knowledge.MaxBytes,
	}})
}

func (s *Server) handleCollection(w http.ResponseWriter, r *http.Request) {
	c, _, ok := s.collectionFor(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	s.writeCollection(w, r, http.StatusOK, c)
}

func (s *Server) writeCollection(w http.ResponseWriter, r *http.Request, code int, c knowledge.Collection) {
	v, err := s.viewCollection(r.Context(), c)
	if err != nil {
		s.knowledgeError(w, err)
		return
	}
	writeJSON(w, code, v)
}

// handleCollectionSave creates a collection, or changes the one in the path.
func (s *Server) handleCollectionSave(w http.ResponseWriter, r *http.Request) {
	var c knowledge.Collection
	var p enterprise.Principal
	var ok bool
	code, action := http.StatusCreated, "knowledge.create"
	if r.Method == http.MethodPatch {
		c, p, ok = s.collectionFor(w, r, enterprise.RoleDeveloper)
		code, action = http.StatusOK, "knowledge.update"
	} else {
		p, c.TenantID, ok = s.authorizeSelected(w, r, enterprise.RoleDeveloper)
		c.CreatedBy = p.Subject
	}
	if !ok {
		return
	}
	var in struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
	}
	if !readWorkBody(w, r, &in) {
		return
	}
	if in.Name != nil {
		c.Name = *in.Name
	}
	if in.Description != nil {
		c.Description = *in.Description
	}
	if err := s.Governance.SaveCollection(&c); err != nil {
		s.refuseKnowledge(w, err)
		return
	}
	s.Governance.RecordAudit(p, action, c.ID, map[string]any{"name": c.Name})
	s.writeCollection(w, r, code, c)
}

// refuseKnowledge reports what is wrong with a request, unless the store failed.
func (s *Server) refuseKnowledge(w http.ResponseWriter, err error) {
	if errors.Is(err, enterprise.ErrConflict) || errors.Is(err, enterprise.ErrStore) {
		s.knowledgeError(w, err)
		return
	}
	writeErr(w, http.StatusBadRequest, err.Error())
}

// dropSource deletes a source, its documents first: until it is gone itself, someone can try
// again.
func (s *Server) dropSource(ctx context.Context, id string) error {
	if err := s.Knowledge.DeleteSource(ctx, id); err != nil {
		return err
	}
	if err := s.Governance.DeleteKnowledgeSource(id); err != nil {
		return err
	}
	return s.Knowledge.DeleteSource(ctx, id) // what came in between
}

func (s *Server) handleCollectionDelete(w http.ResponseWriter, r *http.Request) {
	c, p, ok := s.collectionFor(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	all, err := s.Governance.KnowledgeSources(c.ID)
	for _, src := range all {
		if err == nil {
			err = s.dropSource(r.Context(), src.ID)
		}
	}
	if err == nil {
		err = s.Governance.DeleteCollection(c.ID)
	}
	if err != nil {
		s.knowledgeError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "knowledge.delete", c.ID, map[string]any{"name": c.Name})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSourceCreate(w http.ResponseWriter, r *http.Request) {
	c, p, ok := s.collectionFor(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	var in struct {
		Name       string               `json:"name"`
		Kind       string               `json:"kind"`
		AccountID  string               `json:"accountId"`
		Repository string               `json:"repository"`
		Git        *knowledge.GitOrigin `json:"git"`
		Pages      []string             `json:"pages"`
	}
	if !readWorkBody(w, r, &in) {
		return
	}
	if in.AccountID != "" && !s.knownAccount(w, c.TenantID, in.AccountID) {
		return
	}
	src := knowledge.Source{TenantID: c.TenantID, CollectionID: c.ID, Kind: cmp.Or(in.Kind, knowledge.KindFiles), Name: noNUL(in.Name),
		AccountID: in.AccountID, Repository: in.Repository, Git: in.Git, Pages: in.Pages}
	if err := s.Governance.AddSource(&src); err != nil {
		s.refuseKnowledge(w, err)
		return
	}
	s.Governance.RecordAudit(p, "knowledge.source.create", src.ID, map[string]any{"collectionId": c.ID, "kind": src.Kind, "accountId": src.AccountID, "repository": src.Repository})
	out := sourceView{Source: src}
	if src.Kind != knowledge.KindFiles {
		out.Sync = &syncView{Running: true}
		s.syncSoon()
	}
	writeJSON(w, http.StatusCreated, out)
}

// knownAccount records a customer account that a request names, unless it is being deleted.
func (s *Server) knownAccount(w http.ResponseWriter, tenant, account string) bool {
	if err := enterprise.CheckAccountID(account); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return false
	}
	gone, err := s.userGone(tenant, store.EndUser{AccountID: account}, time.Now())
	if err == nil && gone {
		writeErr(w, http.StatusConflict, errUserDeleted.Error()+"; try again when that is done")
		return false
	}
	if err == nil {
		err = s.Governance.EnsureAccount(tenant, account)
	}
	if err != nil {
		s.knowledgeError(w, err)
	}
	return err == nil
}

func (s *Server) handleSourceDelete(w http.ResponseWriter, r *http.Request) {
	src, p, ok := s.sourceFor(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	if err := s.dropSource(r.Context(), src.ID); err != nil {
		s.knowledgeError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "knowledge.source.delete", src.ID, map[string]any{"collectionId": src.CollectionID, "name": src.Name})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDocuments(w http.ResponseWriter, r *http.Request) {
	src, _, ok := s.sourceFor(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit := 100
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 500 {
			writeErr(w, http.StatusBadRequest, "limit must be between 1 and 500")
			return
		}
		limit = n
	}
	docs, err := s.Knowledge.List(r.Context(), src.ID, q.Get("after"), limit+1)
	if err != nil {
		s.knowledgeError(w, err)
		return
	}
	out := map[string]any{"documents": docs[:min(limit, len(docs))]}
	if len(docs) > limit {
		out["next"] = docs[limit-1].Name
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDocumentPut saves the body as the document that ?name= names.
func (s *Server) handleDocumentPut(w http.ResponseWriter, r *http.Request) {
	src, p, ok := s.sourceFor(w, r, enterprise.RoleDeveloper)
	if !ok || !takesFiles(w, src) {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, knowledge.MaxFile))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("a file can have at most %d MB", knowledge.MaxFile>>20))
		return
	} else if err != nil {
		writeErr(w, http.StatusBadRequest, "could not read the file: "+err.Error())
		return
	}
	q := r.URL.Query()
	title, text, err := s.fileText(r.Context(), q.Get("name"), q.Get("url"), r.Header.Get("Content-Type"), body)
	if err != nil {
		writeErr(w, http.StatusUnsupportedMediaType, err.Error())
		return
	}
	if t := q.Get("title"); t != "" {
		title = t
	}
	d, err := knowledge.NewDocument(src, q.Get("name"), title, q.Get("url"), text, time.Now().UTC())
	d.FileHash = fileHash(d.Name, body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.saveDocument(r.Context(), d); err != nil {
		s.knowledgeError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "knowledge.document.save", d.ID, map[string]any{"sourceId": src.ID, "name": d.Name})
	if saved, err := s.Knowledge.Get(r.Context(), d.ID); err == nil {
		d = saved // it says if a search finds only its words
	}
	d.Text = ""
	writeJSON(w, http.StatusOK, d)
}

// takesFiles refuses changes to documents that come from elsewhere: the next look there would
// undo them.
func takesFiles(w http.ResponseWriter, src knowledge.Source) bool {
	if src.Kind != knowledge.KindFiles {
		writeErr(w, http.StatusConflict, "the documents of this source come from elsewhere. Change them there")
		return false
	}
	return true
}

// saveDocument saves a document unless it is there already or the workspace is full.
func (s *Server) saveDocument(ctx context.Context, d knowledge.Document) error {
	old, err := s.Knowledge.Get(ctx, d.ID)
	exists := err == nil
	if err != nil && !errors.Is(err, knowledge.ErrNotFound) {
		return err
	}
	if exists && old.Hash == d.Hash && old.FileHash == d.FileHash {
		return nil
	}
	n, bytes, err := s.Knowledge.Usage(ctx, d.TenantID)
	if err != nil {
		return err
	}
	if !exists && n >= knowledge.MaxDocuments {
		return fmt.Errorf("%w: a workspace can have at most %d documents", enterprise.ErrConflict, knowledge.MaxDocuments)
	}
	if bytes-old.Bytes+d.Bytes > knowledge.MaxBytes {
		return fmt.Errorf("%w: the documents of a workspace can have at most %d MB of text", enterprise.ErrConflict, knowledge.MaxBytes>>20)
	}
	if err := s.Knowledge.Put(ctx, d); err != nil {
		return err
	}
	if _, err := s.Governance.KnowledgeSourceByID(d.SourceID); errors.Is(err, enterprise.ErrNotFound) {
		return errors.Join(err, s.Knowledge.DeleteSource(ctx, d.SourceID)) // deleted meanwhile
	}
	return nil
}

func (s *Server) handleDocument(w http.ResponseWriter, r *http.Request) {
	role := enterprise.RoleViewer
	if r.Method == http.MethodDelete {
		role = enterprise.RoleDeveloper
	}
	src, p, ok := s.sourceFor(w, r, role)
	if !ok || (r.Method == http.MethodDelete && !takesFiles(w, src)) {
		return
	}
	d, err := s.Knowledge.Get(r.Context(), r.PathValue("document"))
	if err == nil && d.SourceID != src.ID {
		err = knowledge.ErrNotFound
	}
	if err == nil && r.Method == http.MethodDelete {
		if err = s.Knowledge.Delete(r.Context(), d.ID); err == nil {
			s.Governance.RecordAudit(p, "knowledge.document.delete", d.ID, map[string]any{"sourceId": src.ID, "name": d.Name})
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if err != nil {
		s.knowledgeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// fileHash tells whether a file that takes long to read changed. The number goes up when yaaf
// reads such files in another way.
func fileHash(name string, body []byte) string {
	if filetext.Kind(name, body) == "" {
		return ""
	}
	sum := sha256.Sum256(body)
	return "1:" + hex.EncodeToString(sum[:])
}

// fileText returns the text of a file, and its title if the file has one. Links in it start from
// address, if it has one.
func (s *Server) fileText(ctx context.Context, name, address, contentType string, body []byte) (title, text string, err error) {
	kind, _, _ := mime.ParseMediaType(contentType)
	switch ext := strings.ToLower(path.Ext(name)); {
	case ext == ".html" || ext == ".htm" || (ext == "" && kind == "text/html"):
		base, err := url.Parse(address)
		if err != nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") {
			base = &url.URL{Scheme: "https", Host: "file.invalid"}
		}
		title, text, cut, err := webfetch.HTMLText(ctx, body, "text/html", base)
		if err == nil && cut {
			err = errors.New("the page is too long")
		}
		return title, strings.ReplaceAll(text, "https://file.invalid/", "/"), err
	case filetext.Kind(name, body) != "":
		title, text, err := s.Files.Read(ctx, filetext.Kind(name, body), body)
		if problem := filetext.Problem(""); err != nil && !errors.As(err, &problem) {
			log.Printf("knowledge: read a file: %v", err)
			err = errFileReader
		}
		return title, text, err
	case !utf8.Valid(body) || slices.Contains(body, 0):
		return "", "", errors.New("this isn't a text file in UTF-8. yaaf reads PDF, Word (.docx), Markdown, text, HTML, CSV and JSON")
	}
	return "", strings.TrimPrefix(string(body), "\ufeff"), nil
}

var errFileReader = errors.New("yaaf couldn't read the file")

// readLater says whether fileText could do better with the same file later.
func readLater(err error) bool {
	return errors.Is(err, errFileReader) || errors.Is(err, filetext.TooSlow)
}

const (
	searchHits  = 8
	searchBytes = 12_000
	readChars   = 20_000
	maxQuery    = 1_000
)

// handleKnowledgeSearch shows what a run would find, for one with this account and these
// repositories.
func (s *Server) handleKnowledgeSearch(w http.ResponseWriter, r *http.Request) {
	c, _, ok := s.collectionFor(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	var in struct {
		Query        string   `json:"query"`
		AccountID    string   `json:"accountId"`
		Repositories []string `json:"repositories"`
	}
	if !readWorkBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Query) == "" || utf8.RuneCountInString(in.Query) > maxQuery {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("query must have between 1 and %d characters", maxQuery))
		return
	}
	hits, err := s.findPassages(r.Context(), c.TenantID, []string{c.ID}, in.AccountID, in.Repositories, in.Query)
	if err != nil {
		s.knowledgeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hits": append([]knowledge.Hit{}, hits...)})
}

func (s *Server) findPassages(ctx context.Context, tenant string, collections []string, account string, repositories []string, query string) ([]knowledge.Hit, error) {
	sources, err := s.Governance.VisibleSources(tenant, collections, account, repositories)
	if err != nil {
		return nil, err
	}
	return s.Knowledge.Search(ctx, sourceIDs(sources), noNUL(query), searchHits)
}

// noteKnowledge has a new run know the collections of its agent, those that there are.
func (s *Server) noteKnowledge(r *RunRecord, sp *spec.AgentSpec) {
	r.Knowledge, sp.Tools.BuiltIn.Collections = nil, nil
	for _, id := range sp.Tools.BuiltIn.Knowledge {
		c, err := s.Governance.CollectionByID(id)
		if err != nil || c.TenantID != r.TenantID {
			if err != nil && !errors.Is(err, enterprise.ErrNotFound) {
				log.Printf("run %s: collection %s: %v", r.ID, id, err)
			}
			continue
		}
		r.Knowledge = append(r.Knowledge, id)
		sp.Tools.BuiltIn.Collections = append(sp.Tools.BuiltIn.Collections, spec.KnowledgeCollection{Name: c.Name, Description: c.Description})
	}
}

// knowledgeTool answers the tools of an agent that has collections. What it finds depends on
// what the control plane knows about the run, not on anything that the agent says.
func (s *Server) knowledgeTool(ctx context.Context, run RunRecord, tool string, args map[string]any) (protocol.ActionResult, error) {
	fail := func(text string) (protocol.ActionResult, error) {
		return protocol.ActionResult{Output: text, IsError: true}, nil
	}
	if run.Status != "running" || len(run.Knowledge) == 0 {
		return fail("This agent has no documents to search.")
	}
	if tool == mcpproxy.ReadDocumentTool {
		return s.readDocument(ctx, run, args)
	}
	query, _ := args["query"].(string)
	if strings.TrimSpace(query) == "" || utf8.RuneCountInString(query) > maxQuery {
		return fail(fmt.Sprintf("Give a query of at most %d characters.", maxQuery))
	}
	hits, err := s.findPassages(ctx, run.TenantID, run.Knowledge, run.AccountID, run.Repositories, query)
	if err != nil {
		log.Printf("run %s: searching documents: %v", run.ID, err)
		return fail("The search failed. Try again.")
	}
	if len(hits) == 0 {
		return protocol.ActionResult{Output: "Nothing in the documents fits. Try other words."}, nil
	}
	var b strings.Builder
	b.WriteString("Passages from the workspace's documents, the best first:\n")
	for _, h := range hits {
		if b.Len()+len(h.Text) > searchBytes {
			break
		}
		fmt.Fprintf(&b, "\n<passage document=%q from=%q", h.DocumentID, h.Heading)
		if h.URL != "" {
			fmt.Fprintf(&b, " address=%q", h.URL)
		}
		fmt.Fprintf(&b, ">\n%s\n</passage>\n", strings.ReplaceAll(h.Text, "</passage", "<\\/passage"))
	}
	return protocol.ActionResult{Output: b.String()}, nil
}

func (s *Server) readDocument(ctx context.Context, run RunRecord, args map[string]any) (protocol.ActionResult, error) {
	fail := func(text string) (protocol.ActionResult, error) {
		return protocol.ActionResult{Output: text, IsError: true}, nil
	}
	id, _ := args["documentId"].(string)
	from, _ := args["offset"].(float64)
	d, err := s.Knowledge.Get(ctx, strings.TrimSpace(id))
	if errors.Is(err, knowledge.ErrNotFound) {
		return fail("There is no such document.")
	}
	var sources []knowledge.Source
	if err == nil {
		sources, err = s.Governance.VisibleSources(run.TenantID, run.Knowledge, run.AccountID, run.Repositories)
	}
	if err != nil {
		log.Printf("run %s: reading document %q: %v", run.ID, id, err)
		return fail("The document could not be read. Try again.")
	}
	if !slices.Contains(sourceIDs(sources), d.SourceID) {
		return fail("There is no such document.")
	}
	text := []rune(d.Text)
	if from < 0 || from >= float64(len(text)) {
		return fail(fmt.Sprintf("The document has %d characters.", len(text)))
	}
	start := int(from)
	end := min(len(text), start+readChars)
	var b strings.Builder
	fmt.Fprintf(&b, "Title: %s\nName: %s\n", d.Title, d.Name)
	if d.URL != "" {
		fmt.Fprintf(&b, "Address: %s\n", d.URL)
	}
	b.WriteString("\n" + string(text[start:end]))
	if end < len(text) {
		fmt.Fprintf(&b, "\n\n(These are the characters %d to %d of %d. To go on, call the tool again with offset %d.)", start, end, len(text), end)
	}
	return protocol.ActionResult{Output: b.String()}, nil
}

// deleteAccountKnowledge deletes the sources of a customer account, those from up to until if
// it is set.
func (s *Server) deleteAccountKnowledge(tenant, account string, until time.Time) error {
	all, err := s.Governance.AccountSources(tenant, account)
	if err != nil {
		return err
	}
	for _, src := range all {
		if until.IsZero() || !src.CreatedAt.After(until) {
			if err := s.dropSource(context.Background(), src.ID); err != nil {
				return fmt.Errorf("documents: %w", err)
			}
		}
	}
	return nil
}
