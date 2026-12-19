package md4agents

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.uber.org/zap"
)

func newJanitorFixture(t *testing.T) (m *MarkdownForAgents, root, cacheDir string) {
	t.Helper()
	root, cacheDir = t.TempDir(), t.TempDir()
	m = &MarkdownForAgents{Root: root, CacheDir: cacheDir, rootResolved: root, cacheResolved: cacheDir}
	m.log = zap.NewNop()
	return m, root, cacheDir
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestJanitorRemovesOnlyOrphans(t *testing.T) {
	m, root, cacheDir := newJanitorFixture(t)
	mustWrite(t, filepath.Join(root, "a.html"), "<p>a</p>")
	mustWrite(t, filepath.Join(root, "sub", "b.html"), "<p>b</p>")
	keep := []string{
		filepath.Join(cacheDir, "a.html.md"),
		filepath.Join(cacheDir, "sub", "b.html.md"),
		filepath.Join(cacheDir, "notes.txt"), // not a sidecar
	}
	gone := []string{
		filepath.Join(cacheDir, "deleted.html.md"),
		filepath.Join(cacheDir, "sub", "deleted.html.md"),
	}
	for _, p := range append(append([]string{}, keep...), gone...) {
		mustWrite(t, p, "x")
	}

	newJanitor(m, time.Hour).sweep(context.Background())

	for _, p := range keep {
		if !exists(p) {
			t.Errorf("removed live file %s", p)
		}
	}
	for _, p := range gone {
		if exists(p) {
			t.Errorf("orphan %s survived", p)
		}
	}
}

// If root can't be opened (deleted, or mid-deploy), every sidecar would
// look like an orphan; the sweep must back off instead.
func TestJanitorSkipsSweepWhenRootMissing(t *testing.T) {
	m, root, cacheDir := newJanitorFixture(t)
	sidecar := filepath.Join(cacheDir, "a.html.md")
	mustWrite(t, sidecar, "x")
	m.rootResolved = filepath.Join(root, "does-not-exist")

	newJanitor(m, time.Hour).sweep(context.Background())

	if !exists(sidecar) {
		t.Fatal("sidecar deleted while root was unavailable")
	}
}

func TestJanitorStaysInsideCacheDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on windows")
	}
	m, _, cacheDir := newJanitorFixture(t)
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.html.md")
	mustWrite(t, victim, "not ours")
	if err := os.Symlink(outside, filepath.Join(cacheDir, "link")); err != nil {
		t.Fatal(err)
	}

	newJanitor(m, time.Hour).sweep(context.Background())

	if !exists(victim) {
		t.Fatal("janitor deleted a file outside cache_dir through a symlink")
	}
}
