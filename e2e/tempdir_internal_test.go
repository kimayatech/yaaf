package e2e

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// dataDirPrefix names every directory tempDataDir makes in this test binary.
// The process id keeps the end-of-run sweep (TestMain, tempdir_internal_test.go)
// away from directories of other test processes running at the same time.
func dataDirPrefix() string { return fmt.Sprintf("yaaf-e2e-%d-", os.Getpid()) }

// Removal of a data dir is retried for up to dataDirRemoveBudget, because a
// background run may still be writing for a moment after the test ends.
const dataDirRemoveBudget = 5 * time.Second

// strictCleanup reports whether YAAF_E2E_STRICT_CLEANUP=1 is set (CI sets
// it): then a data dir that is still being written after its test ended fails
// the test, and one the final sweep can't remove fails the run, instead of
// only being logged.
func strictCleanup() bool { return os.Getenv("YAAF_E2E_STRICT_CLEANUP") == "1" }

// tempDataDir is t.TempDir for directories that background runs may still be
// writing to when the test ends. Removal tolerates late writes (it retries
// for a bounded time instead of failing the test the way t.TempDir's cleanup
// does), but if files keep appearing after that, it logs which ones: that
// means something the test started (a run, worker or goroutine) outlived it.
// Such a directory is removed again by the sweep in TestMain once every test
// has finished.
func tempDataDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", dataDirPrefix())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if left, attempts := removeDataDir(dir, dataDirRemoveBudget); len(left) > 0 {
			report := t.Logf
			if strictCleanup() {
				report = t.Errorf
			}
			report("tempDataDir: %s still has files after %d removal attempts over %s; something the test started is still writing after it ended (a background run, worker or goroutine that was not shut down). It is removed again after all tests. Remaining: %v",
				dir, attempts, dataDirRemoveBudget, left)
		}
	})
	return dir
}

// removeDataDir removes dir, retrying with backoff until it stays gone or the
// budget runs out. It returns up to 10 paths that were still there at the end
// (none on success) and how many attempts it made.
func removeDataDir(dir string, budget time.Duration) (left []string, attempts int) {
	deadline := time.Now().Add(budget)
	wait := 25 * time.Millisecond
	for {
		attempts++
		if err := os.RemoveAll(dir); err == nil {
			// Make sure a late writer didn't recreate it straight away.
			time.Sleep(20 * time.Millisecond)
			if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
				return nil, attempts
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(wait)
		if wait < 500*time.Millisecond {
			wait *= 2
		}
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return nil
		}
		if len(left) >= 10 {
			return fs.SkipAll
		}
		if !d.IsDir() {
			left = append(left, p)
		}
		return nil
	})
	if len(left) == 0 {
		left = []string{dir}
	}
	return left, attempts
}

// TestMain runs the e2e tests (both this package and e2e_test, which share
// one test binary) and then sweeps any data dir a test's cleanup could not
// remove, so no yaaf-e2e-* directories are left in the temp dir.
func TestMain(m *testing.M) {
	code := m.Run()
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), dataDirPrefix()+"*"))
	for _, dir := range matches {
		if left, attempts := removeDataDir(dir, dataDirRemoveBudget); len(left) > 0 {
			fmt.Fprintf(os.Stderr, "e2e: WARNING: could not remove %s after %d attempts; files are still being written after all tests finished (a leaked run, worker or goroutine): %v\n", dir, attempts, left)
			if strictCleanup() && code == 0 {
				fmt.Fprintln(os.Stderr, "e2e: FAIL: leaked temp dirs (YAAF_E2E_STRICT_CLEANUP=1)")
				code = 1
			}
		}
	}
	os.Exit(code)
}
