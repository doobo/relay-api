package routes

import (
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"relay-api/internal/config"
	"relay-api/internal/db"
	"relay-api/internal/executorhub"
	"relay-api/internal/httperr"
	"relay-api/internal/middleware"
	"relay-api/internal/taskprompt"
	"relay-api/internal/util"
)

// aiProjectCodePattern keeps project codes safe for the prompt prefix and URLs.
var aiProjectCodePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)

// AITaskAdmin serves the /admin/ai-projects and /admin/ai-tasks resource APIs.
type AITaskAdmin struct {
	secrets *util.SecretBox
	cfg     config.Config
	hub     *executorhub.Hub
}

// NewAITaskAdmin wires the admin handlers.
func NewAITaskAdmin(secrets *util.SecretBox, cfg config.Config) *AITaskAdmin {
	return &AITaskAdmin{secrets: secrets, cfg: cfg}
}

// SetExecutorHub attaches the executor notifier (optional in tests).
func (h *AITaskAdmin) SetExecutorHub(hub *executorhub.Hub) {
	h.hub = hub
}

// Register mounts the admin routes on the resource mux.
func (h *AITaskAdmin) Register(mux *http.ServeMux) {
	mux.HandleFunc("/admin/ai-projects", h.projects)
	mux.HandleFunc("/admin/ai-projects/{id}", h.projectByID)
	mux.HandleFunc("/admin/ai-tasks", h.tasks)
	mux.HandleFunc("/admin/ai-tasks/{id}", h.taskByID)
	mux.HandleFunc("/admin/ai-tasks/{id}/delete", h.taskDelete)
	mux.HandleFunc("/admin/ai-tasks/{id}/token/reset", h.taskResetToken)
	mux.HandleFunc("/admin/ai-tasks/{id}/prompt", h.taskPrompt)
	mux.HandleFunc("/admin/ai-tasks/{id}/comments", h.taskComment)
	mux.HandleFunc("/admin/ai-tasks/{id}/runs", h.taskRuns)
	mux.HandleFunc("/admin/ai-tasks/{id}/executions", h.taskExecutions)
	mux.HandleFunc("/admin/ai-tasks/{id}/queue", h.taskQueue)
	mux.HandleFunc("/admin/ai-tasks/{id}/requeue", h.taskRequeue)
	mux.HandleFunc("/admin/ai-tasks/{id}/cancel-execution", h.taskCancelExecution)
}

type aiProjectDTO struct {
	ID                   int64   `json:"id"`
	Code                 string  `json:"code"`
	Name                 string  `json:"name"`
	Workdir              string  `json:"workdir"`
	DefaultExecutorGroup string  `json:"default_executor_group"`
	Description          *string `json:"description"`
	PromptTemplate       *string `json:"prompt_template"`
	VerifyPromptTemplate *string `json:"verify_prompt_template"`
	Enabled              int     `json:"enabled"`
	TaskCount            int64   `json:"task_count"`
	CreatedAt            int64   `json:"created_at"`
	UpdatedAt            int64   `json:"updated_at"`
}

func toAIProjectDTO(project db.AIProjectRow) aiProjectDTO {
	group := project.DefaultExecutorGroup
	if group == "" {
		group = "default"
	}
	return aiProjectDTO{
		ID:                   project.ID,
		Code:                 project.Code,
		Name:                 project.Name,
		Workdir:              project.Workdir,
		DefaultExecutorGroup: group,
		Description:          project.Description,
		PromptTemplate:       project.PromptTemplate,
		VerifyPromptTemplate: project.VerifyPromptTemplate,
		Enabled:              boolInt(project.Enabled),
		TaskCount:            project.TaskCount,
		CreatedAt:            project.CreatedAt,
		UpdatedAt:            project.UpdatedAt,
	}
}

func normalizeProjectExecutorGroup(w http.ResponseWriter, raw *string) (string, bool) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return "default", true
	}
	group, ok := normalizeExecutorGroup(*raw)
	if !ok {
		invalidRequest(w, "defaultExecutorGroup must match [A-Za-z0-9][A-Za-z0-9_-]{0,31}")
		return "", false
	}
	return group, true
}

type aiTaskDTO struct {
	ID                 int64   `json:"id"`
	ProjectID          int64   `json:"project_id"`
	ProjectCode        string  `json:"project_code"`
	Prefix             string  `json:"prefix"`
	Title              string  `json:"title"`
	Content            string  `json:"content"`
	Status             int     `json:"status"`
	Queued             bool    `json:"queued"`
	Priority           int     `json:"priority"`
	TokenPrefix        string  `json:"token_prefix"`
	RunCount           int     `json:"run_count"`
	LastResult         *string `json:"last_result"`
	LastComment        *string `json:"last_comment"`
	Score              *int    `json:"score"`
	ExecutorID         *int64  `json:"executor_id"`
	ExecutorGroup      string  `json:"executor_group"`
	CurrentExecutionID *int64  `json:"current_execution_id"`
	SessionID          *string `json:"session_id"`
	ExecutorAttempts   int     `json:"executor_attempts"`
	CreatedAt          int64   `json:"created_at"`
	UpdatedAt          int64   `json:"updated_at"`
	StartedAt          *int64  `json:"started_at"`
	FinishedAt         *int64  `json:"finished_at"`
	ArchivedAt         *int64  `json:"archived_at"`
}

func toAITaskDTO(task db.AITaskRow, projectCode string) aiTaskDTO {
	return aiTaskDTO{
		ID:                 task.ID,
		ProjectID:          task.ProjectID,
		ProjectCode:        projectCode,
		Prefix:             taskprompt.Prefix(projectCode, task.ID),
		Title:              task.Title,
		Content:            task.Content,
		Status:             task.Status,
		Queued:             task.Queued,
		Priority:           task.Priority,
		TokenPrefix:        task.TokenPrefix,
		RunCount:           task.RunCount,
		LastResult:         task.LastResult,
		LastComment:        task.LastComment,
		Score:              task.Score,
		ExecutorID:         task.ExecutorID,
		ExecutorGroup:      task.ExecutorGroup,
		CurrentExecutionID: task.CurrentExecutionID,
		SessionID:          task.SessionID,
		ExecutorAttempts:   task.ExecutorAttempts,
		CreatedAt:          task.CreatedAt,
		UpdatedAt:          task.UpdatedAt,
		StartedAt:          task.StartedAt,
		FinishedAt:         task.FinishedAt,
		ArchivedAt:         task.ArchivedAt,
	}
}

type aiTaskRunDTO struct {
	ID           int64   `json:"id"`
	TaskID       int64   `json:"task_id"`
	Kind         string  `json:"kind"`
	StatusBefore int     `json:"status_before"`
	StatusAfter  int     `json:"status_after"`
	Result       *string `json:"result"`
	Comment      *string `json:"comment"`
	Score        *int    `json:"score"`
	Source       string  `json:"source"`
	Actor        *string `json:"actor"`
	CreatedAt    int64   `json:"created_at"`
}

func toAITaskRunDTO(run db.AITaskRunRow) aiTaskRunDTO {
	return aiTaskRunDTO{
		ID:           run.ID,
		TaskID:       run.TaskID,
		Kind:         run.Kind,
		StatusBefore: run.StatusBefore,
		StatusAfter:  run.StatusAfter,
		Result:       run.Result,
		Comment:      run.Comment,
		Score:        run.Score,
		Source:       run.Source,
		Actor:        run.Actor,
		CreatedAt:    run.CreatedAt,
	}
}

type aiTaskExecutionDTO struct {
	ID             int64   `json:"id"`
	TaskID         int64   `json:"task_id"`
	ExecutorID     *int64  `json:"executor_id"`
	ExecutorName   *string `json:"executor_name"`
	Adapter        string  `json:"adapter"`
	Status         string  `json:"status"`
	SessionID      *string `json:"session_id"`
	ExitCode       *int    `json:"exit_code"`
	DurationMs     *int64  `json:"duration_ms"`
	OutputTail     *string `json:"output_tail"`
	Error          *string `json:"error"`
	LeaseExpiresAt *int64  `json:"lease_expires_at"`
	StartedAt      int64   `json:"started_at"`
	FinishedAt     *int64  `json:"finished_at"`
	CreatedAt      int64   `json:"created_at"`
}

func toAITaskExecutionDTO(execution db.AITaskExecutionRow) aiTaskExecutionDTO {
	return aiTaskExecutionDTO{
		ID:             execution.ID,
		TaskID:         execution.TaskID,
		ExecutorID:     execution.ExecutorID,
		ExecutorName:   execution.ExecutorName,
		Adapter:        execution.Adapter,
		Status:         execution.Status,
		SessionID:      execution.SessionID,
		ExitCode:       execution.ExitCode,
		DurationMs:     execution.DurationMs,
		OutputTail:     execution.OutputTail,
		Error:          execution.Error,
		LeaseExpiresAt: execution.LeaseExpiresAt,
		StartedAt:      execution.StartedAt,
		FinishedAt:     execution.FinishedAt,
		CreatedAt:      execution.CreatedAt,
	}
}

// ------------------------------------------------------------------ projects

func (h *AITaskAdmin) projects(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		projects, err := db.ListAIProjects()
		if err != nil {
			internalError(w, "list ai projects", err)
			return
		}
		data := make([]aiProjectDTO, 0, len(projects))
		for _, project := range projects {
			data = append(data, toAIProjectDTO(project))
		}
		httperr.WriteJSON(w, http.StatusOK, map[string]any{"data": data})
	case http.MethodPost:
		h.createProject(w, r)
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

func (h *AITaskAdmin) createProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code                 string  `json:"code"`
		Name                 string  `json:"name"`
		Workdir              string  `json:"workdir"`
		DefaultExecutorGroup *string `json:"defaultExecutorGroup"`
		Description          *string `json:"description"`
		PromptTemplate       *string `json:"promptTemplate"`
		VerifyPromptTemplate *string `json:"verifyPromptTemplate"`
		Enabled              *bool   `json:"enabled"`
	}
	if _, ok := decodeBody(w, r, &body); !ok {
		return
	}
	defaultGroup, ok := normalizeProjectExecutorGroup(w, body.DefaultExecutorGroup)
	if !ok {
		return
	}
	code := strings.ToUpper(strings.TrimSpace(body.Code))
	if !aiProjectCodePattern.MatchString(code) {
		invalidRequest(w, "code must match [A-Za-z0-9][A-Za-z0-9_-]{0,31}")
		return
	}
	if strings.TrimSpace(body.Name) == "" || strings.TrimSpace(body.Workdir) == "" {
		invalidRequest(w, "name and workdir are required")
		return
	}
	if err := taskprompt.ValidateTemplate(derefString(body.PromptTemplate)); err != nil {
		invalidRequest(w, "promptTemplate: "+err.Error())
		return
	}
	if err := taskprompt.ValidateTemplate(derefString(body.VerifyPromptTemplate)); err != nil {
		invalidRequest(w, "verifyPromptTemplate: "+err.Error())
		return
	}
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	project, err := db.CreateAIProject(db.NewAIProject{
		Code:                 code,
		Name:                 strings.TrimSpace(body.Name),
		Workdir:              strings.TrimSpace(body.Workdir),
		DefaultExecutorGroup: defaultGroup,
		Description:          emptyToNil(body.Description),
		PromptTemplate:       emptyToNil(body.PromptTemplate),
		VerifyPromptTemplate: emptyToNil(body.VerifyPromptTemplate),
		Enabled:              enabled,
	})
	if err != nil {
		if isUniqueViolation(err) {
			httperr.Write(w, http.StatusConflict, "A project with this code already exists", "invalid_request_error", "constraint_violation")
			return
		}
		internalError(w, "create ai project", err)
		return
	}
	_ = db.RecordAudit("ai_project_create", "ai_project:"+strconv.FormatInt(project.ID, 10), clientIP(r))
	httperr.WriteJSON(w, http.StatusCreated, toAIProjectDTO(*project))
}

func (h *AITaskAdmin) projectByID(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	switch r.Method {
	case http.MethodGet:
		project, err := db.GetAIProject(id)
		if err != nil {
			internalError(w, "get ai project", err)
			return
		}
		if project == nil {
			httperr.NotFound(w)
			return
		}
		httperr.WriteJSON(w, http.StatusOK, toAIProjectDTO(*project))
	case http.MethodPut:
		h.updateProject(w, r, id)
	case http.MethodDelete:
		removed, err := db.DeleteAIProject(id)
		if err != nil {
			internalError(w, "delete ai project", err)
			return
		}
		if !removed {
			httperr.NotFound(w)
			return
		}
		_ = db.RecordAudit("ai_project_delete", "ai_project:"+strconv.FormatInt(id, 10), clientIP(r))
		httperr.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		methodNotAllowed(w, "GET, PUT, DELETE")
	}
}

func (h *AITaskAdmin) updateProject(w http.ResponseWriter, r *http.Request, id int64) {
	var body struct {
		Code                 *string `json:"code"`
		Name                 *string `json:"name"`
		Workdir              *string `json:"workdir"`
		DefaultExecutorGroup *string `json:"defaultExecutorGroup"`
		Description          *string `json:"description"`
		PromptTemplate       *string `json:"promptTemplate"`
		VerifyPromptTemplate *string `json:"verifyPromptTemplate"`
		Enabled              *bool   `json:"enabled"`
	}
	fields, ok := decodeBody(w, r, &body)
	if !ok {
		return
	}
	patch := db.AIProjectPatch{
		Code:    body.Code,
		Name:    body.Name,
		Workdir: body.Workdir,
		Enabled: body.Enabled,
	}
	if body.DefaultExecutorGroup != nil {
		group, ok := normalizeProjectExecutorGroup(w, body.DefaultExecutorGroup)
		if !ok {
			return
		}
		patch.DefaultExecutorGroup = &group
	}
	if body.Code != nil {
		code := strings.ToUpper(strings.TrimSpace(*body.Code))
		if !aiProjectCodePattern.MatchString(code) {
			invalidRequest(w, "code must match [A-Za-z0-9][A-Za-z0-9_-]{0,31}")
			return
		}
		patch.Code = &code
	}
	if body.Name != nil && strings.TrimSpace(*body.Name) == "" {
		invalidRequest(w, "name must not be empty")
		return
	}
	if body.Workdir != nil && strings.TrimSpace(*body.Workdir) == "" {
		invalidRequest(w, "workdir must not be empty")
		return
	}
	if body.Name != nil {
		trimmed := strings.TrimSpace(*body.Name)
		patch.Name = &trimmed
	}
	if body.Workdir != nil {
		trimmed := strings.TrimSpace(*body.Workdir)
		patch.Workdir = &trimmed
	}
	if set, value := nullableString(fields, "description"); set {
		patch.DescriptionSet = true
		if value != nil {
			trimmed := strings.TrimSpace(*value)
			patch.Description = &trimmed
		}
	}
	if set, value := nullableString(fields, "promptTemplate"); set {
		if err := taskprompt.ValidateTemplate(derefString(value)); err != nil {
			invalidRequest(w, "promptTemplate: "+err.Error())
			return
		}
		patch.PromptTemplateSet = true
		patch.PromptTemplate = emptyToNil(value)
	}
	if set, value := nullableString(fields, "verifyPromptTemplate"); set {
		if err := taskprompt.ValidateTemplate(derefString(value)); err != nil {
			invalidRequest(w, "verifyPromptTemplate: "+err.Error())
			return
		}
		patch.VerifyPromptSet = true
		patch.VerifyPromptTemplate = emptyToNil(value)
	}
	project, err := db.UpdateAIProject(id, patch)
	if err != nil {
		if isUniqueViolation(err) {
			httperr.Write(w, http.StatusConflict, "A project with this code already exists", "invalid_request_error", "constraint_violation")
			return
		}
		internalError(w, "update ai project", err)
		return
	}
	if project == nil {
		httperr.NotFound(w)
		return
	}
	_ = db.RecordAudit("ai_project_update", "ai_project:"+strconv.FormatInt(id, 10), clientIP(r))
	httperr.WriteJSON(w, http.StatusOK, toAIProjectDTO(*project))
}

// --------------------------------------------------------------------- tasks

func (h *AITaskAdmin) tasks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.listTasks(w, r)
	case http.MethodPost:
		h.createTask(w, r)
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

func (h *AITaskAdmin) listTasks(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	filter := db.AITaskFilter{
		ProjectID:     parseInt64(query.Get("projectId")),
		Query:         query.Get("q"),
		ExecutorGroup: strings.TrimSpace(query.Get("executorGroup")),
		Limit:         parseInt(query.Get("limit")),
		Offset:        parseInt(query.Get("offset")),
	}
	if raw := strings.TrimSpace(query.Get("executorId")); raw != "" {
		id := parseInt64(raw)
		if id > 0 {
			filter.ExecutorID = &id
		}
	}
	if raw := strings.TrimSpace(query.Get("status")); raw != "" {
		status, err := strconv.Atoi(raw)
		if err != nil || !validAITaskStatus(status) {
			invalidRequest(w, "status must be 0, 1, 2, 3 or 4")
			return
		}
		filter.Status = &status
	}
	tasks, total, err := db.ListAITasks(filter)
	if err != nil {
		internalError(w, "list ai tasks", err)
		return
	}
	projects, err := db.ListAIProjects()
	if err != nil {
		internalError(w, "list ai projects", err)
		return
	}
	codes := make(map[int64]string, len(projects))
	for _, project := range projects {
		codes[project.ID] = project.Code
	}
	data := make([]aiTaskDTO, 0, len(tasks))
	for _, task := range tasks {
		data = append(data, toAITaskDTO(task, codes[task.ProjectID]))
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]any{"data": data, "total": total})
}

func (h *AITaskAdmin) createTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProjectID     int64   `json:"projectId"`
		Title         string  `json:"title"`
		Content       string  `json:"content"`
		Priority      *int    `json:"priority"`
		ExecutorGroup *string `json:"executorGroup"`
		ExecutorID    *int64  `json:"executorId"`
	}
	if _, ok := decodeBody(w, r, &body); !ok {
		return
	}
	if body.ProjectID <= 0 || strings.TrimSpace(body.Title) == "" || strings.TrimSpace(body.Content) == "" {
		invalidRequest(w, "projectId, title and content are required")
		return
	}
	project, err := db.GetAIProject(body.ProjectID)
	if err != nil {
		internalError(w, "get ai project", err)
		return
	}
	if project == nil {
		invalidRequest(w, "project not found")
		return
	}
	if !project.Enabled {
		invalidRequest(w, "project is disabled")
		return
	}
	// An omitted executorGroup defaults to the project's configured group; an
	// explicit value still wins, and an executor id resolves its own group.
	group, executorID, ok := h.resolveTaskExecutor(w, body.ExecutorGroup, body.ExecutorID, project.DefaultExecutorGroup)
	if !ok {
		return
	}
	priority := 100
	if body.Priority != nil && *body.Priority > 0 {
		priority = *body.Priority
	}
	rawToken, hash, enc, prefix, err := h.newAITaskToken()
	if err != nil {
		internalError(w, "encrypt ai task token", err)
		return
	}
	var createdBy *int64
	if auth := middleware.AdminAuthFrom(r.Context()); auth != nil && auth.User != nil {
		createdBy = &auth.User.ID
	}
	task, err := db.CreateAITask(db.NewAITask{
		ProjectID:     body.ProjectID,
		Title:         strings.TrimSpace(body.Title),
		Content:       strings.TrimSpace(body.Content),
		Priority:      priority,
		ExecutorID:    executorID,
		ExecutorGroup: group,
		TokenHash:     hash,
		TokenEnc:      enc,
		TokenPrefix:   prefix,
		TokenRotated:  nowMs(),
		CreatedBy:     createdBy,
	})
	if err != nil {
		internalError(w, "create ai task", err)
		return
	}
	_ = db.RecordAudit("ai_task_create", "ai_task:"+strconv.FormatInt(task.ID, 10), clientIP(r))
	payload, err := h.buildPrompt(*project, *task, taskprompt.KindExecute, h.baseURL(r))
	if err != nil {
		internalError(w, "build ai task prompt", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httperr.WriteJSON(w, http.StatusCreated, map[string]any{
		"task":         toAITaskDTO(*task, project.Code),
		"token":        rawToken,
		"callback_url": payload.CallbackURL,
		"prompt":       payload.Prompt,
	})
}

func (h *AITaskAdmin) taskByID(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	switch r.Method {
	case http.MethodGet:
		task, project, ok := h.loadTaskAndProject(w, id)
		if !ok {
			return
		}
		httperr.WriteJSON(w, http.StatusOK, toAITaskDTO(*task, project.Code))
	case http.MethodPut:
		h.updateTask(w, r, id)
	case http.MethodDelete:
		h.discardTask(w, r, id)
	default:
		methodNotAllowed(w, "GET, PUT, DELETE")
	}
}

func (h *AITaskAdmin) updateTask(w http.ResponseWriter, r *http.Request, id int64) {
	var body struct {
		Title         *string `json:"title"`
		Content       *string `json:"content"`
		Priority      *int    `json:"priority"`
		Status        *int    `json:"status"`
		ExecutorGroup *string `json:"executorGroup"`
		ExecutorID    *int64  `json:"executorId"`
	}
	fields, ok := decodeBody(w, r, &body)
	if !ok {
		return
	}
	task, project, ok := h.loadTaskAndProject(w, id)
	if !ok {
		return
	}
	if body.Title != nil && strings.TrimSpace(*body.Title) == "" {
		invalidRequest(w, "title must not be empty")
		return
	}
	if body.Content != nil && strings.TrimSpace(*body.Content) == "" {
		invalidRequest(w, "content must not be empty")
		return
	}
	if body.Priority != nil && *body.Priority <= 0 {
		invalidRequest(w, "priority must be positive")
		return
	}
	if body.Status != nil {
		if !validAITaskStatus(*body.Status) {
			invalidRequest(w, "status must be 0, 1, 2, 3 or 4")
			return
		}
		if err := db.ValidateAITaskTransition(task.Status, *body.Status, "admin"); err != nil {
			writeAITaskTransitionError(w, err)
			return
		}
	}
	group := task.ExecutorGroup
	executorID := task.ExecutorID
	if body.ExecutorGroup != nil {
		normalized, ok := normalizeExecutorGroup(*body.ExecutorGroup)
		if !ok {
			invalidRequest(w, "executorGroup must match [A-Za-z0-9][A-Za-z0-9_-]{0,31}")
			return
		}
		group = normalized
	}
	executorSet := fieldPresent(fields, "executorId")
	if executorSet {
		if body.ExecutorID == nil || *body.ExecutorID <= 0 {
			executorID = nil
		} else {
			executor, err := db.GetAIExecutor(*body.ExecutorID)
			if err != nil {
				internalError(w, "get ai executor", err)
				return
			}
			if executor == nil {
				invalidRequest(w, "executor not found")
				return
			}
			if body.ExecutorGroup == nil {
				group = executor.GroupName
			}
			if group != executor.GroupName {
				httperr.Write(w, http.StatusBadRequest, "Executor group does not match executorGroup", "invalid_request_error", "executor_group_mismatch")
				return
			}
			executorID = body.ExecutorID
		}
	} else if executorID != nil {
		executor, err := db.GetAIExecutor(*executorID)
		if err != nil {
			internalError(w, "get ai executor", err)
			return
		}
		if executor == nil || executor.GroupName != group {
			httperr.Write(w, http.StatusBadRequest, "Executor group does not match executorGroup", "invalid_request_error", "executor_group_mismatch")
			return
		}
	}
	patch := db.AITaskPatch{
		Title:         body.Title,
		Content:       body.Content,
		Priority:      body.Priority,
		Status:        body.Status,
		ExecutorGroup: &group,
	}
	if executorSet {
		patch.ExecutorIDSet = true
		patch.ExecutorID = executorID
	}
	updated, err := db.UpdateAITask(id, patch)
	if err != nil {
		internalError(w, "update ai task", err)
		return
	}
	if updated == nil {
		httperr.NotFound(w)
		return
	}
	_ = db.RecordAudit("ai_task_update", "ai_task:"+strconv.FormatInt(id, 10), clientIP(r))
	if h.hub != nil {
		h.hub.NotifyAll()
	}
	httperr.WriteJSON(w, http.StatusOK, toAITaskDTO(*updated, project.Code))
}

func (h *AITaskAdmin) discardTask(w http.ResponseWriter, r *http.Request, id int64) {
	task, _, ok := h.loadTaskAndProject(w, id)
	if !ok {
		return
	}
	if task.Status != db.AITaskStatusDiscarded {
		status := db.AITaskStatusDiscarded
		updated, err := db.UpdateAITask(id, db.AITaskPatch{Status: &status})
		if err != nil {
			writeAITaskTransitionError(w, err)
			return
		}
		if updated == nil {
			httperr.NotFound(w)
			return
		}
	}
	_ = db.RecordAudit("ai_task_discard", "ai_task:"+strconv.FormatInt(id, 10), clientIP(r))
	httperr.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *AITaskAdmin) taskDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		methodNotAllowed(w, "DELETE")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	removed, err := db.DeleteAITask(id)
	if errors.Is(err, db.ErrAITaskExecutionRunning) {
		httperr.Write(w, http.StatusConflict, "Cancel the running execution before deleting this task", "invalid_request_error", "task_execution_running")
		return
	}
	if err != nil {
		internalError(w, "delete ai task", err)
		return
	}
	if !removed {
		httperr.NotFound(w)
		return
	}
	_ = db.RecordAudit("ai_task_delete", "ai_task:"+strconv.FormatInt(id, 10), clientIP(r))
	if h.hub != nil {
		h.hub.NotifyAll()
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *AITaskAdmin) taskResetToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	_, project, ok := h.loadTaskAndProject(w, id)
	if !ok {
		return
	}
	rawToken, hash, enc, prefix, err := h.newAITaskToken()
	if err != nil {
		internalError(w, "encrypt ai task token", err)
		return
	}
	updated, err := db.ResetAITaskToken(id, hash, enc, prefix)
	if err != nil {
		internalError(w, "reset ai task token", err)
		return
	}
	if updated == nil {
		httperr.NotFound(w)
		return
	}
	payload, err := h.buildPrompt(*project, *updated, taskprompt.KindExecute, h.baseURL(r))
	if err != nil {
		internalError(w, "build ai task prompt", err)
		return
	}
	_ = db.RecordAudit("ai_task_token_reset", "ai_task:"+strconv.FormatInt(id, 10), clientIP(r))
	w.Header().Set("Cache-Control", "no-store")
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"token":        rawToken,
		"task":         toAITaskDTO(*updated, project.Code),
		"callback_url": payload.CallbackURL,
		"prompt":       payload.Prompt,
	})
}

func (h *AITaskAdmin) taskPrompt(w http.ResponseWriter, r *http.Request) {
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
	task, project, ok := h.loadTaskAndProject(w, id)
	if !ok {
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind == "" {
		kind = taskprompt.KindExecute
	}
	payload, err := h.buildPrompt(*project, *task, kind, h.baseURL(r))
	if err != nil {
		if errors.Is(err, errUnknownPromptKind) {
			invalidRequest(w, "kind must be execute, continue or verify")
			return
		}
		internalError(w, "build ai task prompt", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	_ = db.RecordAudit("ai_task_prompt_copy", "ai_task:"+strconv.FormatInt(id, 10), clientIP(r))
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"kind":         kind,
		"prefix":       payload.Prefix,
		"callback_url": payload.CallbackURL,
		"task_url":     payload.TaskURL,
		"comment_url":  payload.CommentURL,
		"token":        payload.Token,
		"prompt":       payload.Prompt,
	})
}

func (h *AITaskAdmin) taskComment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	var body struct {
		Comment string `json:"comment"`
		Score   *int   `json:"score"`
		Status  *int   `json:"status"`
	}
	if _, ok := decodeBody(w, r, &body); !ok {
		return
	}
	comment := strings.TrimSpace(body.Comment)
	if comment == "" && body.Score == nil && body.Status == nil {
		invalidRequest(w, "comment, score or status is required")
		return
	}
	if body.Score != nil && !validAIScore(*body.Score) {
		invalidRequest(w, "score must be between 0 and 100")
		return
	}
	if body.Status != nil && !validAITaskStatus(*body.Status) {
		invalidRequest(w, "status must be 0, 1, 2, 3 or 4")
		return
	}
	task, project, ok := h.loadTaskAndProject(w, id)
	if !ok {
		return
	}
	if body.Status != nil {
		if err := db.ValidateAITaskTransition(task.Status, *body.Status, "admin"); err != nil {
			writeAITaskTransitionError(w, err)
			return
		}
	}
	var commentPtr *string
	if comment != "" {
		commentPtr = &comment
	}
	run, _, err := db.AppendAITaskRun(db.AITaskRunInput{
		TaskID:  id,
		Kind:    "comment",
		Status:  body.Status,
		Comment: commentPtr,
		Score:   body.Score,
		Source:  "admin",
		Actor:   adminUsername(middleware.AdminAuthFrom(r.Context())),
	})
	if err != nil {
		writeAITaskTransitionError(w, err)
		return
	}
	updated, err := db.GetAITask(id)
	if err != nil {
		internalError(w, "get ai task", err)
		return
	}
	_ = db.RecordAudit("ai_task_comment", "ai_task:"+strconv.FormatInt(id, 10), clientIP(r))
	httperr.WriteJSON(w, http.StatusOK, map[string]any{
		"run":  toAITaskRunDTO(*run),
		"task": toAITaskDTO(*updated, project.Code),
	})
}

func (h *AITaskAdmin) taskRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	if _, _, ok := h.loadTaskAndProject(w, id); !ok {
		return
	}
	query := r.URL.Query()
	runs, err := db.ListAITaskRuns(id, parseInt(query.Get("limit")), parseInt64(query.Get("beforeId")))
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

func (h *AITaskAdmin) taskExecutions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	if _, _, ok := h.loadTaskAndProject(w, id); !ok {
		return
	}
	executions, err := db.ListAITaskExecutions(id, parseInt(r.URL.Query().Get("limit")))
	if err != nil {
		internalError(w, "list ai task executions", err)
		return
	}
	data := make([]aiTaskExecutionDTO, 0, len(executions))
	for _, execution := range executions {
		data = append(data, toAITaskExecutionDTO(execution))
	}
	httperr.WriteJSON(w, http.StatusOK, map[string]any{"data": data})
}

// queuePromptPatch reads the optional {"prompt": "..."} body shared by queue
// and requeue. The detail view renders the generated prompt in an editable box,
// and an admin expects the edited text to be dispatched verbatim. An absent
// field leaves an existing override untouched; an explicit empty string clears
// it so the next claim falls back to the generated prompt.
func (h *AITaskAdmin) queuePromptPatch(w http.ResponseWriter, r *http.Request, patch *db.AITaskPatch) bool {
	if r.ContentLength == 0 {
		return true
	}
	var body struct {
		Prompt *string `json:"prompt"`
	}
	fields, ok := decodeBody(w, r, &body)
	if !ok {
		return false
	}
	if !fieldPresent(fields, "prompt") {
		return true
	}
	prompt := strings.TrimSpace(derefString(body.Prompt))
	patch.PromptOverrideEncSet = true
	if prompt == "" {
		return true
	}
	enc, err := h.secrets.Encrypt(prompt)
	if err != nil {
		internalError(w, "encrypt ai task prompt", err)
		return false
	}
	patch.PromptOverrideEnc = &enc
	return true
}

func (h *AITaskAdmin) taskQueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	task, project, ok := h.loadTaskAndProject(w, id)
	if !ok {
		return
	}
	if task.Status != db.AITaskStatusInit {
		invalidRequest(w, "only init tasks can be queued")
		return
	}
	patch := db.AITaskPatch{}
	if !h.queuePromptPatch(w, r, &patch) {
		return
	}
	queued := true
	patch.Queued = &queued
	updated, err := db.UpdateAITask(id, patch)
	if err != nil {
		internalError(w, "queue ai task", err)
		return
	}
	_ = db.RecordAudit("ai_task_queue", "ai_task:"+strconv.FormatInt(id, 10), clientIP(r))
	if h.hub != nil {
		h.hub.NotifyAll()
	}
	httperr.WriteJSON(w, http.StatusOK, toAITaskDTO(*updated, project.Code))
}

func (h *AITaskAdmin) taskRequeue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	task, project, ok := h.loadTaskAndProject(w, id)
	if !ok {
		return
	}
	if task.CurrentExecutionID != nil {
		execution, err := db.GetAITaskExecution(*task.CurrentExecutionID)
		if err != nil {
			internalError(w, "get execution", err)
			return
		}
		if execution != nil && execution.Status == "running" {
			invalidRequest(w, "cancel the running execution first")
			return
		}
	}
	status := db.AITaskStatusInit
	queued := true
	group := task.ExecutorGroup
	if task.ExecutorID != nil {
		executor, err := db.GetAIExecutor(*task.ExecutorID)
		if err != nil {
			internalError(w, "get ai executor", err)
			return
		}
		if executor != nil {
			group = executor.GroupName
		}
	}
	patch := db.AITaskPatch{Status: &status, Queued: &queued, ExecutorGroup: &group}
	if !h.queuePromptPatch(w, r, &patch) {
		return
	}
	updated, err := db.UpdateAITask(id, patch)
	if err != nil {
		writeAITaskTransitionError(w, err)
		return
	}
	_ = db.RecordAudit("ai_task_requeue", "ai_task:"+strconv.FormatInt(id, 10), clientIP(r))
	if h.hub != nil {
		h.hub.NotifyAll()
	}
	httperr.WriteJSON(w, http.StatusOK, toAITaskDTO(*updated, project.Code))
}

func (h *AITaskAdmin) taskCancelExecution(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	id, ok := pathID(r)
	if !ok {
		invalidRequest(w, "Invalid id")
		return
	}
	task, project, ok := h.loadTaskAndProject(w, id)
	if !ok {
		return
	}
	if task.CurrentExecutionID == nil {
		invalidRequest(w, "task has no running execution")
		return
	}
	execution, err := db.GetAITaskExecution(*task.CurrentExecutionID)
	if err != nil {
		internalError(w, "get execution", err)
		return
	}
	if execution == nil || execution.Status != "running" {
		invalidRequest(w, "task has no running execution")
		return
	}
	_, updated, err := db.CancelAITaskExecution(execution.ID, "cancelled by admin")
	if err != nil {
		internalError(w, "cancel ai task execution", err)
		return
	}
	_ = db.RecordAudit("ai_task_cancel_execution", "ai_task:"+strconv.FormatInt(id, 10), clientIP(r))
	if h.hub != nil {
		h.hub.NotifyAll()
	}
	httperr.WriteJSON(w, http.StatusOK, toAITaskDTO(*updated, project.Code))
}

// -------------------------------------------------------------------- helpers

func (h *AITaskAdmin) buildPrompt(project db.AIProjectRow, task db.AITaskRow, kind, baseURL string) (aiPromptPayload, error) {
	return buildAITaskPrompt(h.secrets, project, task, kind, baseURL)
}

func (h *AITaskAdmin) newAITaskToken() (raw, hash, enc, prefix string, err error) {
	raw = "att_" + util.RandomToken(40)
	hash = util.SHA256Hex(raw)
	enc, err = h.secrets.Encrypt(raw)
	if err != nil {
		return "", "", "", "", err
	}
	prefix = raw
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return raw, hash, enc, prefix, nil
}

func (h *AITaskAdmin) loadTaskAndProject(w http.ResponseWriter, id int64) (*db.AITaskRow, *db.AIProjectRow, bool) {
	task, err := db.GetAITask(id)
	if err != nil {
		internalError(w, "get ai task", err)
		return nil, nil, false
	}
	if task == nil {
		httperr.NotFound(w)
		return nil, nil, false
	}
	project, err := db.GetAIProject(task.ProjectID)
	if err != nil {
		internalError(w, "get ai project", err)
		return nil, nil, false
	}
	if project == nil {
		httperr.NotFound(w)
		return nil, nil, false
	}
	return task, project, true
}

func (h *AITaskAdmin) baseURL(r *http.Request) string {
	if h.cfg.PublicBaseURL != "" {
		return h.cfg.PublicBaseURL
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		if index := strings.Index(proto, ","); index >= 0 {
			proto = strings.TrimSpace(proto[:index])
		}
		if proto != "" {
			scheme = proto
		}
	}
	return scheme + "://" + r.Host
}

func validAITaskStatus(status int) bool {
	return status >= db.AITaskStatusInit && status <= db.AITaskStatusFailed
}

var aiExecutorGroupPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)

func normalizeExecutorGroup(raw string) (string, bool) {
	group := strings.TrimSpace(raw)
	if group == "" {
		group = "default"
	}
	if !aiExecutorGroupPattern.MatchString(group) {
		return "", false
	}
	return group, true
}

func (h *AITaskAdmin) resolveTaskExecutor(w http.ResponseWriter, groupPtr *string, executorIDPtr *int64, currentGroup string) (string, *int64, bool) {
	group := currentGroup
	if group == "" {
		group = "default"
	}
	if groupPtr != nil {
		normalized, ok := normalizeExecutorGroup(*groupPtr)
		if !ok {
			invalidRequest(w, "executorGroup must match [A-Za-z0-9][A-Za-z0-9_-]{0,31}")
			return "", nil, false
		}
		group = normalized
	}
	if executorIDPtr == nil || *executorIDPtr <= 0 {
		return group, nil, true
	}
	executor, err := db.GetAIExecutor(*executorIDPtr)
	if err != nil {
		internalError(w, "get ai executor", err)
		return "", nil, false
	}
	if executor == nil {
		invalidRequest(w, "executor not found")
		return "", nil, false
	}
	if groupPtr == nil {
		group = executor.GroupName
	}
	if group != executor.GroupName {
		httperr.Write(w, http.StatusBadRequest, "Executor group does not match executorGroup", "invalid_request_error", "executor_group_mismatch")
		return "", nil, false
	}
	return group, executorIDPtr, true
}

func validAIScore(score int) bool {
	return score >= 0 && score <= 100
}

func writeAITaskTransitionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrAITaskDiscarded):
		httperr.Write(w, http.StatusConflict, "Task is discarded", "invalid_request_error", "task_discarded")
	case errors.Is(err, db.ErrAITaskFailed):
		httperr.Write(w, http.StatusConflict, "Task is failed; requeue it first", "invalid_request_error", "task_failed")
	case errors.Is(err, db.ErrInvalidAITaskTransition):
		httperr.Write(w, http.StatusConflict, "Invalid task status transition", "invalid_request_error", "invalid_status_transition")
	default:
		slog.Error("ai task transition", "error", err)
		httperr.Write(w, http.StatusInternalServerError, "Internal server error", "internal_error", "internal_error")
	}
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func emptyToNil(value *string) *string {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil
	}
	cleaned := strings.TrimSpace(*value)
	return &cleaned
}

func parseInt(raw string) int {
	value, _ := strconv.Atoi(strings.TrimSpace(raw))
	return value
}

func parseInt64(raw string) int64 {
	value, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return value
}
