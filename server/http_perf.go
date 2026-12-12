package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// gzipPool reuses gzip writers across HTTP responses to avoid per-request ~300KB
// flate state allocations.
var gzipPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	bypass      bool
}

func (g *gzipResponseWriter) decide() {
	if g.wroteHeader {
		return
	}
	ct := strings.ToLower(g.Header().Get("Content-Type"))
	// Never buffer/compress SSE streams or already-compressed binary downloads.
	if strings.Contains(ct, "text/event-stream") ||
		strings.Contains(ct, "application/zip") ||
		strings.Contains(ct, "application/gzip") ||
		strings.Contains(ct, "application/octet-stream") ||
		strings.HasPrefix(ct, "image/") ||
		g.Header().Get("Content-Encoding") != "" {
		g.bypass = true
		return
	}
	g.Header().Del("Content-Length")
	g.Header().Set("Content-Encoding", "gzip")
	g.Header().Add("Vary", "Accept-Encoding")
	gz := gzipPool.Get().(*gzip.Writer)
	gz.Reset(g.ResponseWriter)
	g.gz = gz
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	if code == http.StatusNoContent || code == http.StatusNotModified {
		g.bypass = true
	} else {
		g.decide()
	}
	g.wroteHeader = true
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.bypass || g.gz == nil {
		return g.ResponseWriter.Write(b)
	}
	return g.gz.Write(b)
}

func (g *gzipResponseWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}

func (g *gzipResponseWriter) close() {
	if g.gz != nil {
		_ = g.gz.Close()
		g.gz.Reset(io.Discard)
		gzipPool.Put(g.gz)
		g.gz = nil
	}
}

// gzipMiddleware compresses JSON/text API responses when the client advertises
// gzip support, automatically bypassing SSE streams and binary downloads.
func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		// Fast-path skip for known SSE stream paths so http.Flusher is direct.
		if strings.HasSuffix(r.URL.Path, "/stream") || strings.Contains(r.URL.Path, "/stream/") {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{ResponseWriter: w}
		defer gw.close()
		next.ServeHTTP(gw, r)
	})
}

// ttlCacheEntry holds a short-lived API read snapshot shared across concurrent
// UI polls (e.g. multiple browser tabs polling /api/stats or /api/tasks).
type ttlCacheEntry struct {
	val any
	exp time.Time
}

type sfEntry struct {
	done chan struct{}
	val  any
	err  error
}

// shortTTLCache is a lightweight in-memory singleflight + TTL cache for hot
// read-only dashboard/list API endpoints so bursts of UI polling collapse into
// a single DB query every 1.5–2 seconds.
type shortTTLCache struct {
	mu      sync.RWMutex
	entries map[string]ttlCacheEntry
	sfMu    sync.Mutex
	sf      map[string]*sfEntry
}

func newShortTTLCache() *shortTTLCache {
	return &shortTTLCache{
		entries: make(map[string]ttlCacheEntry),
		sf:      make(map[string]*sfEntry),
	}
}

func (c *shortTTLCache) GetOrDo(key string, ttl time.Duration, fn func() (any, error)) (any, error) {
	if c == nil || ttl <= 0 {
		return fn()
	}
	now := time.Now()
	c.mu.RLock()
	if e, ok := c.entries[key]; ok && now.Before(e.exp) {
		c.mu.RUnlock()
		return e.val, nil
	}
	c.mu.RUnlock()

	c.sfMu.Lock()
	if call, ok := c.sf[key]; ok {
		c.sfMu.Unlock()
		<-call.done
		return call.val, call.err
	}
	call := &sfEntry{done: make(chan struct{})}
	c.sf[key] = call
	c.sfMu.Unlock()

	defer func() {
		close(call.done)
		c.sfMu.Lock()
		delete(c.sf, key)
		c.sfMu.Unlock()
	}()

	call.val, call.err = fn()
	if call.err == nil {
		c.mu.Lock()
		if len(c.entries) > 256 {
			// Sweep expired entries to keep memory bounded.
			sweepNow := time.Now()
			for k, v := range c.entries {
				if !sweepNow.Before(v.exp) {
					delete(c.entries, k)
				}
			}
			if len(c.entries) > 256 {
				clear(c.entries)
			}
		}
		c.entries[key] = ttlCacheEntry{val: call.val, exp: time.Now().Add(ttl)}
		c.mu.Unlock()
	}
	return call.val, call.err
}

func (c *shortTTLCache) InvalidatePrefix(prefix string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	for k := range c.entries {
		if prefix == "" || strings.HasPrefix(k, prefix) {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
}
