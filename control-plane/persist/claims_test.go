package persist

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
)

func TestCreateAndReplaceState(t *testing.T) {
	file, err := NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stores := map[string]enterprise.Persistence{"file": file, "memory": enterprise.NewMemoryPersistence()}
	if url := os.Getenv("YAAF_TEST_DATABASE_URL"); url != "" {
		db, err := sql.Open("pgx", url)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := store.AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		stores["postgres"] = &Postgres{DB: db}
	}
	for name, p := range stores {
		t.Run(name, func(t *testing.T) {
			c := p.(enterprise.StateCreator)
			id := fmt.Sprintf("claim-%d", time.Now().UnixNano())
			defer p.DeleteState("test", id)
			check := func(what string, want bool) func(bool, error) {
				return func(got bool, err error) {
					t.Helper()
					if err != nil || got != want {
						t.Fatalf("%s: %v %v, want %v", what, got, err, want)
					}
				}
			}
			check("replace nothing", false)(c.ReplaceState("test", id, []byte(`{"b":1,"a":2}`), []byte(`{"b":2}`)))
			check("create", true)(c.CreateState("test", id, []byte(`{"b":1,"a":2}`)))
			check("create again", false)(c.CreateState("test", id, []byte(`{"b":3}`)))
			seen, _, err := p.GetState("test", id)
			if err != nil {
				t.Fatal(err)
			}
			check("replace what was read", true)(c.ReplaceState("test", id, seen, []byte(`{"b":2}`)))
			check("replace it twice", false)(c.ReplaceState("test", id, seen, []byte(`{"b":4}`)))
			if raw, ok, _ := p.GetState("test", id); !ok || (string(raw) != `{"b":2}` && string(raw) != `{"b": 2}`) {
				t.Fatalf("now %s", raw)
			}
		})
	}
}
