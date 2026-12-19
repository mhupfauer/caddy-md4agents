package md4agents

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPreferMarkdown(t *testing.T) {
	cases := []struct {
		accept string
		want   bool
	}{
		{"text/markdown", true},
		{"text/html", false},
		{"text/html, text/markdown;q=0.9", false},
		{"text/markdown, text/html;q=0.9", true},
		{"text/markdown;q=0.8, text/html;q=0.8", true},
		{"*/*", false},
		{"", false},
		{"text/x-markdown", true},
		{"application/json", false},
		{"text/markdown;q=0", false},
		{"text/markdown;q=0, text/html", false},
	}
	for _, c := range cases {
		if got := preferMarkdown(c.accept); got != c.want {
			t.Errorf("preferMarkdown(%q) = %v, want %v", c.accept, got, c.want)
		}
	}
}

func TestNegotiate(t *testing.T) {
	m := &MarkdownForAgents{URLSuffix: ".md", QueryParam: "format"}

	t.Run("url suffix", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/docs/page.md", nil)
		want, rewrite := m.negotiate(r)
		if !want || rewrite != "/docs/page.html" {
			t.Fatalf("got (%v, %q)", want, rewrite)
		}
	})

	t.Run("query param", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/docs/page?format=md", nil)
		want, rewrite := m.negotiate(r)
		if !want || rewrite != "" {
			t.Fatalf("got (%v, %q)", want, rewrite)
		}
	})

	t.Run("accept header", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/docs/page", nil)
		r.Header.Set("Accept", "text/markdown")
		want, rewrite := m.negotiate(r)
		if !want || rewrite != "" {
			t.Fatalf("got (%v, %q)", want, rewrite)
		}
	})

	t.Run("no signal", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/docs/page", nil)
		r.Header.Set("Accept", "text/html,*/*")
		want, _ := m.negotiate(r)
		if want {
			t.Fatal("should not negotiate without explicit markdown")
		}
	})
}

// passNext adapts a function to caddyhttp.Handler for ServeHTTP tests.
type passNext func(http.ResponseWriter, *http.Request) error

func (f passNext) ServeHTTP(w http.ResponseWriter, r *http.Request) error { return f(w, r) }

func runPassthrough(t *testing.T, method, accept string, upstream func(http.ResponseWriter)) *httptest.ResponseRecorder {
	t.Helper()
	m := &MarkdownForAgents{URLSuffix: ".md", QueryParam: "format"}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/page.html", nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if err := m.ServeHTTP(rec, req, passNext(func(w http.ResponseWriter, _ *http.Request) error {
		upstream(w)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	return rec
}

func varyTokens(h http.Header) []string {
	var out []string
	for _, v := range h.Values("Vary") {
		for _, tok := range strings.Split(v, ",") {
			if tok = strings.TrimSpace(tok); tok != "" {
				out = append(out, strings.ToLower(tok))
			}
		}
	}
	return out
}

func countToken(toks []string, want string) int {
	n := 0
	for _, t := range toks {
		if t == want {
			n++
		}
	}
	return n
}

func TestPassthroughHTMLVariesOnAccept(t *testing.T) {
	html := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Vary", "Accept-Encoding")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<p>hi</p>"))
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := runPassthrough(t, method, "text/html,*/*", html)
		toks := varyTokens(rec.Header())
		if countToken(toks, "accept") != 1 || countToken(toks, "accept-encoding") != 1 {
			t.Errorf("%s: Vary = %q, want Accept-Encoding and Accept once each", method, toks)
		}
	}
}

func TestPassthroughVaryOnImplicitHeader(t *testing.T) {
	viaWrite := runPassthrough(t, http.MethodGet, "", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<p>implicit 200</p>"))
	})
	if countToken(varyTokens(viaWrite.Header()), "accept") != 1 {
		t.Errorf("Write path: Vary = %q", viaWrite.Header().Values("Vary"))
	}

	viaReadFrom := runPassthrough(t, http.MethodGet, "", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/xhtml+xml")
		rf, ok := w.(io.ReaderFrom)
		if !ok {
			t.Fatal("wrapper must keep io.ReaderFrom")
		}
		_, _ = rf.ReadFrom(io.LimitReader(strings.NewReader("<p>copied</p>"), 64))
	})
	if countToken(varyTokens(viaReadFrom.Header()), "accept") != 1 {
		t.Errorf("ReadFrom path: Vary = %q", viaReadFrom.Header().Values("Vary"))
	}
}

func TestPassthroughVaryLeavesOthersAlone(t *testing.T) {
	cases := []struct {
		name, method, ct, vary string
		wantAccept             int
	}{
		{"image not varied", http.MethodGet, "image/png", "", 0},
		{"existing accept kept single", http.MethodGet, "text/html", "accept", 1},
		{"vary star untouched", http.MethodGet, "text/html", "*", 0},
		{"POST not negotiable", http.MethodPost, "text/html", "", 0},
	}
	for _, c := range cases {
		rec := runPassthrough(t, c.method, "text/html", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", c.ct)
			if c.vary != "" {
				w.Header().Set("Vary", c.vary)
			}
			w.WriteHeader(http.StatusOK)
		})
		if got := countToken(varyTokens(rec.Header()), "accept"); got != c.wantAccept {
			t.Errorf("%s: Vary = %q", c.name, rec.Header().Values("Vary"))
		}
	}
}

func TestPassthroughWrapperKeepsResponseController(t *testing.T) {
	rec := runPassthrough(t, http.MethodGet, "", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatalf("Flush through wrapper: %v", err)
		}
	})
	if !rec.Flushed {
		t.Fatal("flush did not reach the underlying writer")
	}
}
