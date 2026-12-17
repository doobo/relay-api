package web

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerServesGzipAndETag(t *testing.T) {
	handler := Handler()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept-Encoding", "gzip, deflate")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	if got := recorder.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	etag := recorder.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	reader, err := gzip.NewReader(recorder.Body)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	data, err := io.ReadAll(reader)
	if err != nil || len(data) == 0 {
		t.Fatalf("read gzip body: len=%d err=%v", len(data), err)
	}

	// Identity response for a client that does not accept gzip.
	plain := httptest.NewRecorder()
	handler.ServeHTTP(plain, httptest.NewRequest(http.MethodGet, "/", nil))
	if plain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("unexpected encoding: %q", plain.Header().Get("Content-Encoding"))
	}
	if plain.Body.Len() <= recorder.Body.Len() {
		t.Fatalf("gzip body (%d) should be smaller than raw (%d)", recorder.Body.Len(), plain.Body.Len())
	}

	// Conditional request gets 304 with the same ETag.
	conditional := httptest.NewRequest(http.MethodGet, "/", nil)
	conditional.Header.Set("If-None-Match", etag)
	notModified := httptest.NewRecorder()
	handler.ServeHTTP(notModified, conditional)
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d", notModified.Code)
	}
	if notModified.Body.Len() != 0 {
		t.Fatalf("304 body = %d bytes", notModified.Body.Len())
	}

	// Unknown paths still return JSON 404.
	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, httptest.NewRequest(http.MethodGet, "/nope.js", nil))
	if missing.Code != http.StatusNotFound || !strings.Contains(missing.Body.String(), "not_found") {
		t.Fatalf("missing status=%d body=%q", missing.Code, missing.Body.String())
	}
}
