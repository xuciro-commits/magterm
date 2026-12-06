package gateway

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// The worker installs an internally consistent public shell generation. Any
// embedded asset change updates the worker script, even if sw.js is unchanged.
var mobileShellRevision = sync.OnceValue(func() string {
	h := sha256.New()
	_ = fs.WalkDir(assets, "web", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := assets.ReadFile(path)
		if err != nil {
			return err
		}
		h.Write([]byte(path))
		h.Write([]byte{0})
		h.Write(b)
		h.Write([]byte{0})
		return nil
	})
	return hex.EncodeToString(h.Sum(nil)[:12])
})

var mobileGzipCache sync.Map // [32]byte content digest -> []byte; embedded static assets only

func acceptsMobileGzip(header string) bool {
	explicit, wildcard := -1.0, -1.0
	for _, value := range strings.Split(header, ",") {
		parts := strings.Split(value, ";")
		coding := strings.ToLower(strings.TrimSpace(parts[0]))
		if coding != "gzip" && coding != "*" {
			continue
		}
		q := 1.0
		for _, param := range parts[1:] {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err != nil || n < 0 || n > 1 {
					q = 0
				} else {
					q = n
				}
			}
		}
		if coding == "gzip" {
			explicit = q
		} else {
			wildcard = q
		}
	}
	if explicit >= 0 {
		return explicit > 0
	}
	return wildcard > 0
}

func mobileCompressedAsset(b []byte) []byte {
	key := sha256.Sum256(b)
	if found, ok := mobileGzipCache.Load(key); ok {
		return found.([]byte)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil
	}
	if err := zw.Close(); err != nil {
		return nil
	}
	result, _ := mobileGzipCache.LoadOrStore(key, buf.Bytes())
	return result.([]byte)
}

func mobileETagMatches(header, etag string) bool {
	for _, item := range strings.Split(header, ",") {
		item = strings.TrimSpace(item)
		if item == "*" || strings.TrimPrefix(item, "W/") == etag {
			return true
		}
	}
	return false
}

func writeMobileStatic(w http.ResponseWriter, r *http.Request, b []byte, contentType, cacheControl, csp string) {
	if csp != "" {
		w.Header().Set("Content-Security-Policy", csp)
	}
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Magterm-Shell-Revision", mobileShellRevision())
	compressible := strings.HasPrefix(contentType, "text/") || strings.HasPrefix(contentType, "application/javascript") || strings.HasPrefix(contentType, "image/svg+xml")
	if compressible {
		w.Header().Set("Vary", "Accept-Encoding")
		if len(b) >= 256 && acceptsMobileGzip(r.Header.Get("Accept-Encoding")) {
			if compressed := mobileCompressedAsset(b); len(compressed) > 0 && len(compressed) < len(b) {
				b = compressed
				w.Header().Set("Content-Encoding", "gzip")
			}
		}
	}
	sum := sha256.Sum256(b)
	etag := `"sha256-` + hex.EncodeToString(sum[:12]) + `"`
	w.Header().Set("ETag", etag)
	if mobileETagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}
