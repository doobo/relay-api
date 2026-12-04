package routes

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"relay-api/internal/db"
	"relay-api/internal/httperr"
	"relay-api/internal/middleware"
	"relay-api/internal/util"
)

// tunnelHarness wires the /free tunnel exactly as main.go does: no body parser
// and no API-key auth in front of it.
type tunnelHarness struct {
	handler http.Handler
	secrets *util.SecretBox
}

func newTunnelHarness(t testing.TB) tunnelHarness {
	t.Helper()
	t.Setenv("DATABASE_PATH", filepath.Join(t.TempDir(), "gateway.db"))
	t.Setenv("SECRET_KEY_FILE", filepath.Join(t.TempDir(), ".secret-key"))
	t.Setenv("SECRET_ENCRYPTION_KEY", "")
	// The httptest mock listens on 127.0.0.1; allow private upstreams.
	t.Setenv("ALLOW_PRIVATE_UPSTREAMS", "1")

	if _, err := db.Open(filepath.Join(t.TempDir(), "tunnel.db")); err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(db.Get()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	secrets, err := util.NewSecretBox()
	if err != nil {
		t.Fatalf("secret box: %v", err)
	}

	mux := http.NewServeMux()
	NewTunnelRoutes(secrets).Register(mux, "/free")
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { httperr.NotFound(w) })
	return tunnelHarness{handler: middleware.RequestLog(mux, "/free"), secrets: secrets}
}

func TestTunnelPassthrough(t *testing.T) {
	harness := newTunnelHarness(t)

	var (
		mu      sync.Mutex
		lastReq capturedRequest
	)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastReq = capturedRequest{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Headers: r.Header.Clone(), Body: string(body)}
		mu.Unlock()
		w.Header().Set("content-type", "application/octet-stream")
		_, _ = w.Write([]byte("echo:" + string(body)))
	}))
	defer mock.Close()

	capture := func() capturedRequest {
		mu.Lock()
		defer mu.Unlock()
		return lastReq
	}

	encrypted, err := harness.secrets.Encrypt("config-secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	headers := `{"X-Cfg":"{{headers.xcustom}}"}`
	mustConfig(t, db.NewAPIConfig{
		Name: "raw", Method: "NONE", URL: mock.URL + "/echo",
		Headers: &headers, APIKey: &encrypted,
		StreamTimeoutMs: 15000, StreamMaxBodyMb: 0, Route: "free", Enabled: true,
	})
	// A wildcard config: the tail and the query string must survive.
	mustConfig(t, db.NewAPIConfig{
		Name: "api/**", Method: "POST", URL: mock.URL + "/base",
		StreamTimeoutMs: 15000, Route: "free", Enabled: true,
	})
	// Same name but on /open: the tunnel must not match it.
	mustConfig(t, db.NewAPIConfig{
		Name: "onlyopen", Method: "POST", URL: mock.URL + "/open-only",
		StreamTimeoutMs: 15000, Route: "open", Enabled: true,
	})

	call := func(t *testing.T, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		for key, value := range headers {
			request.Header.Set(key, value)
		}
		recorder := httptest.NewRecorder()
		harness.handler.ServeHTTP(recorder, request)
		return recorder
	}

	t.Run("raw body and config headers pass through", func(t *testing.T) {
		recorder := call(t, http.MethodPost, "/free/raw?x=1", "hello raw", map[string]string{"Xcustom": "abc"})
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
		if recorder.Body.String() != "echo:hello raw" {
			t.Fatalf("body = %q", recorder.Body.String())
		}
		if recorder.Header().Get("X-Request-ID") == "" {
			t.Fatal("missing X-Request-ID")
		}
		seen := capture()
		if seen.Method != http.MethodPost || seen.Path != "/echo" {
			t.Fatalf("upstream saw %s %s", seen.Method, seen.Path)
		}
		if seen.RawQuery != "x=1" {
			t.Fatalf("query = %q", seen.RawQuery)
		}
		if seen.Body != "hello raw" {
			t.Fatalf("body passthrough = %q", seen.Body)
		}
		if seen.Headers.Get("X-Cfg") != "abc" {
			t.Fatalf("config header not templated: %q", seen.Headers.Get("X-Cfg"))
		}
		if seen.Headers.Get("Accept-Encoding") != "identity" {
			t.Fatalf("accept-encoding = %q", seen.Headers.Get("Accept-Encoding"))
		}
		if seen.Headers.Get("Authorization") != "Bearer config-secret" {
			t.Fatalf("config api_key not applied: %q", seen.Headers.Get("Authorization"))
		}
	})

	t.Run("wildcard forwards tail and query", func(t *testing.T) {
		recorder := call(t, http.MethodGet, "/free/api/users/1?fields=name", "", nil)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
		seen := capture()
		if seen.Path != "/base/users/1" || seen.RawQuery != "fields=name" {
			t.Fatalf("upstream saw path=%q query=%q", seen.Path, seen.RawQuery)
		}
		// A second request must not inherit the first one's tail: the cached
		// upstream URL is shared, so the handler has to work on a copy.
		recorder = call(t, http.MethodGet, "/free/api/users/2?fields=id", "", nil)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
		seen = capture()
		if seen.Path != "/base/users/2" || seen.RawQuery != "fields=id" {
			t.Fatalf("second request saw path=%q query=%q", seen.Path, seen.RawQuery)
		}
	})

	t.Run("config on the open route is not served by the tunnel", func(t *testing.T) {
		recorder := call(t, http.MethodPost, "/free/onlyopen", "{}", nil)
		if recorder.Code != http.StatusNotFound || !strings.Contains(recorder.Body.String(), "config_not_found") {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("unknown config records a 404", func(t *testing.T) {
		recorder := call(t, http.MethodGet, "/free/nope", "", nil)
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("status = %d", recorder.Code)
		}
	})
}

func TestTunnelBodyLimit(t *testing.T) {
	harness := newTunnelHarness(t)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer mock.Close()

	mustConfig(t, db.NewAPIConfig{
		Name: "small", Method: "POST", URL: mock.URL,
		StreamTimeoutMs: 15000, StreamMaxBodyMb: 1, Route: "free", Enabled: true,
	})

	t.Run("declared content-length over limit is rejected fast", func(t *testing.T) {
		big := strings.Repeat("a", 2*1024*1024)
		request := httptest.NewRequest(http.MethodPost, "/free/small", strings.NewReader(big))
		recorder := httptest.NewRecorder()
		harness.handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "request_too_large") {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("unknown content-length is cut off while streaming", func(t *testing.T) {
		// A plain io.Reader hides its length, so the request is sent chunked and
		// the handler cannot fast-reject: the limit must trip mid-stream.
		big := strings.Repeat("a", 2*1024*1024)
		request := httptest.NewRequest(http.MethodPost, "/free/small", io.NopCloser(strings.NewReader(big)))
		request.ContentLength = -1
		recorder := httptest.NewRecorder()
		harness.handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "request_too_large") {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("body under the limit is forwarded", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/free/small", strings.NewReader("small body"))
		recorder := httptest.NewRecorder()
		harness.handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
	})
}

// upstreamFraming is what the upstream saw of the request framing.
type upstreamFraming struct {
	contentLength    int64
	transferEncoding []string
	lengthHeader     string
}

// TestTunnelContentLengthPassthrough locks the framing optimisation: a client
// that declares its body length must reach the upstream with the same
// Content-Length instead of chunked encoding, in both the uncapped and the
// capped (default streamMaxBodyMb=8 style) configuration. A client that streams
// without a length must stay chunked, because the limiter cannot know the
// length there.
func TestTunnelContentLengthPassthrough(t *testing.T) {
	harness := newTunnelHarness(t)

	var (
		mu   sync.Mutex
		last upstreamFraming
	)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		last = upstreamFraming{
			contentLength:    r.ContentLength,
			transferEncoding: r.TransferEncoding,
			lengthHeader:     r.Header.Get("Content-Length"),
		}
		mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer mock.Close()

	capture := func() upstreamFraming {
		mu.Lock()
		defer mu.Unlock()
		return last
	}

	mustConfig(t, db.NewAPIConfig{
		Name: "uncapped", Method: "POST", URL: mock.URL,
		StreamTimeoutMs: 15000, StreamMaxBodyMb: 0, Route: "free", Enabled: true,
	})
	mustConfig(t, db.NewAPIConfig{
		Name: "capped", Method: "POST", URL: mock.URL,
		StreamTimeoutMs: 15000, StreamMaxBodyMb: 8, Route: "free", Enabled: true,
	})

	for _, name := range []string{"uncapped", "capped"} {
		t.Run(name+"/declared length reaches the upstream", func(t *testing.T) {
			body := strings.Repeat("a", 2048)
			request := httptest.NewRequest(http.MethodPost, "/free/"+name, strings.NewReader(body))
			recorder := httptest.NewRecorder()
			harness.handler.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
			}
			seen := capture()
			if seen.contentLength != int64(len(body)) {
				t.Fatalf("upstream ContentLength = %d, want %d", seen.contentLength, len(body))
			}
			if seen.lengthHeader != strconv.Itoa(len(body)) {
				t.Fatalf("upstream Content-Length header = %q, want %d", seen.lengthHeader, len(body))
			}
			if len(seen.transferEncoding) != 0 {
				t.Fatalf("upstream TransferEncoding = %v, want none", seen.transferEncoding)
			}
		})
	}

	t.Run("unknown length stays chunked", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/free/capped", io.NopCloser(strings.NewReader("streamed")))
		request.ContentLength = -1
		recorder := httptest.NewRecorder()
		harness.handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
		seen := capture()
		if seen.contentLength != -1 {
			t.Fatalf("upstream ContentLength = %d, want -1", seen.contentLength)
		}
		if len(seen.transferEncoding) != 1 || seen.transferEncoding[0] != "chunked" {
			t.Fatalf("upstream TransferEncoding = %v, want [chunked]", seen.transferEncoding)
		}
	})

	// The production path: net/http's server-side body reader (not the
	// httptest request one) must hand the transport exactly the declared bytes,
	// otherwise a mismatched Content-Length would fail the upstream call.
	t.Run("real client connection", func(t *testing.T) {
		proxy := httptest.NewServer(harness.handler)
		defer proxy.Close()

		body := strings.Repeat("b", 4096)
		response, err := http.Post(proxy.URL+"/free/capped", "application/octet-stream", strings.NewReader(body))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		_, readErr := io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Fatalf("read response: %v", readErr)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", response.StatusCode)
		}
		seen := capture()
		if seen.contentLength != int64(len(body)) || seen.lengthHeader != strconv.Itoa(len(body)) {
			t.Fatalf("upstream saw ContentLength=%d header=%q, want %d", seen.contentLength, seen.lengthHeader, len(body))
		}
	})
}

// TestTunnelClientDisconnect verifies that cancelling the client request (as a
// disconnect would) cancels the in-flight upstream call and records 499.
func TestTunnelClientDisconnect(t *testing.T) {
	harness := newTunnelHarness(t)

	upstreamStarted := make(chan struct{})
	upstreamCanceled := make(chan struct{})
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drain the body so the server's background read can detect the client
		// closing the connection and cancel r.Context().
		go func() { _, _ = io.Copy(io.Discard, r.Body) }()
		close(upstreamStarted)
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer mock.Close()

	mustConfig(t, db.NewAPIConfig{
		Name: "block", Method: "POST", URL: mock.URL,
		StreamTimeoutMs: 0, Route: "free", Enabled: true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodPost, "/free/block", strings.NewReader("x")).WithContext(ctx)
	recorder := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		harness.handler.ServeHTTP(recorder, request)
		close(done)
	}()

	select {
	case <-upstreamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream never received the request")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after cancellation")
	}
	select {
	case <-upstreamCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream was not cancelled after the client disconnected")
	}
	if recorder.Code != 499 {
		t.Fatalf("status = %d, want 499", recorder.Code)
	}
}

// firstWriteRecorder signals the first body write so a test can cancel the
// client only after the relay has already streamed something back.
type firstWriteRecorder struct {
	*httptest.ResponseRecorder
	wrote chan struct{}
	once  sync.Once
}

func (r *firstWriteRecorder) Write(p []byte) (int, error) {
	n, err := r.ResponseRecorder.Write(p)
	if n > 0 {
		r.once.Do(func() { close(r.wrote) })
	}
	return n, err
}

// TestTunnelClientDisconnectMidStreamKeepsStatus verifies that a client which
// closes after receiving body bytes is not logged as a 504: the upstream read
// fails with context.Canceled, but that is a client-initiated end to the
// stream, not an upstream gateway timeout. The row keeps the upstream status
// (so a successful long stream stays a 200) and explains the early close.
func TestTunnelClientDisconnectMidStreamKeepsStatus(t *testing.T) {
	harness := newTunnelHarness(t)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("upstream has no flusher")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		flusher.Flush()
		// Stay open like a long-lived stream; the client will end it.
		<-r.Context().Done()
	}))
	defer mock.Close()

	mustConfig(t, db.NewAPIConfig{
		Name: "midstream", Method: "GET", URL: mock.URL,
		StreamTimeoutMs: 0, Route: "free", Enabled: true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodGet, "/free/midstream", nil).WithContext(ctx)
	recorder := &firstWriteRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		wrote:            make(chan struct{}),
	}

	done := make(chan struct{})
	go func() {
		harness.handler.ServeHTTP(recorder, request)
		close(done)
	}()

	select {
	case <-recorder.wrote:
	case <-time.After(3 * time.Second):
		t.Fatal("relay never streamed a body chunk to the client")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after the client disconnected")
	}
	if err := db.FlushUsage(context.Background()); err != nil {
		t.Fatalf("flush usage: %v", err)
	}

	var status *int
	var message *string
	row := db.Get().QueryRow(`SELECT status, error FROM usage_logs ORDER BY id DESC LIMIT 1`)
	if err := row.Scan(&status, &message); err != nil {
		t.Fatalf("scan usage: %v", err)
	}
	if status == nil || *status != http.StatusOK {
		t.Fatalf("recorded status = %v, want 200", status)
	}
	if message == nil || !strings.Contains(*message, "client disconnected after") {
		t.Fatalf("recorded error = %v, want a client-disconnect note", message)
	}
}

// TestTunnelStreamTimeout verifies that a stream which stops producing data is
// cut by streamTimeoutMs and recorded as 504 instead of lingering forever (and
// being logged as a clean 200).
func TestTunnelStreamTimeout(t *testing.T) {
	harness := newTunnelHarness(t)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			_, _ = w.Write([]byte("partial"))
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer mock.Close()

	mustConfig(t, db.NewAPIConfig{
		Name: "stall", Method: "GET", URL: mock.URL,
		StreamTimeoutMs: 150, Route: "free", Enabled: true,
	})

	started := time.Now()
	recorder := httptest.NewRecorder()
	harness.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/free/stall", nil))
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("handler ran for %v; the stream timeout did not cut it short", elapsed)
	}
	if err := db.FlushUsage(context.Background()); err != nil {
		t.Fatalf("flush usage: %v", err)
	}

	var status *int
	var message *string
	row := db.Get().QueryRow(`SELECT status, error FROM usage_logs ORDER BY id DESC LIMIT 1`)
	if err := row.Scan(&status, &message); err != nil {
		t.Fatalf("scan usage: %v", err)
	}
	if status == nil || *status != http.StatusGatewayTimeout {
		t.Fatalf("recorded status = %v, want 504", status)
	}
	if message == nil || !strings.Contains(*message, "timeout") {
		t.Fatalf("recorded error = %v, want a timeout", message)
	}
}

// TestTunnelUsage verifies the usage row shape: kind=api, no API key, and a
// target_url without the query string.
func TestTunnelUsage(t *testing.T) {
	harness := newTunnelHarness(t)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer mock.Close()

	mustConfig(t, db.NewAPIConfig{
		Name: "logged", Method: "POST", URL: mock.URL + "/path",
		StreamTimeoutMs: 15000, Route: "free", Enabled: true,
	})

	request := httptest.NewRequest(http.MethodPost, "/free/logged?secret=1", strings.NewReader("{}"))
	recorder := httptest.NewRecorder()
	harness.handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	// The tunnel records usage asynchronously; flush the batch writer so the
	// row is visible before it is asserted on.
	if err := db.FlushUsage(context.Background()); err != nil {
		t.Fatalf("flush usage: %v", err)
	}

	var (
		kind      string
		apiKeyID  *int64
		targetURL *string
		status    *int
	)
	row := db.Get().QueryRow(
		`SELECT kind, api_key_id, target_url, status FROM usage_logs ORDER BY id DESC LIMIT 1`,
	)
	if err := row.Scan(&kind, &apiKeyID, &targetURL, &status); err != nil {
		t.Fatalf("scan usage: %v", err)
	}
	if kind != "api" || apiKeyID != nil {
		t.Fatalf("kind = %q, api_key_id = %v", kind, apiKeyID)
	}
	if targetURL == nil || *targetURL != mock.URL+"/path" {
		t.Fatalf("target_url = %v", targetURL)
	}
	if status == nil || *status != http.StatusOK {
		t.Fatalf("status = %v", status)
	}
}

// TestTunnelActiveStreamOutlivesTimeout verifies StreamTimeoutMs is an
// inactivity limit: a stream that keeps producing data is not cut just because
// it has run longer than the configured timeout.
func TestTunnelActiveStreamOutlivesTimeout(t *testing.T) {
	harness := newTunnelHarness(t)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("upstream has no flusher")
		}
		w.WriteHeader(http.StatusOK)
		for i := 0; i < 8; i++ {
			_, _ = w.Write([]byte("chunk\n"))
			flusher.Flush()
			time.Sleep(30 * time.Millisecond)
		}
	}))
	defer mock.Close()

	mustConfig(t, db.NewAPIConfig{
		Name: "active", Method: "GET", URL: mock.URL,
		StreamTimeoutMs: 80, Route: "free", Enabled: true,
	})

	started := time.Now()
	recorder := httptest.NewRecorder()
	harness.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/free/active", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if elapsed := time.Since(started); elapsed < 200*time.Millisecond {
		t.Fatalf("stream finished in %v; the upstream did not stream long enough", elapsed)
	}
	if got := strings.Count(recorder.Body.String(), "chunk"); got != 8 {
		t.Fatalf("received %d chunks, want 8", got)
	}
}

// TestTunnelClientIP verifies the usage row records the caller address,
// preferring Cloudflare's CF-Connecting-IP over the socket address.
func TestTunnelClientIP(t *testing.T) {
	harness := newTunnelHarness(t)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer mock.Close()

	mustConfig(t, db.NewAPIConfig{
		Name: "ip", Method: "POST", URL: mock.URL,
		StreamTimeoutMs: 15000, Route: "free", Enabled: true,
	})

	request := httptest.NewRequest(http.MethodPost, "/free/ip", strings.NewReader("{}"))
	request.RemoteAddr = "10.0.0.1:1234"
	request.Header.Set("CF-Connecting-IP", "203.0.113.9")
	recorder := httptest.NewRecorder()
	harness.handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	if err := db.FlushUsage(context.Background()); err != nil {
		t.Fatalf("flush usage: %v", err)
	}

	var clientIP *string
	if err := db.Get().QueryRow(`SELECT client_ip FROM usage_logs ORDER BY id DESC LIMIT 1`).Scan(&clientIP); err != nil {
		t.Fatalf("scan usage: %v", err)
	}
	if clientIP == nil || *clientIP != "203.0.113.9" {
		t.Fatalf("client_ip = %v, want 203.0.113.9", clientIP)
	}
}

// TestTunnelForwardsTrailers verifies an upstream's HTTP trailers survive the
// relay (gRPC relies on them for grpc-status).
func TestTunnelForwardsTrailers(t *testing.T) {
	harness := newTunnelHarness(t)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Trailer", "X-Trailer")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("body"))
		w.Header().Set("X-Trailer", "done")
	}))
	defer mock.Close()

	mustConfig(t, db.NewAPIConfig{
		Name: "trailers", Method: "GET", URL: mock.URL,
		StreamTimeoutMs: 15000, Route: "free", Enabled: true,
	})

	proxy := httptest.NewServer(harness.handler)
	defer proxy.Close()

	response, err := http.Get(proxy.URL + "/free/trailers")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(body) != "body" {
		t.Fatalf("body = %q", body)
	}
	if got := response.Trailer.Get("X-Trailer"); got != "done" {
		t.Fatalf("trailer = %q, want done", got)
	}
}

// TestTunnelCopyBufferSize locks the TUNNEL_COPY_BUFFER_KB plumbing: the chunk
// is clamped to a sane window and the copy loop still relays a body that spans
// several chunks.
func TestTunnelCopyBufferSize(t *testing.T) {
	t.Cleanup(func() { SetTunnelCopyBufferSize(defaultTunnelCopyBuffer) })

	for _, testCase := range []struct {
		name string
		in   int
		want int
	}{
		{"below the flush threshold", 8 * 1024, tunnelFlushBytes},
		{"default", defaultTunnelCopyBuffer, defaultTunnelCopyBuffer},
		{"larger", 128 * 1024, 128 * 1024},
		{"above the cap", 8 << 20, maxTunnelCopyBuffer},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := SetTunnelCopyBufferSize(testCase.in); got != testCase.want {
				t.Fatalf("effective size = %d, want %d", got, testCase.want)
			}
		})
	}

	// A body spanning several 128 KiB chunks must arrive intact.
	SetTunnelCopyBufferSize(128 * 1024)
	payload := bytes.Repeat([]byte("x"), 300*1024)
	recorder := httptest.NewRecorder()
	written, err := copyAndFlush(recorder, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("copyAndFlush: %v", err)
	}
	if written != int64(len(payload)) || recorder.Body.Len() != len(payload) {
		t.Fatalf("relayed %d bytes (recorder %d), want %d", written, recorder.Body.Len(), len(payload))
	}
}

// TestTunnelStaticConfigHeaders covers the pre-rendered header path: a config
// with no template placeholders is applied from the cache without building a
// template context.
func TestTunnelStaticConfigHeaders(t *testing.T) {
	harness := newTunnelHarness(t)

	seen := make(chan http.Header, 1)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer mock.Close()

	headers := `{"X-Static":"fixed","X-Other":"also-fixed"}`
	mustConfig(t, db.NewAPIConfig{
		Name: "static", Method: "GET", URL: mock.URL,
		Headers: &headers, StreamTimeoutMs: 15000, Route: "free", Enabled: true,
	})

	request := httptest.NewRequest(http.MethodGet, "/free/static", nil)
	recorder := httptest.NewRecorder()
	harness.handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	upstream := <-seen
	if upstream.Get("X-Static") != "fixed" || upstream.Get("X-Other") != "also-fixed" {
		t.Fatalf("static config headers = %v", upstream)
	}
}

// sizeRecordingReader records the buffer size copyAndFlush passes to each Read,
// so a test can see the small-to-large chunk promotion without reaching into
// the pools.
type sizeRecordingReader struct {
	reads []int
	data  []byte
}

func (r *sizeRecordingReader) Read(p []byte) (int, error) {
	r.reads = append(r.reads, len(p))
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// TestTunnelCopyBufferStartsSmall pins the adaptive copy buffer: a response
// starts with the 8 KiB chunk and only a full small read promotes it to the
// configured large chunk. That keeps an idle tunnel at 8 KiB instead of the
// configured size, while a bulk transfer still gets large reads.
func TestTunnelCopyBufferStartsSmall(t *testing.T) {
	t.Cleanup(func() { SetTunnelCopyBufferSize(defaultTunnelCopyBuffer) })
	const large = 128 * 1024
	SetTunnelCopyBufferSize(large)

	t.Run("small body stays small", func(t *testing.T) {
		src := &sizeRecordingReader{data: bytes.Repeat([]byte("x"), 4*1024)}
		recorder := httptest.NewRecorder()
		written, err := copyAndFlush(recorder, src)
		if err != nil {
			t.Fatalf("copyAndFlush: %v", err)
		}
		if written != 4*1024 || recorder.Body.Len() != 4*1024 {
			t.Fatalf("relayed %d bytes (recorder %d), want 4096", written, recorder.Body.Len())
		}
		for _, size := range src.reads {
			if size != tunnelSmallBuffer {
				t.Fatalf("read sizes = %v, want all %d", src.reads, tunnelSmallBuffer)
			}
		}
	})

	t.Run("full small read promotes", func(t *testing.T) {
		payload := bytes.Repeat([]byte("x"), 300*1024)
		src := &sizeRecordingReader{data: payload}
		recorder := httptest.NewRecorder()
		written, err := copyAndFlush(recorder, src)
		if err != nil {
			t.Fatalf("copyAndFlush: %v", err)
		}
		if written != int64(len(payload)) || recorder.Body.Len() != len(payload) {
			t.Fatalf("relayed %d bytes (recorder %d), want %d", written, recorder.Body.Len(), len(payload))
		}
		if len(src.reads) < 2 {
			t.Fatalf("read sizes = %v, want a promotion to %d", src.reads, large)
		}
		if src.reads[0] != tunnelSmallBuffer || src.reads[1] != large {
			t.Fatalf("read sizes = %v, want [%d %d ...]", src.reads, tunnelSmallBuffer, large)
		}
	})
}

// TestTunnelHeaderPassthrough locks the opt-in /free header passthrough: the
// default filter strips Authorization/Cookie, while a config that enables
// PassThroughHeaders forwards them unchanged. Either way the gateway still
// replaces Accept-Encoding and X-Request-ID.
func TestTunnelHeaderPassthrough(t *testing.T) {
	harness := newTunnelHarness(t)

	var (
		mu   sync.Mutex
		last http.Header
	)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		last = r.Header.Clone()
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer mock.Close()

	mustConfig(t, db.NewAPIConfig{
		Name: "filtered", Method: "NONE", URL: mock.URL,
		StreamTimeoutMs: 15000, Route: "free", Enabled: true,
	})
	mustConfig(t, db.NewAPIConfig{
		Name: "passthrough", Method: "NONE", URL: mock.URL,
		PassThroughHeaders: true, StreamTimeoutMs: 15000, Route: "free", Enabled: true,
	})

	capture := func() http.Header {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
	call := func(t *testing.T, path string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer client-token")
		request.Header.Set("Cookie", "session=abc")
		request.Header.Set("X-Custom", "kept")
		recorder := httptest.NewRecorder()
		harness.handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
	}

	t.Run("off by default strips credentials", func(t *testing.T) {
		call(t, "/free/filtered")
		seen := capture()
		if got := seen.Get("Authorization"); got != "" {
			t.Fatalf("authorization = %q, want stripped", got)
		}
		if got := seen.Get("Cookie"); got != "" {
			t.Fatalf("cookie = %q, want stripped", got)
		}
		if got := seen.Get("X-Custom"); got != "kept" {
			t.Fatalf("x-custom = %q, want kept", got)
		}
	})

	t.Run("enabled forwards credentials", func(t *testing.T) {
		call(t, "/free/passthrough")
		seen := capture()
		if got := seen.Get("Authorization"); got != "Bearer client-token" {
			t.Fatalf("authorization = %q, want passthrough", got)
		}
		if got := seen.Get("Cookie"); got != "session=abc" {
			t.Fatalf("cookie = %q, want passthrough", got)
		}
		if got := seen.Get("X-Custom"); got != "kept" {
			t.Fatalf("x-custom = %q, want kept", got)
		}
		if got := seen.Get("Accept-Encoding"); got != "identity" {
			t.Fatalf("accept-encoding = %q, want identity", got)
		}
		if got := seen.Get("X-Request-Id"); got == "" {
			t.Fatal("missing gateway x-request-id")
		}
	})
}

// TestTunnelWebSocketUpgrade covers the HTTP/1.1 protocol switch: the client's
// Upgrade/Connection headers reach the upstream, the 101 handshake is relayed
// verbatim, and the post-handshake bytes flow in both directions.
func TestTunnelWebSocketUpgrade(t *testing.T) {
	harness := newTunnelHarness(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "missing upgrade", http.StatusBadRequest)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijacker", http.StatusInternalServerError)
			return
		}
		conn, bufrw, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = bufrw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: test-accept\r\n\r\n")
		_ = bufrw.Flush()
		// Echo the upgraded byte stream so the test can prove both directions.
		_, _ = io.Copy(conn, bufrw.Reader)
	}))
	defer upstream.Close()

	mustConfig(t, db.NewAPIConfig{
		Name: "ws", Method: "NONE", URL: upstream.URL,
		StreamTimeoutMs: 15000, Route: "free", Enabled: true,
	})

	handlerDone := make(chan struct{})

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		harness.handler.ServeHTTP(w, r)
	}))
	defer gateway.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(gateway.URL, "http://"))
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	_, _ = fmt.Fprintf(conn, "GET /free/ws HTTP/1.1\r\nHost: gateway\r\n"+
		"Upgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGVzdA==\r\nSec-WebSocket-Version: 13\r\n\r\n")

	reader := bufio.NewReader(conn)
	status, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(status, "101") {
		t.Fatalf("status line = %q, want 101", status)
	}
	var headers strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read handshake header: %v", err)
		}
		headers.WriteString(line)
		if line == "\r\n" {
			break
		}
	}
	if !strings.Contains(strings.ToLower(headers.String()), "sec-websocket-accept: test-accept") {
		t.Fatalf("handshake headers = %q", headers.String())
	}

	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write upgraded bytes: %v", err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(reader, echo); err != nil {
		t.Fatalf("read echoed bytes: %v", err)
	}
	if string(echo) != "ping" {
		t.Fatalf("echo = %q, want %q", echo, "ping")
	}

	// Wait for the gateway handler so its async usage write completes before the
	// harness closes the database. The handler returns after serveUpgraded.
	_ = conn.Close()
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway handler did not finish after the client closed")
	}
}

// TestTunnelErrorsLogAtErrorLevel checks that /free failures are visible even
// though the access log skips the tunnel: an upstream connection failure is
// logged as a server error, while successful tunnels stay silent.
func TestTunnelErrorsLogAtErrorLevel(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	harness := newTunnelHarness(t)
	mustConfig(t, db.NewAPIConfig{
		Name: "dead", Method: "GET", URL: "http://127.0.0.1:1",
		StreamTimeoutMs: 2000, Route: "free", Enabled: true,
	})

	recorder := httptest.NewRecorder()
	harness.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/free/dead", nil))
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	output := buf.String()
	if !strings.Contains(output, "level=ERROR") || !strings.Contains(output, "tunnel request failed") {
		t.Fatalf("missing tunnel error log:\n%s", output)
	}
	if !strings.Contains(output, "config=dead") {
		t.Fatalf("error log has no config field:\n%s", output)
	}
}
