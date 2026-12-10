package routes

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"relay-api/internal/config"
	"relay-api/internal/db"
	"relay-api/internal/executorhub"
	"relay-api/internal/httperr"
	"relay-api/internal/middleware"
	"relay-api/internal/util"
)

// AIExecutorAdmin serves /admin/ai-executors and enrollment management.
type AIExecutorAdmin struct {
	secrets *util.SecretBox
	cfg     config.Config
	hub     *executorhub.Hub
}

func NewAIExecutorAdmin(secrets *util.SecretBox, cfg config.Config, hub *executorhub.Hub) *AIExecutorAdmin {
	return &AIExecutorAdmin{secrets: secrets, cfg: cfg, hub: hub}
}

func (h *AIExecutorAdmin) Register(mux *http.ServeMux) {
	mux.HandleFunc("/admin/ai-executors", h.executors)
	mux.HandleFunc("/admin/ai-executors/adapters", h.executorAdapters)
	mux.HandleFunc("/admin/ai-executors/enrollment", h.enrollment)
	mux.HandleFunc("/admin/ai-executors/enrollment/rotate", h.enrollmentRotate)
	mux.HandleFunc("/admin/ai-executors/{id}", h.executorByID)
	mux.HandleFunc("/admin/ai-executors/{id}/token/reset", h.executorResetToken)
	mux.HandleFunc("/admin/ai-executors/{id}/offline", h.executorOffline)
	mux.HandleFunc("/admin/ai-executors/{id}/online", h.executorOnline)
	mux.HandleFunc("/admin/ai-executors/{id}/auth", h.executorAuth)
}

func (h *AIExecutorAdmin) executorAdapters(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	httperr.WriteJSON(w, http.StatusOK, map[string][]string{"data": configuredExecutorAdapters(h.cfg)})
}

func configuredExecutorAdapters(cfg config.Config) []string {
	if len(cfg.AIExecutorAllowedAdapters) == 0 {
		return []string{"opencode"}
	}
	data := make([]string, 0, len(cfg.AIExecutorAllowedAdapters))
	seen := make(map[string]struct{}, len(cfg.AIExecutorAllowedAdapters))
	for _, adapter := range cfg.AIExecutorAllowedAdapters {
		adapter = strings.TrimSpace(adapter)
		if adapter == "" {
			continue
		}
		if _, ok := seen[adapter]; ok {
			continue
		}
		seen[adapter] = struct{}{}
		data = append(data, adapter)
	}
	return data
}

func executorAdapterAllowed(cfg config.Config, adapter string) bool {
	for _, allowed := range configuredExecutorAdapters(cfg) {
		if allowed == adapter {
			return true
		}
	}
	return false
}

type aiExecutorDTO struct {
	ID                int64   `json:"id"`
	Name              string  `json:"name"`
	GroupName         string  `json:"group_name"`
	Adapter           string  `json:"adapter"`
	Model             string  `json:"model"`
	ConfigPath        string  `json:"config_path"`
	StateFile         string  `json:"state_file"`
	ExpiresAt         int64   `json:"expires_at"`
	Transport         string  `json:"transport"`
	PollIntervalMs    int     `json:"poll_interval_ms"`
	MaxConcurrency    int     `json:"max_concurrency"`
	Enabled           int     `json:"enabled"`
	Online            bool    `json:"online"`
	Busy              bool    `json:"busy"`
	Status            string  `json:"status"`
	CurrentTaskID     *int64  `json:"current_task_id"`
	RunningExecutions int     `json:"running_executions"`
	TokenPrefix       string  `json:"token_prefix"`
	InstanceID        *string `json:"instance_id"`
	RegisteredVia     string  `json:"registered_via"`
	Hostname          *string `json:"hostname"`
	Version           *string `json:"version"`
	LastSeenAt        *int64  `json:"last_seen_at"`
	LastError         *string `json:"last_error"`
	RegisteredAt      *int64  `json:"registered_at"`
	CreatedAt         int64   `json:"created_at"`
	UpdatedAt         int64   `json:"updated_at"`
}

func (h *AIExecutorAdmin) toDTO(status db.AIExecutorStatus, now int64) aiExecutorDTO {
	row := status.AIExecutorRow
	online := row.Enabled && row.LastSeenAt != nil && now-*row.LastSeenAt <= int64(h.cfg.AIExecutorOfflineSec)*1000
	state := "offline"
	switch {
	case !row.Enabled:
		state = "disabled"
	case status.RunningExecutions > 0 && online:
		state = "busy"
	case online:
		state = "idle"
	}
	return aiExecutorDTO{
		ID: row.ID, Name: row.Name, GroupName: row.GroupName, Adapter: row.Adapter,
		Model: row.Model, ConfigPath: row.ConfigPath, StateFile: row.StateFile, ExpiresAt: row.TokenExpiresAt,
		Transport: row.Transport, PollIntervalMs: row.PollIntervalMs,
		MaxConcurrency: row.MaxConcurrency, Enabled: boolInt(row.Enabled),
		Online: online, Busy: status.RunningExecutions > 0, Status: state,
		CurrentTaskID: status.CurrentTaskID, RunningExecutions: status.RunningExecutions,
		TokenPrefix: row.TokenPrefix, InstanceID: row.InstanceID,
		RegisteredVia: row.RegisteredVia, Hostname: row.Hostname, Version: row.Version,
		LastSeenAt: row.LastSeenAt, LastError: row.LastError,
		RegisteredAt: row.RegisteredAt, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

func (h *AIExecutorAdmin) executors(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		statuses, err := db.ListAIExecutorStatus()
		if err != nil {
			internalError(w, "list ai executors", err)
			return
		}
		now := time.Now().UnixMilli()
		data := make([]aiExecutorDTO, 0, len(statuses))
		for _, status := range statuses {
			data = append(data, h.toDTO(status, now))
		}
		httperr.WriteJSON(w, http.StatusOK, map[string]any{"data": data})
	case http.MethodPost:
		h.createExecutor(w, r)
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

func (h *AIExecutorAdmin) createExecutor(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name           string `json:"name"`
		Group          string `json:"group"`
		Adapter        string `json:"adapter"`
		Model          string `json:"model"`
		Transport      string `json:"transport"`
		PollIntervalMs *int   `json:"pollIntervalMs"`
		MaxConcurrency *int   `json:"maxConcurrency"`
	}
	if _, ok := decodeBody(w, r, &body); !ok {
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		invalidRequest(w, "name is required")
		return
	}
	group, ok := normalizeExecutorGroup(body.Group)
	if !ok {
		invalidRequest(w, "group must match [A-Za-z0-9][A-Za-z0-9_-]{0,31}")
		return
	}
	adapter := strings.TrimSpace(body.Adapter)
	if adapter == "" {
		adapter = "opencode"
	}
	if !executorAdapterAllowed(h.cfg, adapter) {
		invalidRequest(w, "adapter is not enabled by AI_EXECUTOR_ALLOWED_ADAPTERS")
		return
	}
	transport := strings.TrimSpace(body.Transport)
	if transport == "" {
		transport = "h2"
	}
	if transport != "h2" && transport != "websocket" && transport != "poll" {
		invalidRequest(w, "transport must be h2, websocket or poll")
		return
	}
	poll := h.cfg.AIExecutorPollIntervalMs
	if body.PollIntervalMs != nil && *body.PollIntervalMs >= 1000 {
		poll = *body.PollIntervalMs
	}
	max := 1
	if body.MaxConcurrency != nil && *body.MaxConcurrency > 0 {
		max = *body.MaxConcurrency
	}
	raw := "aex_" + util.RandomToken(40)
	enc, err := h.secrets.Encrypt(raw)
	if err != nil {
		internalError(w, "encrypt executor token", err)
		return
	}
	var createdBy *int64
	if auth := middleware.AdminAuthFrom(r.Context()); auth != nil && auth.User != nil {
		createdBy = &auth.User.ID
	}
	executor, err := db.CreateAIExecutor(db.NewAIExecutor{
		Name: name, GroupName: group, Adapter: adapter, Model: body.Model, Transport: transport,
		PollIntervalMs: poll, MaxConcurrency: max, Enabled: true,
		RegisteredVia: "admin", TokenHash: util.SHA256Hex(raw), TokenEnc: enc,
		TokenPrefix: prefixToken(raw), TokenRotatedAt: nowMs(), CreatedBy: createdBy,
	})
	if err != nil {
		if isUniqueViolation(err) {
			httperr.Write(w, http.StatusConflict, "Executor name already exists", "invalid_request_error", "constraint_violation")
			return
		}
		internalError(w, "create ai executor", err)
		return
	}
	_ = db.RecordAudit("ai_executor_create", "ai_executor:"+strconv.FormatInt(executor.ID, 10), clientIP(r))
	w.Header().Set("Cache-Control", "no-store")
	httperr.WriteJSON(w, http.StatusCreated, map[string]any{
		"executor": h.toDTO(db.AIExecutorStatus{AIExecutorRow: *executor}, time.Now().UnixMilli()),
		"token":    raw,
		"auth":     h.authPayload(r, *executor, raw),
	})
}

func (h *AIExecutorAdmin) executorByID(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	switch r.Method {
	case http.MethodGet:
		executor, err := db.GetAIExecutor(id)
		if err != nil {
			internalError(w, "get ai executor", err)
			return
		}
		if executor == nil {
			httperr.NotFound(w)
			return
		}
		status := db.AIExecutorStatus{AIExecutorRow: *executor}
		if statuses, err := db.ListAIExecutorStatus(); err == nil {
			for _, candidate := range statuses {
				if candidate.ID == executor.ID {
					status = candidate
					break
				}
			}
		}
		httperr.WriteJSON(w, http.StatusOK, h.toDTO(status, time.Now().UnixMilli()))
	case http.MethodPut:
		h.updateExecutor(w, r, id)
	case http.MethodDelete:
		force := strings.TrimSpace(r.URL.Query().Get("force")) == "1"
		removed, err := db.DeleteAIExecutor(id, force)
		if err != nil {
			invalidRequest(w, err.Error())
			return
		}
		if !removed {
			httperr.NotFound(w)
			return
		}
		_ = db.RecordAudit("ai_executor_delete", "ai_executor:"+strconv.FormatInt(id, 10), clientIP(r))
		httperr.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		methodNotAllowed(w, "GET, PUT, DELETE")
	}
}

func (h *AIExecutorAdmin) updateExecutor(w http.ResponseWriter, r *http.Request, id int64) {
	var body struct {
		Name           *string `json:"name"`
		Group          *string `json:"group"`
		Adapter        *string `json:"adapter"`
		Model          *string `json:"model"`
		ConfigPath     *string `json:"configPath"`
		StateFile      *string `json:"stateFile"`
		ExpiresAt      *int64  `json:"expiresAt"`
		Transport      *string `json:"transport"`
		PollIntervalMs *int    `json:"pollIntervalMs"`
		MaxConcurrency *int    `json:"maxConcurrency"`
		Enabled        *bool   `json:"enabled"`
	}
	if _, ok := decodeBody(w, r, &body); !ok {
		return
	}
	if body.Name != nil && strings.TrimSpace(*body.Name) == "" {
		invalidRequest(w, "name must not be empty")
		return
	}
	if body.Group != nil {
		group, ok := normalizeExecutorGroup(*body.Group)
		if !ok {
			invalidRequest(w, "group must match [A-Za-z0-9][A-Za-z0-9_-]{0,31}")
			return
		}
		body.Group = &group
	}
	if body.Transport != nil {
		switch *body.Transport {
		case "h2", "websocket", "poll":
		default:
			invalidRequest(w, "transport must be h2, websocket or poll")
			return
		}
	}
	if body.PollIntervalMs != nil && *body.PollIntervalMs < 1000 {
		invalidRequest(w, "pollIntervalMs must be at least 1000")
		return
	}
	if body.MaxConcurrency != nil && *body.MaxConcurrency < 1 {
		invalidRequest(w, "maxConcurrency must be positive")
		return
	}
	if body.ConfigPath != nil {
		path, ok := validateExecutorLocalPath(*body.ConfigPath)
		if !ok {
			invalidRequest(w, "configPath must be a non-empty path shorter than 4096 characters")
			return
		}
		body.ConfigPath = &path
	}
	if body.StateFile != nil {
		path, ok := validateExecutorLocalPath(*body.StateFile)
		if !ok {
			invalidRequest(w, "stateFile must be a non-empty path shorter than 4096 characters")
			return
		}
		body.StateFile = &path
	}
	if body.ExpiresAt != nil && *body.ExpiresAt < 0 {
		invalidRequest(w, "expiresAt must be zero (never) or a future timestamp")
		return
	}
	if body.ExpiresAt != nil && *body.ExpiresAt > 0 && *body.ExpiresAt <= nowMs() {
		invalidRequest(w, "expiresAt must be in the future")
		return
	}
	executor, err := db.UpdateAIExecutor(id, db.AIExecutorPatch{
		Name: body.Name, GroupName: body.Group, Adapter: body.Adapter, Model: body.Model,
		ConfigPath: body.ConfigPath, StateFile: body.StateFile,
		TokenExpiresAt: body.ExpiresAt, Transport: body.Transport,
		PollIntervalMs: body.PollIntervalMs, MaxConcurrency: body.MaxConcurrency,
		Enabled: body.Enabled,
	})
	if err != nil {
		if isUniqueViolation(err) {
			httperr.Write(w, http.StatusConflict, "Executor name already exists", "invalid_request_error", "constraint_violation")
			return
		}
		internalError(w, "update ai executor", err)
		return
	}
	if executor == nil {
		httperr.NotFound(w)
		return
	}
	_ = db.RecordAudit("ai_executor_update", "ai_executor:"+strconv.FormatInt(id, 10), clientIP(r))
	httperr.WriteJSON(w, http.StatusOK, h.toDTO(db.AIExecutorStatus{AIExecutorRow: *executor}, time.Now().UnixMilli()))
}

func (h *AIExecutorAdmin) executorResetToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	executor, err := db.GetAIExecutor(id)
	if err != nil {
		internalError(w, "get ai executor", err)
		return
	}
	if executor == nil {
		httperr.NotFound(w)
		return
	}
	raw := "aex_" + util.RandomToken(40)
	enc, err := h.secrets.Encrypt(raw)
	if err != nil {
		internalError(w, "encrypt executor token", err)
		return
	}
	updated, err := db.ResetAIExecutorToken(id, util.SHA256Hex(raw), enc, prefixToken(raw))
	if err != nil {
		internalError(w, "reset executor token", err)
		return
	}
	_ = db.RecordAudit("ai_executor_token_reset", "ai_executor:"+strconv.FormatInt(id, 10), clientIP(r))
	if h.hub != nil {
		h.hub.Notify(id)
	}
	w.Header().Set("Cache-Control", "no-store")
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"executor": h.toDTO(db.AIExecutorStatus{AIExecutorRow: *updated}, time.Now().UnixMilli()),
		"token":    raw,
		"auth":     h.authPayload(r, *updated, raw),
	})
}

func (h *AIExecutorAdmin) executorOffline(w http.ResponseWriter, r *http.Request) {
	h.setEnabled(w, r, false)
}

func (h *AIExecutorAdmin) executorOnline(w http.ResponseWriter, r *http.Request) {
	h.setEnabled(w, r, true)
}

func (h *AIExecutorAdmin) setEnabled(w http.ResponseWriter, r *http.Request, enabled bool) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	executor, err := db.SetAIExecutorEnabled(id, enabled)
	if err != nil {
		internalError(w, "set executor enabled", err)
		return
	}
	if executor == nil {
		httperr.NotFound(w)
		return
	}
	action := "ai_executor_online"
	if !enabled {
		action = "ai_executor_offline"
	}
	_ = db.RecordAudit(action, "ai_executor:"+strconv.FormatInt(id, 10), clientIP(r))
	if h.hub != nil {
		h.hub.Notify(id)
	}
	httperr.WriteJSON(w, http.StatusOK, h.toDTO(db.AIExecutorStatus{AIExecutorRow: *executor}, time.Now().UnixMilli()))
}

func (h *AIExecutorAdmin) executorAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	if !middleware.IsAdminAuth(middleware.AdminAuthFrom(r.Context())) {
		forbiddenRole(w, "Your account has read-only access")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	executor, err := db.GetAIExecutor(id)
	if err != nil {
		internalError(w, "get ai executor", err)
		return
	}
	if executor == nil {
		httperr.NotFound(w)
		return
	}
	raw, err := h.secrets.Decrypt(executor.TokenEnc)
	if err != nil {
		internalError(w, "decrypt executor token", err)
		return
	}
	_ = db.RecordAudit("ai_executor_auth_copy", "ai_executor:"+strconv.FormatInt(id, 10), clientIP(r))
	w.Header().Set("Cache-Control", "no-store")
	httperr.WriteJSON(w, http.StatusOK, h.authPayload(r, *executor, raw))
}

// -------------------------------------------------------------- enrollment

func (h *AIExecutorAdmin) enrollment(w http.ResponseWriter, r *http.Request) {
	if !middleware.IsAdminAuth(middleware.AdminAuthFrom(r.Context())) {
		forbiddenRole(w, "Your account has read-only access")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		token, expires, err := h.enrollmentToken()
		if err != nil {
			internalError(w, "get enrollment token", err)
			return
		}
		httperr.WriteJSON(w, http.StatusOK, h.enrollmentPayload(r, token, expires))
	case http.MethodPut:
		if h.cfg.AIExecutorEnrollToken != "" {
			invalidRequest(w, "enrollment token is managed by AI_EXECUTOR_ENROLL_TOKEN")
			return
		}
		var body struct {
			ExpiresAt *int64 `json:"expiresAt"`
		}
		if _, ok := decodeBody(w, r, &body); !ok {
			return
		}
		expires := int64(0)
		if body.ExpiresAt != nil {
			expires = *body.ExpiresAt
		}
		if err := db.SetExecutorEnrollmentExpiry(expires); err != nil {
			internalError(w, "set enrollment expiry", err)
			return
		}
		token, actual, err := h.enrollmentToken()
		if err != nil {
			internalError(w, "get enrollment token", err)
			return
		}
		httperr.WriteJSON(w, http.StatusOK, h.enrollmentPayload(r, token, actual))
	default:
		methodNotAllowed(w, "GET, PUT")
	}
}

func (h *AIExecutorAdmin) enrollmentToken() (string, int64, error) {
	if h.cfg.AIExecutorEnrollToken != "" {
		return h.cfg.AIExecutorEnrollToken, h.cfg.AIExecutorEnrollExpiresAt, nil
	}
	return db.GetExecutorEnrollmentToken(h.secrets)
}

func (h *AIExecutorAdmin) enrollmentRotate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if !middleware.IsAdminAuth(middleware.AdminAuthFrom(r.Context())) {
		forbiddenRole(w, "Your account has read-only access")
		return
	}
	if h.cfg.AIExecutorEnrollToken != "" {
		invalidRequest(w, "enrollment token is managed by AI_EXECUTOR_ENROLL_TOKEN")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var body struct {
		ExpiresAt *int64 `json:"expiresAt"`
	}
	if _, ok := decodeBody(w, r, &body); !ok {
		return
	}
	expires := int64(0)
	if body.ExpiresAt != nil {
		expires = *body.ExpiresAt
	}
	token, err := db.RotateExecutorEnrollmentToken(h.secrets, expires)
	if err != nil {
		internalError(w, "rotate enrollment token", err)
		return
	}
	_ = db.RecordAudit("ai_executor_enrollment_rotate", "ai_executor_settings:1", clientIP(r))
	httperr.WriteJSON(w, http.StatusOK, h.enrollmentPayload(r, token, expires))
}

func (h *AIExecutorAdmin) enrollmentPayload(r *http.Request, token string, expires int64) map[string]any {
	path := authConfigPath(r)
	model := authModel(r, h.cfg.AIExecutorDefaultModel)
	mode := "enroll"
	cfg := h.executorConfigForEnrollment(h.publicBaseURL(r), token, model)
	return map[string]any{
		"enrollment": map[string]any{
			"token": token, "token_prefix": prefixToken(token),
			"expires_at": expires, "permanent": expires == 0,
			"updated_at": nowMs(),
		},
		"auth": map[string]any{
			"mode": mode, "config_path": path,
			"command": "relay-executor serve --config " + shellQuote(path),
			"config":  cfg,
		},
	}
}

func (h *AIExecutorAdmin) authPayload(r *http.Request, executor db.AIExecutorRow, token string) map[string]any {
	path := authConfigPathFor(r, executor.ConfigPath)
	if path == "" {
		path = "/etc/relay-executor/executor.json"
	}
	fallback := h.cfg.AIExecutorDefaultModel
	if executor.Model != "" {
		fallback = executor.Model
	}
	model := authModel(r, fallback)
	cfg := map[string]any{
		"server_url":      h.publicBaseURL(r),
		"token":           token,
		"name":            executor.Name,
		"group":           executor.GroupName,
		"adapter":         executor.Adapter,
		"transport":       executor.Transport,
		"model":           model,
		"poll_interval":   strconv.Itoa(executor.PollIntervalMs) + "ms",
		"max_concurrency": executor.MaxConcurrency,
		"state_file":      executor.StateFile,
	}
	inline := "relay-executor serve --server " + h.publicBaseURL(r) +
		" --token " + token + " --name " + executor.Name + " --group " + executor.GroupName +
		" --adapter " + executor.Adapter + " --transport " + executor.Transport +
		" --state-file " + shellQuote(executor.StateFile)
	if model != "" {
		inline += " --model " + model
	}
	return map[string]any{
		"mode":           "command",
		"config_path":    path,
		"command":        "relay-executor serve --config " + shellQuote(path),
		"config":         cfg,
		"inline_command": inline,
	}
}

func validateExecutorLocalPath(value string) (string, bool) {
	path := strings.TrimSpace(value)
	return path, path != "" && len(path) <= 4096 && !strings.ContainsRune(path, '\x00')
}

func (h *AIExecutorAdmin) executorConfigForEnrollment(baseURL, token, model string) map[string]any {
	return map[string]any{
		"server_url":       baseURL,
		"enrollment_token": token,
		"name":             "build-01",
		"group":            "default",
		"adapter":          "opencode",
		"model":            model,
		"transport":        "h2",
		"poll_interval":    "5s",
		"max_concurrency":  1,
		"state_file":       "/var/lib/relay-executor/state.json",
	}
}

func (h *AIExecutorAdmin) publicBaseURL(r *http.Request) string {
	if h.cfg.PublicBaseURL != "" {
		return strings.TrimRight(h.cfg.PublicBaseURL, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		scheme = strings.Split(proto, ",")[0]
	}
	return scheme + "://" + r.Host
}

func authConfigPath(r *http.Request) string {
	return authConfigPathFor(r, "/etc/relay-executor/executor.json")
}

func authConfigPathFor(r *http.Request, fallback string) string {
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		path = strings.TrimSpace(fallback)
	}
	return path
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func authModel(r *http.Request, fallback string) string {
	if value := strings.TrimSpace(r.URL.Query().Get("model")); value != "" {
		return value
	}
	return fallback
}

func prefixToken(raw string) string {
	if len(raw) > 12 {
		return raw[:12]
	}
	return raw
}
