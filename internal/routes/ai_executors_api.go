package routes

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"relay-api/internal/config"
	"relay-api/internal/db"
	"relay-api/internal/executorhub"
	"relay-api/internal/httperr"
	"relay-api/internal/middleware"
	"relay-api/internal/taskprompt"
	"relay-api/internal/util"
)

// AIExecutorAPI is the executor control plane.
type AIExecutorAPI struct {
	cfg     config.Config
	secrets *util.SecretBox
	hub     *executorhub.Hub
	limiter *middleware.RateLimiter
}

func NewAIExecutorAPI(cfg config.Config, secrets *util.SecretBox, hub *executorhub.Hub, limiter *middleware.RateLimiter) *AIExecutorAPI {
	return &AIExecutorAPI{cfg: cfg, secrets: secrets, hub: hub, limiter: limiter}
}

func (h *AIExecutorAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("/api/ai/executors/register", h.register)
	mux.HandleFunc("/api/ai/executors/hello", h.hello)
	mux.HandleFunc("/api/ai/executors/events", h.events)
	mux.HandleFunc("/api/ai/executors/ws", h.ws)
	mux.HandleFunc("/api/ai/executors/claim", h.claim)
	mux.HandleFunc("/api/ai/executors/tasks/{id}/heartbeat", h.heartbeat)
	mux.HandleFunc("/api/ai/executors/tasks/{id}/result", h.result)
	mux.HandleFunc("/api/ai/executors/tasks/{id}/fail", h.fail)
	mux.HandleFunc("/api/ai/executors/tasks/{id}/release", h.release)
}

// RegisterExecutor is exported for the pre-auth route in main.go.
func (h *AIExecutorAPI) RegisterExecutor(w http.ResponseWriter, r *http.Request) {
	h.register(w, r)
}

type executorHello struct {
	Name           string `json:"name"`
	Version        string `json:"version"`
	Hostname       string `json:"hostname"`
	Group          string `json:"group"`
	Adapter        string `json:"adapter"`
	Model          string `json:"model"`
	Transport      string `json:"transport"`
	MaxConcurrency int    `json:"maxConcurrency"`
}

func (h *AIExecutorAPI) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if !h.cfg.AIExecutorEnabled || !h.cfg.AIExecutorAutoRegister {
		httperr.Write(w, http.StatusForbidden, "Auto registration is disabled", "permission_error", "auto_register_disabled")
		return
	}
	if h.cfg.AIExecutorRegisterRateLimit > 0 {
		if retry, ok := h.limiter.Check("executor-register:"+clientIP(r), h.cfg.AIExecutorRegisterRateLimit); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			httperr.Write(w, http.StatusTooManyRequests, "Rate limit exceeded", "rate_limit_error", "rate_limit_exceeded")
			return
		}
	}
	token := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(token) > 7 && strings.EqualFold(token[:7], "bearer ") {
		token = strings.TrimSpace(token[7:])
	} else {
		token = ""
	}
	if valid, expired := h.enrollmentTokenState(token); !valid {
		if expired {
			httperr.Write(w, http.StatusForbidden, "Enrollment token has expired", "permission_error", "enrollment_expired")
		} else {
			httperr.Write(w, http.StatusUnauthorized, "Invalid enrollment token", "authentication_error", "executor_auth_required")
		}
		return
	}
	var body executorHello
	if !h.decodeBody(w, r, &body) {
		return
	}
	group, ok := normalizeExecutorGroup(body.Group)
	if !ok {
		httperr.Write(w, http.StatusBadRequest, "Invalid group", "invalid_request_error", "invalid_group")
		return
	}
	if body.Adapter == "" {
		body.Adapter = "opencode"
	}
	if !h.allowedAdapter(body.Adapter) {
		httperr.Write(w, http.StatusBadRequest, "Adapter is not allowed", "invalid_request_error", "invalid_adapter")
		return
	}
	if body.Transport != "h2" && body.Transport != "websocket" && body.Transport != "poll" {
		body.Transport = "h2"
	}
	instanceID := strings.TrimSpace(r.Header.Get("X-Executor-Instance"))
	if instanceID == "" {
		instanceID = util.RandomToken(24)
	}
	raw := "aex_" + util.RandomToken(40)
	enc, err := h.secrets.Encrypt(raw)
	if err != nil {
		internalError(w, "encrypt executor token", err)
		return
	}
	max := body.MaxConcurrency
	if max < 1 {
		max = 1
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = strings.TrimSpace(body.Hostname)
	}
	if name == "" {
		name = "executor"
	}
	executor, created, err := db.RegisterAIExecutor(db.NewAIExecutor{
		Name: name, GroupName: group, Adapter: body.Adapter, Model: body.Model,
		Transport: body.Transport, PollIntervalMs: h.cfg.AIExecutorPollIntervalMs,
		MaxConcurrency: max, Enabled: true, InstanceID: &instanceID,
		RegisteredVia: "enroll", TokenHash: util.SHA256Hex(raw), TokenEnc: enc,
		TokenPrefix: prefixToken(raw), TokenRotatedAt: nowMs(),
		Hostname: &body.Hostname, Version: &body.Version,
	})
	if err != nil {
		internalError(w, "register executor", err)
		return
	}
	if !executor.Enabled {
		httperr.Write(w, http.StatusForbidden, "Executor is disabled", "permission_error", "executor_disabled")
		return
	}
	if !created {
		if decrypted, err := h.secrets.Decrypt(executor.TokenEnc); err == nil {
			raw = decrypted
		}
	}
	_ = db.RecordAudit("ai_executor_register", "ai_executor:"+strconv.FormatInt(executor.ID, 10), clientIP(r))
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"executorId": executor.ID, "name": executor.Name, "group": executor.GroupName,
		"token": raw, "heartbeatSeconds": h.cfg.AIExecutorHeartbeatSec,
		"leaseSeconds":   h.cfg.AIExecutorLeaseSec,
		"pollIntervalMs": h.cfg.AIExecutorPollIntervalMs,
	})
}

func (h *AIExecutorAPI) enrollmentTokenState(raw string) (valid, expired bool) {
	if raw == "" {
		return false, false
	}
	if h.cfg.AIExecutorEnrollToken != "" {
		if subtle.ConstantTimeCompare([]byte(raw), []byte(h.cfg.AIExecutorEnrollToken)) != 1 {
			return false, false
		}
		if h.cfg.AIExecutorEnrollExpiresAt != 0 && h.cfg.AIExecutorEnrollExpiresAt <= time.Now().UnixMilli() {
			return false, true
		}
		return true, false
	}
	hash, expires, err := db.GetExecutorEnrollmentHashAndExpiry()
	if err != nil {
		return false, false
	}
	if expires != 0 && expires <= time.Now().UnixMilli() {
		// Still verify the token so an unrelated caller does not learn the
		// expiry state of a secret it does not possess.
		if subtle.ConstantTimeCompare([]byte(util.SHA256Hex(raw)), []byte(hash)) == 1 {
			return false, true
		}
		return false, false
	}
	return subtle.ConstantTimeCompare([]byte(util.SHA256Hex(raw)), []byte(hash)) == 1, false
}

func (h *AIExecutorAPI) allowedAdapter(adapter string) bool {
	return executorAdapterAllowed(h.cfg, adapter)
}

func (h *AIExecutorAPI) hello(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	auth := middleware.ExecutorAuthFrom(r.Context())
	if auth == nil || auth.Executor == nil {
		writeExecutorAuthRequired(w)
		return
	}
	var body executorHello
	if !h.decodeBody(w, r, &body) {
		return
	}
	group := body.Group
	if group == "" {
		group = auth.Executor.GroupName
	}
	if _, ok := normalizeExecutorGroup(group); !ok {
		httperr.Write(w, http.StatusBadRequest, "Invalid group", "invalid_request_error", "invalid_group")
		return
	}
	executor, err := db.TouchAIExecutor(auth.Executor.ID, group, body.Model, body.Version, body.Hostname, body.Transport, "")
	if err != nil {
		internalError(w, "touch executor", err)
		return
	}
	if executor == nil {
		httperr.NotFound(w)
		return
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"executorId": executor.ID, "group": executor.GroupName,
		"heartbeatSeconds": h.cfg.AIExecutorHeartbeatSec,
		"leaseSeconds":     h.cfg.AIExecutorLeaseSec,
		"pollIntervalMs":   h.cfg.AIExecutorPollIntervalMs,
		"serverTime":       nowMs(), "transport": executor.Transport,
	})
}

func (h *AIExecutorAPI) claim(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	auth := middleware.ExecutorAuthFrom(r.Context())
	if auth == nil || auth.Executor == nil {
		writeExecutorAuthRequired(w)
		return
	}
	if executorNeedsTouch(auth.Executor) {
		if current, err := db.TouchAIExecutor(auth.Executor.ID, "", "", "", "", "", ""); err == nil && current != nil {
			auth.Executor = current
		}
	}
	var body struct {
		WaitSeconds int `json:"waitSeconds"`
	}
	_ = h.decodeBody(w, r, &body)
	wait := time.Duration(body.WaitSeconds) * time.Second
	if wait <= 0 || wait > time.Duration(h.cfg.AIExecutorClaimWaitSec)*time.Second {
		wait = 0
	}
	// Poll-mode claims have no wait: skip the hub subscriber channel and both
	// timers, which would otherwise be allocated and torn down on every empty
	// poll (the common idle case).
	if wait == 0 {
		claimed, response, err := h.claimOnce(auth.Executor, r)
		if err != nil {
			writeExecutorAPIError(w, err)
			return
		}
		if claimed {
			httperr.WriteJSON(w, http.StatusOK, response)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}

	ch, cancel := h.hub.Subscribe(auth.Executor.ID)
	defer cancel()
	deadlineTimer := time.NewTimer(wait)
	defer deadlineTimer.Stop()
	deadlineC := deadlineTimer.C
	// Hub notifications wake the executor as soon as a task becomes claimable;
	// the fallback timer is only a safety net for a missed notification and is
	// deliberately long so idle long-polls do not keep hitting SQLite.
	fallback := time.NewTimer(10 * time.Second)
	defer fallback.Stop()
	for {
		claimed, response, err := h.claimOnce(auth.Executor, r)
		if err != nil {
			writeExecutorAPIError(w, err)
			return
		}
		if claimed {
			httperr.WriteJSON(w, http.StatusOK, response)
			return
		}
		select {
		case <-ch:
		case <-fallback.C:
			fallback.Reset(10 * time.Second)
		case <-deadlineC:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// executorPresenceTouchInterval throttles last_seen_at writes while an
// executor is actively polling. Presence is informational; one write every few
// seconds is plenty and keeps claim polls off the SQLite writer.
const executorPresenceTouchInterval = 5 * time.Second

func executorNeedsTouch(executor *db.AIExecutorRow) bool {
	if executor == nil {
		return false
	}
	if executor.LastSeenAt == nil {
		return true
	}
	return time.Now().UnixMilli()-*executor.LastSeenAt >= executorPresenceTouchInterval.Milliseconds()
}

// claimOnce claims a task and renders its prompt. The response is the body sent
// to the executor.
func (h *AIExecutorAPI) claimOnce(executor *db.AIExecutorRow, r *http.Request) (bool, map[string]any, error) {
	// Read-only pre-check: an idle claim must not open a write transaction on
	// the single SQLite writer (or burn a random claim token).
	claimable, err := db.HasClaimableAITask(executor)
	if err != nil {
		return false, nil, err
	}
	if !claimable {
		return false, nil, nil
	}
	raw := "acl_" + util.RandomToken(40)
	hash := util.SHA256Hex(raw)
	claimed, err := db.ClaimAITask(executor, hash, executor.Adapter, time.Duration(h.cfg.AIExecutorLeaseSec)*time.Second)
	if err != nil {
		return false, nil, err
	}
	if claimed == nil {
		return false, nil, nil
	}
	project, err := db.GetAIProject(claimed.Task.ProjectID)
	if err != nil {
		return false, nil, err
	}
	if project == nil {
		_, _, _ = db.ReleaseAITaskExecution(executor.ID, claimed.Execution.ID, hash, "project not found")
		return false, nil, fmt.Errorf("project not found")
	}
	kind := promptKind(claimed.Task, executor.ID)
	prompt := ""
	if claimed.PromptOverrideEnc != nil {
		if override, err := h.secrets.Decrypt(*claimed.PromptOverrideEnc); err != nil {
			slog.Warn("decrypt ai task prompt override", "task_id", claimed.Task.ID, "error", err)
		} else if strings.TrimSpace(override) != "" {
			prompt = override
		}
	}
	if prompt == "" {
		payload, err := buildAITaskPrompt(h.secrets, *project, claimed.Task, kind, h.baseURL(r))
		if err != nil {
			_, _, _ = db.ReleaseAITaskExecution(executor.ID, claimed.Execution.ID, hash, "prompt build failed")
			return false, nil, err
		}
		prompt = payload.Prompt
	}
	var sessionID *string
	if kind == taskprompt.KindContinue {
		sessionID = claimed.Task.SessionID
	}
	response := map[string]any{
		"task": map[string]any{
			"id": claimed.Task.ID,
			"project": map[string]any{
				"code": project.Code, "name": project.Name, "workdir": project.Workdir,
			},
			"title":         claimed.Task.Title,
			"executorGroup": claimed.Task.ExecutorGroup,
			"kind":          kind,
			"prompt":        prompt,
			"sessionId":     sessionID,
		},
		"executionId":    claimed.Execution.ID,
		"claimToken":     raw,
		"leaseExpiresAt": claimed.Execution.LeaseExpiresAt,
	}
	return true, response, nil
}

func (h *AIExecutorAPI) heartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	auth := middleware.ExecutorAuthFrom(r.Context())
	if auth == nil || auth.Executor == nil {
		writeExecutorAuthRequired(w)
		return
	}
	var body struct {
		ExecutionID int64  `json:"executionId"`
		ClaimToken  string `json:"claimToken"`
		Progress    string `json:"progress"`
	}
	if !h.decodeBody(w, r, &body) {
		return
	}
	execution, err := db.HeartbeatAITaskExecution(auth.Executor.ID, body.ExecutionID, util.SHA256Hex(body.ClaimToken), time.Duration(h.cfg.AIExecutorLeaseSec)*time.Second)
	if err != nil {
		writeExecutorAPIError(w, err)
		return
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "leaseExpiresAt": execution.LeaseExpiresAt,
	})
}

func (h *AIExecutorAPI) result(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	auth := middleware.ExecutorAuthFrom(r.Context())
	if auth == nil || auth.Executor == nil {
		writeExecutorAuthRequired(w)
		return
	}
	var body struct {
		ExecutionID int64  `json:"executionId"`
		ClaimToken  string `json:"claimToken"`
		Status      int    `json:"status"`
		SessionID   string `json:"sessionId"`
		ExitCode    int    `json:"exitCode"`
		DurationMs  int64  `json:"durationMs"`
		Result      string `json:"result"`
		Comment     string `json:"comment"`
		OutputTail  string `json:"outputTail"`
	}
	if !h.decodeBody(w, r, &body) {
		return
	}
	if body.Status != 0 && body.Status != db.AITaskStatusFinished {
		invalidRequest(w, "status must be 2 (finished)")
		return
	}
	execution, task, err := db.FinishAITaskExecution(
		auth.Executor.ID, body.ExecutionID, util.SHA256Hex(body.ClaimToken),
		body.SessionID, body.ExitCode, body.DurationMs,
		truncateText(body.OutputTail, h.cfg.AIExecutorOutputTailKB*1024),
		body.Result, body.Comment,
	)
	if err != nil {
		writeExecutorAPIError(w, err)
		return
	}
	if h.hub != nil {
		h.hub.Notify(auth.Executor.ID)
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "execution": toAITaskExecutionDTO(*execution),
		"task_id": task.ID, "status": task.Status, "sessionId": task.SessionID,
	})
}

func (h *AIExecutorAPI) fail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	auth := middleware.ExecutorAuthFrom(r.Context())
	if auth == nil || auth.Executor == nil {
		writeExecutorAuthRequired(w)
		return
	}
	var body struct {
		ExecutionID int64  `json:"executionId"`
		ClaimToken  string `json:"claimToken"`
		Error       string `json:"error"`
		ExitCode    int    `json:"exitCode"`
		DurationMs  int64  `json:"durationMs"`
		OutputTail  string `json:"outputTail"`
	}
	if !h.decodeBody(w, r, &body) {
		return
	}
	execution, task, err := db.FailAITaskExecution(
		auth.Executor.ID, body.ExecutionID, util.SHA256Hex(body.ClaimToken),
		body.Error, body.ExitCode, body.DurationMs,
		truncateText(body.OutputTail, h.cfg.AIExecutorOutputTailKB*1024),
	)
	if err != nil {
		writeExecutorAPIError(w, err)
		return
	}
	if h.hub != nil {
		h.hub.Notify(auth.Executor.ID)
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "execution": toAITaskExecutionDTO(*execution),
		"task_id": task.ID, "status": task.Status,
	})
}

func (h *AIExecutorAPI) release(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	auth := middleware.ExecutorAuthFrom(r.Context())
	if auth == nil || auth.Executor == nil {
		writeExecutorAuthRequired(w)
		return
	}
	var body struct {
		ExecutionID int64  `json:"executionId"`
		ClaimToken  string `json:"claimToken"`
		Reason      string `json:"reason"`
	}
	if !h.decodeBody(w, r, &body) {
		return
	}
	execution, task, err := db.ReleaseAITaskExecution(
		auth.Executor.ID, body.ExecutionID, util.SHA256Hex(body.ClaimToken), body.Reason,
	)
	if err != nil {
		writeExecutorAPIError(w, err)
		return
	}
	if h.hub != nil {
		// The released task is claimable again for any executor in the group,
		// so wake every waiter (release is a rare shutdown path).
		h.hub.NotifyAll()
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": true, "execution": toAITaskExecutionDTO(*execution),
		"task_id": task.ID, "status": task.Status,
	})
}

func (h *AIExecutorAPI) events(w http.ResponseWriter, r *http.Request) {
	auth := middleware.ExecutorAuthFrom(r.Context())
	if auth == nil || auth.Executor == nil {
		writeExecutorAuthRequired(w)
		return
	}
	if current, err := db.TouchAIExecutor(auth.Executor.ID, "", "", "", "", "", ""); err == nil && current != nil {
		auth.Executor = current
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		httperr.Write(w, http.StatusInternalServerError, "Streaming unsupported", "internal_error", "stream_unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	fmt.Fprint(w, "retry: 3000\n\n")
	writeSSE(w, flusher, "ready", map[string]any{
		"executorId": auth.Executor.ID, "group": auth.Executor.GroupName,
		"heartbeatSeconds": h.cfg.AIExecutorHeartbeatSec,
		"leaseSeconds":     h.cfg.AIExecutorLeaseSec,
	})
	ch, cancel := h.hub.Subscribe(auth.Executor.ID)
	defer cancel()
	ping := time.NewTicker(time.Duration(h.cfg.AIExecutorSSEPingSec) * time.Second)
	defer ping.Stop()
	first := true
	for {
		if first {
			first = false
		} else {
			select {
			case <-r.Context().Done():
				return
			case <-ping.C:
				if !writeSSE(w, flusher, "ping", map[string]any{"time": nowMs()}) {
					return
				}
				if !h.checkExecutorConnection(auth.Executor.ID, auth.Executor.TokenHash, w, flusher) {
					return
				}
				// A ping is not a task notification; do not open a claim
				// transaction just because the connection is still alive.
				continue
			case <-ch:
				current, err := db.GetAIExecutor(auth.Executor.ID)
				if err != nil || current == nil || !current.Enabled || current.TokenHash != auth.Executor.TokenHash {
					_ = writeSSE(w, flusher, "offline", map[string]any{"reason": "executor disabled or token rotated"})
					return
				}
			}
		}
		claimed, response, err := h.claimOnce(auth.Executor, r)
		if err != nil {
			writeSSE(w, flusher, "error", map[string]any{"message": err.Error()})
			return
		}
		if claimed {
			if !writeSSE(w, flusher, "task", response) {
				// The client may not have received the task; release it so it can
				// be claimed again immediately.
				if id, ok := response["executionId"].(int64); ok {
					if raw, ok := response["claimToken"].(string); ok {
						_, _, _ = db.ReleaseAITaskExecution(auth.Executor.ID, id, util.SHA256Hex(raw), "sse write failed")
					}
				}
				return
			}
			// More than one slot may be free (max concurrency > 1): try to
			// claim again immediately before waiting for the next wakeup.
			first = true
		}
	}
}

func (h *AIExecutorAPI) checkExecutorConnection(executorID int64, tokenHash string, w http.ResponseWriter, flusher http.Flusher) bool {
	current, err := db.GetAIExecutor(executorID)
	if err != nil || current == nil || !current.Enabled || current.TokenHash != tokenHash {
		_ = writeSSE(w, flusher, "offline", map[string]any{"reason": "executor disabled or token rotated"})
		return false
	}
	if executorNeedsTouch(current) {
		_, _ = db.TouchAIExecutor(executorID, "", "", "", "", "", "")
	}
	return true
}

func writeSSE(w http.ResponseWriter, flusher http.Flusher, event string, data any) bool {
	payload, err := json.Marshal(data)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, payload); err != nil {
		return false
	}
	flusher.Flush()
	return true
}

func (h *AIExecutorAPI) ws(w http.ResponseWriter, r *http.Request) {
	auth := middleware.ExecutorAuthFrom(r.Context())
	if auth == nil || auth.Executor == nil {
		writeExecutorAuthRequired(w)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	if current, err := db.TouchAIExecutor(auth.Executor.ID, "", "", "", "", "", ""); err == nil && current != nil {
		auth.Executor = current
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	ctx := r.Context()
	go func() {
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	}()
	_ = conn.Write(ctx, websocket.MessageText, mustJSON(map[string]any{
		"type": "hello_ack", "executorId": auth.Executor.ID,
		"heartbeatSeconds": h.cfg.AIExecutorHeartbeatSec,
		"leaseSeconds":     h.cfg.AIExecutorLeaseSec,
	}))
	ch, cancel := h.hub.Subscribe(auth.Executor.ID)
	defer cancel()
	ping := time.NewTicker(time.Duration(h.cfg.AIExecutorSSEPingSec) * time.Second)
	defer ping.Stop()
	first := true
	for {
		if first {
			first = false
		} else {
			select {
			case <-ctx.Done():
				return
			case <-ping.C:
				if executorNeedsTouch(auth.Executor) {
					if current, err := db.TouchAIExecutor(auth.Executor.ID, "", "", "", "", "", ""); err == nil && current != nil {
						auth.Executor = current
					}
				}
				// Do not claim on a keepalive tick: queued tasks wake the loop
				// through the hub notification channel.
				continue
			case <-ch:
			}
		}
		current, err := db.GetAIExecutor(auth.Executor.ID)
		if err != nil || current == nil || !current.Enabled || current.TokenHash != auth.Executor.TokenHash {
			_ = conn.Write(ctx, websocket.MessageText, mustJSON(map[string]any{"type": "offline", "reason": "executor disabled or token rotated"}))
			_ = conn.Close(websocket.StatusPolicyViolation, "offline")
			return
		}
		claimed, response, err := h.claimOnce(auth.Executor, r)
		if err != nil {
			_ = conn.Write(ctx, websocket.MessageText, mustJSON(map[string]any{"type": "error", "message": err.Error()}))
			return
		}
		if claimed {
			response["type"] = "task"
			if err := conn.Write(ctx, websocket.MessageText, mustJSON(response)); err != nil {
				return
			}
			first = true
		}
	}
}

func mustJSON(value any) []byte {
	data, _ := json.Marshal(value)
	return data
}

func (h *AIExecutorAPI) baseURL(r *http.Request) string {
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

func (h *AIExecutorAPI) decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	limit := h.cfg.AIExecutorBodyLimitBytes
	if limit <= 0 {
		limit = 2 * 1024 * 1024
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httperr.Write(w, http.StatusRequestEntityTooLarge, "Request body too large", "invalid_request_error", "request_too_large")
			return false
		}
		httperr.Write(w, http.StatusBadRequest, "Invalid request body", "invalid_request_error", "invalid_json")
		return false
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return true
	}
	if err := json.Unmarshal(data, dst); err != nil {
		httperr.Write(w, http.StatusBadRequest, "Invalid JSON body", "invalid_request_error", "invalid_json")
		return false
	}
	return true
}

func writeExecutorAuthRequired(w http.ResponseWriter) {
	httperr.Write(w, http.StatusUnauthorized, "Invalid executor token", "authentication_error", "executor_auth_required")
}

func writeExecutorAPIError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrClaimLost):
		httperr.Write(w, http.StatusConflict, "Claim lost; task was reassigned or expired", "invalid_request_error", "claim_lost")
	case errors.Is(err, db.ErrAITaskDiscarded):
		httperr.Write(w, http.StatusConflict, "Task is discarded", "invalid_request_error", "task_discarded")
	case errors.Is(err, db.ErrAITaskFailed):
		httperr.Write(w, http.StatusConflict, "Task is failed; requeue it first", "invalid_request_error", "task_failed")
	case errors.Is(err, db.ErrExecutionNotFound), errors.Is(err, sql.ErrNoRows):
		httperr.Write(w, http.StatusNotFound, "Execution not found", "not_found_error", "execution_not_found")
	default:
		slog.Error("executor api", "error", err)
		httperr.Write(w, http.StatusInternalServerError, "Internal server error", "internal_error", "internal_error")
	}
}

func truncateText(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	return value[len(value)-limit:]
}
