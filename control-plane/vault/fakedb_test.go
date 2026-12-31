package vault

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"time"
)

// fakeDB is a tiny in-memory stand-in for the workspace_secrets table, with
// switchable failures, so the vault's Postgres paths can be tested without a
// server.
type fakeDB struct {
	mu        sync.Mutex
	rows      map[string]fakeRow
	failExec  bool
	failQuery bool
}

type fakeRow struct {
	ct   []byte
	desc string
	ts   time.Time
}

func newFakeDB() (*fakeDB, *sql.DB) {
	f := &fakeDB{rows: map[string]fakeRow{}}
	return f, sql.OpenDB(f)
}

func (f *fakeDB) set(fn func()) { f.mu.Lock(); fn(); f.mu.Unlock() }

func (f *fakeDB) Connect(context.Context) (driver.Conn, error) { return fakeConn{f}, nil }
func (f *fakeDB) Driver() driver.Driver                        { return nil }

type fakeConn struct{ f *fakeDB }

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("prepare unsupported") }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("tx unsupported") }

func (c fakeConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	f := c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failExec {
		return nil, errors.New("connection refused")
	}
	name := args[0].Value.(string)
	switch {
	case strings.HasPrefix(q, "INSERT INTO workspace_secrets"):
		if _, exists := f.rows[name]; exists && strings.Contains(q, "DO NOTHING") {
			return driver.RowsAffected(0), nil
		}
		f.rows[name] = fakeRow{ct: args[1].Value.([]byte), desc: args[2].Value.(string), ts: args[3].Value.(time.Time)}
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "UPDATE workspace_secrets"):
		r, ok := f.rows[name]
		if !ok {
			return driver.RowsAffected(0), nil
		}
		r.ct, r.ts = args[1].Value.([]byte), args[2].Value.(time.Time)
		f.rows[name] = r
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "DELETE FROM workspace_secrets"):
		if _, ok := f.rows[name]; !ok {
			return driver.RowsAffected(0), nil
		}
		delete(f.rows, name)
		return driver.RowsAffected(1), nil
	}
	return nil, errors.New("unexpected exec: " + q)
}

func (c fakeConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	f := c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failQuery {
		return nil, errors.New("connection refused")
	}
	if !strings.Contains(q, "FROM workspace_secrets") {
		return &fakeRows{}, nil // oauth_connections: empty
	}
	if strings.Contains(q, "WHERE name=$1") {
		out := &fakeRows{cols: []string{"ciphertext", "description", "updated_at"}}
		if r, ok := f.rows[args[0].Value.(string)]; ok {
			out.data = [][]driver.Value{{r.ct, r.desc, r.ts}}
		}
		return out, nil
	}
	out := &fakeRows{cols: []string{"name", "ciphertext", "description", "updated_at"}}
	for n, r := range f.rows {
		out.data = append(out.data, []driver.Value{n, r.ct, r.desc, r.ts})
	}
	return out, nil
}

type fakeRows struct {
	cols []string
	data [][]driver.Value
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if len(r.data) == 0 {
		return io.EOF
	}
	copy(dest, r.data[0])
	r.data = r.data[1:]
	return nil
}
