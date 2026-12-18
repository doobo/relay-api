package routes

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"relay-api/internal/config"
	"relay-api/internal/db"
	"relay-api/internal/httperr"
	"relay-api/internal/middleware"
	"relay-api/internal/util"
)

// ForwardRoutes serves the JSON forwarder mounted at /open/* (and, later, the
// same logic on /free with a different handler). It maps a request path to an
// API config, applies the config's templates and forwards the result.
type ForwardRoutes struct {
	cfg     config.Config
	secrets *util.SecretBox
	route   string
}

// NewForwardRoutes builds the forwarder for a mount ("open"/"free").
func NewForwardRoutes(cfg config.Config, secrets *util.SecretBox, route string) *ForwardRoutes {
	return &ForwardRoutes{cfg: cfg, secrets: secrets, route: route}
}

// Register mounts the catch-all handler under prefix.
func (h *ForwardRoutes) Register(mux *http.ServeMux, prefix string) {
	mux.HandleFunc(prefix+"/{path...}", h.handle)
}

func (h *ForwardRoutes) handle(w http.ResponseWriter, r *http.Request) {
	auth := middleware.APIAuthFrom(r.Context())
	requestID := middleware.RequestID(r.Context())
	clientIP := util.ClientIP(r)
	startedAt := time.Now()

	configPath := strings.Trim(r.PathValue("path"), "/")
	apiConfig, rest, err := db.ResolveAPIConfig(configPath, h.route)
	if err != nil {
		internalError(w, "resolve api config", err)
		return
	}
	if apiConfig == nil {
		message := "API config '" + configPath + "' not found"
		if wildcard, _ := db.FindWildcardConfigBelow(configPath, h.route); wildcard != "" {
			message = "API config '" + configPath + "' not found - '" + wildcard +
				"' only matches paths below it, e.g. /" + h.route + "/" + configPath + "/<id>"
		}
		httperr.Write(w, http.StatusNotFound, message, "not_found_error", "config_not_found")
		return
	}

	// API-config permission (allowed_apis); empty = unrestricted.
	if auth != nil {
		allowed := auth.Key.AllowedAPIList()
		if len(allowed) > 0 && !containsString(allowed, apiConfig.Name) {
			httperr.Write(w, http.StatusForbidden, "API config '"+apiConfig.Name+"' is not allowed for this API key", "permission_error", "config_not_allowed")
			return
		}
	}

	var targetURL *string
	var upstreamHeaders http.Header
	var headerSnapshots func() (*string, *string)
	if h.cfg.UsageHeaderSnapshots {
		headerSnapshots = func() (*string, *string) {
			return snapshotHTTPHeaders(r.Header), snapshotHTTPHeaders(upstreamHeaders)
		}
	}
	record := func(status int, errMsg *string) {
		var keyPtr *int64
		if auth != nil {
			keyID := auth.Key.ID
			keyPtr = &keyID
		}
		configID := apiConfig.ID
		latency := time.Since(startedAt).Milliseconds()
		ip := clientIP
		db.RecordUsageAsync(db.UsageRecord{
			RequestID:       requestID,
			APIKeyID:        keyPtr,
			Kind:            "api",
			APIConfigID:     &configID,
			TargetURL:       targetURL,
			LatencyMs:       &latency,
			Status:          &status,
			Error:           errMsg,
			ClientIP:        &ip,
			HeaderSnapshots: headerSnapshots,
		})
	}

	clientMethod := r.Method
	method := util.ResolveUpstreamMethod(apiConfig.Method, clientMethod)

	rawBody := middleware.RequestBody(r.Context())
	staticHeaders, dynamicHeaders := configHeaderPlan(apiConfig)
	requestTemplate := configRequestTemplate(apiConfig)
	needsTemplateContext := len(dynamicHeaders) > 0 ||
		(requestTemplate != nil && requestTemplate.Dynamic())

	// The template context is only built when a template actually references
	// it. A plain passthrough request skips the JSON parse and the header/query
	// maps entirely.
	var templateContext map[string]any
	if needsTemplateContext {
		var clientBody any
		if clientMethod != http.MethodGet && clientMethod != http.MethodHead && len(rawBody) > 0 {
			var parsed any
			if json.Unmarshal(rawBody, &parsed) == nil {
				clientBody = parsed
			} else {
				clientBody = string(rawBody)
			}
		}
		// Template contexts are plain map[string]any so {{headers.x}} /
		// {{query.x}} lookups work (lookupPath only descends into
		// JSON-shaped maps).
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
		templateContext = map[string]any{"body": clientBody, "headers": headersContext, "query": queryContext}
	}

	var renderedConfigHeaders map[string]string
	if len(staticHeaders)+len(dynamicHeaders) > 0 {
		renderedConfigHeaders = make(map[string]string, len(staticHeaders)+len(dynamicHeaders))
		for key, value := range staticHeaders {
			renderedConfigHeaders[key] = value
		}
		for key, template := range dynamicHeaders {
			renderedConfigHeaders[key] = asString(template.Render(templateContext))
		}
	}
	upstreamHeaders = util.ForwardedRequestHeader(r.Header)
	for key, value := range renderedConfigHeaders {
		upstreamHeaders.Set(key, value)
	}
	upstreamHeaders.Set("x-request-id", requestID)

	if apiConfig.APIKey != nil && *apiConfig.APIKey != "" {
		plaintext, err := configAPIKey(h.secrets, apiConfig)
		if err != nil {
			internalError(w, "decrypt api config key", err)
			return
		}
		if plaintext != "" && !hasHeader(upstreamHeaders, "authorization") {
			upstreamHeaders.Set("authorization", "Bearer "+plaintext)
		}
	}

	parsedURL, err := configUpstreamURL(apiConfig)
	if err != nil {
		invalidRequest(w, err.Error())
		return
	}
	if rest != "" {
		parsedURL.Path = strings.TrimRight(parsedURL.Path, "/") + "/" + rest
	}
	parsedURL.RawQuery = r.URL.RawQuery
	target := parsedURL.Scheme + "://" + parsedURL.Host + parsedURL.Path
	targetURL = &target

	var requestBody io.Reader
	if requestTemplate != nil {
		upstreamBody, unresolved := requestTemplate.RenderAndFindUnresolved(templateContext)
		if len(unresolved) > 0 {
			message := "Request template has unresolved placeholders: " + strings.Join(unresolved, ", ")
			invalidRequest(w, message)
			record(http.StatusBadRequest, &message)
			return
		}
		if method != http.MethodGet && method != http.MethodHead && upstreamBody != nil {
			reader, err := requestBodyReader(upstreamBody)
			if err != nil {
				internalError(w, "marshal upstream body", err)
				return
			}
			requestBody = reader
		}
	} else if method != http.MethodGet && method != http.MethodHead &&
		clientMethod != http.MethodGet && clientMethod != http.MethodHead && len(rawBody) > 0 {
		// Pure passthrough: reuse the bytes BodyParser already buffered rather
		// than decoding and re-encoding the JSON body.
		requestBody = bytes.NewReader(rawBody)
	}

	timeoutMs := apiConfig.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = h.cfg.RequestTimeoutMs
	}

	response, err := util.FetchUpstream(r.Context(), "", util.FetchOptions{
		Method:    method,
		Header:    upstreamHeaders,
		Body:      requestBody,
		TimeoutMs: timeoutMs,
		URL:       parsedURL,
		OwnURL:    true,
		H2C:       apiConfig.UpstreamH2C,
	})
	if err != nil {
		message := err.Error()
		if errors.Is(err, util.ErrUpstreamTimeout) {
			httperr.Write(w, http.StatusGatewayTimeout, "Upstream request timed out", "upstream_error", "upstream_timeout")
			record(http.StatusGatewayTimeout, &message)
			return
		}
		httperr.Write(w, http.StatusBadGateway, message, "upstream_error", "upstream_error")
		record(http.StatusBadGateway, &message)
		return
	}
	defer response.Body.Close()

	responseTemplate := configResponseTemplate(apiConfig)
	if responseTemplate != nil && response.StatusCode < 300 {
		data, err := io.ReadAll(response.Body)
		if err != nil {
			message := err.Error()
			httperr.Write(w, http.StatusBadGateway, message, "upstream_error", "upstream_error")
			record(http.StatusBadGateway, &message)
			return
		}
		var upstreamJSON any
		if err := json.Unmarshal(data, &upstreamJSON); err != nil {
			httperr.Write(w, http.StatusBadGateway, "Upstream returned non-JSON response but response template is configured", "upstream_error", "upstream_error")
			record(http.StatusBadGateway, stringPtr("Response template configured but upstream returned non-JSON"))
			return
		}
		bodyContext := map[string]any{"data": upstreamJSON}
		rendered, unresolved := responseTemplate.RenderAndFindUnresolved(bodyContext)
		if len(unresolved) > 0 {
			message := "Response template has unresolved placeholders: " + strings.Join(unresolved, ", ")
			httperr.Write(w, http.StatusBadGateway, message, "upstream_error", "upstream_error")
			record(http.StatusBadGateway, &message)
			return
		}
		encoded, err := json.Marshal(rendered)
		if err != nil {
			internalError(w, "marshal rendered response", err)
			return
		}
		writeUpstreamHeaders(w, response.Header, requestID)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(encoded)
		record(response.StatusCode, nil)
		return
	}

	// Pure passthrough.
	writeUpstreamHeaders(w, response.Header, requestID)
	declaredTrailers := declareTrailers(w, response.Trailer)
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
	forwardTrailers(w, response.Trailer, declaredTrailers)
	record(response.StatusCode, nil)
}

func writeUpstreamHeaders(w http.ResponseWriter, header http.Header, requestID string) {
	util.CopyResponseHeaders(w.Header(), header)
	w.Header().Set("X-Request-ID", requestID)
}

// requestBodyReader turns a rendered template result into an upstream reader.
func requestBodyReader(value any) (io.Reader, error) {
	if text, ok := value.(string); ok {
		return strings.NewReader(text), nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(encoded), nil
}

// configHeaderTemplates returns the config's pre-compiled header templates,
// falling back to a per-request compile for rows that did not come through the
// enabled-config cache.
func configHeaderTemplates(config *db.APIConfigRow) map[string]*util.Template {
	if config.ParsedHeaders != nil {
		return config.ParsedHeaders
	}
	headers := parseStringMap(config.Headers)
	if len(headers) == 0 {
		return nil
	}
	templates := make(map[string]*util.Template, len(headers))
	for key, value := range headers {
		templates[key] = util.ParseTemplate(value)
	}
	return templates
}

// configRequestTemplate returns the compiled request template, or nil when the
// config has none.
func configRequestTemplate(config *db.APIConfigRow) *util.Template {
	if config.ParsedRequestTemplate != nil {
		return config.ParsedRequestTemplate
	}
	value := parseJSONValue(config.RequestTemplate)
	if value == nil {
		return nil
	}
	return util.ParseTemplate(value)
}

// configResponseTemplate returns the compiled response template, or nil when
// the config has none.
func configResponseTemplate(config *db.APIConfigRow) *util.Template {
	if config.ParsedResponseTemplate != nil {
		return config.ParsedResponseTemplate
	}
	value := parseJSONValue(config.ResponseTemplate)
	if value == nil {
		return nil
	}
	return util.ParseTemplate(value)
}

// configHeaderPlan splits the config's headers into values that are constant
// (pre-rendered when the enabled-config cache was built) and templates that
// still need the request context. Rows loaded outside the cache fall back to a
// per-request classification, matching the previous behaviour.
func configHeaderPlan(config *db.APIConfigRow) (static map[string]string, dynamic map[string]*util.Template) {
	templates := configHeaderTemplates(config)
	if len(templates) == 0 {
		return nil, nil
	}
	if config.ParsedHeadersDynamic {
		return nil, templates
	}
	if config.ParsedHeadersStatic != nil {
		return config.ParsedHeadersStatic, nil
	}
	static = make(map[string]string, len(templates))
	for key, template := range templates {
		if template.Dynamic() {
			return nil, templates
		}
		static[key] = asString(template.Render(nil))
	}
	return static, nil
}

// parseStringMap decodes a stored JSON object of strings.
func parseStringMap(raw *string) map[string]string {
	if raw == nil || *raw == "" {
		return nil
	}
	var values map[string]string
	if err := json.Unmarshal([]byte(*raw), &values); err != nil {
		return nil
	}
	return values
}

// parseJSONValue decodes a stored JSON value (nil when absent or invalid).
func parseJSONValue(raw *string) any {
	if raw == nil || *raw == "" {
		return nil
	}
	var value any
	if err := json.Unmarshal([]byte(*raw), &value); err != nil {
		return nil
	}
	return value
}

func parseStrings(raw *string) []string {
	if raw == nil || *raw == "" {
		return nil
	}
	var values []string
	if err := json.Unmarshal([]byte(*raw), &values); err != nil {
		return nil
	}
	return values
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// asString renders a template result as a header value.
func asString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		return string(encoded)
	}
}

func hasHeader(headers http.Header, name string) bool {
	for key := range headers {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

func stringPtr(value string) *string {
	return &value
}
