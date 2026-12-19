package md4agents

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"golang.org/x/net/html"
)

// Regression tests for the 2026-12-19 security validation findings.

const testPage = `<html><head><title>T</title></head><body><main><h1>Public Page</h1>` +
	`<p>First paragraph with enough filler text to span a few hundred bytes of markup.</p>` +
	`<p>Second paragraph with enough filler text to span a few hundred bytes of markup.</p>` +
	`<p>Third paragraph with enough filler text to span a few hundred bytes of markup.</p>` +
	`<p>THE-END-MARKER</p></main></body></html>`

// fakeUpstream behaves like a typical static origin: it honours Range and
// conditional requests via http.ServeContent and gzips the body when the
// client offers gzip. It records the headers of the last request it saw.
type fakeUpstream struct {
	mu   sync.Mutex
	seen []*http.Request
	// alwaysGzip / always206 make the origin ignore the request headers,
	// to exercise the response-side backstop.
	alwaysGzip bool
	always206  bool
}

func (u *fakeUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) error {
	u.mu.Lock()
	u.seen = append(u.seen, r.Clone(context.Background()))
	alwaysGzip, always206 := u.alwaysGzip, u.always206
	u.mu.Unlock()

	switch {
	case always206:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Range", "bytes 0-40/999")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(testPage[:41]))
	case alwaysGzip || strings.Contains(r.Header.Get("Accept-Encoding"), "gzip"):
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write([]byte(testPage))
		_ = zw.Close()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Vary", "Accept-Encoding")
		_, _ = w.Write(buf.Bytes())
	default:
		modTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		http.ServeContent(w, r, "page.html", modTime, strings.NewReader(testPage))
	}
	return nil
}

func (u *fakeUpstream) last() *http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.seen[len(u.seen)-1]
}

func newDynamicTestModule(t *testing.T) *MarkdownForAgents {
	t.Helper()
	m := newTestModule(t, t.TempDir())
	m.Root = ""
	return m
}

func serve(t *testing.T, m *MarkdownForAgents, next http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	err := m.ServeHTTP(rec, req, handlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		next.ServeHTTP(w, r)
		return nil
	}))
	if err != nil {
		t.Fatalf("ServeHTTP: %v", err)
	}
	return rec
}

type handlerFunc func(http.ResponseWriter, *http.Request) error

func (f handlerFunc) ServeHTTP(w http.ResponseWriter, r *http.Request) error { return f(w, r) }

// adapt wraps a fakeUpstream as an http.Handler for serve().
func adaptUpstream(u *fakeUpstream) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = u.ServeHTTP(w, r) })
}

// F1: a Range request must not get a byte slice of the page converted and
// cached under the canonical key.
func TestDynamicRangeDoesNotPoisonCache(t *testing.T) {
	m := newDynamicTestModule(t)
	up := &fakeUpstream{}

	attack := httptest.NewRequest(http.MethodGet, "/page.md", nil)
	attack.Header.Set("Range", "bytes=0-60")
	attack.Header.Set("If-Range", `"whatever"`)
	rec := serve(t, m, adaptUpstream(up), attack)
	if got := up.last().Header.Get("Range"); got != "" {
		t.Fatalf("Range forwarded upstream: %q", got)
	}
	if got := up.last().Header.Get("If-Range"); got != "" {
		t.Fatalf("If-Range forwarded upstream: %q", got)
	}
	if !strings.Contains(rec.Body.String(), "THE-END-MARKER") {
		t.Fatalf("Range request got partial markdown: %q", rec.Body.String())
	}
	if attack.Header.Get("Range") == "" {
		t.Fatal("client request headers must not be mutated")
	}

	victim := serve(t, m, adaptUpstream(up), httptest.NewRequest(http.MethodGet, "/page.md", nil))
	if !strings.Contains(victim.Body.String(), "THE-END-MARKER") {
		t.Fatalf("cache poisoned with partial content: %q", victim.Body.String())
	}
}

// F1 backstop: an origin that answers 206 regardless must not be converted
// or cached.
func TestDynamicPartialResponseNotConvertedOrCached(t *testing.T) {
	m := newDynamicTestModule(t)
	up := &fakeUpstream{always206: true}

	rec := serve(t, m, adaptUpstream(up), httptest.NewRequest(http.MethodGet, "/page.md", nil))
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected the 206 to pass through untouched, got %d", rec.Code)
	}
	if n, _ := m.cache.stats(); n != 0 {
		t.Fatalf("partial response was cached (%d entries)", n)
	}

	up.always206 = false
	rec2 := serve(t, m, adaptUpstream(up), httptest.NewRequest(http.MethodGet, "/page.md", nil))
	if !strings.Contains(rec2.Body.String(), "THE-END-MARKER") {
		t.Fatalf("expected full markdown once origin behaves, got %q", rec2.Body.String())
	}
}

// F2: the upstream must be asked for an identity-encoded body, so a client's
// Accept-Encoding can't get gzip bytes converted and cached.
func TestDynamicAcceptEncodingDoesNotPoisonCache(t *testing.T) {
	m := newDynamicTestModule(t)
	up := &fakeUpstream{}

	req := httptest.NewRequest(http.MethodGet, "/page.md", nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	rec := serve(t, m, adaptUpstream(up), req)
	if got := up.last().Header.Get("Accept-Encoding"); got != "identity" {
		t.Fatalf("upstream Accept-Encoding = %q, want identity", got)
	}
	if !strings.Contains(rec.Body.String(), "# Public Page") {
		t.Fatalf("expected converted markdown, got %q", rec.Body.String())
	}

	victim := serve(t, m, adaptUpstream(up), httptest.NewRequest(http.MethodGet, "/page.md", nil))
	if !strings.Contains(victim.Body.String(), "# Public Page") {
		t.Fatalf("cache poisoned: %q", victim.Body.String())
	}
}

// F2 backstop: an origin that compresses regardless must not be converted
// or cached.
func TestDynamicEncodedResponseNotConvertedOrCached(t *testing.T) {
	m := newDynamicTestModule(t)
	up := &fakeUpstream{alwaysGzip: true}

	rec := serve(t, m, adaptUpstream(up), httptest.NewRequest(http.MethodGet, "/page.md", nil))
	if ct := rec.Header().Get("Content-Type"); strings.HasPrefix(ct, "text/markdown") {
		t.Fatalf("gzip body was relabelled as markdown")
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("passthrough must keep Content-Encoding, got %v", rec.Header())
	}
	if n, _ := m.cache.stats(); n != 0 {
		t.Fatalf("encoded response was cached (%d entries)", n)
	}
}

func TestIsConvertibleHTMLRequiresCompleteIdentityBody(t *testing.T) {
	cases := []struct {
		name   string
		status int
		ce     string
		want   bool
	}{
		{"200 plain", 200, "", true},
		{"200 identity", 200, "identity", true},
		{"200 gzip", 200, "gzip", false},
		{"200 br", 200, "br", false},
		{"206 partial", 206, "", false},
		{"204 no content", 204, "", false},
		{"203 non-authoritative", 203, "", false},
	}
	for _, c := range cases {
		cw := newCaptureWriter(httptest.NewRecorder(), 1<<20)
		cw.Header().Set("Content-Type", "text/html")
		if c.ce != "" {
			cw.Header().Set("Content-Encoding", c.ce)
		}
		cw.WriteHeader(c.status)
		if got := cw.isConvertibleHTML(); got != c.want {
			t.Errorf("%s: isConvertibleHTML = %v, want %v", c.name, got, c.want)
		}
	}
}

// Conditional validators belong to the markdown representation: the
// upstream must not see them (it would answer 304 for the HTML), and our
// own If-None-Match handling must still produce a 304.
func TestDynamicConditionalsHandledLocally(t *testing.T) {
	m := newDynamicTestModule(t)
	up := &fakeUpstream{}

	first := serve(t, m, adaptUpstream(up), httptest.NewRequest(http.MethodGet, "/page.md", nil))
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}

	m.cache, _ = newCache(64, 0, 64<<20, 8<<20) // force an upstream fetch
	req := httptest.NewRequest(http.MethodGet, "/page.md", nil)
	req.Header.Set("If-None-Match", etag)
	req.Header.Set("If-Modified-Since", time.Now().UTC().Format(http.TimeFormat))
	rec := serve(t, m, adaptUpstream(up), req)
	for _, k := range []string{"If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since"} {
		if v := up.last().Header.Get(k); v != "" {
			t.Errorf("%s forwarded upstream: %q", k, v)
		}
	}
	if rec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 from markdown ETag, got %d", rec.Code)
	}
}

// F3: only GET and HEAD are negotiated.
func TestNegotiateOnlySafeMethods(t *testing.T) {
	m := &MarkdownForAgents{URLSuffix: ".md", QueryParam: "format"}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		r := httptest.NewRequest(method, "/docs/page.md?format=md", nil)
		r.Header.Set("Accept", "text/markdown")
		if want, rewrite := m.negotiate(r); want || rewrite != "" {
			t.Errorf("%s negotiated markdown: (%v, %q)", method, want, rewrite)
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		r := httptest.NewRequest(method, "/docs/page.md", nil)
		if want, _ := m.negotiate(r); !want {
			t.Errorf("%s should still negotiate", method)
		}
	}
}

func TestNonGetRequestPathNotRewritten(t *testing.T) {
	m := newDynamicTestModule(t)
	var gotMethod, gotPath string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	})
	for _, method := range []string{http.MethodDelete, http.MethodPut, http.MethodPost} {
		req := httptest.NewRequest(method, "/files/report.md", nil)
		req.Header.Set("Accept", "text/markdown")
		serve(t, m, next, req)
		if gotMethod != method || gotPath != "/files/report.md" {
			t.Errorf("%s reached upstream as %s %s", method, gotMethod, gotPath)
		}
	}
}

func TestStaticPathLeavesNonGetToNextHandler(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "page.html"), testPage)
	m := newTestModule(t, root)
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	rec := serve(t, m, next, httptest.NewRequest(http.MethodPost, "/page.md", nil))
	if !called || rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST was answered by the static path: called=%v code=%d", called, rec.Code)
	}
}

// F4: the static path honours a file_server-style hide list.
func TestStaticPathHonoursHide(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "page.html"), testPage)
	mustWrite(t, filepath.Join(root, "drafts", "secret.html"), "<html><body><p>EMBARGOED</p></body></html>")
	mustWrite(t, filepath.Join(root, "drafts", "notes.md"), "EMBARGOED author notes\n")
	mustWrite(t, filepath.Join(root, "private", "a.html"), "<html><body><p>EMBARGOED</p></body></html>")
	mustWrite(t, filepath.Join(root, "privateer.html"), "<html><body><p>pirate</p></body></html>")

	m := newTestModule(t, root)
	m.Hide = []string{"drafts", filepath.Join(root, "private")}

	// next stands in for a file_server WITHOUT the hide list: if a hidden
	// file fell through, the dynamic path would convert this.
	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body><p>EMBARGOED via next</p></body></html>"))
	})

	hidden := []*http.Request{
		httptest.NewRequest(http.MethodGet, "/drafts/secret.md", nil),
		httptest.NewRequest(http.MethodGet, "/drafts/notes.md", nil),
		httptest.NewRequest(http.MethodGet, "/private/a.md", nil),
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/drafts/secret.html", nil)
			r.Header.Set("Accept", "text/markdown")
			return r
		}(),
	}
	for _, req := range hidden {
		nextCalled = false
		rec := serve(t, m, next, req)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "EMBARGOED") {
			t.Errorf("%s: hidden file served: %d %q", req.URL.Path, rec.Code, rec.Body.String())
		}
		if nextCalled {
			t.Errorf("%s: hidden file fell through to the next handler", req.URL.Path)
		}
	}

	for _, p := range []string{"/page.md", "/privateer.md"} {
		rec := serve(t, m, next, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/markdown") {
			t.Errorf("%s: visible file not served: %d", p, rec.Code)
		}
	}
}

func TestStaticHideCoversSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on windows")
	}
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "drafts", "secret.html"), "<html><body><p>EMBARGOED</p></body></html>")
	if err := os.Symlink(filepath.Join(root, "drafts", "secret.html"), filepath.Join(root, "link.html")); err != nil {
		t.Fatal(err)
	}
	m := newTestModule(t, root)
	m.Hide = []string{"drafts"}
	rec := httptest.NewRecorder()
	served, err := m.serveStatic(rec, httptest.NewRequest(http.MethodGet, "/link.md", nil), "/link.html")
	if err != nil || !served || rec.Code != http.StatusNotFound {
		t.Fatalf("link to hidden file: served=%v err=%v code=%d body=%q", served, err, rec.Code, rec.Body.String())
	}
}

func TestPathHiddenMatchesFileServerRules(t *testing.T) {
	base := t.TempDir()
	p := func(rel string) string { return filepath.Join(base, filepath.FromSlash(rel)) }
	cases := []struct {
		file string
		hide []string
		want bool
	}{
		{p("site/drafts/a.html"), []string{"drafts"}, true},
		{p("site/draftsman.html"), []string{"drafts"}, false},
		{p("site/.git/x.html"), []string{".*"}, true},
		{p("site/a.html"), []string{".*"}, false},
		{p("site/x.draft.html"), []string{"*.draft.html"}, true},
		{p("site/private/a.html"), []string{p("site/private")}, true},
		{p("site/privateer.html"), []string{p("site/private")}, false},
		{p("site/a/b.html"), []string{p("site/*/b.html")}, true},
		{p("site/a.html"), nil, false},
	}
	for _, c := range cases {
		if got := pathHidden(c.file, c.hide); got != c.want {
			t.Errorf("pathHidden(%q, %q) = %v, want %v", c.file, c.hide, got, c.want)
		}
	}
}

func TestPregeneratorSkipsHidden(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "drafts", "secret.html"), "<html><body><p>EMBARGOED</p></body></html>")
	m := newTestModule(t, root)
	m.Hide = []string{"drafts"}
	newPregenerator(m).process(context.Background(), filepath.Join(root, "drafts", "secret.html"))
	if _, err := os.Stat(filepath.Join(m.CacheDir, "drafts", "secret.html.md")); err == nil {
		t.Fatal("hidden file was pregenerated into the sidecar cache")
	}
}

func TestCaddyfileHide(t *testing.T) {
	d := caddyfile.NewTestDispenser(`markdown_for_agents {
		hide drafts .*
		hide /srv/site/private
	}`)
	var m MarkdownForAgents
	if err := m.UnmarshalCaddyfile(d); err != nil {
		t.Fatal(err)
	}
	if len(m.Hide) != 3 || m.Hide[0] != "drafts" || m.Hide[1] != ".*" || m.Hide[2] != "/srv/site/private" {
		t.Fatalf("Hide = %q", m.Hide)
	}

	d = caddyfile.NewTestDispenser(`markdown_for_agents {
		hide
	}`)
	var m2 MarkdownForAgents
	if err := m2.UnmarshalCaddyfile(d); err == nil {
		t.Fatal("expected an error for `hide` without arguments")
	}
}

// F5: a sidecar is reused only for the exact source bytes it was made from.
func TestSidecarInvalidatedBySameMtimeEdit(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "pricing.html")
	fixed := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

	mustWrite(t, src, `<html><body><p>INTERNAL partner discount 40</p></body></html>`)
	bumpMtime(t, src, fixed)
	m := newTestModule(t, root)
	get := func() string {
		t.Helper()
		rec := httptest.NewRecorder()
		if _, err := m.serveStatic(rec, httptest.NewRequest(http.MethodGet, "/pricing.md", nil), "/pricing.html"); err != nil {
			t.Fatal(err)
		}
		return rec.Body.String()
	}
	if !strings.Contains(get(), "INTERNAL") {
		t.Fatal("v1 not served")
	}

	// Same mtime, different size (in-memory key changes, sidecar must not win).
	mustWrite(t, src, `<html><body><p>Contact sales.</p></body></html>`)
	bumpMtime(t, src, fixed)
	if body := get(); strings.Contains(body, "INTERNAL") || !strings.Contains(body, "Contact sales") {
		t.Fatalf("stale sidecar served after same-mtime edit: %q", body)
	}

	// Same mtime AND same size, after a restart (fresh in-memory cache).
	mustWrite(t, src, `<html><body><p>Contact SALES.</p></body></html>`)
	bumpMtime(t, src, fixed)
	m.cache, _ = newCache(64, 0, 64<<20, 8<<20)
	if body := get(); !strings.Contains(body, "Contact SALES") {
		t.Fatalf("stale sidecar served after same-size same-mtime edit: %q", body)
	}

	// Restore of an older file: source mtime goes backwards.
	mustWrite(t, src, `<html><body><p>Restored copy.</p></body></html>`)
	bumpMtime(t, src, fixed.Add(-24*time.Hour))
	if body := get(); !strings.Contains(body, "Restored copy") {
		t.Fatalf("stale sidecar served after mtime moved backwards: %q", body)
	}
}

func TestSidecarLegacyFormatRegenerated(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "p.html"), `<html><body><p>fresh</p></body></html>`)
	m := newTestModule(t, root)
	sidecar := filepath.Join(m.CacheDir, "p.html.md")
	mustWrite(t, sidecar, "legacy sidecar without header\n")
	bumpMtime(t, sidecar, time.Now().Add(time.Hour))

	rec := httptest.NewRecorder()
	if _, err := m.serveStatic(rec, httptest.NewRequest(http.MethodGet, "/p.md", nil), "/p.html"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.Body.String(), "fresh") {
		t.Fatalf("legacy sidecar was trusted: %q", rec.Body.String())
	}
	data, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte(sidecarMagic)) {
		t.Fatalf("sidecar not rewritten in the new format: %q", data)
	}
	if strings.Contains(rec.Body.String(), sidecarMagic) {
		t.Fatal("sidecar header leaked into the response body")
	}
}

// A panic inside the converter must become an error, not a process crash,
// and must release its semaphore slot.
func TestConverterPanicIsRecovered(t *testing.T) {
	m := newDynamicTestModule(t)
	m.conv.Register.PreRenderer(func(_ converter.Context, doc *html.Node) {
		panic("boom")
	}, converter.PriorityEarly)
	m.sem = make(chan struct{}, 1)

	for i := 0; i < 2; i++ { // second call proves the slot was released
		if _, err := m.convertWithTimeout(context.Background(), []byte(testPage)); err == nil {
			t.Fatal("expected an error from a panicking converter")
		}
	}

	// Through the dynamic path the original HTML is served instead.
	up := &fakeUpstream{}
	rec := serve(t, m, adaptUpstream(up), httptest.NewRequest(http.MethodGet, "/page.md", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<h1>Public Page</h1>") {
		t.Fatalf("expected HTML fallback, got %d %q", rec.Code, rec.Body.String())
	}
}

func TestMarkdownResponsesAreNosniff(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "p.html"), testPage)
	m := newTestModule(t, root)
	rec := httptest.NewRecorder()
	if _, err := m.serveStatic(rec, httptest.NewRequest(http.MethodGet, "/p.md", nil), "/p.html"); err != nil {
		t.Fatal(err)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
}

// F6: with Caddy's default directive order the module must wrap
// reverse_proxy (the documented reverse-proxy mode) and file_server, and
// still run after authentication.
//
// Directive order is decided by directive *name*, so the real handler
// packages aren't needed: stub directives named basic_auth, reverse_proxy
// and file_server are registered below (importing the real ones would pull
// eight extra modules into go.mod just for this test). If a test ever
// imports the real packages, the duplicate registration panics loudly.
type stubHandler struct{}

func (s stubHandler) ServeHTTP(http.ResponseWriter, *http.Request, caddyhttp.Handler) error {
	return nil
}

type stubAuth struct{ stubHandler }
type stubReverseProxy struct{ stubHandler }
type stubFileServer struct{ stubHandler }

func (stubAuth) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "http.handlers.stub_basic_auth", New: func() caddy.Module { return new(stubAuth) }}
}
func (stubReverseProxy) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "http.handlers.stub_reverse_proxy", New: func() caddy.Module { return new(stubReverseProxy) }}
}
func (stubFileServer) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "http.handlers.stub_file_server", New: func() caddy.Module { return new(stubFileServer) }}
}

func init() {
	stubs := map[string]caddyhttp.MiddlewareHandler{
		"basic_auth":    stubAuth{},
		"reverse_proxy": stubReverseProxy{},
		"file_server":   stubFileServer{},
	}
	for dir, h := range stubs {
		caddy.RegisterModule(h.(caddy.Module))
		h := h
		httpcaddyfile.RegisterHandlerDirective(dir, func(hp httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
			for hp.NextBlock(0) {
			}
			hp.RemainingArgs()
			return h, nil
		})
	}
}

func TestDirectiveOrderWrapsTerminalHandlers(t *testing.T) {
	cfg := `:8080 {
		basic_auth /admin/* {
			alice hash
		}
		file_server
		reverse_proxy /api/* 127.0.0.1:9
		markdown_for_agents
	}`
	out, _, err := caddyconfig.GetAdapter("caddyfile").Adapt([]byte(cfg), nil)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []struct {
						Handle []struct {
							Handler string `json:"handler"`
						} `json:"handle"`
					} `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	pos := map[string]int{}
	i := 0
	for _, srv := range doc.Apps.HTTP.Servers {
		for _, r := range srv.Routes {
			for _, h := range r.Handle {
				if _, ok := pos[h.Handler]; !ok {
					pos[h.Handler] = i
				}
				i++
			}
		}
	}
	for _, name := range []string{"stub_basic_auth", "markdown_for_agents", "stub_reverse_proxy", "stub_file_server"} {
		if _, ok := pos[name]; !ok {
			t.Fatalf("handler %q missing from adapted config: %s", name, out)
		}
	}
	if !(pos["stub_basic_auth"] < pos["markdown_for_agents"]) {
		t.Errorf("markdown_for_agents runs before basic_auth: %v", pos)
	}
	if !(pos["markdown_for_agents"] < pos["stub_reverse_proxy"]) {
		t.Errorf("reverse_proxy runs before markdown_for_agents: %v", pos)
	}
	if !(pos["markdown_for_agents"] < pos["stub_file_server"]) {
		t.Errorf("file_server runs before markdown_for_agents: %v", pos)
	}
}
