package util

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrUpstreamTimeout marks a request that exceeded its configured timeout (as
// opposed to a client-side cancellation).
var ErrUpstreamTimeout = errors.New("upstream timeout")

// Upstream connection-pool sizing. The standard library default transport keeps
// only two idle connections per host (http.DefaultMaxIdleConnsPerHost), so
// concurrent requests to the same upstream force a fresh TCP/TLS handshake and
// a fresh DNS lookup for nearly every one. Xray's XHTTP transport fans a single
// client into many parallel POST/GET streams, which makes that default the
// largest throughput limiter when relaying it. The pool is therefore sized for
// hundreds of concurrent AI requests to one host, so a 300-way burst reuses
// warm connections instead of churning through handshakes (and file
// descriptors) it cannot get back.
const (
	maxIdleConns        = 2048
	maxIdleConnsPerHost = 1024
	idleConnTimeout     = 90 * time.Second
	dialTimeout         = 10 * time.Second
	dialKeepAlive       = 30 * time.Second
	tlsSessionCacheSize = 512
	// A 1 MiB HTTP/2 frame cuts frame-header overhead on bulk relay traffic
	// while staying well below the 16 MiB maximum (each connection may have to
	// buffer one frame per direction).
	upstreamMaxReadFrameSize = 1 << 20
	// Ping an HTTP/2 connection after this much silence. A long-lived stream
	// can otherwise sit on a connection whose peer disappeared without a FIN;
	// the ping turns that into a prompt connection failure.
	upstreamHTTP2SendPing = 30 * time.Second
	upstreamHTTP2PingWait = 15 * time.Second
)

// httpsTransport serves https upstreams and plaintext http upstreams over
// HTTP/1.1. ForceAttemptHTTP2 lets https endpoints negotiate HTTP/2.
//
// A custom TLSClientConfig (the session cache) and DialContext disable the
// standard library's implicit HTTP/2 setup, so ForceAttemptHTTP2 has to stay
// true. The session cache lets a freshly dialed connection resume instead of
// performing a full TLS handshake, which matters when an upstream pool grows
// during a burst.
var httpsTransport = &http.Transport{
	Proxy:             http.ProxyFromEnvironment,
	ForceAttemptHTTP2: true,
	// The relay forwards bytes; transparently asking for gzip and decompressing
	// every upstream response would make the gateway pay zlib CPU per request
	// (and adds latency to SSE chunks). Callers that want compression can opt
	// in through their own Accept-Encoding header / config.
	DisableCompression:  true,
	MaxIdleConns:        maxIdleConns,
	MaxIdleConnsPerHost: maxIdleConnsPerHost,
	IdleConnTimeout:     idleConnTimeout,
	TLSHandshakeTimeout: dialTimeout,
	DialContext: (&net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: dialKeepAlive,
	}).DialContext,
	TLSClientConfig: &tls.Config{
		ClientSessionCache: tls.NewLRUClientSessionCache(tlsSessionCacheSize),
	},
	// Tune HTTP/2 itself: bigger frames reduce framing overhead, and the ping
	// timeout detects an upstream connection that died silently during a long
	// stream. Go's HTTP/2 defaults otherwise apply (notably a 1 MiB receive
	// window per stream), so a high-BDP upstream is not throttled to
	// window/RTT.
	HTTP2: &http.HTTP2Config{
		MaxReadFrameSize: upstreamMaxReadFrameSize,
		SendPingTimeout:  upstreamHTTP2SendPing,
		PingTimeout:      upstreamHTTP2PingWait,
	},
}

// h2cProtocols makes the h2c client speak only cleartext HTTP/2 for http://
// URLs. HTTP/1.1 is left out on purpose: an h2c opt-in must not silently fall
// back to HTTP/1.1 (the previous x/net/http2.Transport behaved the same way).
var h2cProtocols = func() *http.Protocols {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return protocols
}()

// h2cTransport serves cleartext HTTP/2 upstreams. It is used only by requests
// whose config sets FetchOptions.H2C, because a plain HTTP/1.1 upstream (most
// APIs, and any server without a cleartext HTTP/2 listener) rejects an h2c
// preface.
//
// This uses the standard library transport rather than x/net/http2.Transport:
// connection pooling, dial timeouts and HTTP/2 settings then behave exactly
// like the TLS transport above. Proxy is nil because an XHTTP upstream is
// reached directly (the bundled XHTTP configs are local/private endpoints).
var h2cTransport = &http.Transport{
	Proxy:               nil,
	Protocols:           h2cProtocols,
	DisableCompression:  true,
	MaxIdleConns:        maxIdleConns,
	MaxIdleConnsPerHost: maxIdleConnsPerHost,
	IdleConnTimeout:     idleConnTimeout,
	DialContext: (&net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: dialKeepAlive,
	}).DialContext,
	// Match the TLS transport's frame size and silence detection so an h2c
	// upstream gets the same throughput and dead-connection handling.
	HTTP2: &http.HTTP2Config{
		MaxReadFrameSize: upstreamMaxReadFrameSize,
		SendPingTimeout:  upstreamHTTP2SendPing,
		PingTimeout:      upstreamHTTP2PingWait,
	},
}

// httpClient has no global timeout: per-call timeouts are applied via context,
// and streaming calls deliberately run without one.
var httpClient = &http.Client{Transport: httpsTransport}

// upgradeTransport serves protocol-upgrade requests (WebSocket). An upgrade
// can only happen on HTTP/1.1 - HTTP/2 forbids 101 and has no place to tunnel
// the post-upgrade bytes - so ALPN is pinned to http/1.1 even for https
// upstreams that would otherwise negotiate h2. The pool is shared with the
// general relay pool sizes; an upgraded connection leaves the pool for the
// lifetime of the tunnel anyway.
var upgradeTransport = &http.Transport{
	Proxy:               http.ProxyFromEnvironment,
	ForceAttemptHTTP2:   false,
	DisableCompression:  true,
	MaxIdleConns:        maxIdleConns,
	MaxIdleConnsPerHost: maxIdleConnsPerHost,
	IdleConnTimeout:     idleConnTimeout,
	TLSHandshakeTimeout: dialTimeout,
	DialContext: (&net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: dialKeepAlive,
	}).DialContext,
	TLSClientConfig: &tls.Config{
		ClientSessionCache: tls.NewLRUClientSessionCache(tlsSessionCacheSize),
		NextProtos:         []string{"http/1.1"},
	},
	// A non-nil, empty TLSNextProto map disables the transport's automatic
	// HTTP/2 setup; NextProtos above already prevents negotiating it.
	TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
}

// upgradeClient sends upgrade requests over HTTP/1.1.
var upgradeClient = &http.Client{Transport: upgradeTransport}

// h2cClient sends cleartext HTTP/2 for http:// upstreams that opt in.
var h2cClient = &http.Client{Transport: h2cTransport}

// FetchOptions describes one upstream request.
type FetchOptions struct {
	Method  string
	Headers map[string]string
	// Header, when non-nil, is installed as the request header instead of
	// building one from Headers. The relay's hot path already has an
	// http.Header (client headers plus config headers), so this avoids a
	// map->header conversion per request. The map is not cloned; callers must
	// not mutate it until the response body is closed. Keys here replace
	// same-named keys from Headers.
	Header http.Header
	Body   io.Reader
	// TimeoutMs bounds the whole request, including reading the body. Use it
	// for non-streaming calls.
	TimeoutMs int
	// HeaderTimeoutMs bounds only the wait for response headers. It is for
	// streaming calls, where TimeoutMs is 0 and a stalled upstream must not
	// hold the request open forever: once headers arrive the timer stops and
	// the body may stream for as long as it needs.
	HeaderTimeoutMs int
	// IdleTimeoutMs bounds inactivity while reading a streaming response
	// body. The timer restarts on every byte received, so a long-lived stream
	// that keeps producing data may run past it, while one that stops
	// producing data is cancelled (ErrUpstreamTimeout) instead of pinning the
	// handler forever. Ignored when TimeoutMs > 0, because that already bounds
	// the whole call.
	IdleTimeoutMs int
	// BodyIdleTimeoutMs bounds inactivity while sending the request body. A
	// client that opens an upload and then stalls would otherwise hold the
	// request, its upstream connection and both sockets forever: the server's
	// IdleTimeout only applies between requests, and ReadTimeout is unset.
	// The timer restarts whenever the body produces bytes and stops once the
	// body ends. Ignored when TimeoutMs > 0.
	BodyIdleTimeoutMs int
	// URL, when set, is used directly instead of parsing rawURL. Callers that
	// already hold a parsed URL (a cached provider base, or a validated config
	// target) skip url.Parse on every request. Unless OwnURL is set the value
	// is copied, so callers may reuse theirs.
	URL *url.URL
	// OwnURL transfers ownership of URL to this call: the request installs the
	// pointer directly instead of cloning the URL. Set it only for a fresh
	// per-request URL (tunnel/forward config targets, provider endpoints).
	OwnURL bool
	// ContentLength, when > 0, declares the body length so the upstream sees a
	// Content-Length instead of Transfer-Encoding: chunked. A relayed client
	// body already carries its length in Request.ContentLength, but the generic
	// io.ReadCloser branch would otherwise drop it: HTTP/1.1 then pays a chunked
	// frame per write, and the HTTP/2 client allocates a full-size body scratch
	// buffer per in-flight request (see x/net/http2 frameScratchBufferLen) plus
	// an extra empty END_STREAM DATA frame. Leave it 0 (unknown) whenever the
	// body length is not guaranteed to match, e.g. a capped/limited reader.
	ContentLength int64
	// H2C sends an http:// upstream over cleartext HTTP/2 instead of HTTP/1.1.
	// Only set it for upstreams known to speak h2c; https:// URLs ignore it.
	H2C bool
	// ForceHTTP1 pins the request to HTTP/1.1. Protocol upgrades (WebSocket)
	// need it: RFC 7540 forbids 101 Switching Protocols, and the upgraded
	// byte stream only exists on an HTTP/1.1 connection. It also makes the
	// response.Body an io.ReadWriteCloser when the upstream switches
	// protocols.
	ForceHTTP1 bool
}

// FetchUpstream performs an upstream request. timeoutMs <= 0 disables the
// overall timeout (used for streaming). A timeout maps to ErrUpstreamTimeout;
// other failures (network, client cancellation) pass through unchanged.
//
// HeaderTimeoutMs, when set on a streaming call, bounds only the wait for
// response headers. Without it a stalled upstream that never sends headers
// would hold the stream (and its goroutine/socket) open indefinitely.
//
// The timeout context must outlive FetchUpstream itself: callers stream
// response.Body afterwards, and cancelling on return would truncate every
// streamed body. So the cancel function is deferred to the body's Close.
func FetchUpstream(ctx context.Context, rawURL string, opts FetchOptions) (*http.Response, error) {
	if opts.TimeoutMs <= 0 && opts.HeaderTimeoutMs <= 0 && opts.IdleTimeoutMs <= 0 && opts.BodyIdleTimeoutMs <= 0 {
		return do(ctx, rawURL, opts)
	}

	var (
		requestCtx context.Context
		cancel     context.CancelFunc
	)
	if opts.TimeoutMs > 0 {
		requestCtx, cancel = context.WithTimeout(ctx, time.Duration(opts.TimeoutMs)*time.Millisecond)
	} else {
		requestCtx, cancel = context.WithCancel(ctx)
	}

	// One watchdog timer covers both the wait for response headers and the
	// response body's idle timeout: once headers arrive the same timer is
	// re-armed for the body instead of allocating a second timer per request.
	// A zero overall TimeoutMs is the streaming-only path; TimeoutMs > 0 keeps
	// using the context deadline.
	var (
		watch         *streamWatchdog
		headerStarted bool
		idleTimeout   time.Duration
	)
	if opts.TimeoutMs <= 0 && (opts.HeaderTimeoutMs > 0 || opts.IdleTimeoutMs > 0) {
		watch = &streamWatchdog{cancel: cancel}
		if opts.HeaderTimeoutMs > 0 {
			headerStarted = true
			watch.arm(time.Duration(opts.HeaderTimeoutMs) * time.Millisecond)
		}
		if opts.IdleTimeoutMs > 0 {
			idleTimeout = time.Duration(opts.IdleTimeoutMs) * time.Millisecond
		}
	}

	// The upload timer must cover do itself: a stalled body blocks RoundTrip
	// before any response exists. It is stopped as soon as do returns,
	// otherwise it could cut the (streaming) response body.
	var bodyIdle *bodyIdleTimeoutReader
	if opts.TimeoutMs <= 0 && opts.BodyIdleTimeoutMs > 0 && opts.Body != nil {
		bodyIdle = newBodyIdleTimeoutReader(opts.Body, cancel, time.Duration(opts.BodyIdleTimeoutMs)*time.Millisecond)
		opts.Body = bodyIdle
	}

	response, err := do(requestCtx, rawURL, opts)
	if bodyIdle != nil {
		// Stop first: after do returns the body must not cancel the streaming
		// response, but a timer that already fired has cancelled it and must be
		// reported as a timeout rather than as a generic request failure.
		bodyIdle.Stop()
		if bodyIdle.Fired() {
			if watch != nil {
				watch.stop()
			}
			cancel()
			if response != nil && response.Body != nil {
				_ = response.Body.Close()
			}
			return nil, fmt.Errorf("%w while sending request body after %dms", ErrUpstreamTimeout, opts.BodyIdleTimeoutMs)
		}
	}
	if headerStarted {
		if !watch.stopHeader() {
			watch.phase.Store(watchPhaseDone)
			if ctx.Err() == nil {
				// The header timer fired (or was firing) while the request was
				// still in flight. Treat it as an upstream timeout rather than
				// handing back a body whose context is already cancelled.
				cancel()
				if response != nil && response.Body != nil {
					_ = response.Body.Close()
				}
				return nil, fmt.Errorf("%w after %dms", ErrUpstreamTimeout, opts.HeaderTimeoutMs)
			}
		}
	}
	if err != nil {
		if watch != nil {
			watch.stop()
		}
		cancel()
		if opts.TimeoutMs > 0 && requestCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			return nil, fmt.Errorf("%w after %dms", ErrUpstreamTimeout, opts.TimeoutMs)
		}
		return nil, err
	}
	if response.Body == nil {
		if watch != nil {
			watch.stop()
		}
		cancel()
		return response, nil
	}
	body := response.Body
	if opts.TimeoutMs <= 0 && idleTimeout > 0 && watch != nil {
		watch.phase.Store(watchPhaseBody)
		watch.arm(idleTimeout)
		body = newIdleTimeoutBody(body, watch, idleTimeout)
	} else if watch != nil {
		watch.stop()
	}
	response.Body = &cancelOnClose{ReadCloser: body, cancel: cancel}
	return response, nil
}

// streamWatchdog owns the single timeout timer shared by the response-header
// deadline and, once headers arrive, the body idle deadline. phase makes the
// callback single-shot and tells FetchUpstream/idleTimeoutBody which timeout
// fired; once a timer fires late in a transition it is treated as done.
type streamWatchdog struct {
	cancel    context.CancelFunc
	phase     atomic.Int32
	bodyFired atomic.Bool
	timer     *time.Timer
}

const (
	watchPhaseHeader int32 = iota
	watchPhaseBody
	watchPhaseDone
)

func (w *streamWatchdog) arm(timeout time.Duration) {
	if w.timer == nil {
		w.timer = time.AfterFunc(timeout, w.onTimeout)
		return
	}
	w.timer.Reset(timeout)
}

func (w *streamWatchdog) onTimeout() {
	switch w.phase.Swap(watchPhaseDone) {
	case watchPhaseHeader:
		w.cancel()
	case watchPhaseBody:
		w.bodyFired.Store(true)
		w.cancel()
	}
}

// stopHeader disarms the header timer if it has not fired. A false return means
// the timer expired (or its callback is about to run) and the caller must treat
// the request as a header timeout.
func (w *streamWatchdog) stopHeader() bool {
	if w.timer == nil || w.timer.Stop() {
		w.phase.Store(watchPhaseDone)
		return true
	}
	return false
}

func (w *streamWatchdog) stop() {
	w.phase.Store(watchPhaseDone)
	if w.timer != nil {
		w.timer.Stop()
	}
}

// idleTimeoutBody resets the shared watchdog on every body read/write. When it
// fires, cancellation makes the pending read fail and the body reports
// ErrUpstreamTimeout instead of a generic cancellation error.
type idleTimeoutBody struct {
	io.ReadCloser
	watch   *streamWatchdog
	timeout time.Duration
}

func newIdleTimeoutBody(body io.ReadCloser, watch *streamWatchdog, timeout time.Duration) *idleTimeoutBody {
	return &idleTimeoutBody{ReadCloser: body, watch: watch, timeout: timeout}
}

func (b *idleTimeoutBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.watch.bodyFired.Load() {
		b.watch.stop()
		return n, fmt.Errorf("%w after %dms", ErrUpstreamTimeout, b.timeout.Milliseconds())
	}
	if n > 0 {
		b.watch.timer.Reset(b.timeout)
	}
	if err != nil {
		b.watch.stop()
	}
	return n, err
}

func (b *idleTimeoutBody) Close() error {
	b.watch.stop()
	return b.ReadCloser.Close()
}

// Write forwards to the upgraded connection when the wrapped body supports it.
// net/http exposes an io.ReadWriteCloser for a 101 Switching Protocols
// response, and a WebSocket proxy needs that write half; a normal response
// body is read-only and reports io.ErrClosedPipe instead of panicking on a
// mistaken type assertion. Writes count as activity, so an active upload keeps
// the idle timer from reaping the tunnel.
func (b *idleTimeoutBody) Write(p []byte) (int, error) {
	writer, ok := b.ReadCloser.(io.Writer)
	if !ok {
		return 0, io.ErrClosedPipe
	}
	if b.watch.bodyFired.Load() {
		b.watch.stop()
		return 0, fmt.Errorf("%w after %dms", ErrUpstreamTimeout, b.timeout.Milliseconds())
	}
	n, err := writer.Write(p)
	if n > 0 {
		b.watch.timer.Reset(b.timeout)
	}
	if err != nil {
		b.watch.stop()
	}
	return n, err
}

// bodyIdleTimeoutReader cancels the request when the request body stops
// producing bytes for the configured interval. A stalled upload would
// otherwise block RoundTrip forever, holding the request goroutine, the
// upstream connection and both client/upstream sockets.
type bodyIdleTimeoutReader struct {
	reader  io.Reader
	cancel  context.CancelFunc
	timeout time.Duration
	timer   *time.Timer
	fired   atomic.Bool
}

func newBodyIdleTimeoutReader(reader io.Reader, cancel context.CancelFunc, timeout time.Duration) *bodyIdleTimeoutReader {
	body := &bodyIdleTimeoutReader{reader: reader, cancel: cancel, timeout: timeout}
	body.timer = time.AfterFunc(timeout, func() {
		body.fired.Store(true)
		cancel()
		// Cancelling the context makes RoundTrip return, but the transport's
		// write goroutine may still be blocked inside Read of the client body.
		// Closing the underlying body is what unblocks it, so a client that
		// stalls mid-upload actually releases the request.
		if closer, ok := reader.(io.Closer); ok {
			_ = closer.Close()
		}
	})
	return body
}

func (b *bodyIdleTimeoutReader) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	if b.fired.Load() {
		b.timer.Stop()
		return n, fmt.Errorf("%w after %dms", ErrUpstreamTimeout, b.timeout.Milliseconds())
	}
	if n > 0 {
		b.timer.Reset(b.timeout)
	}
	if err != nil {
		b.timer.Stop()
	}
	return n, err
}

// Stop disarms the timer once the request body is no longer being read.
func (b *bodyIdleTimeoutReader) Stop() { b.timer.Stop() }

// Close stops the timer and releases the client body. Implementing io.Closer
// also lets the transport close the body when the request is cancelled.
func (b *bodyIdleTimeoutReader) Close() error {
	b.timer.Stop()
	if closer, ok := b.reader.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// Fired reports whether the body sat idle past the timeout. A fired timer has
// already cancelled the request context, so the caller must not return the
// response as success.
func (b *bodyIdleTimeoutReader) Fired() bool { return b.fired.Load() }

// cancelOnClose releases the timeout context when the body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
	once   sync.Once
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.once.Do(c.cancel)
	return err
}

// Write delegates to the upgraded connection when the wrapped body supports it
// (the HTTP/1.1 101 case); otherwise the body is read-only.
func (c *cancelOnClose) Write(p []byte) (int, error) {
	writer, ok := c.ReadCloser.(io.Writer)
	if !ok {
		return 0, io.ErrClosedPipe
	}
	return writer.Write(p)
}

func do(ctx context.Context, rawURL string, opts FetchOptions) (*http.Response, error) {
	var (
		request *http.Request
		err     error
	)
	if opts.URL != nil {
		request = newRequestWithURL(ctx, opts.Method, opts.URL, opts.Body, opts.OwnURL)
	} else {
		request, err = http.NewRequestWithContext(ctx, opts.Method, rawURL, opts.Body)
		if err != nil {
			return nil, err
		}
	}
	// A declared length turns the body back into a framed request: HTTP/1.1
	// drops Transfer-Encoding: chunked, HTTP/2 can end the stream on the final
	// DATA frame.
	if opts.ContentLength > 0 {
		request.ContentLength = opts.ContentLength
	}
	if opts.Header != nil && len(opts.Headers) == 0 {
		// FetchOptions.Header is already a per-request header set and its
		// contract forbids the caller from mutating it while in flight. Using
		// it directly avoids allocating a second map and copying every entry
		// on the hot tunnel path.
		request.Header = opts.Header
	} else {
		if request.Header == nil {
			request.Header = make(http.Header, len(opts.Header)+len(opts.Headers))
		}
		for key, values := range opts.Header {
			request.Header[key] = values
		}
		for key, value := range opts.Headers {
			request.Header.Set(key, value)
		}
	}
	if opts.H2C && request.URL.Scheme == "http" {
		return h2cClient.Do(request)
	}
	if opts.ForceHTTP1 {
		// Protocol upgrades need HTTP/1.1 even when the URL is https and the
		// upstream would otherwise pick h2 via ALPN.
		return upgradeClient.Do(request)
	}
	return httpClient.Do(request)
}

// newRequestWithURL builds a client request around an already-parsed URL. It is
// the fast path for the relay: net/http's NewRequest would parse the URL string
// again, and that parse is otherwise paid on every forwarded request. Body
// length and replay handling mirror NewRequest for the reader types the relay
// uses.
func newRequestWithURL(ctx context.Context, method string, target *url.URL, body io.Reader, ownURL bool) *http.Request {
	var urlPtr *url.URL
	if ownURL {
		urlPtr = target
	} else {
		u := *target
		urlPtr = &u
	}
	request := &http.Request{
		Method:     method,
		URL:        urlPtr,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Host:       urlPtr.Host,
		Body:       http.NoBody,
	}
	if body != nil {
		switch typed := body.(type) {
		case *bytes.Buffer:
			request.ContentLength = int64(typed.Len())
			request.Body = io.NopCloser(typed)
			request.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(typed.Bytes())), nil
			}
		case *bytes.Reader:
			request.ContentLength = int64(typed.Len())
			request.Body = io.NopCloser(typed)
			snapshot := *typed
			request.GetBody = func() (io.ReadCloser, error) {
				clone := snapshot
				return io.NopCloser(&clone), nil
			}
		case *strings.Reader:
			request.ContentLength = int64(typed.Len())
			request.Body = io.NopCloser(typed)
			snapshot := *typed
			request.GetBody = func() (io.ReadCloser, error) {
				clone := snapshot
				return io.NopCloser(&clone), nil
			}
		case io.ReadCloser:
			request.Body = typed
		default:
			request.Body = io.NopCloser(typed)
		}
	}
	return request.WithContext(ctx)
}

// requestHeaderBlocklist are hop-by-hop / auth / browser-state headers that are
// never forwarded upstream. `cookie` is blocked because it belongs to this
// gateway's own origin.
var requestHeaderBlocklist = map[string]bool{
	"authorization":       true,
	"cookie":              true,
	"host":                true,
	"content-length":      true,
	"connection":          true,
	"keep-alive":          true,
	"transfer-encoding":   true,
	"upgrade":             true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailer":             true,
	"expect":              true,
	"accept-encoding":     true,
	"x-request-id":        true,
}

// responseHeaderBlocklist are headers never copied back to clients.
var responseHeaderBlocklist = map[string]bool{
	"content-length":    true,
	"connection":        true,
	"keep-alive":        true,
	"transfer-encoding": true,
	"content-encoding":  true,
	"set-cookie":        true,
}

// Canonical-case blocklists plus a no-allocation canonical-key check let the
// hot path avoid strings.ToLower/CanonicalHeaderKey allocations for the
// headers net/http already canonicalizes when parsing a request/response.
var (
	requestHeaderBlocklistCanonical  = canonicalKeySet(requestHeaderBlocklist)
	responseHeaderBlocklistCanonical = canonicalKeySet(responseHeaderBlocklist)
	transportManagedCanonical        = canonicalKeySet(transportManagedHeader)
)

func canonicalKeySet(blocklist map[string]bool) map[string]bool {
	out := make(map[string]bool, len(blocklist))
	for name := range blocklist {
		out[http.CanonicalHeaderKey(name)] = true
	}
	return out
}

// isCanonicalHeaderKey reports whether name is already in net/http's canonical
// MIME header form (First-Letter-Capitalized), without allocating.
func isCanonicalHeaderKey(name string) bool {
	upper := true
	for index := 0; index < len(name); index++ {
		c := name[index]
		if upper {
			if c >= 'a' && c <= 'z' {
				return false
			}
		} else if c >= 'A' && c <= 'Z' {
			return false
		}
		upper = c == '-'
	}
	return true
}

func blockedHeader(blocklist, canonicalBlocklist map[string]bool, name string) bool {
	if canonicalBlocklist[name] {
		return true
	}
	if isCanonicalHeaderKey(name) {
		return false
	}
	return blocklist[strings.ToLower(name)]
}

func blockedRequestHeader(name string) bool {
	return blockedHeader(requestHeaderBlocklist, requestHeaderBlocklistCanonical, name)
}

func blockedResponseHeader(name string) bool {
	return blockedHeader(responseHeaderBlocklist, responseHeaderBlocklistCanonical, name)
}

func transportManaged(name string) bool {
	return blockedHeader(transportManagedHeader, transportManagedCanonical, name)
}

// ForwardedRequestHeaders builds the upstream header map directly from a client
// header set, lowercasing each name once and dropping hop-by-hop/auth headers.
// It is the single-pass equivalent of normalizing a header set and then calling
// FilterRequestHeaders.
func ForwardedRequestHeaders(headers http.Header) map[string]string {
	out := make(map[string]string, len(headers))
	for key, values := range headers {
		if len(values) == 0 {
			continue
		}
		name := strings.ToLower(key)
		if requestHeaderBlocklist[name] {
			continue
		}
		out[name] = values[0]
	}
	return out
}

// ForwardedRequestHeader is the http.Header fast path of
// ForwardedRequestHeaders: it copies the first value of each allowed client
// header into a fresh header set, preserving the canonical names net/http
// already parsed. The relay uses it so the tunnel does not allocate an
// intermediate map[string]string and then copy it again into the request.
func ForwardedRequestHeader(headers http.Header) http.Header {
	return ForwardedRequestHeaderCapacity(headers, 0)
}

// ForwardedRequestHeaderCapacity is ForwardedRequestHeader with a map
// capacity hint for the extra config/framework headers the caller will add.
// Pre-sizing avoids the map growth a low client-header count would trigger
// once those headers are inserted.
func ForwardedRequestHeaderCapacity(headers http.Header, extraCapacity int) http.Header {
	if extraCapacity < 0 {
		extraCapacity = 0
	}
	out := make(http.Header, len(headers)+extraCapacity)
	for key, values := range headers {
		if len(values) == 0 || blockedRequestHeader(key) {
			continue
		}
		out[key] = values[:1]
	}
	return out
}

// PassthroughRequestHeader copies every client header, including the ones the
// default filter removes (Authorization, Cookie, ...). It is the opt-in /free
// behaviour for upstreams that authenticate with the caller's own credentials.
//
// It still drops headers net/http manages for this hop: forwarding Host would
// route the upstream request to the gateway's name, Content-Length /
// Transfer-Encoding / Connection describe the client connection, and
// Accept-Encoding would negotiate a body compression the raw tunnel returns
// without its Content-Encoding header.
func PassthroughRequestHeader(headers http.Header) http.Header {
	return PassthroughRequestHeaderCapacity(headers, 0)
}

// PassthroughRequestHeaderCapacity is PassthroughRequestHeader with a map
// capacity hint for the headers the caller will add to the result.
func PassthroughRequestHeaderCapacity(headers http.Header, extraCapacity int) http.Header {
	if extraCapacity < 0 {
		extraCapacity = 0
	}
	out := make(http.Header, len(headers)+extraCapacity)
	for key, values := range headers {
		if len(values) == 0 || transportManaged(key) {
			continue
		}
		out[key] = values
	}
	return out
}

// transportManagedHeader lists headers that must be produced by net/http or
// that describe one hop rather than the end-to-end request.
var transportManagedHeader = map[string]bool{
	"host":                true,
	"content-length":      true,
	"connection":          true,
	"keep-alive":          true,
	"transfer-encoding":   true,
	"upgrade":             true,
	"proxy-connection":    true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailer":             true,
	"expect":              true,
	"accept-encoding":     true,
}

// FilterRequestHeaders drops blocked headers from a client header set.
func FilterRequestHeaders(headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers))
	for key, value := range headers {
		if !blockedRequestHeader(key) {
			out[key] = value
		}
	}
	return out
}

// FilterResponseHeaders drops blocked headers from an upstream response.
func FilterResponseHeaders(headers http.Header) map[string]string {
	out := map[string]string{}
	for key, values := range headers {
		if blockedResponseHeader(key) || len(values) == 0 {
			continue
		}
		out[key] = values[0]
	}
	return out
}

// CopyResponseHeaders writes the upstream response headers that are safe to
// relay directly onto dst, skipping the map allocation FilterResponseHeaders
// would make. It is the streaming fast path used by the tunnel and SSE relay.
func CopyResponseHeaders(dst http.Header, src http.Header) {
	for key, values := range src {
		if len(values) == 0 || blockedResponseHeader(key) {
			continue
		}
		// Canonicalise once here, matching Header.Set, so an HTTP/1.1 client
		// does not see mixed-case names from a lowercased h2 upstream.
		if !isCanonicalHeaderKey(key) {
			key = http.CanonicalHeaderKey(key)
		}
		dst[key] = values
	}
}

// ResolveUpstreamMethod decides the method for a forwarded config request:
// blank keeps the historical POST default, "NONE" forwards the client's verb.
func ResolveUpstreamMethod(configured, clientMethod string) string {
	pinned := strings.ToUpper(strings.TrimSpace(configured))
	if pinned == "" {
		return "POST"
	}
	if pinned == "NONE" {
		return strings.ToUpper(clientMethod)
	}
	return pinned
}

// IsFailoverStatus reports whether an upstream status triggers failover.
func IsFailoverStatus(status int) bool {
	return status == 408 || status == 429 || status >= 500
}

// UpstreamStatusError carries a non-2xx upstream status.
type UpstreamStatusError struct {
	Status int
	Body   string
}

func (e *UpstreamStatusError) Error() string {
	return fmt.Sprintf("Upstream %d: %s", e.Status, e.Body)
}

// ReadBodyLimited reads at most limit bytes and closes the response body.
func ReadBodyLimited(response *http.Response, limit int64) string {
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, limit))
	if err != nil {
		return ""
	}
	return string(data)
}
