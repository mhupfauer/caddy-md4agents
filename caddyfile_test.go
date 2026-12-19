package md4agents

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
)

func TestUnmarshalCaddyfile(t *testing.T) {
	input := `markdown_for_agents /srv/site {
		root            /srv/site
		cache_dir       /var/cache/md
		url_suffix      .md
		query_param     format
		cache_size      8192
		cache_ttl       2h
		max_body_bytes  10485760
		pregenerate
		main_selector   article
		strip_tags      nav footer aside
		strip_selectors .ad "#cookie"
	}`

	d := caddyfile.NewTestDispenser(input)
	var m MarkdownForAgents
	if err := m.UnmarshalCaddyfile(d); err != nil {
		t.Fatal(err)
	}

	if m.Root != "/srv/site" {
		t.Errorf("Root = %q", m.Root)
	}
	if m.CacheDir != "/var/cache/md" {
		t.Errorf("CacheDir = %q", m.CacheDir)
	}
	if m.URLSuffix != ".md" {
		t.Errorf("URLSuffix = %q", m.URLSuffix)
	}
	if m.QueryParam != "format" {
		t.Errorf("QueryParam = %q", m.QueryParam)
	}
	if m.CacheSize != 8192 {
		t.Errorf("CacheSize = %d", m.CacheSize)
	}
	if time.Duration(m.CacheTTL) != 2*time.Hour {
		t.Errorf("CacheTTL = %v", time.Duration(m.CacheTTL))
	}
	if m.MaxBodyBytes != 10485760 {
		t.Errorf("MaxBodyBytes = %d", m.MaxBodyBytes)
	}
	if !m.Pregenerate {
		t.Error("Pregenerate should be true")
	}
	if m.MainSelector != "article" {
		t.Errorf("MainSelector = %q", m.MainSelector)
	}
	if len(m.StripTags) != 3 || m.StripTags[0] != "nav" {
		t.Errorf("StripTags = %v", m.StripTags)
	}
	if len(m.StripSelectors) != 2 || m.StripSelectors[1] != "#cookie" {
		t.Errorf("StripSelectors = %v", m.StripSelectors)
	}
}

func TestUnmarshalCaddyfileMinimal(t *testing.T) {
	d := caddyfile.NewTestDispenser(`markdown_for_agents`)
	var m MarkdownForAgents
	if err := m.UnmarshalCaddyfile(d); err != nil {
		t.Fatal(err)
	}
	if m.Root != "" {
		t.Errorf("Root should be empty, got %q", m.Root)
	}
}

func TestUnmarshalCaddyfileUnknownDirective(t *testing.T) {
	d := caddyfile.NewTestDispenser(`markdown_for_agents { nonsense }`)
	var m MarkdownForAgents
	if err := m.UnmarshalCaddyfile(d); err == nil {
		t.Error("expected error for unknown subdirective")
	}
}

// provisionFromCaddyfile parses a markdown_for_agents block and runs the
// real Provision, the way Caddy does when it loads a config.
func provisionFromCaddyfile(t *testing.T, input string) *MarkdownForAgents {
	t.Helper()
	var m MarkdownForAgents
	if err := m.UnmarshalCaddyfile(caddyfile.NewTestDispenser(input)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	t.Cleanup(cancel)
	if err := m.Provision(ctx); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	t.Cleanup(func() { _ = m.Cleanup() })
	return &m
}

// noFallThrough fails the test if the static path hands the request to the
// next handler instead of serving it.
func noFallThrough(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request %s fell through to the next handler", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})
}

// A relative root (and cache_dir) is resolved against Caddy's working
// directory. It used to stay relative after EvalSymlinks, so every file
// failed the containment check and the static path silently fell through.
func TestProvisionRelativeRootAndCacheDir(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "site", "docs", "page.html"),
		"<html><body><main><h1>Relative root</h1><p>served</p></main></body></html>")
	t.Chdir(dir)

	m := provisionFromCaddyfile(t, `markdown_for_agents {
		root      site
		cache_dir cache
	}`)
	for name, p := range map[string]string{
		"Root": m.Root, "CacheDir": m.CacheDir,
		"rootResolved": m.rootResolved, "cacheResolved": m.cacheResolved,
	} {
		if !filepath.IsAbs(p) {
			t.Errorf("%s = %q, want an absolute path", name, p)
		}
	}

	rec := serve(t, m, noFallThrough(t), httptest.NewRequest("GET", "/docs/page.md", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "# Relative root") {
		t.Fatalf("got %d %q, want 200 with the converted page", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "cache", "docs", "page.html.md")); err != nil {
		t.Errorf("sidecar not written under the relative cache_dir: %v", err)
	}
}

// The default cache_dir is derived from the absolute root, so "./site" and
// "/abs/site" share one cache instead of the relative spelling getting its own.
func TestProvisionRelativeRootDefaultCacheDir(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "site", "page.html"), "<html><body><h1>Default cache</h1></body></html>")
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Chdir(dir)

	m := provisionFromCaddyfile(t, `markdown_for_agents {
		root ./site
	}`)
	absRoot := filepath.Join(dir, "site")
	if want := filepath.Join(caddy.AppDataDir(), "md4agents", safeDirSegment(absRoot)); m.CacheDir != want {
		t.Errorf("CacheDir = %q, want %q", m.CacheDir, want)
	}
	rec := serve(t, m, noFallThrough(t), httptest.NewRequest("GET", "/page.md", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "# Default cache") {
		t.Fatalf("got %d %q, want 200 with the converted page", rec.Code, rec.Body.String())
	}
}
