package routes

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relay-api/internal/db"
	"relay-api/internal/httperr"
	"relay-api/internal/logging"
	"relay-api/internal/metrics"
	"relay-api/internal/middleware"
	"relay-api/internal/util"
)

// bodyLimitMarker mirrors the reference tunnel's error text: it lets the error
// path recognise an oversized upload even when the HTTP stack wraps the reader
// error before it reaches us (the `exceeded` flag is the primary signal).
const bodyLimitMarker = "tunnel body exceeds configured limit"

// errBodyTooLarge is returned by limitedBody once a body crosses its cap.
var errBodyTooLarge = errors.New(bodyLimitMarker)

// Shared immutable header value slices for the two headers every tunnel sets.
// Header values are read-only once the request reaches the transport (the
// client-header fast path already shares client value slices the same way), so
// reusing them removes per-request slice allocations.
var (
	identityEncodingHeaderValue  = []string{"identity"}
	connectionUpgradeHeaderValue = []string{"Upgrade"}
)

// TunnelRoutes serves the public /free/* raw streaming tunnel. Unlike the JSON
// forwarder on /open/*, it never buffers or parses the body: the client stream
// is piped upstream untouched and the upstream response is piped back the same
// way, so long-lived streaming/long-polling protocols can ride it.
//
// There is deliberately no auth, scope, quota or rate-limit middleware in front
// of it: /free configs are registered as public. SSRF checks, header filtering
// and per-config size/time limits still apply.
type TunnelRoutes struct {
	secrets *util.SecretBox

	// usageSample records one in N successful tunnel requests. XHTTP packet
	// mode turns a single client into thousands of tiny requests, so writing a
	// usage row for every one of them is mostly noise; errors are always
	// recorded. 1 (the default) records every request.
	usageSample int
	usageSeq    atomic.Uint64
}

// NewTunnelRoutes builds the tunnel handler.
func NewTunnelRoutes(secrets *util.SecretBox) *TunnelRoutes {
	return &TunnelRoutes{secrets: secrets, usageSample: 1}
}

// SetUsageSample records one in every n successful tunnel requests. n <= 1
// keeps every request.
func (h *TunnelRoutes) SetUsageSample(n int) {
	if n < 1 {
		n = 1
	}
	h.usageSample = n
}

// shouldRecord decides whether a tunnel response is written to usage_logs under
// the configured sampling rate. Only successful responses are sampled.
func (h *TunnelRoutes) shouldRecord(status int, errMsg *string) bool {
	if h.usageSample <= 1 || errMsg != nil || status < 200 || status >= 300 {
		return true
	}
	seq := h.usageSeq.Add(1)
	return (seq-1)%uint64(h.usageSample) == 0
}

// tunnelRecorder owns the per-request state needed to log failures and enqueue
// a usage row. It is a stack struct with methods instead of a closure: a
// closure capturing every request local made all of them escape on every
// successful packet, even when sampling skipped the usage write.
type tunnelRecorder struct {
	routes    *TunnelRoutes
	request   *http.Request
	requestID string
	startedAt time.Time
	apiConfig *db.APIConfigRow
	parsedURL *url.URL
}

func (rec *tunnelRecorder) record(status int, errMsg *string) {
	r := rec.request
	apiConfig := rec.apiConfig
	// /free is skipped by the access log so packet-mode traffic stays quiet,
	// but its failures still have to be visible: log them at the
	// status-derived level and leave successful tunnels silent.
	if errMsg != nil || status >= http.StatusBadRequest {
		attrs := []slog.Attr{
			slog.String("request_id", rec.requestID),
			slog.String("config", apiConfig.Name),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", status),
			slog.Int64("latency_ms", time.Since(rec.startedAt).Milliseconds()),
			slog.String("client_ip", util.ClientIP(r)),
		}
		if errMsg != nil {
			attrs = append(attrs, slog.String("error", *errMsg))
		}
		slog.LogAttrs(r.Context(), logging.LevelForStatus(status), "tunnel request failed", attrs...)
	}
	if !rec.routes.shouldRecord(status, errMsg) {
		return
	}
	configID := apiConfig.ID
	latency := time.Since(rec.startedAt).Milliseconds()
	ip := util.ClientIP(r)
	flags := db.UsageFlagAPIConfigID | db.UsageFlagClientIP | db.UsageFlagLatencyMs | db.UsageFlagStatus
	var target string
	if rec.parsedURL != nil {
		target = rec.parsedURL.Scheme + "://" + rec.parsedURL.Host + rec.parsedURL.Path
		flags |= db.UsageFlagTargetURL
	}
	db.RecordUsageAsync(db.UsageRecord{
		RequestID:        rec.requestID,
		Kind:             "api",
		Stream:           true,
		Error:            errMsg,
		ValueFlags:       flags,
		APIConfigIDValue: configID,
		TargetURLValue:   target,
		LatencyMsValue:   latency,
		StatusValue:      status,
		ClientIPValue:    ip,
	})
}

// Register mounts the catch-all handler under prefix. The handler is attached
// to a plain subtree pattern, so a tunnel request takes one ServeMux match
// instead of matching the root mount and then a second tunnel mux.
func (h *TunnelRoutes) Register(mux *http.ServeMux, prefix string) {
	base := strings.TrimRight(prefix, "/")
	mux.HandleFunc(base+"/", func(w http.ResponseWriter, r *http.Request) {
		configPath := strings.Trim(strings.TrimPrefix(r.URL.Path, base), "/")
		h.handlePath(w, r, configPath)
	})
}

// handle keeps the PathValue-based entry point for callers that mount this
// handler through a wildcard pattern instead of Register.
func (h *TunnelRoutes) handle(w http.ResponseWriter, r *http.Request) {
	h.handlePath(w, r, strings.Trim(r.PathValue("path"), "/"))
}

func (h *TunnelRoutes) handlePath(w http.ResponseWriter, r *http.Request, configPath string) {
	requestID := middleware.RequestID(r.Context())
	startedAt := time.Now()

	metrics.TunnelActive.Add(1)
	defer metrics.TunnelActive.Add(-1)
	apiConfig, rest, err := db.ResolveAPIConfig(configPath, "free")
	if err != nil {
		internalError(w, "resolve api config", err)
		return
	}
	if apiConfig == nil {
		message := "API config '" + configPath + "' not found"
		if wildcard, _ := db.FindWildcardConfigBelow(configPath, "free"); wildcard != "" {
			message = "API config '" + configPath + "' not found - '" + wildcard +
				"' only matches paths below it, e.g. /free/" + configPath + "/<id>"
		}
		httperr.Write(w, http.StatusNotFound, message, "not_found_error", "config_not_found")
		return
	}

	// The target URL and client IP are only needed for failures and sampled
	// usage rows; the recorder resolves them lazily so the common un-sampled
	// packet does not pay for a ClientIP parse or URL concatenation.
	recorder := tunnelRecorder{
		routes:    h,
		request:   r,
		requestID: requestID,
		startedAt: startedAt,
		apiConfig: apiConfig,
	}

	// The client verb is always forwarded as-is: a tunnel pins no method, or the
	// two halves of a split protocol (a long-polling GET down, a streaming POST
	// up) could never both be served.
	clientMethod := strings.ToUpper(r.Method)

	// A protocol upgrade (WebSocket and anything else using 101) is tunnelled
	// as raw bytes after the handshake. It needs the Connection/Upgrade headers
	// and an HTTP/1.1 upstream hop; a normal request keeps the plain path.
	upgradeRequest := isUpgradeRequest(r)

	staticHeaders, dynamicTemplates := configHeaderPlan(apiConfig)

	// Config headers still work, but only headers/query can be templated: a
	// tunnel never parses the body, so {{body.*}} has nothing to read. Static
	// values are pre-rendered by the config cache, and the template context is
	// built only when a template actually references it.
	var templateContext map[string]any
	if len(dynamicTemplates) > 0 {
		headersContext := map[string]any{}
		for key, values := range r.Header {
			if len(values) > 0 {
				headersContext[strings.ToLower(key)] = values[0]
			}
		}
		queryContext := map[string]any{}
		for key, values := range r.URL.Query() {
			if len(values) > 0 {
				queryContext[key] = values[0]
			}
		}
		templateContext = map[string]any{"headers": headersContext, "query": queryContext, "body": nil}
	}

	// Build the upstream header set directly as an http.Header: the tunnel then
	// skips the intermediate map[string]string that FetchOptions.Headers would
	// copy into the request. A config can opt into forwarding the caller's own
	// Authorization/Cookie/custom headers; otherwise the default filter keeps
	// this gateway's auth space out of the upstream request.
	extraHeaderCapacity := len(staticHeaders) + len(dynamicTemplates) + 2
	if apiConfig.APIKey != nil && *apiConfig.APIKey != "" {
		extraHeaderCapacity++
	}
	if upgradeRequest {
		extraHeaderCapacity += 2
	}
	var upstreamHeaders http.Header
	if apiConfig.PassThroughHeaders {
		upstreamHeaders = util.PassthroughRequestHeaderCapacity(r.Header, extraHeaderCapacity)
	} else {
		upstreamHeaders = util.ForwardedRequestHeaderCapacity(r.Header, extraHeaderCapacity)
	}
	if apiConfig.ParsedHeadersStaticHTTP != nil {
		// Static config headers are pre-canonicalised and their value slices
		// are immutable, so merging them is a plain map assignment.
		for key, values := range apiConfig.ParsedHeadersStaticHTTP {
			upstreamHeaders[key] = values
		}
	} else {
		for key, value := range staticHeaders {
			upstreamHeaders.Set(key, value)
		}
	}
	for key, template := range dynamicTemplates {
		upstreamHeaders.Set(key, asString(template.Render(templateContext)))
	}
	// Never negotiate compression on a tunnel: a compressed upstream stream
	// would have to be decompressed (and thus buffered) on the way back, which
	// breaks long-lived protocols and can re-encode bytes the client expects
	// verbatim. The canonical keys avoid Header.Set's per-request key/slice
	// allocations.
	upstreamHeaders["Accept-Encoding"] = identityEncodingHeaderValue
	upstreamHeaders["X-Request-Id"] = []string{requestID}

	if upgradeRequest {
		// Connection and Upgrade are hop-by-hop and dropped by both header
		// filters, but a 101 handshake cannot happen without them. The client's
		// requested protocol wins over any config header: replacing it would
		// make the handshake invalid.
		upstreamHeaders["Connection"] = connectionUpgradeHeaderValue
		upstreamHeaders["Upgrade"] = []string{r.Header.Get("Upgrade")}
	}

	// Stored config keys are encrypted at rest; upstream needs plaintext. The
	// cache decrypts them once when the config set loads (see configAPIKey)
	// and caches the immutable Authorization value slice too.
	if apiConfig.APIKey != nil && *apiConfig.APIKey != "" {
		plaintext, err := configAPIKey(h.secrets, apiConfig)
		if err != nil {
			internalError(w, "decrypt api config key", err)
			return
		}
		// A config header named authorization wins over the stored key.
		if plaintext != "" {
			if _, exists := upstreamHeaders["Authorization"]; !exists {
				if apiConfig.ParsedAuthHeader != nil {
					upstreamHeaders["Authorization"] = apiConfig.ParsedAuthHeader
				} else {
					upstreamHeaders["Authorization"] = []string{"Bearer " + plaintext}
				}
			}
		}
	}

	recorder.parsedURL, err = configUpstreamURL(apiConfig)
	if err != nil {
		invalidRequest(w, err.Error())
		return
	}
	if rest != "" {
		recorder.parsedURL.Path = strings.TrimRight(recorder.parsedURL.Path, "/") + "/" + rest
	}
	recorder.parsedURL.RawQuery = r.URL.RawQuery

	// Raw body passthrough: the client stream is handed upstream untouched, so
	// nothing is buffered, decoded as text, or JSON-parsed. The size cap is
	// opt-in per config (0 = unlimited) and enforced while streaming.
	maxBodyBytes := int64(0)
	if apiConfig.StreamMaxBodyMb > 0 {
		maxBodyBytes = int64(apiConfig.StreamMaxBodyMb) * 1024 * 1024
	}
	hasBody := clientMethod != http.MethodGet && clientMethod != http.MethodHead
	var (
		body          io.Reader
		contentLength int64
		limited       *limitedBody
	)
	if hasBody && r.Body != nil {
		// Fast reject when the declared size already exceeds the cap.
		if maxBodyBytes > 0 && r.ContentLength > maxBodyBytes {
			message := "request body too large"
			recorder.record(http.StatusBadRequest, &message)
			writeTooLarge(w, apiConfig.StreamMaxBodyMb)
			return
		}
		// Forward the client's declared length so the upstream receives a
		// Content-Length instead of chunked framing. This applies to the capped
		// body too: a declaration over the cap was just rejected, so the bytes
		// the limiter will see are exactly the declared ones. A client that
		// streams without a length (ContentLength < 0) keeps chunked framing
		// upstream, because the limiter makes the length unknowable there.
		if r.ContentLength > 0 {
			contentLength = r.ContentLength
		}
		if maxBodyBytes > 0 {
			limited = &limitedBody{reader: r.Body, limit: maxBodyBytes}
			body = limited
		} else {
			body = r.Body
		}
	}

	// A zero stream timeout means "no timeout": a tunnel may legitimately idle
	// for a long time. A non-zero timeout is an inactivity limit, not a total
	// duration: HeaderTimeoutMs bounds the wait for response headers,
	// BodyIdleTimeoutMs bounds a stalled upload and IdleTimeoutMs restarts on
	// every body byte, so an active multi-hour stream is never cut just for
	// being old. A client disconnect cancels the request context too
	// (r.Context()), so a dead tunnel does not keep an upstream request alive.
	response, err := util.FetchUpstream(r.Context(), "", util.FetchOptions{
		Method:            clientMethod,
		Header:            upstreamHeaders,
		Body:              body,
		ContentLength:     contentLength,
		HeaderTimeoutMs:   apiConfig.StreamTimeoutMs,
		BodyIdleTimeoutMs: apiConfig.StreamTimeoutMs,
		IdleTimeoutMs:     apiConfig.StreamTimeoutMs,
		URL:               recorder.parsedURL,
		OwnURL:            true,
		H2C:               apiConfig.UpstreamH2C && !upgradeRequest,
		ForceHTTP1:        upgradeRequest,
	})
	if err != nil {
		if r.Context().Err() != nil {
			// The client is gone, so nobody can read a response - just stop. The
			// aborted call is still recorded (499), so a dead tunnel leaves a
			// trace instead of silently vanishing from the usage log.
			message := "client disconnected"
			recorder.record(499, &message)
			w.WriteHeader(499)
			return
		}
		message := err.Error()
		tooLargeError := (limited != nil && limited.exceeded) || strings.Contains(message, bodyLimitMarker)
		if tooLargeError {
			recorder.record(http.StatusBadRequest, &message)
			writeTooLarge(w, apiConfig.StreamMaxBodyMb)
			return
		}
		if errors.Is(err, util.ErrUpstreamTimeout) {
			recorder.record(http.StatusGatewayTimeout, &message)
			httperr.Write(w, http.StatusGatewayTimeout, "Upstream request timed out", "upstream_error", "upstream_timeout")
			return
		}
		recorder.record(http.StatusBadGateway, &message)
		httperr.Write(w, http.StatusBadGateway, message, "upstream_error", "upstream_error")
		return
	}

	// A successful upgrade switches the connection to the new protocol: hand
	// both sockets to the bidirectional copier and stop the normal response
	// path, which would otherwise try to frame the raw bytes as an HTTP body.
	if upgradeRequest && response.StatusCode == http.StatusSwitchingProtocols {
		err := serveUpgraded(w, response, requestID)
		if err == nil {
			recorder.record(http.StatusSwitchingProtocols, nil)
			return
		}
		message := err.Error()
		if errors.Is(err, errUpgradeUnsupported) {
			// Nothing was hijacked yet, so the client can still receive a
			// proper error response.
			recorder.record(http.StatusNotImplemented, &message)
			httperr.Write(w, http.StatusNotImplemented, message, "invalid_request_error", "upgrade_unsupported")
		} else {
			recorder.record(http.StatusBadGateway, &message)
		}
		_ = response.Body.Close()
		return
	}
	defer response.Body.Close()

	// Stream the upstream response straight back - the body is copied in chunks
	// and flushed as it arrives, so chunked/push responses keep their timing.
	util.CopyResponseHeaders(w.Header(), response.Header)
	// HTTP/2 trailers carry gRPC's grpc-status and similar end-of-stream
	// metadata. They only survive the relay when the keys are declared before
	// WriteHeader; forwardTrailers below fills in the values after the copy.
	declaredTrailers := declareTrailers(w, response.Trailer)
	w.Header().Set("X-Request-ID", requestID)
	w.WriteHeader(response.StatusCode)
	// Recorded after the response is copied: the usage write no longer sits
	// between the client and its first byte (and, being async, does not block
	// the handler on the single SQLite connection either). A stream reaped by
	// the configured idle timeout is recorded as 504; a client that leaves
	// after receiving data keeps the upstream status and gets a note instead.
	// HTTP/1.1 has no server-level write timeout here (WriteTimeout would cut
	// long-lived streams), so arm an idle deadline that every successful write
	// extends: an active tunnel stays up, a client that stops reading is
	// dropped after the configured interval. HTTP/2's WriteByteTimeout handles
	// that direction already.
	streamWriter := w
	var clearWriteDeadline func()
	if r.ProtoMajor == 1 && apiConfig.StreamTimeoutMs > 0 {
		deadlineWriter := newTunnelWriteDeadlineWriter(w, time.Duration(apiConfig.StreamTimeoutMs)*time.Millisecond)
		streamWriter = deadlineWriter
		clearWriteDeadline = deadlineWriter.clear
	}
	written, copyErr := copyAndFlush(streamWriter, response.Body)
	if clearWriteDeadline != nil {
		// The connection may be reused for the next request; do not let this
		// response's deadline leak into it.
		clearWriteDeadline()
	}
	forwardTrailers(w, response.Trailer, declaredTrailers)
	switch {
	case copyErr == nil:
		recorder.record(response.StatusCode, nil)
	case r.Context().Err() != nil, errors.Is(copyErr, errClientDisconnected):
		// The client closed the stream (or its write failed) while the response
		// was being relayed. Cancelling the request also cancels the upstream
		// body read, so this must be classified before the read-error branch:
		// otherwise a client-initiated close would be logged as a 504 upstream
		// timeout, which is the false-504 this tunnel is meant to avoid.
		//
		// Data was already flowing, so keep the upstream's status (a successful
		// long stream stays a 200) and only annotate the row with the early
		// close. A disconnect before any body byte is still worth flagging as
		// 499, mirroring the pre-header disconnect path above.
		message := fmt.Sprintf("client disconnected after %d bytes", written)
		if written > 0 {
			recorder.record(response.StatusCode, &message)
		} else {
			recorder.record(499, &message)
		}
	case errors.Is(copyErr, util.ErrUpstreamTimeout), errors.Is(copyErr, context.DeadlineExceeded):
		// A timeout that fires mid-stream arrives here as a body read error;
		// name it explicitly so the usage row is diagnosable.
		message := copyErr.Error()
		if !strings.Contains(message, "timeout") {
			message = fmt.Sprintf("%v after %dms", util.ErrUpstreamTimeout, apiConfig.StreamTimeoutMs)
		}
		recorder.record(http.StatusGatewayTimeout, &message)
	default:
		// A read/reset failure that is not a timeout is an upstream failure,
		// not a gateway timeout: 502 identifies the side that broke.
		message := copyErr.Error()
		recorder.record(http.StatusBadGateway, &message)
	}
}

// declareTrailers announces the upstream's trailer keys before the response
// headers are committed. It returns the lowercased key set so forwardTrailers
// knows which names were predeclared and which need the TrailerPrefix form.
func declareTrailers(w http.ResponseWriter, trailers http.Header) map[string]bool {
	if len(trailers) == 0 {
		return nil
	}
	declared := make(map[string]bool, len(trailers))
	for key := range trailers {
		w.Header().Add("Trailer", key)
		declared[strings.ToLower(key)] = true
	}
	return declared
}

// forwardTrailers writes the trailer values collected while copying the body.
// Keys that could not be predeclared (an upstream that only reveals trailers at
// EOF) use http.TrailerPrefix, which net/http recognises for both HTTP/1.1
// chunked trailers and HTTP/2 trailing HEADERS.
func forwardTrailers(w http.ResponseWriter, trailers http.Header, declared map[string]bool) {
	if len(trailers) == 0 {
		return
	}
	wrote := false
	for key, values := range trailers {
		if len(values) == 0 {
			continue
		}
		name := key
		if !declared[strings.ToLower(key)] {
			name = http.TrailerPrefix + key
		}
		w.Header()[name] = values
		wrote = true
	}
	if wrote {
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
}

// writeTooLarge renders the shared 400 for an over-limit tunnel body.
func writeTooLarge(w http.ResponseWriter, limitMb int) {
	message := "Request body too large (limit " + strconv.Itoa(limitMb) + " MB)"
	httperr.Write(w, http.StatusBadRequest, message, "invalid_request_error", "request_too_large")
}

// limitedBody wraps the client's raw body so an oversized upload is cut off
// while it streams, instead of being buffered first. `exceeded` is recorded
// when the cap trips, so the caller can report a size error even if the HTTP
// stack wraps the reader error before it surfaces.
type limitedBody struct {
	reader   io.Reader
	limit    int64
	seen     int64
	exceeded bool
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.seen += int64(n)
	if b.seen > b.limit {
		b.exceeded = true
		return n, errBodyTooLarge
	}
	return n, err
}

// Close releases the client body. Implementing io.Closer (rather than leaving
// callers to wrap the limiter in io.NopCloser) lets the upstream transport close
// the client stream when the request is cancelled or finishes.
func (b *limitedBody) Close() error {
	if closer, ok := b.reader.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// Tunnel copy tuning. The previous loop flushed every 32 KiB, turning a bulk
// relay into one syscall/DATA frame per chunk; a larger buffer plus a throttle
// keeps the response prompt while cutting the flush count by an order of
// magnitude.
//
// The buffer is held for the whole response, including while blocked on a read
// with nothing to relay, so its size multiplies by the number of concurrent
// tunnels. Most XHTTP streams are short exchanges or long-lived trickles that
// never fill a big chunk, so every response starts with an 8 KiB buffer and is
// promoted once to the configured large chunk (TUNNEL_COPY_BUFFER_KB, default
// 64 KiB) only when a read fills the small one. An idle tunnel therefore costs
// 8 KiB instead of 64 KiB, while a bulk relay still gets large reads; the
// upgrade is one-way so a mixed stream cannot thrash between buffers.
const (
	tunnelSmallBuffer       = 8 * 1024
	defaultTunnelCopyBuffer = 64 * 1024
	maxTunnelCopyBuffer     = 1 << 20
	tunnelFlushBytes        = 32 * 1024
	tunnelFlushInterval     = 200 * time.Microsecond
)

// tunnelBufferPool recycles the large chunk; tunnelSmallBufferPool the chunk
// every response starts with. Both pools are shared by the 3000-tunnel worst
// case, so a short request does not allocate at packet-mode rates.
var (
	tunnelBufferPool      = newTunnelBufferPool(defaultTunnelCopyBuffer)
	tunnelSmallBufferPool = newTunnelBufferPool(tunnelSmallBuffer)
	// tunnelCopyChunk is the large chunk size the current pool hands out.
	tunnelCopyChunk = defaultTunnelCopyBuffer
)

// newTunnelBufferPool builds the pool around one chunk size.
func newTunnelBufferPool(size int) *sync.Pool {
	return &sync.Pool{
		New: func() any {
			buffer := make([]byte, size)
			return &buffer
		},
	}
}

// SetTunnelCopyBufferSize replaces the relay's large copy chunk size and returns
// the effective value. Call it once at startup, before serving: it swaps the
// pool, and mixing chunk sizes would defeat the short-read flush heuristic in
// copyAndFlush (n < len(buffer)). The size is clamped to [flush threshold,
// 1 MiB], below which the flush threshold can never be reached and above which
// the per-tunnel memory cost stops buying syscalls.
func SetTunnelCopyBufferSize(size int) int {
	switch {
	case size < tunnelFlushBytes:
		size = tunnelFlushBytes
	case size > maxTunnelCopyBuffer:
		size = maxTunnelCopyBuffer
	}
	tunnelBufferPool = newTunnelBufferPool(size)
	tunnelCopyChunk = size
	return size
}

// errClientDisconnected marks a tunnel copy that failed writing to the client
// rather than reading from upstream, so the usage row can record 499.
var errClientDisconnected = errors.New("client disconnected")

// copyAndFlush streams src into w so a long-lived response is delivered as it
// is produced. It flushes once enough has accumulated, once a short read shows
// nothing more is buffered upstream (so the client sees it immediately), or
// once the last flush is getting stale. Without a flusher it degrades to
// io.Copy.
//
// It returns the number of bytes relayed to the client along with the outcome:
// nil on a clean end of stream, errClientDisconnected when the client went away,
// and the read error otherwise (an upstream reset, or the configured stream
// timeout expiring mid-response). The byte count lets the caller tell a client
// that left after receiving data from one that vanished before the body began.
func copyAndFlush(w http.ResponseWriter, src io.Reader) (int64, error) {
	flusher, _ := w.(http.Flusher)
	if flusher == nil {
		written, err := io.Copy(w, src)
		if err != nil {
			return written, err
		}
		return written, nil
	}
	smallPtr := tunnelSmallBufferPool.Get().(*[]byte)
	largePtr := (*[]byte)(nil)
	defer func() {
		if largePtr != nil {
			tunnelBufferPool.Put(largePtr)
			return
		}
		tunnelSmallBufferPool.Put(smallPtr)
	}()
	buffer := *smallPtr
	var (
		pending int
		written int64
	)
	lastFlush := time.Now()
	for {
		n, err := src.Read(buffer)
		if n > 0 {
			// A full small read means the source has more queued than the
			// small chunk: promote once to the configured large chunk, moving
			// the bytes already read into it. The upgrade is never reversed, so
			// a mixed stream does not thrash between pool sizes.
			if largePtr == nil && n == len(buffer) && tunnelCopyChunk > len(buffer) {
				largePtr = tunnelBufferPool.Get().(*[]byte)
				buffer = *largePtr
				copy(buffer, (*smallPtr)[:n])
				tunnelSmallBufferPool.Put(smallPtr)
				smallPtr = nil
				metrics.CopyBufferPromotions.Add(1)
			}
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				return written, fmt.Errorf("%w: %v", errClientDisconnected, writeErr)
			}
			written += int64(n)
			pending += n
		}
		if pending > 0 && (pending >= tunnelFlushBytes ||
			n < len(buffer) ||
			time.Since(lastFlush) >= tunnelFlushInterval) {
			flusher.Flush()
			pending = 0
			lastFlush = time.Now()
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return written, nil
			}
			return written, err
		}
	}
}

// tunnelWriteDeadlineWriter extends the client write deadline on every write.
// Without it an HTTP/1.1 client that stops reading blocks Write forever: the
// server has no WriteTimeout (it is a total-duration limit and would cut
// long-lived streams). Extending the deadline per write keeps an active stream
// alive, while a write that makes no progress for the configured interval fails
// and closes the tunnel. HTTP/2 does not need this: HTTP2Config.WriteByteTimeout
// already closes a connection whose writes stop making progress.
type writeDeadlineSetter interface {
	SetWriteDeadline(time.Time) error
}

type responseUnwrapper interface {
	Unwrap() http.ResponseWriter
}

type tunnelWriteDeadlineWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
	timeout    time.Duration
}

func newTunnelWriteDeadlineWriter(w http.ResponseWriter, timeout time.Duration) *tunnelWriteDeadlineWriter {
	return &tunnelWriteDeadlineWriter{
		ResponseWriter: w,
		timeout:        timeout,
	}
}

func (w *tunnelWriteDeadlineWriter) setWriteDeadline(deadline time.Time) {
	// net/http's server response implements SetWriteDeadline directly; skip
	// constructing a ResponseController (and its per-call interface walk) on
	// the hot path. Only wrapped writers that expose Unwrap can still reach an
	// underlying implementation through ResponseController.
	if setter, ok := w.ResponseWriter.(writeDeadlineSetter); ok {
		_ = setter.SetWriteDeadline(deadline)
		return
	}
	if _, ok := w.ResponseWriter.(responseUnwrapper); !ok {
		return
	}
	if w.controller == nil {
		w.controller = http.NewResponseController(w.ResponseWriter)
	}
	_ = w.controller.SetWriteDeadline(deadline)
}

func (w *tunnelWriteDeadlineWriter) Write(p []byte) (int, error) {
	w.setWriteDeadline(time.Now().Add(w.timeout))
	return w.ResponseWriter.Write(p)
}

// Flush keeps the wrapper an http.Flusher so copyAndFlush still streams.
func (w *tunnelWriteDeadlineWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
		return
	}
	if w.controller == nil {
		w.controller = http.NewResponseController(w.ResponseWriter)
	}
	_ = w.controller.Flush()
}

// clear removes the deadline so a reused keep-alive connection does not inherit
// this response's limit.
func (w *tunnelWriteDeadlineWriter) clear() {
	w.setWriteDeadline(time.Time{})
}

// errUpgradeUnsupported marks a protocol upgrade the current connection cannot
// carry. It is returned before the connection is hijacked, so the caller can
// still write an HTTP error response.
var errUpgradeUnsupported = errors.New("protocol upgrade requires an HTTP/1.1 connection")

// isUpgradeRequest reports whether the client asked to switch protocols
// (WebSocket and friends): the Connection header must contain the "upgrade"
// token and Upgrade must name the new protocol.
func isUpgradeRequest(r *http.Request) bool {
	return headerHasToken(r.Header, "Connection", "upgrade") &&
		strings.TrimSpace(r.Header.Get("Upgrade")) != ""
}

// headerHasToken reports whether a comma-separated header contains token,
// compared case-insensitively (Connection: keep-alive, Upgrade).
func headerHasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// serveUpgraded relays an HTTP/1.1 protocol switch. The client connection is
// hijacked and the 101 response is written by hand (net/http's ResponseWriter
// would frame the reply as a normal response), then bytes are copied in both
// directions until either side closes. The upstream body of a 101 is an
// io.ReadWriteCloser, which is the write half of the upgraded socket.
func serveUpgraded(w http.ResponseWriter, response *http.Response, requestID string) error {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return errUpgradeUnsupported
	}
	upgraded, ok := response.Body.(io.ReadWriteCloser)
	if !ok {
		return errors.New("upstream did not return an upgraded connection")
	}
	clientConn, bufrw, err := hijacker.Hijack()
	if err != nil {
		return err
	}
	// From here the connection belongs to us; net/http will not write to it.
	header := response.Header.Clone()
	if header == nil {
		header = make(http.Header)
	}
	header.Set("X-Request-ID", requestID)
	if err := writeSwitchingProtocols(bufrw, header); err != nil {
		_ = clientConn.Close()
		_ = upgraded.Close()
		return err
	}

	done := make(chan struct{}, 2)
	go func() {
		// The bufio.Reader may already hold bytes the client sent right after
		// the handshake, so read through it rather than from the raw conn.
		copyUpgraded(upgraded, bufrw.Reader)
		done <- struct{}{}
	}()
	go func() {
		copyUpgraded(clientConn, upgraded)
		done <- struct{}{}
	}()
	<-done
	// One direction ended (or failed). Closing both sides unblocks the other
	// copy; wait for it so the handler does not return while it still runs.
	_ = clientConn.Close()
	_ = upgraded.Close()
	<-done
	return nil
}

// upgradeCopyBufferSize matches io.Copy's internal buffer size. The pool only
// backs the generic fallback: net.TCPConn and bufio.Reader expose
// ReaderFrom/WriterTo, which keep the zero-copy/sendfile paths intact.
const upgradeCopyBufferSize = 32 * 1024

var upgradeCopyBufferPool = sync.Pool{
	New: func() any {
		buffer := make([]byte, upgradeCopyBufferSize)
		return &buffer
	},
}

func copyUpgraded(dst io.Writer, src io.Reader) {
	if readerFrom, ok := dst.(io.ReaderFrom); ok {
		_, _ = readerFrom.ReadFrom(src)
		return
	}
	if writerTo, ok := src.(io.WriterTo); ok {
		_, _ = writerTo.WriteTo(dst)
		return
	}
	buffer := upgradeCopyBufferPool.Get().(*[]byte)
	_, _ = io.CopyBuffer(dst, src, *buffer)
	upgradeCopyBufferPool.Put(buffer)
}

// writeSwitchingProtocols writes the 101 status line and the upstream headers.
// The upgraded connection has no message framing, so Content-Length,
// Transfer-Encoding and Trailer are omitted; everything else (notably Upgrade,
// Connection and Sec-WebSocket-Accept) has to reach the client verbatim.
func writeSwitchingProtocols(bufrw *bufio.ReadWriter, header http.Header) error {
	if _, err := bufrw.WriteString("HTTP/1.1 101 Switching Protocols\r\n"); err != nil {
		return err
	}
	for key, values := range header {
		switch strings.ToLower(key) {
		case "content-length", "transfer-encoding", "trailer":
			continue
		}
		for _, value := range values {
			if _, err := bufrw.WriteString(key + ": " + value + "\r\n"); err != nil {
				return err
			}
		}
	}
	if _, err := bufrw.WriteString("\r\n"); err != nil {
		return err
	}
	return bufrw.Flush()
}
