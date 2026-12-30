package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/kimayatech/yaaf/runtime/workspace"
)

// maxSnapshotBytes bounds one thread's compressed files. Threads that need more need S3.
const maxSnapshotBytes = 100 << 20

// SnapshotStore keeps workspace snapshots in Postgres, so instances that share the
// database share threads' files.
type SnapshotStore struct{ DB *sql.DB }

var _ workspace.ObjectStore = SnapshotStore{}

func (s SnapshotStore) PutObject(ctx context.Context, key string, data []byte) (string, error) {
	if err := checkSnapshotSize(int64(len(data))); err != nil {
		return "", err
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO workspace_snapshots (key, data, updated_at) VALUES ($1, $2, NOW())
		ON CONFLICT (key) DO UPDATE SET data = EXCLUDED.data, updated_at = NOW()`, key, data)
	return "postgres://workspace_snapshots/" + key, err
}

// PutFile looks at the size first, so that too many files don't fill the memory.
func (s SnapshotStore) PutFile(ctx context.Context, key, file, _ string) (string, error) {
	fi, err := os.Stat(file)
	if err != nil {
		return "", err
	}
	if err := checkSnapshotSize(fi.Size()); err != nil {
		return "", err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return s.PutObject(ctx, key, data)
}

func (s SnapshotStore) OpenObject(ctx context.Context, key string) (io.ReadCloser, error) {
	data, err := s.GetObject(ctx, key)
	return io.NopCloser(bytes.NewReader(data)), err
}

func checkSnapshotSize(n int64) error {
	if n > maxSnapshotBytes {
		return fmt.Errorf("the thread's files are %d MB compressed and Postgres holds at most %d MB: configure an S3 bucket", n>>20, maxSnapshotBytes>>20)
	}
	return nil
}

func (s SnapshotStore) GetObject(ctx context.Context, key string) ([]byte, error) {
	var data []byte
	err := s.DB.QueryRowContext(ctx, `SELECT data FROM workspace_snapshots WHERE key = $1`, key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("snapshot %s: %w", key, os.ErrNotExist)
	}
	return data, err
}

func (s SnapshotStore) DeleteObject(ctx context.Context, key string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM workspace_snapshots WHERE key = $1`, key)
	return err
}

// ObjectHash returns the SHA-256 of an object, in hex, without loading it.
func (s SnapshotStore) ObjectHash(ctx context.Context, key string) (string, error) {
	var hash string
	err := s.DB.QueryRowContext(ctx, `SELECT encode(sha256(data), 'hex') FROM workspace_snapshots WHERE key = $1`, key).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("snapshot %s: %w", key, os.ErrNotExist)
	}
	return hash, err
}
