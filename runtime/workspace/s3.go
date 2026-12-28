package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/runtime/sigv4"
)

// ObjectStore abstracts workspace snapshot & artifact storage (Local Disk, S3, GCS, MinIO).
// GetObject wraps os.ErrNotExist when there is no such object.
type ObjectStore interface {
	PutObject(ctx context.Context, key string, data []byte) (ref string, err error)
	GetObject(ctx context.Context, key string) ([]byte, error)
	// DeleteObject removes an object. A missing one is not an error.
	DeleteObject(ctx context.Context, key string) error
}

// LocalObjectStore persists snapshots on the local filesystem (default for dev/CI).
type LocalObjectStore struct {
	rootDir string
}

func NewLocalObjectStore(rootDir string) (*LocalObjectStore, error) {
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return nil, err
	}
	return &LocalObjectStore{rootDir: rootDir}, nil
}

func (l *LocalObjectStore) PutObject(_ context.Context, key string, data []byte) (string, error) {
	full := filepath.Join(l.rootDir, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		return "", err
	}
	return full, nil
}

func (l *LocalObjectStore) GetObject(_ context.Context, key string) ([]byte, error) {
	full := filepath.Join(l.rootDir, filepath.FromSlash(key))
	return os.ReadFile(full)
}

func (l *LocalObjectStore) DeleteObject(_ context.Context, key string) error {
	err := os.Remove(filepath.Join(l.rootDir, filepath.FromSlash(key)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// S3Config configures an S3-compatible object store (AWS S3, GCS S3-interop, or MinIO).
type S3Config struct {
	Endpoint  string // e.g. "http://127.0.0.1:9000" or "https://s3.us-east-1.amazonaws.com"
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
}

// S3ObjectStore uploads & downloads workspace snapshots over HTTP signed with AWS SigV4.
type S3ObjectStore struct {
	cfg        S3Config
	httpClient *http.Client
}

func NewS3ObjectStore(cfg S3Config) *S3ObjectStore {
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	return &S3ObjectStore{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: 60 * time.Second},
	}
}

func (s *S3ObjectStore) objectURL(key string) string {
	return fmt.Sprintf("%s/%s/%s", strings.TrimRight(s.cfg.Endpoint, "/"), s.cfg.Bucket, strings.TrimLeft(key, "/"))
}

func (s *S3ObjectStore) PutObject(ctx context.Context, key string, data []byte) (string, error) {
	u := s.objectURL(key)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/gzip")
	if s.cfg.AccessKey != "" {
		sigv4.SignRequest(req, data, s.cfg.Region, "s3", s.cfg.AccessKey, s.cfg.SecretKey, "", time.Now().UTC())
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("s3 PUT %s returned %d: %s", key, resp.StatusCode, string(body))
	}
	return "s3://" + s.cfg.Bucket + "/" + strings.TrimLeft(key, "/"), nil
}

func (s *S3ObjectStore) GetObject(ctx context.Context, key string) ([]byte, error) {
	u := s.objectURL(key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if s.cfg.AccessKey != "" {
		sigv4.SignRequest(req, nil, s.cfg.Region, "s3", s.cfg.AccessKey, s.cfg.SecretKey, "", time.Now().UTC())
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// AWS answers 403 for a missing object when the key may not list the bucket. Keys
	// that can't read at all can't be told apart, so say that it looks like this.
	if resp.StatusCode == http.StatusForbidden {
		log.Printf("s3 GET %s returned 403: treating it as missing. If it exists, the credentials lack s3:GetObject", key)
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("s3 GET %s: %w", key, os.ErrNotExist)
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("s3 GET %s returned %d", key, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// DeleteObject removes an object. In a bucket with versioning, S3 keeps the old versions
// until the bucket's lifecycle rules remove them.
func (s *S3ObjectStore) DeleteObject(ctx context.Context, key string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.objectURL(key), nil)
	if err != nil {
		return err
	}
	if s.cfg.AccessKey != "" {
		sigv4.SignRequest(req, nil, s.cfg.Region, "s3", s.cfg.AccessKey, s.cfg.SecretKey, "", time.Now().UTC())
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		if resp.StatusCode == http.StatusNotFound && !strings.Contains(string(body), "NoSuchBucket") {
			return nil // it is gone already
		}
		return fmt.Errorf("s3 DELETE %s returned %d: %s", key, resp.StatusCode, body)
	}
	return nil
}
