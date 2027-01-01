// Package knowledge keeps the documents that agents can search.
//
// A collection has sources, and a source has documents. An agent's spec names collections. A
// source can be limited to one customer account or to runs in certain repositories, and
// everything in it is limited alike.
package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kimayatech/yaaf/runtime/webfetch"
	"github.com/kimayatech/yaaf/spec"
)

const (
	MaxCollections = 100    // in a workspace
	MaxSources     = 5_000  // in a collection
	MaxDocuments   = 20_000 // in a workspace
	MaxBytes       = 200 << 20
	MaxFile        = 10 << 20
	MaxText        = 5 << 20 // of one document
)

type Collection struct {
	ID          string    `json:"id"`
	TenantID    string    `json:"tenantId"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	CreatedBy   string    `json:"createdBy,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// Kinds of sources, by where their documents come from.
const (
	KindFiles = "files" // someone uploads them
	KindGit   = "git"   // a Git repository
	KindPages = "pages" // web pages
)

const (
	MaxPages    = 100   // of a source
	MaxGitFiles = 5_000 // of a source
	maxPatterns = 20
)

// GitOrigin is what a source takes from a repository.
type GitOrigin struct {
	URL    string `json:"url"`
	Branch string `json:"branch,omitempty"` // empty means the repository's main one
	Folder string `json:"folder,omitempty"` // empty means all
	// Files are patterns for file names, such as *.md.
	Files []string `json:"files,omitempty"`
}

// textFiles are the files that a source takes unless it says others.
var textFiles = []string{"*.md", "*.mdx", "*.markdown", "*.txt", "*.rst", "*.adoc", "*.html"}

// Check fills in the parts of an origin and says what is wrong with it.
func (o *GitOrigin) Check() error {
	repo := spec.Repository{URL: strings.TrimSpace(o.URL)}
	if !strings.Contains(repo.URL, "://") {
		repo.URL = "https://" + repo.URL
	}
	if err := repo.Validate(); err != nil {
		return err
	}
	o.URL, o.Branch, o.Folder = repo.URL, strings.TrimSpace(o.Branch), strings.Trim(strings.TrimSpace(o.Folder), "/")
	if o.Branch != "" && (len(o.Branch) > 250 || !branchName.MatchString(o.Branch) || strings.Contains(o.Branch, "..")) {
		return fmt.Errorf("%q isn't the name of a branch", o.Branch)
	}
	if len(o.Folder) > 500 || hasControl(o.Folder) || (o.Folder != "" && path.Clean(o.Folder) != o.Folder) || o.Folder == ".." || strings.HasPrefix(o.Folder, "../") {
		return fmt.Errorf("%q isn't a folder in a repository, such as docs/guides", o.Folder)
	}
	if len(o.Files) > maxPatterns {
		return fmt.Errorf("a source can have at most %d patterns for files", maxPatterns)
	}
	for i, p := range o.Files {
		p = strings.TrimSpace(p)
		if _, err := path.Match(p, "x"); err != nil || p == "" || len(p) > 100 || strings.Contains(p, "/") {
			return fmt.Errorf("%q isn't a pattern for file names, such as *.md", p)
		}
		o.Files[i] = p
	}
	return nil
}

var branchName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/+@#-]*$`)

// Takes says whether a file of the repository belongs to the source.
func (o GitOrigin) Takes(file string) bool {
	if o.Folder != "" && !strings.HasPrefix(file, o.Folder+"/") {
		return false
	}
	files := o.Files
	if len(files) == 0 {
		files = textFiles
	}
	name := path.Base(file)
	return slices.ContainsFunc(files, func(p string) bool { ok, _ := path.Match(p, name); return ok })
}

// CheckPages tidies a list of addresses and says what is wrong with it.
func CheckPages(pages []string) ([]string, error) {
	var out []string
	for _, p := range pages {
		if p = strings.TrimSpace(p); p == "" || slices.Contains(out, p) {
			continue
		}
		if err := webfetch.CheckAddress(p); err != nil {
			return nil, fmt.Errorf("%.200q: %w", p, err)
		}
		if len(p) > 500 {
			return nil, errors.New("an address can have at most 500 characters")
		}
		out = append(out, p)
	}
	if len(out) == 0 || len(out) > MaxPages {
		return nil, fmt.Errorf("a source of web pages needs between 1 and %d addresses", MaxPages)
	}
	return out, nil
}

// Sync is how a source with documents from elsewhere is kept up to date.
type Sync struct {
	SourceID string    `json:"sourceId"`
	TenantID string    `json:"tenantId"`
	Next     time.Time `json:"next"`           // when to look again
	Until    time.Time `json:"until,omitzero"` // an instance is at it, for no longer than this
	At       time.Time `json:"at,omitzero"`    // when it last ended
	Commit   string    `json:"commit,omitempty"`
	Branch   string    `json:"branch,omitempty"`
	Error    string    `json:"error,omitempty"`
	// Skipped is how many files or pages couldn't be read, and SkippedWhy says why for a few.
	Skipped    int      `json:"skipped,omitempty"`
	SkippedWhy []string `json:"skippedWhy,omitempty"`
	// RepairAt is when to read the same commit again, because documents lack a part. Repairs
	// counts the times that this didn't help.
	RepairAt time.Time `json:"repairAt,omitzero"`
	Repairs  int       `json:"repairs,omitempty"`
	// Slow counts how often a file took too long to read, by the file's hash. One that did so twice
	// is left out until the day after SlowAt. Unfinished says that files weren't tried yet,
	// because such files used up the time.
	Slow       map[string]int `json:"slow,omitempty"`
	SlowAt     time.Time      `json:"slowAt,omitzero"`
	Unfinished bool           `json:"unfinished,omitempty"`
}

type Source struct {
	ID           string `json:"id"`
	TenantID     string `json:"tenantId"`
	CollectionID string `json:"collectionId"`
	Kind         string `json:"kind"`
	Name         string `json:"name"`
	// AccountID, if set, is the only customer account whose runs see the source.
	AccountID string `json:"accountId,omitempty"`
	// Repository, if set, limits it to runs that work in such a repository. It is an address
	// without https://, or a pattern such as github.com/acme/*.
	Repository string `json:"repository,omitempty"`
	// Git or Pages says where the documents of such a source come from.
	Git       *GitOrigin `json:"git,omitempty"`
	Pages     []string   `json:"pages,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
}

// Document is a text with its place in a source.
type Document struct {
	ID       string `json:"id"`
	TenantID string `json:"tenantId"`
	SourceID string `json:"sourceId"`
	Name     string `json:"name"` // unique in its source, such as guides/refunds.md
	Title    string `json:"title"`
	URL      string `json:"url,omitempty"`
	Text     string `json:"text,omitempty"` // left out in a list
	// Hash changes with the text. An index returns none for a document that it should get again,
	// because a part of it couldn't be saved.
	Hash      string    `json:"-"`
	FileHash  string    `json:"-"` // of a file that takes long to read, such as a PDF
	Bytes     int64     `json:"bytes"`
	UpdatedAt time.Time `json:"updatedAt"`
	// WordsOnly is set if the embeddings service failed, so that a search finds the document only
	// by its words. The index sets it.
	WordsOnly bool `json:"wordsOnly,omitempty"`
}

// Hit is a passage that a search found.
type Hit struct {
	DocumentID string `json:"documentId"`
	SourceID   string `json:"sourceId"`
	Name       string `json:"name"`
	Title      string `json:"title"`
	URL        string `json:"url,omitempty"`
	Heading    string `json:"heading,omitempty"` // the headings above it
	Text       string `json:"text"`

	n int // which passage of the document
}

// Index holds the documents. Callers decide which sources a search may use.
type Index interface {
	// Put saves a document in place of the one with its id.
	Put(ctx context.Context, d Document) error
	Get(ctx context.Context, id string) (Document, error)
	// List returns a source's documents by name, from after on, without their texts.
	List(ctx context.Context, source, after string, limit int) ([]Document, error)
	Delete(ctx context.Context, id string) error
	DeleteSource(ctx context.Context, source string) error
	DeleteTenant(ctx context.Context, tenant string) error
	// Usage counts what a workspace has.
	Usage(ctx context.Context, tenant string) (documents int, bytes int64, err error)
	// Counts returns how many documents each of the sources has.
	Counts(ctx context.Context, sources []string) (map[string]int, error)
	Search(ctx context.Context, sources []string, query string, limit int) ([]Hit, error)
}

var ErrNotFound = errors.New("not found")

// DocumentID is the same each time that a source gets a document of this name.
func DocumentID(source, name string) string {
	sum := sha256.Sum256([]byte(source + "\x00" + name))
	return "doc_" + hex.EncodeToString(sum[:12])
}

// NewDocument checks a document and fills in what follows from its text.
func NewDocument(s Source, name, title, url, text string, now time.Time) (Document, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "" || len(name) > 500 || hasControl(name):
		return Document{}, errors.New("a document needs a name of at most 500 characters, such as guides/refunds.md")
	case !utf8.ValidString(name):
		return Document{}, errors.New("the name isn't in UTF-8")
	case len(text) > MaxText:
		return Document{}, fmt.Errorf("a document can have at most %d MB of text", MaxText>>20)
	case len(url) > 2000 || hasControl(url) || !utf8.ValidString(url):
		return Document{}, errors.New("the address is too long or has control characters")
	}
	text = strings.ReplaceAll(strings.ToValidUTF8(text, ""), "\x00", "")
	if strings.TrimSpace(text) == "" {
		return Document{}, errors.New("the document has no text")
	}
	if title = oneLine(title, 200); title == "" {
		if hasHeadings(name) {
			title = oneLine(firstHeading(text), 200)
		}
		if title == "" {
			title = name[strings.LastIndexByte(name, '/')+1:]
		}
	}
	d := Document{ID: DocumentID(s.ID, name), TenantID: s.TenantID, SourceID: s.ID, Name: name, Title: title, URL: url, Text: text, Bytes: int64(len(text)), UpdatedAt: now}
	sum := sha256.Sum256([]byte(title + "\x00" + url + "\x00" + text))
	d.Hash = hex.EncodeToString(sum[:])
	return d, nil
}

func hasControl(s string) bool { return strings.ContainsFunc(s, unicode.IsControl) }

// oneLine also drops what Postgres refuses, since titles come out of files.
func oneLine(s string, most int) string {
	s = strings.Join(strings.FieldsFunc(strings.ToValidUTF8(s, ""), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if utf8.RuneCountInString(s) > most {
		s = string([]rune(s)[:most]) + "…"
	}
	return s
}

func firstHeading(text string) string {
	for line := range strings.Lines(text[:min(len(text), 5000)]) {
		if level, title := heading(line); level == 1 {
			return title
		}
	}
	return ""
}
