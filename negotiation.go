package md4agents

import (
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
)

// negotiateMarkdown decides whether the caller wants Markdown for this request.
// It returns (wantMarkdown, rewrittenPath). The rewrittenPath is non-empty when
// the request used a URL-based hint (suffix or query) that should be stripped
// before the inner handler sees it, so the upstream still resolves the HTML
// resource.
//
// Only GET and HEAD are negotiated. Every other method passes through
// untouched: rewriting `DELETE /files/a.md` to `/files/a.html` would aim a
// state-changing request at a different resource, and the static path
// would otherwise answer POST/PUT/DELETE with a 200 instead of letting the
// next handler reject them.
func (m *MarkdownForAgents) negotiate(r *http.Request) (bool, string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false, ""
	}

	// 1. URL suffix (e.g. /docs/page.md → /docs/page.html)
	if m.URLSuffix != "" && strings.HasSuffix(r.URL.Path, m.URLSuffix) {
		base := strings.TrimSuffix(r.URL.Path, m.URLSuffix)
		// Prefer .html sibling; if absent the upstream will 404 — caller decides.
		return true, base + ".html"
	}

	// 2. Query parameter (e.g. ?format=md)
	if m.QueryParam != "" {
		if v := r.URL.Query().Get(m.QueryParam); v == "md" || v == "markdown" {
			return true, ""
		}
	}

	// 3. Accept header content negotiation
	if accept := r.Header.Get("Accept"); accept != "" {
		return preferMarkdown(accept), ""
	}
	return false, ""
}

// preferMarkdown returns true if the Accept header expresses a preference
// for text/markdown over text/html. Wildcards (text/*, */*) don't count
// as a preference for markdown — the client must explicitly ask for it.
//
// Per RFC 7231 §5.3.1, q=0 means "not acceptable" — we honor that and
// refuse to serve markdown when the client explicitly disclaimed it,
// even if no other media type is listed.
func preferMarkdown(accept string) bool {
	var (
		mdQ   float64 = -1
		htmlQ float64 = -1
	)
	for _, part := range strings.Split(accept, ",") {
		mime, q := parseAcceptPart(part)
		switch mime {
		case "text/markdown", "text/x-markdown":
			if q > mdQ {
				mdQ = q
			}
		case "text/html", "application/xhtml+xml":
			if q > htmlQ {
				htmlQ = q
			}
		}
	}
	if mdQ <= 0 {
		return false
	}
	if htmlQ < 0 {
		return true
	}
	return mdQ >= htmlQ
}

func parseAcceptPart(part string) (mime string, q float64) {
	q = 1.0
	segs := strings.Split(strings.TrimSpace(part), ";")
	mime = strings.TrimSpace(segs[0])
	for _, p := range segs[1:] {
		p = strings.TrimSpace(p)
		if !strings.HasPrefix(p, "q=") {
			continue
		}
		if f, err := strconv.ParseFloat(p[2:], 64); err == nil {
			q = f
		}
	}
	return mime, q
}

// varyAcceptWriter adds "Accept" to the Vary header of HTML responses that
// pass through without conversion. The same URL is served as markdown to a
// client that negotiates for it (`Accept: text/markdown`), so without the
// token a shared cache (CDN) could hand a stored HTML response to an agent,
// or keep serving whichever variant it saw first. Non-HTML responses are
// left alone: they are never converted, and `Vary: Accept` would only
// fragment caches for images and stylesheets.
//
// Embedding caddyhttp.ResponseWriterWrapper keeps http.ResponseController
// (Flush, Hijack, deadlines) working through Unwrap.
type varyAcceptWriter struct {
	*caddyhttp.ResponseWriterWrapper
	decided bool
}

func newVaryAcceptWriter(w http.ResponseWriter) *varyAcceptWriter {
	return &varyAcceptWriter{ResponseWriterWrapper: &caddyhttp.ResponseWriterWrapper{ResponseWriter: w}}
}

// addVary runs once, just before the final response header is committed.
func (v *varyAcceptWriter) addVary() {
	if v.decided {
		return
	}
	v.decided = true
	h := v.Header()
	if !isHTMLContentType(h.Get("Content-Type")) {
		return
	}
	for _, val := range h.Values("Vary") {
		for _, tok := range strings.Split(val, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "*" || strings.EqualFold(tok, "Accept") {
				return
			}
		}
	}
	h.Add("Vary", "Accept")
}

func (v *varyAcceptWriter) WriteHeader(code int) {
	if code >= 200 { // 1xx (e.g. 103 Early Hints) is not the final header
		v.addVary()
	}
	v.ResponseWriterWrapper.WriteHeader(code)
}

func (v *varyAcceptWriter) Write(p []byte) (int, error) {
	v.addVary()
	return v.ResponseWriterWrapper.Write(p)
}

// ReadFrom must be intercepted too: the embedded wrapper's ReadFrom hands
// the copy straight to the underlying writer, which would commit an
// implicit 200 without passing through Write.
func (v *varyAcceptWriter) ReadFrom(r io.Reader) (int64, error) {
	v.addVary()
	return v.ResponseWriterWrapper.ReadFrom(r)
}

func isHTMLContentType(ct string) bool {
	return strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml")
}
