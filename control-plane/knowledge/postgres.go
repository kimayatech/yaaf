package knowledge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

// Postgres is an Index in the tables of migrations 017 and 018.
type Postgres struct {
	DB *sql.DB
	// Embedder, if set, lets a search find passages by their meaning too.
	Embedder *mcpproxy.OpenAIEmbedder

	mu   sync.Mutex
	down time.Time // no more tries until then
}

var (
	embedWaits = []time.Duration{500 * time.Millisecond, 2 * time.Second, 5 * time.Second}
	embedPause = time.Minute
)

// embed tries again if the service has too much to do. Once it fails, the documents that follow
// don't wait for it, for a minute.
func (p *Postgres) embed(ctx context.Context, texts []string) (out [][]float32, err error) {
	p.mu.Lock()
	paused := time.Now().Before(p.down)
	p.mu.Unlock()
	if paused {
		return nil, errors.New("the embeddings service failed a moment ago")
	}
	var status mcpproxy.EmbeddingsStatus
	for i := 0; ; i++ {
		out, err = p.Embedder.EmbedAll(ctx, texts)
		status = 0
		if err == nil && len(out[0]) == mcpproxy.EmbeddingDim {
			return out, nil
		} else if err == nil {
			err = fmt.Errorf("the embeddings service sent %d dimensions, not %d", len(out[0]), mcpproxy.EmbeddingDim)
		}
		if again := errors.As(err, &status) && (status == http.StatusTooManyRequests || status >= 500); !again || i == len(embedWaits) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(embedWaits[i]):
		}
	}
	aboutTheText := status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity
	if ctx.Err() == nil && !aboutTheText {
		p.mu.Lock()
		p.down = time.Now().Add(embedPause)
		p.mu.Unlock()
	}
	return nil, err
}

// hashColumn leaves out the hash of a document that has passages without a vector.
func (p *Postgres) hashColumn() string {
	if p.Embedder == nil {
		return "hash"
	}
	return "CASE WHEN EXISTS (SELECT 1 FROM knowledge_passages WHERE document_id = knowledge_documents.id AND embedding IS NULL) THEN '' ELSE hash END"
}

const (
	candidates = 200 // that a search ranks
	// farthest is the cosine distance from which on a passage says something else.
	farthest   = 0.75
	embedBatch = 64
)

func (p *Postgres) Put(ctx context.Context, d Document) error {
	cut := passages(d)
	column := func() []string { return make([]string, len(cut)) }
	headings, bodies, vectors, tops, texts := column(), column(), column(), column(), column()
	for i, c := range cut {
		headings[i], bodies[i] = c.heading, c.text
		// Postgres would keep example.com or a-b as one word, which a query for example misses.
		tops[i], texts[i] = strings.Join(tokens(c.heading), " "), strings.Join(tokens(c.text), " ")
	}
	if p.Embedder != nil {
		for from := 0; from < len(cut); from += embedBatch {
			to := min(len(cut), from+embedBatch)
			batch := make([]string, 0, to-from)
			for _, c := range cut[from:to] {
				batch = append(batch, c.heading+"\n"+c.text)
			}
			got, err := p.embed(ctx, batch)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				// It can still be found by its words.
				log.Printf("knowledge: document %s is saved without its meaning: %v", d.ID, err)
				break
			}
			for i, v := range got {
				vectors[from+i] = mcpproxy.FormatPGVector(v)
			}
		}
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_documents (id, tenant_id, source_id, name, title, url, body, hash, bytes, updated_at, file_hash)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		ON CONFLICT (id) DO UPDATE SET title=EXCLUDED.title, url=EXCLUDED.url, body=EXCLUDED.body, hash=EXCLUDED.hash, bytes=EXCLUDED.bytes, updated_at=EXCLUDED.updated_at, file_hash=EXCLUDED.file_hash`,
		d.ID, d.TenantID, d.SourceID, d.Name, d.Title, d.URL, d.Text, d.Hash, d.Bytes, d.UpdatedAt, d.FileHash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM knowledge_passages WHERE document_id=$1`, d.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO knowledge_passages (document_id, n, source_id, heading, body, embedding, words)
		SELECT $1, n, $2, heading, body, NULLIF(v, '')::vector,
			setweight(to_tsvector('english', top), 'A') || to_tsvector('english', text) || setweight(to_tsvector('simple', top), 'A') || to_tsvector('simple', text)
		FROM unnest($3::text[], $4::text[], $5::text[], $6::text[], $7::text[]) WITH ORDINALITY AS t(heading, body, v, top, text, n)`,
		d.ID, d.SourceID, headings, bodies, vectors, tops, texts); err != nil {
		return err
	}
	return tx.Commit()
}

func (p *Postgres) Get(ctx context.Context, id string) (d Document, err error) {
	err = p.DB.QueryRowContext(ctx, `SELECT id, tenant_id, source_id, name, title, url, body, `+p.hashColumn()+`, bytes, updated_at, file_hash FROM knowledge_documents WHERE id=$1`, id).
		Scan(&d.ID, &d.TenantID, &d.SourceID, &d.Name, &d.Title, &d.URL, &d.Text, &d.Hash, &d.Bytes, &d.UpdatedAt, &d.FileHash)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	d.WordsOnly = err == nil && d.Hash == ""
	return d, err
}

func (p *Postgres) List(ctx context.Context, source, after string, limit int) ([]Document, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT id, tenant_id, source_id, name, title, url, `+p.hashColumn()+`, bytes, updated_at FROM knowledge_documents
		WHERE source_id=$1 AND name COLLATE "C" > $2 ORDER BY name COLLATE "C" LIMIT $3`, source, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Document{}
	for rows.Next() {
		var d Document
		if err := rows.Scan(&d.ID, &d.TenantID, &d.SourceID, &d.Name, &d.Title, &d.URL, &d.Hash, &d.Bytes, &d.UpdatedAt); err != nil {
			return nil, err
		}
		d.WordsOnly = d.Hash == ""
		out = append(out, d)
	}
	return out, rows.Err()
}

func (p *Postgres) exec(ctx context.Context, query string, arg string) error {
	_, err := p.DB.ExecContext(ctx, query, arg)
	return err
}

func (p *Postgres) Delete(ctx context.Context, id string) error {
	return p.exec(ctx, `DELETE FROM knowledge_documents WHERE id=$1`, id)
}

func (p *Postgres) DeleteSource(ctx context.Context, source string) error {
	return p.exec(ctx, `DELETE FROM knowledge_documents WHERE source_id=$1`, source)
}

func (p *Postgres) DeleteTenant(ctx context.Context, tenant string) error {
	return p.exec(ctx, `DELETE FROM knowledge_documents WHERE tenant_id=$1`, tenant)
}

func (p *Postgres) Usage(ctx context.Context, tenant string) (n int, bytes int64, err error) {
	err = p.DB.QueryRowContext(ctx, `SELECT count(*), COALESCE(sum(bytes), 0)::bigint FROM knowledge_documents WHERE tenant_id=$1`, tenant).Scan(&n, &bytes)
	return n, bytes, err
}

func (p *Postgres) Counts(ctx context.Context, sources []string) (map[string]int, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT source_id, count(*) FROM knowledge_documents WHERE source_id = ANY($1) GROUP BY source_id`, sources)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func (p *Postgres) Search(ctx context.Context, sources []string, query string, limit int) ([]Hit, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	var words, near []Hit
	if want := terms(query); len(want) > 0 {
		// The words have only letters and digits, so they can't be operators.
		either := strings.Join(want, " | ")
		hits, err := p.hits(ctx, `SELECT p.document_id, p.n, p.source_id, d.name, d.title, d.url, p.heading, p.body
			FROM (SELECT document_id, n, source_id, heading, body, ts_rank_cd(words, q, 1) AS rank
				FROM knowledge_passages, (SELECT to_tsquery('english', $2) || to_tsquery('simple', $2) AS q) AS q
				WHERE source_id = ANY($1) AND words @@ q ORDER BY rank DESC LIMIT $3) p
			JOIN knowledge_documents d ON d.id = p.document_id ORDER BY p.rank DESC, p.document_id, p.n`, sources, either, candidates)
		if err != nil {
			return nil, err
		}
		words = byWords(query, hits, false)
	}
	if p.Embedder != nil {
		ectx, cancel := context.WithTimeout(ctx, 10*time.Second)
		vec, err := p.Embedder.Embed(ectx, query)
		cancel()
		if lit := mcpproxy.FormatPGVector(vec); err == nil && lit != "" {
			near, err = p.hits(ctx, `SELECT p.document_id, p.n, p.source_id, d.name, d.title, d.url, p.heading, p.body
				FROM (SELECT document_id, n, source_id, heading, body, embedding <=> $2::vector AS distance FROM knowledge_passages
					WHERE source_id = ANY($1) AND embedding IS NOT NULL ORDER BY distance LIMIT $3) p
				JOIN knowledge_documents d ON d.id = p.document_id WHERE p.distance < $4 ORDER BY p.distance, p.document_id, p.n`, sources, lit, candidates/4, farthest)
			if err != nil {
				return nil, err
			}
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		} else {
			log.Printf("knowledge: a search goes by words only: %v", err)
		}
	}
	return merge(limit, words[:min(len(words), candidates/4)], near), nil
}

func (p *Postgres) hits(ctx context.Context, query string, args ...any) ([]Hit, error) {
	rows, err := p.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Hit
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.DocumentID, &h.n, &h.SourceID, &h.Name, &h.Title, &h.URL, &h.Heading, &h.Text); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return slices.Clip(out), rows.Err()
}
