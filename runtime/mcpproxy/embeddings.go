package mcpproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// EmbeddingDim matches the vector(1536) column in control-plane/store/migrations/001_init.sql.
const EmbeddingDim = 1536

// Embedder generates fixed-dimension vector embeddings for semantic memory search.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
}

// LocalHashEmbedder produces deterministic, normalized 1536-dim word + character-trigram
// feature vectors with zero external dependencies. It powers offline/local semantic
// similarity and acts as a reliable fallback when no remote embedding model is configured.
type LocalHashEmbedder struct {
	Dim int
}

func (e LocalHashEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	dim := e.Dim
	if dim <= 0 {
		dim = EmbeddingDim
	}
	vec := make([]float32, dim)
	tokens := tokenizeForEmbedding(text)
	if len(tokens) == 0 {
		return vec, nil
	}
	addFeature := func(feat string, weight float64) {
		h := fnv.New64a()
		_, _ = h.Write([]byte(feat))
		sum := h.Sum64()
		idx := int(sum % uint64(dim))
		sign := 1.0
		if (sum>>63)&1 == 1 {
			sign = -1.0
		}
		vec[idx] += float32(sign * weight)
	}
	for i, tok := range tokens {
		addFeature("w:"+tok, 2.0)
		// Stem prefix helps match morphological variants (deploy/deploying/deployment).
		if len(tok) >= 5 {
			addFeature("p:"+tok[:5], 1.2)
		}
		// Character trigrams capture fuzzy semantic overlap.
		padded := "^" + tok + "$"
		for j := 0; j+3 <= len(padded); j++ {
			addFeature("g:"+padded[j:j+3], 0.5)
		}
		// Word bigrams capture phrase context.
		if i+1 < len(tokens) {
			addFeature("b:"+tok+"_"+tokens[i+1], 1.0)
		}
	}
	normalizeVector(vec)
	return vec, nil
}

// OpenAIEmbedder calls an OpenAI-compatible /v1/embeddings endpoint (e.g. text-embedding-3-small).
type OpenAIEmbedder struct {
	BaseURL    string
	APIKey     string
	Model      string
	HTTPClient *http.Client
}

func (e *OpenAIEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	all, err := e.EmbedAll(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return all[0], nil
}

// EmbeddingsStatus is the HTTP status with which the service refused a request.
type EmbeddingsStatus int

func (s EmbeddingsStatus) Error() string { return fmt.Sprintf("embeddings HTTP %d", int(s)) }

// EmbedAll embeds several texts with one request.
func (e *OpenAIEmbedder) EmbedAll(ctx context.Context, texts []string) ([][]float32, error) {
	base := strings.TrimRight(e.BaseURL, "/")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	model := e.Model
	if model == "" {
		model = "text-embedding-3-small"
	}
	var input any = texts
	if len(texts) == 1 {
		input = texts[0]
	}
	body, _ := json.Marshal(map[string]any{
		"model": model,
		"input": input,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.APIKey)
	}
	cl := e.HTTPClient
	if cl == nil {
		cl = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, EmbeddingsStatus(resp.StatusCode)
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	vecs := make([][]float32, len(texts))
	for _, d := range out.Data {
		if d.Index >= 0 && d.Index < len(vecs) && len(d.Embedding) > 0 {
			normalizeVector(d.Embedding)
			vecs[d.Index] = d.Embedding
		}
	}
	for _, v := range vecs {
		if v == nil {
			return nil, fmt.Errorf("empty embedding response")
		}
	}
	return vecs, nil
}

// DefaultEmbedder returns an OpenAIEmbedder when YAAF_EMBEDDING_URL or YAAF_EMBEDDING_API_KEY
// is configured, falling back to LocalHashEmbedder for zero-dependency semantic search.
func DefaultEmbedder() Embedder {
	url := strings.TrimSpace(os.Getenv("YAAF_EMBEDDING_URL"))
	key := strings.TrimSpace(os.Getenv("YAAF_EMBEDDING_API_KEY"))
	if url != "" || key != "" {
		return &OpenAIEmbedder{
			BaseURL: url,
			APIKey:  key,
			Model:   strings.TrimSpace(os.Getenv("YAAF_EMBEDDING_MODEL")),
		}
	}
	return LocalHashEmbedder{Dim: EmbeddingDim}
}

// CosineSimilarity computes cosine similarity in [-1, 1] between two vectors.
func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		fa, fb := float64(a[i]), float64(b[i])
		dot += fa * fb
		na += fa * fa
		nb += fb * fb
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// FormatPGVector renders a float32 slice into PostgreSQL pgvector literal syntax: "[0.1,0.2,...]".
// It returns "" unless v has EmbeddingDim values: the column is vector(1536),
// and any other size would make the insert or query fail. Callers then fall
// back to storing no embedding and to keyword search.
func FormatPGVector(v []float32) string {
	if len(v) != EmbeddingDim {
		return ""
	}
	var b strings.Builder
	b.Grow(len(v) * 8)
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'f', 6, 32))
	}
	b.WriteByte(']')
	return b.String()
}

func normalizeVector(v []float32) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
}

func tokenizeForEmbedding(text string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tok := cur.String()
			if len(tok) > 1 {
				tokens = append(tokens, tok)
			}
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}
