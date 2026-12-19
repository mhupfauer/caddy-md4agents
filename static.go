package md4agents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"
)

// errPathEscape is returned by the path resolvers when a candidate path
// resolves outside Root via symlinks. We treat this as a security signal
// and short-circuit the request to 404 — without it, file_server would
// happily follow the same symlink and the dynamic capture path would
// convert and serve the result, defeating the static-path guard.
var errPathEscape = errors.New("path escapes root")

// errHidden is returned by the path resolvers when the file that would be
// served matches the `hide` list. Like errPathEscape it is answered with a
// 404 at the static layer and never falls through: the dynamic path could
// otherwise fetch the same file from file_server and convert it.
var errHidden = errors.New("path is hidden")

// errSourceUnavailable wraps a filesystem-level cause without leaking
// it through the public Error() string. We still want to preserve
// errors.Is identity so an operator's `handle_errors` block (or any
// wrapper that classifies via fs.ErrNotExist / fs.ErrPermission) can
// still differentiate 404 from 500. The Error() method redacts the
// cause; Unwrap() exposes it for errors.Is/As.
type sourceError struct{ cause error }

func (e *sourceError) Error() string { return "source unavailable" }
func (e *sourceError) Unwrap() error { return e.cause }

// errSourceUnavailable returns a redacted error that preserves the
// fs.ErrNotExist / fs.ErrPermission etc. chain identity of `cause`.
func errSourceUnavailable(cause error) error {
	return &sourceError{cause: cause}
}

// serveStatic implements the static-first lookup. It returns (served=true)
// when the request was fully handled (success, 304, or refused-as-escape);
// served=false means the caller should fall back to the dynamic path.
//
// Resolution order, given a logical URL path P:
//  1. ROOT/P stripped of suffix + ".md" (author file) → serve verbatim
//  2. ROOT/P stripped of suffix + ".html"             → convert / cache / serve
//  3. ROOT/P stripped of suffix + "/index.html"       → convert / cache / serve
//  4. miss → served=false
//
// Every disk read goes through resolveAndCheck so a malicious symlink under
// Root can't escape (read), and the sidecar path uses resolveParentAndCheck
// so write-through can't escape CacheDir either. A file matching the `hide`
// list is refused with a 404, mirroring file_server.
//
// The in-memory cache is keyed by absolute source path + mtime + size, and
// sidecars are validated against the source's SHA-256, so a source edit
// implicitly invalidates without an explicit purge.
func (m *MarkdownForAgents) serveStatic(w http.ResponseWriter, r *http.Request, logicalPath string) (bool, error) {
	base := logicalPath
	base = strings.TrimSuffix(base, ".html")
	if m.URLSuffix != "" {
		base = strings.TrimSuffix(base, m.URLSuffix)
	}
	// Lexically confine the request path before it touches the filesystem:
	// cleaning a "/"-rooted path drops every ".." segment, so the joins
	// below can only land under Root. resolveAndCheck still guards against
	// symlink escapes; this closes the textual traversal case up front.
	base = filepath.ToSlash(filepath.Clean("/" + strings.TrimSuffix(base, "/")))

	author, err := m.resolveAuthor(base)
	if err == errPathEscape {
		return true, m.refuseEscape(w, r, base)
	}
	if err == errHidden {
		return true, m.refuseHidden(w, r)
	}
	if author != "" {
		return true, m.serveFile(w, r, author, "author")
	}

	htmlPath, err := m.resolveHTML(base)
	if err == errPathEscape {
		return true, m.refuseEscape(w, r, base)
	}
	if err == errHidden {
		return true, m.refuseHidden(w, r)
	}
	if err != nil {
		return false, nil
	}

	return true, m.serveGenerated(w, r, htmlPath)
}

// refuseEscape writes a 404 (deliberately indistinguishable from a true
// miss, no need to advertise that we caught an escape attempt) and logs
// the attempt for the operator.
func (m *MarkdownForAgents) refuseEscape(w http.ResponseWriter, r *http.Request, base string) error {
	m.log.Warn("refused symlink escape",
		zap.String("path", r.URL.Path),
		zap.String("resolved_base", base))
	http.NotFound(w, r)
	return nil
}

// refuseHidden answers a request for a hidden file with the same 404 a
// file_server `hide` entry produces.
func (m *MarkdownForAgents) refuseHidden(w http.ResponseWriter, r *http.Request) error {
	m.log.Debug("refused hidden file", zap.String("path", r.URL.Path))
	http.NotFound(w, r)
	return nil
}

// isHidden checks both the path as requested under Root and its
// symlink-resolved target, so neither a hidden name nor a link to a hidden
// file gets through.
func (m *MarkdownForAgents) isHidden(paths ...string) bool {
	for _, p := range paths {
		if pathHidden(p, m.Hide) {
			return true
		}
	}
	return false
}

// resolveAuthor returns the canonical path of an author-written `.md`
// file under Root, or "" if none exists. Returns errPathEscape if a
// candidate exists but resolves outside Root via symlink — the caller
// must NOT fall through to a downstream handler in that case.
func (m *MarkdownForAgents) resolveAuthor(base string) (string, error) {
	for _, candidate := range []string{
		filepath.Join(m.Root, filepath.FromSlash(base)+".md"),
		filepath.Join(m.Root, filepath.FromSlash(base), "index.md"),
	} {
		real, err := resolveAndCheck(m.rootResolved, candidate)
		if err != nil {
			if isEscapeErr(err) {
				return "", errPathEscape
			}
			continue
		}
		if st, err := os.Stat(real); err == nil && !st.IsDir() {
			if m.isHidden(candidate, real) {
				return "", errHidden
			}
			return real, nil
		}
	}
	return "", nil
}

func (m *MarkdownForAgents) resolveHTML(base string) (string, error) {
	for _, candidate := range []string{
		filepath.Join(m.Root, filepath.FromSlash(base)+".html"),
		filepath.Join(m.Root, filepath.FromSlash(base), "index.html"),
	} {
		real, err := resolveAndCheck(m.rootResolved, candidate)
		if err != nil {
			if isEscapeErr(err) {
				return "", errPathEscape
			}
			continue
		}
		if st, err := os.Stat(real); err == nil && !st.IsDir() {
			if m.isHidden(candidate, real) {
				return "", errHidden
			}
			return real, nil
		}
	}
	return "", errors.New("no html source")
}

// isEscapeErr distinguishes "this candidate escapes root" from
// "candidate doesn't exist". EvalSymlinks returns NotExist for missing
// paths; anything else from our resolveAndCheck is a security signal.
func isEscapeErr(err error) bool {
	if err == nil {
		return false
	}
	if os.IsNotExist(err) {
		return false
	}
	return strings.Contains(err.Error(), "escapes root")
}

func (m *MarkdownForAgents) serveFile(w http.ResponseWriter, r *http.Request, abs, kind string) error {
	data, err := readBoundedFile(abs, m.MaxBodyBytes)
	if err != nil {
		m.log.Debug("static read failed",
			zap.String("file", abs), zap.String("kind", kind), zap.Error(err))
		return errSourceUnavailable(err)
	}
	e := newEntry(data)
	m.log.Debug("static markdown served",
		zap.String("file", abs), zap.String("kind", kind))
	return m.writeMarkdown(w, r, e, nil)
}

// serveGenerated is the lazy-convert + write-through core. The cache key
// embeds source mtime + size so the in-memory cache is auto-invalidated on
// source change. The disk sidecar records the SHA-256 of the source it was
// generated from and is reused only while that still matches.
//
// We stat the source first (cheap, hits the FS cache after the first
// request) to derive the cache key, *then* open the file only if we'll
// actually do work. Opening before the cache lookup would leak the fd on
// every cache hit because `cache.do` skips the callback (and its defer
// close) on hit.
func (m *MarkdownForAgents) serveGenerated(w http.ResponseWriter, r *http.Request, htmlPath string) error {
	st, err := os.Stat(htmlPath)
	if err != nil {
		m.log.Debug("static stat failed", zap.String("file", htmlPath), zap.Error(err))
		return errSourceUnavailable(err)
	}
	if st.Size() > m.MaxBodyBytes {
		m.log.Warn("source exceeds max_body_bytes",
			zap.String("file", htmlPath),
			zap.Int64("size", st.Size()),
			zap.Int64("max", m.MaxBodyBytes))
		return errSourceUnavailable(nil)
	}
	key := fmt.Sprintf("%s|%d|%d", htmlPath, st.ModTime().UnixNano(), st.Size())

	e, err := m.cache.do(key, func() (*entry, error) {
		f, err := os.Open(htmlPath)
		if err != nil {
			m.log.Debug("static open failed", zap.String("file", htmlPath), zap.Error(err))
			return nil, errSourceUnavailable(err)
		}
		st2, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, errSourceUnavailable(err)
		}
		if st2.ModTime() != st.ModTime() || st2.Size() != st.Size() {
			f.Close()
			m.log.Info("source changed during open; refusing to cache stale",
				zap.String("file", htmlPath))
			return nil, errSourceUnavailable(nil)
		}
		return m.loadOrGenerateFromFile(r.Context(), htmlPath, f)
	})
	if err != nil {
		return err
	}
	return m.writeMarkdown(w, r, e, nil)
}

// loadOrGenerateFromFile reuses the open file handle to avoid the
// stat/open TOCTOU. The handle is consumed regardless (read or closed).
//
// The source is always read (bounded) so its SHA-256 can be compared with
// the one recorded in the sidecar. Mtime comparisons are not enough:
// reproducible builds, `touch -r`, `rsync -a` of fixed-mtime output and
// restores all change content without producing a newer mtime, and the old
// markdown would then be served indefinitely.
func (m *MarkdownForAgents) loadOrGenerateFromFile(ctx context.Context, htmlPath string, f *os.File) (*entry, error) {
	defer f.Close()

	htmlBytes, err := io.ReadAll(io.LimitReader(f, m.MaxBodyBytes+1))
	if err != nil {
		m.log.Debug("static read failed", zap.String("file", htmlPath), zap.Error(err))
		return nil, errSourceUnavailable(err)
	}
	if int64(len(htmlBytes)) > m.MaxBodyBytes {
		m.log.Warn("source exceeded max_body_bytes during read",
			zap.String("file", htmlPath))
		return nil, errSourceUnavailable(nil)
	}
	sum := sha256.Sum256(htmlBytes)
	srcHash := hex.EncodeToString(sum[:])

	sidecar := m.sidecarPath(htmlPath)
	if sidecar != "" {
		limit := m.MaxBodyBytes*2 + int64(len(sidecarHeader(srcHash)))
		if data, err := readBoundedFile(sidecar, limit); err == nil {
			if md, ok := decodeSidecar(data, srcHash); ok {
				return newEntry(md), nil
			}
		}
	}

	md, err := m.convertWithTimeout(ctx, htmlBytes)
	if err != nil {
		m.log.Warn("conversion failed", zap.String("file", htmlPath), zap.Error(err))
		return nil, errSourceUnavailable(err)
	}
	mdBytes := []byte(md)

	if sidecar != "" {
		if err := writeAtomic(sidecar, encodeSidecar(srcHash, mdBytes)); err != nil {
			m.log.Warn("sidecar write failed",
				zap.String("sidecar", sidecar), zap.Error(err))
		}
	}
	return newEntry(mdBytes), nil
}

// sidecarMagic starts the first line of every sidecar file. The rest of
// that line is the hex SHA-256 of the source HTML the markdown below it was
// generated from.
const sidecarMagic = "md4agents-sidecar-v1 sha256="

func sidecarHeader(srcHash string) string {
	return sidecarMagic + srcHash + "\n"
}

func encodeSidecar(srcHash string, md []byte) []byte {
	h := sidecarHeader(srcHash)
	out := make([]byte, 0, len(h)+len(md))
	out = append(out, h...)
	return append(out, md...)
}

// decodeSidecar returns the markdown stored in data if its header records
// srcHash. Sidecars without a header (written by older versions) or
// generated from different source bytes never match, so they are
// regenerated and overwritten on next use.
func decodeSidecar(data []byte, srcHash string) ([]byte, bool) {
	h := sidecarHeader(srcHash)
	if !bytes.HasPrefix(data, []byte(h)) {
		return nil, false
	}
	return data[len(h):], true
}

// loadOrGenerate is the legacy stat-path entry used by the pregenerator,
// which doesn't already hold an open handle.
func (m *MarkdownForAgents) loadOrGenerate(ctx context.Context, htmlPath string, st os.FileInfo) (*entry, error) {
	f, err := os.Open(htmlPath)
	if err != nil {
		return nil, err
	}
	// Re-stat from fd in case anything raced.
	st2, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st2.Size() > m.MaxBodyBytes {
		f.Close()
		return nil, fmt.Errorf("source %s exceeds max_body_bytes (%d > %d)",
			htmlPath, st2.Size(), m.MaxBodyBytes)
	}
	return m.loadOrGenerateFromFile(ctx, htmlPath, f)
}

// sidecarPath maps a source HTML path to its on-disk markdown cache file.
// Returns "" if no cache dir is configured, or if the would-be sidecar
// path escapes CacheDir via symlinks.
//
//	ROOT/docs/about.html  →  CACHE/docs/about.html.md
//
// We append ".md" to the full filename (rather than swapping the extension)
// so the generated file can never collide with an author-written `.md`.
func (m *MarkdownForAgents) sidecarPath(htmlPath string) string {
	if m.CacheDir == "" {
		return ""
	}
	rel, err := filepath.Rel(m.rootResolved, htmlPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		return ""
	}
	candidate := filepath.Join(m.cacheResolved, rel+".md")
	final, err := resolveParentAndCheck(m.cacheResolved, candidate)
	if err != nil {
		return ""
	}
	return final
}

// readBoundedFile reads at most cap+1 bytes via LimitReader so a runaway
// file can't OOM the process. Returns an error if the file exceeds cap.
func readBoundedFile(path string, cap int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if cap <= 0 {
		cap = 4 << 20
	}
	data, err := io.ReadAll(io.LimitReader(f, cap+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > cap {
		return nil, fmt.Errorf("file %s exceeds limit %d", path, cap)
	}
	return data, nil
}

func writeAtomic(dst string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".md4agents-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, dst)
}
