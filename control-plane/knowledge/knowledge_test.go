package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

func TestPassages(t *testing.T) {
	text := "Intro.\n\n# Refunds\n\n## Damaged goods\nWithin 40 days.\n\n```\n# not a heading\n```\n## Other\nNo.\n# Contact\nMail us."
	got := passages(Document{Title: "Shop help", Text: text})
	want := []passage{
		{"Shop help", "Intro."},
		{"Shop help > Refunds > Damaged goods", "Within 40 days.\n\n```\n# not a heading\n```"},
		{"Shop help > Refunds > Other", "No."},
		{"Shop help > Contact", "Mail us."},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%q", got)
	}
	for name, long := range map[string]string{
		"no lines": strings.Repeat("ähm. ", 3000), "no spaces": strings.Repeat("ä", 9001), "paragraphs": strings.Repeat("One two three.\n\n", 1000), "a fence": "```\n" + strings.Repeat("x y\n", 3000),
	} {
		total := 0
		for _, p := range passages(Document{Title: "t", Text: long}) {
			if len(p.text) > passageMost || !utf8.ValidString(p.text) {
				t.Errorf("%s: a passage of %d bytes", name, len(p.text))
			}
			total += len(strings.Join(strings.Fields(p.text), ""))
		}
		if all := len(strings.Join(strings.Fields(long), "")); total != all {
			t.Errorf("%s: %d of %d", name, total, all)
		}
	}
	for _, c := range []struct{ name, text, want string }{
		{"a.md", "# Only", "[{Only Only}]"},
		{"a.md", "# \n", "[{Only #}]"},
		{"a.md", "# FAQ\n## Gift cards are never refundable\n## Shipping\nThree days.\n### Express\n# End",
			"[{Only > FAQ > Gift cards are never refundable Gift cards are never refundable} {Only > FAQ > Shipping Three days.} {Only > FAQ > Shipping > Express Express} {Only > End End}]"},
		{"a.yaml", "# One\n# Two\na: 1\n# Three", "[{Only # One\n# Two\na: 1\n# Three}]"},
		{"https://example.com/a.txt", "# One\nText", "[{Only > One Text}]"},
		{"Release notes 1.2", "# One\nText", "[{Only > One Text}]"},
	} {
		if got := passages(Document{Name: c.name, Title: "Only", Text: c.text}); fmt.Sprint(got) != c.want {
			t.Errorf("%q: %v", c.text, got)
		}
	}
	long := strings.Repeat("long ", 50)
	if got := passages(Document{Title: "Only", Text: "# " + long}); len(got) != 1 || !strings.Contains(got[0].text, strings.TrimSpace(long)) {
		t.Errorf("%q", got)
	}
}

func TestNewDocument(t *testing.T) {
	src := Source{ID: "src_1", TenantID: "acme"}
	d, err := NewDocument(src, "guides/refunds.md", "", "", "Hi\x00\n# Money  back #\nText", time.Now())
	if err != nil || d.Title != "Money back" || strings.Contains(d.Text, "\x00") || d.ID != DocumentID("src_1", "guides/refunds.md") {
		t.Errorf("%+v %v", d, err)
	}
	if d, _ := NewDocument(src, "a.pdf", "T\x00i\xfft\nle", "", "Text", time.Now()); d.Title != "T it le" {
		t.Errorf("%q", d.Title)
	}
	if d, _ := NewDocument(src, "guides/refunds.txt", "", "", "Text", time.Now()); d.Title != "refunds.txt" {
		t.Errorf("%q", d.Title)
	}
	for _, c := range [][2]string{{"", "x"}, {"a\nb", "x"}, {"caf\xe9.md", "x"}, {"a", " "}, {"a", strings.Repeat("a", MaxText+1)}} {
		if _, err := NewDocument(src, c[0], "", "", c[1], time.Now()); err == nil {
			t.Errorf("%.20q %.20q is fine", c[0], c[1])
		}
	}
}

func indexes(t *testing.T) map[string]Index {
	dir := t.TempDir()
	local, err := NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Index{"local": local}
	server := os.Getenv("YAAF_TEST_DATABASE_URL")
	if server == "" {
		return out
	}
	admin, err := sql.Open("pgx", server)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("yaaf_knowledge_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", strings.Replace(server, "/postgres?", "/"+name+"?", 1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = admin.Exec("DROP DATABASE " + name)
		_ = admin.Close()
	})
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	out["postgres"] = &Postgres{DB: db}
	return out
}

func TestIndexes(t *testing.T) {
	ctx := context.Background()
	for kind, x := range indexes(t) {
		t.Run(kind, func(t *testing.T) {
			put := func(tenant, source, name, text string) Document {
				t.Helper()
				d, err := NewDocument(Source{ID: source, TenantID: tenant}, name, "", "https://example.com/"+name, text, time.Now().UTC())
				if err != nil {
					t.Fatal(err)
				}
				if err := x.Put(ctx, d); err != nil {
					t.Fatal(err)
				}
				return d
			}
			// Postgres refuses such a title.
			odd, err := NewDocument(Source{ID: "odd", TenantID: "odd"}, "a.pdf", "T\x00i\xfftle", "", "Text", time.Now().UTC())
			if err == nil {
				err = x.Put(ctx, odd)
			}
			if err != nil {
				t.Error(err)
			}
			find := func(query string, sources ...string) string {
				t.Helper()
				hits, err := x.Search(ctx, sources, query, 3)
				if err != nil {
					t.Fatalf("%q: %v", query, err)
				}
				var names []string
				for _, h := range hits {
					names = append(names, h.Name)
				}
				return strings.Join(names, " ")
			}
			refunds := put("acme", "a", "refunds.md", "# Refunds\nDamaged goods are refunded within 40 days. Write to help@shop.example.com.")
			put("acme", "a", "shipping.md", "# Shipping\nThe parcels take three days. The order number begins with KX-2041.")
			put("acme", "a", "de.md", "# Versand\nPakete nach Österreich dauern länger.")
			put("acme", "a", "hi.md", "# भुगतान\nवापसी चालीस दिनों में होती है।")
			put("acme", "b", "secret.md", "# Refunds\nThis account gets refunds after 90 days.")
			put("other", "c", "theirs.md", "# Refunds\nRefunds for others.")

			for _, c := range []struct{ query, source, want string }{
				{"How do I get a refund for what was damaged?", "a", "refunds.md"},
				{"kx 2041", "a", "shipping.md"},
				{"example", "a", "refunds.md"},
				{"österreich", "a", "de.md"},
				{"वापसी", "a", "hi.md"},
				{"refund", "b", "secret.md"},
				{"the of and", "a", ""},
				{"'); DROP TABLE x | & ! <-> :*", "a", ""},
				{"zebra", "a", ""},
				{"", "a", ""},
			} {
				if got := find(c.query, c.source); got != c.want {
					t.Errorf("%q in %s: %q", c.query, c.source, got)
				}
			}
			if got := find("refund"); got != "" {
				t.Errorf("without a source: %q", got)
			}
			if got := find("refunds", "a", "b"); !strings.Contains(got, "secret.md") || !strings.Contains(got, "refunds.md") {
				t.Errorf("in both: %q", got)
			}

			put("acme", "a", "refunds.md", "# Money back\nAsk the zebra.")
			if find("damaged", "a") != "" || find("zebra", "a") != "refunds.md" {
				t.Error("the old text is still there")
			}
			got, err := x.Get(ctx, refunds.ID)
			if err != nil || got.Title != "Money back" || !strings.Contains(got.Text, "zebra") || got.Hash == "" || got.Hash == refunds.Hash {
				t.Errorf("%+v %v", got, err)
			}
			if l, ok := x.(*Local); ok { // after a restart
				again, err := NewLocal(l.dir)
				if err != nil {
					t.Fatal(err)
				}
				if back, err := again.Get(ctx, refunds.ID); err != nil || back.Hash != got.Hash {
					t.Errorf("%+v %v", back, err)
				}
				if hits, _ := again.Search(ctx, []string{"a"}, "zebra", 3); len(hits) != 1 {
					t.Error("nothing found after a restart")
				}
			}
			docs, err := x.List(ctx, "a", "hi.md", 1)
			if err != nil || len(docs) != 1 || docs[0].Name != "refunds.md" || docs[0].Text != "" {
				t.Errorf("%+v %v", docs, err)
			}
			if n, bytes, err := x.Usage(ctx, "acme"); err != nil || n != 5 || bytes < 100 {
				t.Errorf("%d %d %v", n, bytes, err)
			}
			if err := x.Delete(ctx, refunds.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := x.Get(ctx, refunds.ID); !errors.Is(err, ErrNotFound) || find("zebra", "a") != "" {
				t.Errorf("deleted: %v", err)
			}
			if n, err := x.Counts(ctx, []string{"a", "b"}); err != nil || n["a"] != 3 || n["b"] != 1 {
				t.Errorf("%v %v", n, err)
			}
			if err := errors.Join(x.DeleteSource(ctx, "b"), x.DeleteTenant(ctx, "other")); err != nil {
				t.Fatal(err)
			}
			if find("refunds", "b", "c") != "" || find("parcel", "a") != "shipping.md" {
				t.Error("deleting a source and a workspace")
			}
		})
	}
}

// With an embedding service, a search finds what has other words.
func TestMeaning(t *testing.T) {
	x, _ := indexes(t)["postgres"].(*Postgres)
	if x == nil {
		t.Skip("set YAAF_TEST_DATABASE_URL")
	}
	defer func(old []time.Duration) { embedWaits = old }(embedWaits)
	embedWaits = []time.Duration{time.Millisecond, time.Millisecond}
	down, calls, fails := false, 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls++; down && fails > 0 {
			if fails--; fails == 0 {
				down = false
			}
			w.WriteHeader(429)
			return
		}
		if down {
			w.WriteHeader(500)
			return
		}
		var in struct {
			Input any `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		texts, ok := in.Input.([]any)
		if !ok {
			texts = []any{in.Input}
		}
		var data []map[string]any
		for i := len(texts) - 1; i >= 0; i-- { // in no order
			if strings.Contains(texts[i].(string), "too long") {
				w.WriteHeader(400)
				return
			}
			v := make([]float32, mcpproxy.EmbeddingDim)
			v[2] = 0.1
			if s := strings.ToLower(texts[i].(string)); strings.Contains(s, "money") || strings.Contains(s, "refund") {
				v[0] = 1
			} else {
				v[1] = 1
			}
			data = append(data, map[string]any{"index": i, "embedding": v})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()
	x.Embedder = &mcpproxy.OpenAIEmbedder{BaseURL: srv.URL}
	ctx := context.Background()
	for name, text := range map[string]string{"a.md": "Refunds come in 40 days.", "b.md": "Parcels take three days."} {
		d, _ := NewDocument(Source{ID: "s", TenantID: "acme"}, name, "", "", text, time.Now())
		if err := x.Put(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if hits, err := x.Search(ctx, []string{"s"}, "Where is my money?", 5); err != nil || len(hits) != 1 || hits[0].Name != "a.md" {
		t.Errorf("%+v %v", hits, err)
	}
	if hits, err := x.Search(ctx, []string{"other"}, "Where is my money?", 5); err != nil || len(hits) != 0 {
		t.Errorf("%+v %v", hits, err)
	}
	down = true
	d, _ := NewDocument(Source{ID: "s", TenantID: "acme"}, "c.md", "", "", "Zebras are striped.", time.Now())
	if err := x.Put(ctx, d); err != nil {
		t.Fatal(err)
	}
	if hits, err := x.Search(ctx, []string{"s"}, "zebra", 5); err != nil || len(hits) != 1 {
		t.Errorf("while the service is down: %+v %v", hits, err)
	}

	// The document has no hash until it was saved whole, so the same upload saves it again.
	hash := func() string {
		t.Helper()
		got, err := x.Get(ctx, d.ID)
		list, err2 := x.List(ctx, "s", "b.md", 5)
		if err != nil || err2 != nil || len(list) != 1 || list[0].Hash != got.Hash {
			t.Fatal(got.Hash, list, err, err2)
		}
		return got.Hash
	}
	asked := calls
	if err := x.Put(ctx, d); err != nil || calls != asked || hash() != "" {
		t.Errorf("right after it failed: %d calls, %q %v", calls-asked, hash(), err)
	}
	x.down = time.Time{}
	fails = 2 // and then it answers
	if got, err := x.Get(ctx, d.ID); err != nil || !got.WordsOnly {
		t.Errorf("%+v %v", got, err)
	}
	if err := x.Put(ctx, d); err != nil || hash() != d.Hash {
		t.Errorf("%q %v", hash(), err)
	}
	if got, err := x.Get(ctx, d.ID); err != nil || got.WordsOnly {
		t.Errorf("%+v %v", got, err)
	}

	// A text that the service refuses doesn't stop others.
	refuse := d
	refuse.Text = "too long for it"
	if err := x.Put(ctx, refuse); err != nil || hash() != "" || !x.down.IsZero() {
		t.Errorf("%q %v %v", hash(), x.down, err)
	}
	if err := x.Put(ctx, d); err != nil || hash() != d.Hash {
		t.Errorf("after another was refused: %q %v", hash(), err)
	}
}
