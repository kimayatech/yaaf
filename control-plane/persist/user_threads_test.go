package persist

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// An upgrade finds the threads that agents started for each other, and an end user's
// list leaves them out and uses the index.
func TestPostgresUserThreads(t *testing.T) {
	server := os.Getenv("YAAF_TEST_DATABASE_URL")
	if server == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL")
	}
	admin, err := sql.Open("pgx", server)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("yaaf_user_threads_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec("DROP DATABASE " + name + " WITH (FORCE)") }()
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.AutoMigrate(db))
	st := store.NewPostgresStore(db)
	agent, err := st.CreateAgent(spec.AgentSpec{Metadata: spec.AgentMetadata{Name: "a"}, Runtime: spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "m"}})
	must(err)
	thread := func() string {
		tr, err := st.CreateThread(agent.ID, "ann")
		must(err)
		return tr.ID
	}
	first, delegated, last := thread(), thread(), thread()
	repos := []spec.Repository{{URL: "https://github.com/acme/shop", Push: []string{"yaaf/*"}}}
	with, err := st.CreateUserThread(agent.ID, store.EndUser{ID: "rae"}, false, repos...)
	must(err)
	if got, ok := st.GetThread(with.ID); !ok || !reflect.DeepEqual(got.Repositories, repos) {
		t.Errorf("a thread's repositories: %+v", got)
	}
	if got, ok := st.GetThread(first); !ok || got.Repositories != nil {
		t.Errorf("a thread without repositories: %+v", got)
	}
	st.AppendEvent(protocol.CanonicalEvent{ThreadID: first, Type: protocol.EventSubagentEvent, Payload: map[string]any{"childThreadId": delegated}})

	// Back to the schema before, then upgrade. Every start migrates again.
	_, err = db.Exec(`ALTER TABLE threads DROP COLUMN internal`)
	must(err)
	must(store.AutoMigrate(db))
	must(store.AutoMigrate(db))
	_, err = st.CreateInternalThread(agent.ID, "ann")
	must(err)
	_, err = st.CreateThread(agent.ID, "bob")
	must(err)

	got, err := st.ListUserThreads(store.EndUser{ID: "ann"}, "")
	must(err)
	if len(got) != 2 || got[0].ID != last || got[1].ID != first {
		t.Fatalf("ann's threads: %+v, want %s and %s", got, last, first)
	}
	if got, err := st.ListUserThreads(store.EndUser{ID: "ann"}, "agt_other"); err != nil || len(got) != 0 {
		t.Fatalf("on another agent: %v %v", got, err)
	}

	_, err = db.Exec(`INSERT INTO threads (id, agent_id, end_user_id) SELECT 'thr_many_' || i, $1, 'user_' || i FROM generate_series(1, 20000) i`, agent.ID)
	must(err)
	_, err = db.Exec(`ANALYZE threads`)
	must(err)
	rows, err := db.Query(`EXPLAIN SELECT id FROM threads WHERE end_user_id='ann' AND NOT internal ORDER BY updated_at DESC, id`)
	must(err)
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		must(rows.Scan(&line))
		plan = append(plan, line)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "idx_threads_user_updated") {
		t.Errorf("the list reads the whole table:\n%s", strings.Join(plan, "\n"))
	}

	must(db.Close())
	if _, err := st.ReadEvents(first, 0); err == nil {
		t.Error("a failed read of the events looks like an empty thread")
	}
}
