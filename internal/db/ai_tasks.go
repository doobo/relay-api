package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AI task status values. They are persisted as integers because the public API
// and the task prompt mention the numeric states.
const (
	AITaskStatusInit      = 0
	AITaskStatusRunning   = 1
	AITaskStatusFinished  = 2
	AITaskStatusDiscarded = 3
	AITaskStatusFailed    = 4
)

var (
	// ErrInvalidAITaskStatus is returned for a status outside 0..4.
	ErrInvalidAITaskStatus = errors.New("invalid ai task status")
	// ErrInvalidAITaskTransition is returned when the actor may not make the
	// requested status change (for example an AI token reopening a task).
	ErrInvalidAITaskTransition = errors.New("invalid ai task status transition")
	// ErrAITaskDiscarded is returned when an AI token writes to a discarded task.
	ErrAITaskDiscarded = errors.New("ai task is discarded")
	// ErrAITaskFailed is returned when a write targets a failed task.
	ErrAITaskFailed = errors.New("ai task is failed")
	// ErrAITaskExecutionRunning prevents deleting a task while an executor is
	// actively working on it.
	ErrAITaskExecutionRunning = errors.New("ai task has a running execution")
)

// AIProjectRow is one project that owns AI tasks.
type AIProjectRow struct {
	ID                   int64
	Code                 string
	Name                 string
	Workdir              string
	DefaultExecutorGroup string
	Description          *string
	PromptTemplate       *string
	VerifyPromptTemplate *string
	Enabled              bool
	CreatedAt            int64
	UpdatedAt            int64
	TaskCount            int64
}

const aiProjectColumns = `p.id, p.code, p.name, p.workdir, p.default_executor_group, p.description,
	p.prompt_template, p.verify_prompt_template, p.enabled, p.created_at, p.updated_at,
	(SELECT COUNT(*) FROM ai_tasks t WHERE t.project_id = p.id)`

func scanAIProject(row interface{ Scan(...any) error }) (*AIProjectRow, error) {
	var (
		project AIProjectRow
		desc    sql.NullString
		prompt  sql.NullString
		verify  sql.NullString
		enabled int
	)
	if err := row.Scan(
		&project.ID, &project.Code, &project.Name, &project.Workdir, &project.DefaultExecutorGroup, &desc,
		&prompt, &verify, &enabled, &project.CreatedAt, &project.UpdatedAt, &project.TaskCount,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if project.DefaultExecutorGroup == "" {
		project.DefaultExecutorGroup = "default"
	}
	if desc.Valid {
		project.Description = &desc.String
	}
	if prompt.Valid {
		project.PromptTemplate = &prompt.String
	}
	if verify.Valid {
		project.VerifyPromptTemplate = &verify.String
	}
	project.Enabled = enabled != 0
	return &project, nil
}

// NewAIProject is the create payload for a project.
type NewAIProject struct {
	Code                 string
	Name                 string
	Workdir              string
	DefaultExecutorGroup string
	Description          *string
	PromptTemplate       *string
	VerifyPromptTemplate *string
	Enabled              bool
}

// AIProjectPatch carries optional project fields. *Set fields distinguish
// "clear this nullable value" from "leave it unchanged".
type AIProjectPatch struct {
	Code                 *string
	Name                 *string
	Workdir              *string
	DefaultExecutorGroup *string
	Description          *string
	DescriptionSet       bool
	PromptTemplate       *string
	PromptTemplateSet    bool
	VerifyPromptTemplate *string
	VerifyPromptSet      bool
	Enabled              *bool
}

// CreateAIProject inserts a project and returns the stored row.
func CreateAIProject(input NewAIProject) (*AIProjectRow, error) {
	if strings.TrimSpace(input.DefaultExecutorGroup) == "" {
		input.DefaultExecutorGroup = "default"
	}
	now := time.Now().UnixMilli()
	result, err := Get().Exec(
		`INSERT INTO ai_projects
		 (code, name, workdir, default_executor_group, description, prompt_template, verify_prompt_template, enabled, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		input.Code, input.Name, input.Workdir, input.DefaultExecutorGroup, nullString(input.Description),
		nullString(input.PromptTemplate), nullString(input.VerifyPromptTemplate), boolToInt(input.Enabled), now, now,
	)
	if err != nil {
		return nil, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, err
	}
	return GetAIProject(id)
}

// ListAIProjects returns every project with its task count, ordered by code.
func ListAIProjects() ([]AIProjectRow, error) {
	rows, err := Read().Query(`SELECT ` + aiProjectColumns + ` FROM ai_projects p ORDER BY p.code COLLATE NOCASE, p.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var projects []AIProjectRow
	for rows.Next() {
		project, err := scanAIProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, *project)
	}
	return projects, rows.Err()
}

// GetAIProject loads one project (nil when missing).
func GetAIProject(id int64) (*AIProjectRow, error) {
	return scanAIProject(Read().QueryRow(`SELECT `+aiProjectColumns+` FROM ai_projects p WHERE p.id = ?`, id))
}

// UpdateAIProject applies a partial update and returns the stored row.
func UpdateAIProject(id int64, patch AIProjectPatch) (*AIProjectRow, error) {
	project, err := GetAIProject(id)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return nil, nil
	}
	if patch.Code != nil {
		project.Code = *patch.Code
	}
	if patch.Name != nil {
		project.Name = *patch.Name
	}
	if patch.Workdir != nil {
		project.Workdir = *patch.Workdir
	}
	if patch.DefaultExecutorGroup != nil {
		group := strings.TrimSpace(*patch.DefaultExecutorGroup)
		if group == "" {
			group = "default"
		}
		project.DefaultExecutorGroup = group
	}
	if patch.DescriptionSet {
		project.Description = patch.Description
	}
	if patch.PromptTemplateSet {
		project.PromptTemplate = patch.PromptTemplate
	}
	if patch.VerifyPromptSet {
		project.VerifyPromptTemplate = patch.VerifyPromptTemplate
	}
	if patch.Enabled != nil {
		project.Enabled = *patch.Enabled
	}
	now := time.Now().UnixMilli()
	if _, err := Get().Exec(
		`UPDATE ai_projects SET code = ?, name = ?, workdir = ?, default_executor_group = ?, description = ?,
		 prompt_template = ?, verify_prompt_template = ?, enabled = ?, updated_at = ?
		 WHERE id = ?`,
		project.Code, project.Name, project.Workdir, project.DefaultExecutorGroup, nullString(project.Description),
		nullString(project.PromptTemplate), nullString(project.VerifyPromptTemplate),
		boolToInt(project.Enabled), now, id,
	); err != nil {
		return nil, err
	}
	return GetAIProject(id)
}

// DeleteAIProject removes a project together with its tasks and execution
// records. The cascade is explicit because the AI task tables predate a
// foreign-key ON DELETE policy and keep their history in a child table.
func DeleteAIProject(id int64) (bool, error) {
	removed := false
	err := Transaction(func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM ai_projects WHERE id = ?`, id).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return nil
		}
		if _, err := tx.Exec(
			`DELETE FROM ai_task_runs WHERE task_id IN (SELECT id FROM ai_tasks WHERE project_id = ?)`,
			id,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`DELETE FROM ai_task_executions WHERE task_id IN (SELECT id FROM ai_tasks WHERE project_id = ?)`,
			id,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM ai_tasks WHERE project_id = ?`, id); err != nil {
			return err
		}
		result, err := tx.Exec(`DELETE FROM ai_projects WHERE id = ?`, id)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		removed = affected > 0
		return nil
	})
	if err != nil {
		return false, err
	}
	return removed, nil
}

// DeleteAITask permanently removes a task and its history. Running executions
// must be cancelled first so an executor cannot continue against a deleted task.
func DeleteAITask(id int64) (bool, error) {
	removed := false
	err := Transaction(func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM ai_tasks WHERE id = ?`, id).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return nil
		}
		var running int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM ai_task_executions WHERE task_id = ? AND status = 'running'`, id,
		).Scan(&running); err != nil {
			return err
		}
		if running > 0 {
			return ErrAITaskExecutionRunning
		}
		if _, err := tx.Exec(`DELETE FROM ai_task_runs WHERE task_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM ai_task_executions WHERE task_id = ?`, id); err != nil {
			return err
		}
		result, err := tx.Exec(`DELETE FROM ai_tasks WHERE id = ?`, id)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		removed = affected > 0
		return nil
	})
	if err != nil {
		return false, err
	}
	return removed, nil
}

// AITaskRow is one task dispatched to an AI.
type AITaskRow struct {
	ID                 int64
	ProjectID          int64
	Title              string
	Content            string
	PromptOverrideEnc  *string
	Status             int
	Queued             bool
	Priority           int
	TokenHash          string
	TokenEnc           string
	TokenPrefix        string
	TokenRotated       int64
	LastResult         *string
	LastComment        *string
	Score              *int
	RunCount           int
	ExecutorID         *int64
	ExecutorGroup      string
	CurrentExecutionID *int64
	SessionID          *string
	SessionExecutorID  *int64
	ExecutorAttempts   int
	CreatedBy          *int64
	CreatedAt          int64
	UpdatedAt          int64
	StartedAt          *int64
	FinishedAt         *int64
	ArchivedAt         *int64
}

const aiTaskColumns = `id, project_id, title, content, prompt_override_enc, status, queued, priority,
	token_hash, token_enc, token_prefix, token_rotated_at,
	last_result, last_comment, score, run_count,
	executor_id, executor_group, current_execution_id, session_id,
	session_executor_id, executor_attempts,
	created_by, created_at, updated_at, started_at, finished_at, archived_at`

func scanAITask(row interface{ Scan(...any) error }) (*AITaskRow, error) {
	var (
		task        AITaskRow
		promptEnc   sql.NullString
		lastResult  sql.NullString
		lastCommit  sql.NullString
		score       sql.NullInt64
		queued      int
		executorID  sql.NullInt64
		currentExec sql.NullInt64
		sessionID   sql.NullString
		sessionExec sql.NullInt64
		createdBy   sql.NullInt64
		started     sql.NullInt64
		finished    sql.NullInt64
		archived    sql.NullInt64
	)
	if err := row.Scan(
		&task.ID, &task.ProjectID, &task.Title, &task.Content, &promptEnc, &task.Status, &queued, &task.Priority,
		&task.TokenHash, &task.TokenEnc, &task.TokenPrefix, &task.TokenRotated,
		&lastResult, &lastCommit, &score, &task.RunCount,
		&executorID, &task.ExecutorGroup, &currentExec, &sessionID,
		&sessionExec, &task.ExecutorAttempts,
		&createdBy, &task.CreatedAt, &task.UpdatedAt, &started, &finished, &archived,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if promptEnc.Valid {
		task.PromptOverrideEnc = &promptEnc.String
	}
	if lastResult.Valid {
		task.LastResult = &lastResult.String
	}
	if lastCommit.Valid {
		task.LastComment = &lastCommit.String
	}
	if score.Valid {
		value := int(score.Int64)
		task.Score = &value
	}
	task.Queued = queued != 0
	if executorID.Valid {
		task.ExecutorID = &executorID.Int64
	}
	if currentExec.Valid {
		task.CurrentExecutionID = &currentExec.Int64
	}
	if sessionID.Valid {
		task.SessionID = &sessionID.String
	}
	if sessionExec.Valid {
		task.SessionExecutorID = &sessionExec.Int64
	}
	if createdBy.Valid {
		task.CreatedBy = &createdBy.Int64
	}
	if started.Valid {
		task.StartedAt = &started.Int64
	}
	if finished.Valid {
		task.FinishedAt = &finished.Int64
	}
	if archived.Valid {
		task.ArchivedAt = &archived.Int64
	}
	return &task, nil
}

// NewAITask is the create payload for a task. The caller generates and
// encrypts the token before calling.
type NewAITask struct {
	ProjectID     int64
	Title         string
	Content       string
	Priority      int
	ExecutorID    *int64
	ExecutorGroup string
	TokenHash     string
	TokenEnc      string
	TokenPrefix   string
	TokenRotated  int64
	CreatedBy     *int64
}

// CreateAITask inserts a task in the initial state.
func CreateAITask(input NewAITask) (*AITaskRow, error) {
	now := time.Now().UnixMilli()
	if input.ExecutorGroup == "" {
		input.ExecutorGroup = "default"
		if project, err := GetAIProject(input.ProjectID); err == nil && project != nil && project.DefaultExecutorGroup != "" {
			input.ExecutorGroup = project.DefaultExecutorGroup
		}
	}
	result, err := Get().Exec(
		`INSERT INTO ai_tasks
		 (project_id, title, content, status, priority, executor_id, executor_group,
		  token_hash, token_enc, token_prefix, token_rotated_at, run_count,
		  created_by, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)`,
		input.ProjectID, input.Title, input.Content, AITaskStatusInit, input.Priority,
		nullInt64(input.ExecutorID), input.ExecutorGroup,
		input.TokenHash, input.TokenEnc, input.TokenPrefix, input.TokenRotated,
		nullInt64(input.CreatedBy), now, now,
	)
	if err != nil {
		return nil, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, err
	}
	return GetAITask(id)
}

// AITaskFilter restricts a task list.
type AITaskFilter struct {
	ProjectID     int64
	Status        *int
	Query         string
	ExecutorGroup string
	ExecutorID    *int64
	Limit         int
	Offset        int
}

// ListAITasks returns matching tasks and the total count before pagination.
func ListAITasks(filter AITaskFilter) ([]AITaskRow, int, error) {
	where := []string{"1 = 1"}
	args := []any{}
	if filter.ProjectID > 0 {
		where = append(where, "project_id = ?")
		args = append(args, filter.ProjectID)
	}
	if filter.Status != nil {
		where = append(where, "status = ?")
		args = append(args, *filter.Status)
	}
	if query := strings.TrimSpace(filter.Query); query != "" {
		where = append(where, "(title LIKE ? OR content LIKE ?)")
		like := "%" + query + "%"
		args = append(args, like, like)
	}
	if group := strings.TrimSpace(filter.ExecutorGroup); group != "" {
		where = append(where, "executor_group = ?")
		args = append(args, group)
	}
	if filter.ExecutorID != nil {
		where = append(where, "executor_id = ?")
		args = append(args, *filter.ExecutorID)
	}
	condition := strings.Join(where, " AND ")

	var total int
	if err := Read().QueryRow(`SELECT COUNT(*) FROM ai_tasks WHERE `+condition, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	queryArgs := append(append([]any{}, args...), limit, offset)
	rows, err := Read().Query(
		`SELECT `+aiTaskColumns+` FROM ai_tasks WHERE `+condition+
			` ORDER BY priority ASC, updated_at DESC, id DESC LIMIT ? OFFSET ?`,
		queryArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var tasks []AITaskRow
	for rows.Next() {
		task, err := scanAITask(rows)
		if err != nil {
			return nil, 0, err
		}
		tasks = append(tasks, *task)
	}
	return tasks, total, rows.Err()
}

// GetAITask loads one task (nil when missing).
func GetAITask(id int64) (*AITaskRow, error) {
	return scanAITask(Read().QueryRow(`SELECT `+aiTaskColumns+` FROM ai_tasks WHERE id = ?`, id))
}

// GetAITaskByTokenHash resolves a task token. Only the hash is stored.
func GetAITaskByTokenHash(hash string) (*AITaskRow, error) {
	return scanAITask(Read().QueryRow(`SELECT `+aiTaskColumns+` FROM ai_tasks WHERE token_hash = ?`, hash))
}

// AITaskPatch is the partial update accepted by the admin API. Status changes
// are recorded as a run by UpdateAITask.
type AITaskPatch struct {
	Title                *string
	Content              *string
	Priority             *int
	Status               *int
	Queued               *bool
	ExecutorID           *int64
	ExecutorIDSet        bool
	ExecutorGroup        *string
	PromptOverrideEnc    *string
	PromptOverrideEncSet bool
}

// UpdateAITask applies fields and an optional status change atomically.
func UpdateAITask(id int64, patch AITaskPatch) (*AITaskRow, error) {
	var updated *AITaskRow
	err := Transaction(func(tx *sql.Tx) error {
		task, err := getAITaskTx(tx, id)
		if err != nil || task == nil {
			return err
		}
		now := time.Now().UnixMilli()
		setParts := []string{}
		args := []any{}
		if patch.Title != nil {
			setParts = append(setParts, "title = ?")
			args = append(args, *patch.Title)
		}
		if patch.Content != nil {
			setParts = append(setParts, "content = ?")
			args = append(args, *patch.Content)
		}
		if patch.Priority != nil {
			setParts = append(setParts, "priority = ?")
			args = append(args, *patch.Priority)
		}
		if patch.Queued != nil {
			setParts = append(setParts, "queued = ?")
			args = append(args, boolToInt(*patch.Queued))
		}
		if patch.ExecutorIDSet {
			setParts = append(setParts, "executor_id = ?")
			args = append(args, nullInt64(patch.ExecutorID))
		}
		if patch.ExecutorGroup != nil {
			setParts = append(setParts, "executor_group = ?")
			args = append(args, *patch.ExecutorGroup)
		}
		if patch.PromptOverrideEncSet {
			setParts = append(setParts, "prompt_override_enc = ?")
			args = append(args, nullString(patch.PromptOverrideEnc))
		}
		if len(setParts) > 0 {
			setParts = append(setParts, "updated_at = ?")
			args = append(args, now, id)
			if _, err := tx.Exec(`UPDATE ai_tasks SET `+strings.Join(setParts, ", ")+` WHERE id = ?`, args...); err != nil {
				return err
			}
			task.UpdatedAt = now
			if patch.Title != nil {
				task.Title = *patch.Title
			}
			if patch.Content != nil {
				task.Content = *patch.Content
			}
			if patch.Priority != nil {
				task.Priority = *patch.Priority
			}
			if patch.Queued != nil {
				task.Queued = *patch.Queued
			}
			if patch.ExecutorIDSet {
				task.ExecutorID = patch.ExecutorID
			}
			if patch.ExecutorGroup != nil {
				task.ExecutorGroup = *patch.ExecutorGroup
			}
			if patch.PromptOverrideEncSet {
				task.PromptOverrideEnc = patch.PromptOverrideEnc
			}
		}
		if patch.Status != nil {
			run, _, err := appendRunTx(tx, task, AITaskRunInput{
				Kind:   "status",
				Status: patch.Status,
				Source: "admin",
			}, now)
			if err != nil {
				return err
			}
			_ = run
		}
		updated, err = getAITaskTx(tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// ResetAITaskToken rotates the task token and records the rotation.
func ResetAITaskToken(id int64, hash, enc, prefix string) (*AITaskRow, error) {
	var updated *AITaskRow
	err := Transaction(func(tx *sql.Tx) error {
		task, err := getAITaskTx(tx, id)
		if err != nil || task == nil {
			return err
		}
		now := time.Now().UnixMilli()
		if _, err := tx.Exec(
			`UPDATE ai_tasks SET token_hash = ?, token_enc = ?, token_prefix = ?, token_rotated_at = ?, updated_at = ? WHERE id = ?`,
			hash, enc, prefix, now, now, id,
		); err != nil {
			return err
		}
		task.TokenHash, task.TokenEnc, task.TokenPrefix, task.TokenRotated = hash, enc, prefix, now
		if _, _, err := appendRunTx(tx, task, AITaskRunInput{
			Kind:   "token_reset",
			Source: "admin",
		}, now); err != nil {
			return err
		}
		updated, err = getAITaskTx(tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func getAITaskTx(tx *sql.Tx, id int64) (*AITaskRow, error) {
	return scanAITask(tx.QueryRow(`SELECT `+aiTaskColumns+` FROM ai_tasks WHERE id = ?`, id))
}

// AITaskRunRow is one execution/comment/status record.
type AITaskRunRow struct {
	ID             int64
	TaskID         int64
	Kind           string
	StatusBefore   int
	StatusAfter    int
	Result         *string
	Comment        *string
	Score          *int
	Source         string
	Actor          *string
	RequestID      *string
	IdempotencyKey *string
	CreatedAt      int64
}

const aiTaskRunColumns = `id, task_id, kind, status_before, status_after,
	result, comment, score, source, actor, request_id, idempotency_key, created_at`

func scanAITaskRun(row interface{ Scan(...any) error }) (*AITaskRunRow, error) {
	var (
		run       AITaskRunRow
		result    sql.NullString
		comment   sql.NullString
		score     sql.NullInt64
		actor     sql.NullString
		requestID sql.NullString
		idem      sql.NullString
	)
	if err := row.Scan(
		&run.ID, &run.TaskID, &run.Kind, &run.StatusBefore, &run.StatusAfter,
		&result, &comment, &score, &run.Source, &actor, &requestID, &idem, &run.CreatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if result.Valid {
		run.Result = &result.String
	}
	if comment.Valid {
		run.Comment = &comment.String
	}
	if score.Valid {
		value := int(score.Int64)
		run.Score = &value
	}
	if actor.Valid {
		run.Actor = &actor.String
	}
	if requestID.Valid {
		run.RequestID = &requestID.String
	}
	if idem.Valid {
		run.IdempotencyKey = &idem.String
	}
	return &run, nil
}

// AITaskRunInput is one run to append. Status nil keeps the current state.
type AITaskRunInput struct {
	TaskID         int64
	Kind           string
	Status         *int
	Result         *string
	Comment        *string
	Score          *int
	Source         string
	Actor          string
	RequestID      string
	IdempotencyKey string
}

// AppendAITaskRun adds a run and updates the task snapshot in one transaction.
// The boolean result is false when an idempotency key already existed.
func AppendAITaskRun(input AITaskRunInput) (*AITaskRunRow, bool, error) {
	var (
		run     *AITaskRunRow
		created bool
	)
	err := Transaction(func(tx *sql.Tx) error {
		task, err := getAITaskTx(tx, input.TaskID)
		if err != nil || task == nil {
			return err
		}
		now := time.Now().UnixMilli()
		run, created, err = appendRunTx(tx, task, input, now)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return run, created, nil
}

func appendRunTx(tx *sql.Tx, task *AITaskRow, input AITaskRunInput, now int64) (*AITaskRunRow, bool, error) {
	if input.IdempotencyKey != "" {
		existing, err := scanAITaskRun(tx.QueryRow(
			`SELECT `+aiTaskRunColumns+` FROM ai_task_runs WHERE task_id = ? AND idempotency_key = ?`,
			task.ID, input.IdempotencyKey,
		))
		if err != nil {
			return nil, false, err
		}
		if existing != nil {
			return existing, false, nil
		}
	}

	after := task.Status
	if input.Status != nil {
		after = *input.Status
	}
	if task.Status == AITaskStatusDiscarded && input.Source != "admin" {
		return nil, false, ErrAITaskDiscarded
	}
	if task.Status == AITaskStatusFailed && input.Source == "ai" {
		return nil, false, ErrAITaskFailed
	}
	if err := ValidateAITaskTransition(task.Status, after, input.Source); err != nil {
		return nil, false, err
	}

	kind := strings.TrimSpace(input.Kind)
	if kind == "" {
		kind = "result"
	}
	result, err := tx.Exec(
		`INSERT INTO ai_task_runs
		 (task_id, kind, status_before, status_after, result, comment, score, source, actor, request_id, idempotency_key, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		task.ID, kind, task.Status, after, nullString(input.Result), nullString(input.Comment),
		nullPointerInt(input.Score), input.Source, nullStringPointer(input.Actor),
		nullStringPointer(input.RequestID), nullStringPointer(input.IdempotencyKey), now,
	)
	if err != nil {
		return nil, false, err
	}
	runID, err := result.LastInsertId()
	if err != nil {
		return nil, false, err
	}

	setParts := []string{"run_count = run_count + 1", "updated_at = ?"}
	args := []any{now}
	if after != task.Status {
		setParts = append(setParts, "status = ?")
		args = append(args, after)
	}
	if input.Result != nil {
		setParts = append(setParts, "last_result = ?")
		args = append(args, *input.Result)
	}
	if input.Comment != nil {
		setParts = append(setParts, "last_comment = ?")
		args = append(args, *input.Comment)
	}
	if input.Score != nil {
		setParts = append(setParts, "score = ?")
		args = append(args, *input.Score)
	}
	if after != task.Status {
		switch after {
		case AITaskStatusRunning:
			setParts = append(setParts, "started_at = COALESCE(started_at, ?)", "finished_at = NULL", "archived_at = NULL")
			args = append(args, now)
		case AITaskStatusFinished:
			setParts = append(setParts, "started_at = COALESCE(started_at, ?)", "finished_at = ?", "archived_at = NULL",
				"current_execution_id = NULL")
			args = append(args, now, now)
		case AITaskStatusFailed:
			setParts = append(setParts, "started_at = COALESCE(started_at, ?)", "finished_at = ?", "archived_at = NULL",
				"current_execution_id = NULL")
			args = append(args, now, now)
		case AITaskStatusInit:
			setParts = append(setParts, "started_at = NULL", "finished_at = NULL", "archived_at = NULL",
				"current_execution_id = NULL", "executor_attempts = 0")
		case AITaskStatusDiscarded:
			setParts = append(setParts, "archived_at = ?")
			args = append(args, now)
		}
	}
	args = append(args, task.ID)
	if _, err := tx.Exec(`UPDATE ai_tasks SET `+strings.Join(setParts, ", ")+` WHERE id = ?`, args...); err != nil {
		return nil, false, err
	}

	run, err := scanAITaskRun(tx.QueryRow(`SELECT `+aiTaskRunColumns+` FROM ai_task_runs WHERE id = ?`, runID))
	if err != nil {
		return nil, false, err
	}
	return run, true, nil
}

// ListAITaskRuns returns runs newest first, optionally before a cursor id.
func ListAITaskRuns(taskID int64, limit int, beforeID int64) ([]AITaskRunRow, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	query := `SELECT ` + aiTaskRunColumns + ` FROM ai_task_runs WHERE task_id = ?`
	args := []any{taskID}
	if beforeID > 0 {
		query += ` AND id < ?`
		args = append(args, beforeID)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := Read().Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []AITaskRunRow
	for rows.Next() {
		run, err := scanAITaskRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, *run)
	}
	return runs, rows.Err()
}

// GetAITaskRun loads one run (nil when missing).
func GetAITaskRun(id int64) (*AITaskRunRow, error) {
	return scanAITaskRun(Read().QueryRow(`SELECT `+aiTaskRunColumns+` FROM ai_task_runs WHERE id = ?`, id))
}

// ValidateAITaskTransition enforces the status machine. source is "ai",
// "admin" or "verifier".
func ValidateAITaskTransition(from, to int, source string) error {
	if from < AITaskStatusInit || from > AITaskStatusFailed || to < AITaskStatusInit || to > AITaskStatusFailed {
		return ErrInvalidAITaskStatus
	}
	if from == to {
		return nil
	}
	switch source {
	case "ai":
		if from == AITaskStatusDiscarded {
			return ErrAITaskDiscarded
		}
		if from == AITaskStatusFailed {
			return ErrAITaskFailed
		}
		if (from == AITaskStatusInit || from == AITaskStatusRunning) &&
			(to == AITaskStatusRunning || to == AITaskStatusFinished) {
			return nil
		}
	case "executor":
		if from == AITaskStatusDiscarded {
			return ErrAITaskDiscarded
		}
		if (from == AITaskStatusInit && to == AITaskStatusRunning) ||
			(from == AITaskStatusRunning && (to == AITaskStatusFinished || to == AITaskStatusFailed || to == AITaskStatusInit)) {
			return nil
		}
	case "system":
		if from == AITaskStatusRunning && (to == AITaskStatusFailed || to == AITaskStatusInit) {
			return nil
		}
	case "admin":
		if from == AITaskStatusDiscarded {
			return ErrAITaskDiscarded
		}
		if to == AITaskStatusDiscarded {
			return nil
		}
		if from == AITaskStatusFinished && to == AITaskStatusRunning {
			return nil
		}
		if (from == AITaskStatusInit || from == AITaskStatusRunning) &&
			(to == AITaskStatusRunning || to == AITaskStatusFinished) {
			return nil
		}
		if (from == AITaskStatusFinished || from == AITaskStatusRunning || from == AITaskStatusFailed) &&
			to == AITaskStatusInit {
			return nil
		}
		if from == AITaskStatusRunning && to == AITaskStatusFailed {
			return nil
		}
	}
	return fmt.Errorf("%w: %d -> %d by %s", ErrInvalidAITaskTransition, from, to, source)
}

func nullPointerInt(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullStringPointer(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}
