package routes

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"relay-api/internal/config"
	"relay-api/internal/db"
	"relay-api/internal/httperr"
	"relay-api/internal/middleware"
)

// AITaskAPI serves the public /api/ai/tasks/* endpoints. Task tokens are
// resolved by middleware.AITaskTokenAuth before these handlers run.
type AITaskAPI struct {
	cfg config.Config
}

// NewAITaskAPI wires the AI-facing handlers.
func NewAITaskAPI(cfg config.Config) *AITaskAPI {
	return &AITaskAPI{cfg: cfg}
}

// Register mounts the routes on the AI API mux.
func (h *AITaskAPI) Register(mux *http.ServeMux) {
	mux.HandleFunc("/api/ai/tasks/{id}", h.task)
	mux.HandleFunc("/api/ai/tasks/{id}/results", h.results)
	mux.HandleFunc("/api/ai/tasks/{id}/status", h.status)
	mux.HandleFunc("/api/ai/tasks/{id}/runs", h.runs)
	mux.HandleFunc("/api/ai/tasks/{id}/comments", h.comments)
}

type aiTaskProjectDTO struct {
	ID                   int64  `json:"id"`
	Code                 string `json:"code"`
	Name                 string `json:"name"`
	Workdir              string `json:"workdir"`
	DefaultExecutorGroup string `json:"default_executor_group"`
}

func toAITaskProjectDTO(project db.AIProjectRow) aiTaskProjectDTO {
	group := project.DefaultExecutorGroup
	if group == "" {
		group = "default"
	}
	return aiTaskProjectDTO{ID: project.ID, Code: project.Code, Name: project.Name, Workdir: project.Workdir, DefaultExecutorGroup: group}
}

func (h *AITaskAPI) task(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	task, ok := h.requireTask(w, r)
	if !ok {
		return
	}
	project, err := db.GetAIProject(task.ProjectID)
	if err != nil {
		internalError(w, "get ai project", err)
		return
	}
	if project == nil {
		httperr.NotFound(w)
		return
	}
	runs, err := db.ListAITaskRuns(task.ID, 50, 0)
	if err != nil {
		internalError(w, "list ai task runs", err)
		return
	}
	data := make([]aiTaskRunDTO, 0, len(runs))
	for _, run := range runs {
		data = append(data, toAITaskRunDTO(run))
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"task":    toAITaskDTO(*task, project.Code),
		"project": toAITaskProjectDTO(*project),
		"runs":    data,
	})
}

func (h *AITaskAPI) results(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	task, ok := h.requireTask(w, r)
	if !ok {
		return
	}
	var body struct {
		Result  *string `json:"result"`
		Comment *string `json:"comment"`
		Score   *int    `json:"score"`
		Status  *int    `json:"status"`
	}
	if !h.decodeBody(w, r, &body) {
		return
	}
	result := trimmedPointer(body.Result)
	comment := trimmedPointer(body.Comment)
	if result == nil && comment == nil && body.Score == nil && body.Status == nil {
		invalidRequest(w, "result, comment, score or status is required")
		return
	}
	if body.Score != nil && !validAIScore(*body.Score) {
		invalidRequest(w, "score must be between 0 and 100")
		return
	}
	if body.Status != nil && *body.Status != db.AITaskStatusRunning && *body.Status != db.AITaskStatusFinished {
		invalidRequest(w, "status must be 1 (running) or 2 (finished)")
		return
	}
	run, created, err := db.AppendAITaskRun(db.AITaskRunInput{
		TaskID:         task.ID,
		Kind:           "result",
		Status:         body.Status,
		Result:         result,
		Comment:        comment,
		Score:          body.Score,
		Source:         "ai",
		Actor:          task.TokenPrefix,
		RequestID:      middleware.RequestID(r.Context()),
		IdempotencyKey: idempotencyKey(r),
	})
	if err != nil {
		writeAITaskAPIError(w, err)
		return
	}
	h.writeRunResponse(w, task.ID, run, created)
}

func (h *AITaskAPI) status(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	task, ok := h.requireTask(w, r)
	if !ok {
		return
	}
	var body struct {
		Status  *int    `json:"status"`
		Comment *string `json:"comment"`
	}
	if !h.decodeBody(w, r, &body) {
		return
	}
	if body.Status == nil || (*body.Status != db.AITaskStatusRunning && *body.Status != db.AITaskStatusFinished) {
		invalidRequest(w, "status must be 1 (running) or 2 (finished)")
		return
	}
	run, created, err := db.AppendAITaskRun(db.AITaskRunInput{
		TaskID:         task.ID,
		Kind:           "status",
		Status:         body.Status,
		Comment:        trimmedPointer(body.Comment),
		Source:         "ai",
		Actor:          task.TokenPrefix,
		RequestID:      middleware.RequestID(r.Context()),
		IdempotencyKey: idempotencyKey(r),
	})
	if err != nil {
		writeAITaskAPIError(w, err)
		return
	}
	h.writeRunResponse(w, task.ID, run, created)
}

func (h *AITaskAPI) comments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	task, ok := h.requireTask(w, r)
	if !ok {
		return
	}
	var body struct {
		Comment *string `json:"comment"`
		Score   *int    `json:"score"`
	}
	if !h.decodeBody(w, r, &body) {
		return
	}
	comment := trimmedPointer(body.Comment)
	if comment == nil && body.Score == nil {
		invalidRequest(w, "comment or score is required")
		return
	}
	if body.Score != nil && !validAIScore(*body.Score) {
		invalidRequest(w, "score must be between 0 and 100")
		return
	}
	run, created, err := db.AppendAITaskRun(db.AITaskRunInput{
		TaskID:         task.ID,
		Kind:           "comment",
		Comment:        comment,
		Score:          body.Score,
		Source:         "verifier",
		Actor:          task.TokenPrefix,
		RequestID:      middleware.RequestID(r.Context()),
		IdempotencyKey: idempotencyKey(r),
	})
	if err != nil {
		writeAITaskAPIError(w, err)
		return
	}
	_ = db.RecordAudit("ai_task_verify_comment", "ai_task:"+strconv.FormatInt(task.ID, 10), clientIP(r))
	h.writeRunResponse(w, task.ID, run, created)
}

func (h *AITaskAPI) runs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	task, ok := h.requireTask(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	runs, err := db.ListAITaskRuns(task.ID, parseInt(query.Get("limit")), parseInt64(query.Get("beforeId")))
	if err != nil {
		internalError(w, "list ai task runs", err)
		return
	}
	data := make([]aiTaskRunDTO, 0, len(runs))
	for _, run := range runs {
		data = append(data, toAITaskRunDTO(run))
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (h *AITaskAPI) requireTask(w http.ResponseWriter, r *http.Request) (*db.AITaskRow, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httperr.NotFound(w)
		return nil, false
	}
	auth := middleware.AITaskAuthFrom(r.Context())
	if auth == nil || auth.Task == nil {
		httperr.Write(w, http.StatusUnauthorized, "Invalid task token", "authentication_error", "invalid_task_token")
		return nil, false
	}
	// Tokens are task-scoped: a valid token for task A must not read task B.
	if auth.Task.ID != id {
		httperr.NotFound(w)
		return nil, false
	}
	return auth.Task, true
}

func (h *AITaskAPI) writeRunResponse(w http.ResponseWriter, taskID int64, run *db.AITaskRunRow, created bool) {
	task, err := db.GetAITask(taskID)
	if err != nil {
		internalError(w, "get ai task", err)
		return
	}
	if task == nil || run == nil {
		httperr.NotFound(w)
		return
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"task_id":    task.ID,
		"run_id":     run.ID,
		"status":     task.Status,
		"updated_at": task.UpdatedAt,
		"duplicate":  !created,
	})
}

func (h *AITaskAPI) decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	limit := h.cfg.AITaskBodyLimitBytes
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
	if len(bytes.TrimSpace(data)) == 0 {
		httperr.Write(w, http.StatusBadRequest, "Invalid JSON body", "invalid_request_error", "invalid_json")
		return false
	}
	if err := json.Unmarshal(data, dst); err != nil {
		httperr.Write(w, http.StatusBadRequest, "Invalid JSON body", "invalid_request_error", "invalid_json")
		return false
	}
	return true
}

func writeAITaskAPIError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrAITaskDiscarded):
		httperr.Write(w, http.StatusConflict, "Task is discarded", "invalid_request_error", "task_discarded")
	case errors.Is(err, db.ErrAITaskFailed):
		httperr.Write(w, http.StatusConflict, "Task is failed; requeue it first", "invalid_request_error", "task_failed")
	case errors.Is(err, db.ErrInvalidAITaskTransition):
		httperr.Write(w, http.StatusConflict, "Invalid task status transition", "invalid_request_error", "invalid_status_transition")
	case errors.Is(err, db.ErrInvalidAITaskStatus):
		httperr.Write(w, http.StatusBadRequest, "Invalid task status", "invalid_request_error", "invalid_status")
	default:
		slog.Error("ai task callback", "error", err)
		httperr.Write(w, http.StatusInternalServerError, "Internal server error", "internal_error", "internal_error")
	}
}

func trimmedPointer(value *string) *string {
	if value == nil {
		return nil
	}
	cleaned := strings.TrimSpace(*value)
	if cleaned == "" {
		return nil
	}
	return &cleaned
}

func idempotencyKey(r *http.Request) string {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) > 128 {
		key = key[:128]
	}
	return key
}
