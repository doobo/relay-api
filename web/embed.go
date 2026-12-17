// Package web embeds the admin UI and serves it.
//
// The UI is copied verbatim from the reference gateway's web/ directory: it is
// plain ES modules with absolute asset paths (/style/*.css, /js/**/*.js,
// /favicon.svg) and calls the Admin API same-origin. Serving those exact paths
// is therefore all it takes to reuse the frontend unchanged.
//
// The Twitter/X rewrite of TweetNaCl (web/js/vendor/tweetnacl.js) is vendored
// from the bytebase the reference served from node_modules; the WebCrypto-free
// login fallback dynamically imports it.
package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	"relay-api/internal/httperr"
)

//go:embed index.html favicon.svg style js
var assets embed.FS

// contentTypes pins the MIME types the reference served, so the browser gets
// an ES-module-compatible JS type regardless of the host's mime.types.
var contentTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".svg":  "image/svg+xml",
}

// asset is one embedded file with its lazily-prepared compressed variant.
// Assets are read and compressed once (roughly 330 KiB of text), instead of
// re-reading and re-gzipping on every page load.
type asset struct {
	raw         []byte
	gzip        []byte
	etag        string
	contentType string
}

var (
	assetOnce sync.Once
	assetMap  map[string]asset
)

func loadAssets() map[string]asset {
	assetOnce.Do(func() {
		assetMap = make(map[string]asset)
		_ = fs.WalkDir(assets, ".", func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			data, readErr := assets.ReadFile(name)
			if readErr != nil {
				return readErr
			}
			sum := sha256.Sum256(data)
			item := asset{
				raw:         data,
				etag:        `"` + hex.EncodeToString(sum[:12]) + `"`,
				contentType: contentTypeFor(name),
			}
			if compressibleAsset(name) && len(data) > 512 {
				var buffer bytes.Buffer
				writer, _ := gzip.NewWriterLevel(&buffer, gzip.BestSpeed)
				if _, writeErr := writer.Write(data); writeErr == nil {
					if closeErr := writer.Close(); closeErr == nil {
						item.gzip = buffer.Bytes()
					}
				}
			}
			assetMap[name] = item
			return nil
		})
	})
	return assetMap
}

func compressibleAsset(name string) bool {
	switch path.Ext(name) {
	case ".html", ".css", ".js", ".svg":
		return true
	default:
		return false
	}
}

// Handler serves the embedded UI. It is meant to be mounted on "/" (the lowest
// priority pattern), so it only sees paths no API route matched, and it answers
// unknown paths with the shared JSON 404.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("allow", "GET, HEAD")
			httperr.Write(w, http.StatusMethodNotAllowed, "Method not allowed", "invalid_request_error", "method_not_allowed")
			return
		}

		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name == "" {
			name = "index.html"
		}

		item, ok := loadAssets()[name]
		if !ok {
			httperr.NotFound(w)
			return
		}

		// Assets ship inside the binary and change only with a build, but the
		// URLs have no content hashes. An ETag derived from the bytes means a
		// new build is picked up on the next request while unchanged assets
		// answer 304 instead of re-downloading ~330 KiB every reload.
		w.Header().Set("ETag", item.etag)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Vary", "Accept-Encoding")
		if etagMatches(r.Header.Get("If-None-Match"), item.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}

		w.Header().Set("content-type", item.contentType)
		body := item.raw
		if item.gzip != nil && acceptsGzip(r.Header.Get("Accept-Encoding")) {
			w.Header().Set("Content-Encoding", "gzip")
			body = item.gzip
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	})
}

// etagMatches reports whether an If-None-Match header contains etag (weak
// comparison is fine for our content-derived strong tag).
func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		candidate := strings.TrimSpace(part)
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == etag {
			return true
		}
	}
	return false
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		token := strings.TrimSpace(part)
		if token == "" {
			continue
		}
		if semicolon := strings.IndexByte(token, ';'); semicolon >= 0 {
			if strings.Contains(token[semicolon+1:], "q=0") {
				continue
			}
			token = strings.TrimSpace(token[:semicolon])
		}
		if strings.EqualFold(token, "gzip") {
			return true
		}
	}
	return false
}

func contentTypeFor(name string) string {
	if ctype, ok := contentTypes[path.Ext(name)]; ok {
		return ctype
	}
	return "application/octet-stream"
}
