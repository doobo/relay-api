package db

import (
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"
)

var (
	// ErrClaimLost means the execution no longer owns the task.
	ErrClaimLost = errors.New("ai task claim lost")
	// ErrExecutionNotFound is returned for an unknown execution id.
	ErrExecutionNotFound = errors.New("ai task execution not found")
)

// AITaskExecutionRow is one attempt to execute a task.
type AITaskExecutionRow struct {
	ID             int64
	TaskID         int64
	ExecutorID     *int64
	ExecutorName   *string
	ClaimTokenHash string
	Adapter        string
	Status         string
	SessionID      *string
	ExitCode       *int
	DurationMs     *int64
	OutputTail     *string
	Error          *string
	LeaseExpiresAt *int64
	StartedAt      int64
	FinishedAt     *int64
	CreatedAt      int64
}

const aiTaskExecutionColumns = `id, task_id, executor_id, executor_name, claim_token_hash,
	adapter, status, session_id, exit_code, duration_ms, output_tail, error,
	lease_expires_at, started_at, finished_at, created_at`

func scanAIExecution(row interface{ Scan(...any) error }) (*AITaskExecutionRow, error) {
	var (
		exec       AITaskExecutionRow
		executorID sql.NullInt64
		execName   sql.NullString
		sessionID  sql.NullString
		exitCode   sql.NullInt64
		duration   sql.NullInt64
		outputTail sql.NullString
		errText    sql.NullString
		lease      sql.NullInt64
		finished   sql.NullInt64
	)
	if err := row.Scan(
		&exec.ID, &exec.TaskID, &executorID, &execName, &exec.ClaimTokenHash,
		&exec.Adapter, &exec.Status, &sessionID, &exitCode, &duration,
		&outputTail, &errText, &lease, &exec.StartedAt, &finished, &exec.CreatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if executorID.Valid {
		exec.ExecutorID = &executorID.Int64
	}
	if execName.Valid {
		exec.ExecutorName = &execName.String
	}
	if sessionID.Valid {
		exec.SessionID = &sessionID.String
	}
	if exitCode.Valid {
		value := int(exitCode.Int64)
		exec.ExitCode = &value
	}
	if duration.Valid {
		exec.DurationMs = &duration.Int64
	}
	if outputTail.Valid {
		exec.OutputTail = &outputTail.String
	}
	if errText.Valid {
		exec.Error = &errText.String
	}
	if lease.Valid {
		exec.LeaseExpiresAt = &lease.Int64
	}
	if finished.Valid {
		exec.FinishedAt = &finished.Int64
	}
	return &exec, nil
}

// ClaimedTask is returned to an executor after a successful claim.
type ClaimedTask struct {
	Task      AITaskRow
	Execution AITaskExecutionRow
	// PromptOverrideEnc is the one-shot prompt set by the admin queue action.
	// It is cleared inside the claim transaction so it cannot leak into a
	// later retry.
	PromptOverrideEnc *string
}

// HasClaimableAITask is a read-only pre-check for ClaimAITask. Executors poll
// frequently, and opening a write transaction on the single SQLite writer just
// to discover there is no work creates contention with usage writes. This check
// runs on the read pool; ClaimAITask still re-validates inside its write
// transaction, so a false positive is harmless (another executor may have
// claimed the task in between).
func HasClaimableAITask(executor *AIExecutorRow) (bool, error) {
	if executor == nil || !executor.Enabled {
		return false, nil
	}
	maxConcurrency := executor.MaxConcurrency
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	var (
		running int
		hasTask int
	)
	err := Read().QueryRow(
		`SELECT
		   (SELECT COUNT(*) FROM ai_task_executions WHERE executor_id = ? AND status = 'running'),
		   EXISTS(
		     SELECT 1 FROM ai_tasks
		     WHERE status = ?
		       AND queued = 1
		       AND current_execution_id IS NULL
		       AND (
		         (executor_id IS NOT NULL AND executor_id = ? AND executor_group = ?)
		         OR
		         (executor_id IS NULL AND executor_group = ?)
		       )
		   )`,
		executor.ID, AITaskStatusInit, executor.ID, executor.GroupName, executor.GroupName,
	).Scan(&running, &hasTask)
	if err != nil {
		return false, err
	}
	return running < maxConcurrency && hasTask != 0, nil
}

// ClaimAITask atomically picks a task for an executor. claimHash is
// SHA256(raw claim token); the raw token is returned by the caller only.
func ClaimAITask(executor *AIExecutorRow, claimHash, adapter string, lease time.Duration) (*ClaimedTask, error) {
	if executor == nil || !executor.Enabled {
		return nil, nil
	}
	var claimed *ClaimedTask
	err := Transaction(func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		var running int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM ai_task_executions WHERE executor_id = ? AND status = 'running'`,
			executor.ID,
		).Scan(&running); err != nil {
			return err
		}
		max := executor.MaxConcurrency
		if max < 1 {
			max = 1
		}
		if running >= max {
			return nil
		}
		var taskID int64
		err := tx.QueryRow(
			`SELECT id FROM (
			   SELECT * FROM (
			     SELECT id, priority, created_at FROM ai_tasks
			     WHERE status = ? AND queued = 1 AND current_execution_id IS NULL
			       AND executor_id = ? AND executor_group = ?
			     ORDER BY priority ASC, created_at ASC, id ASC LIMIT 1
			   )
			   UNION ALL
			   SELECT * FROM (
			     SELECT id, priority, created_at FROM ai_tasks
			     WHERE status = ? AND queued = 1 AND current_execution_id IS NULL
			       AND executor_id IS NULL AND executor_group = ?
			     ORDER BY priority ASC, created_at ASC, id ASC LIMIT 1
			   )
			 )
			 ORDER BY priority ASC, created_at ASC, id ASC LIMIT 1`,
			AITaskStatusInit, executor.ID, executor.GroupName,
			AITaskStatusInit, executor.GroupName,
		).Scan(&taskID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		task, err := getAITaskTx(tx, taskID)
		if err != nil || task == nil {
			return err
		}
		promptOverrideEnc := task.PromptOverrideEnc
		result, err := tx.Exec(
			`UPDATE ai_tasks SET status = ?, started_at = COALESCE(started_at, ?),
			 updated_at = ?, executor_attempts = executor_attempts + 1,
			 prompt_override_enc = NULL
			 WHERE id = ? AND status = ? AND current_execution_id IS NULL`,
			AITaskStatusRunning, now, now, taskID, AITaskStatusInit,
		)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return nil
		}
		insert, err := tx.Exec(
			`INSERT INTO ai_task_executions
			 (task_id, executor_id, executor_name, claim_token_hash, adapter, status,
			  lease_expires_at, started_at, created_at)
			 VALUES (?, ?, ?, ?, ?, 'running', ?, ?, ?)`,
			taskID, executor.ID, executor.Name, claimHash, adapter,
			now+lease.Milliseconds(), now, now,
		)
		if err != nil {
			return err
		}
		executionID, err := insert.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE ai_tasks SET current_execution_id = ?, updated_at = ? WHERE id = ?`,
			executionID, now, taskID,
		); err != nil {
			return err
		}
		runningStatus := AITaskStatusRunning
		if _, _, err := appendRunTx(tx, task, AITaskRunInput{
			TaskID: taskID,
			Kind:   "executor_start",
			Status: &runningStatus,
			Source: "executor",
			Actor:  executor.Name,
		}, now); err != nil {
			return err
		}
		task, err = getAITaskTx(tx, taskID)
		if err != nil || task == nil {
			return err
		}
		execution, err := scanAIExecution(tx.QueryRow(
			`SELECT `+aiTaskExecutionColumns+` FROM ai_task_executions WHERE id = ?`, executionID,
		))
		if err != nil {
			return err
		}
		claimed = &ClaimedTask{Task: *task, Execution: *execution, PromptOverrideEnc: promptOverrideEnc}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// HeartbeatAITaskExecution extends a claim lease.
func HeartbeatAITaskExecution(executorID, executionID int64, claimHash string, lease time.Duration) (*AITaskExecutionRow, error) {
	var execution *AITaskExecutionRow
	var err error
	err = Transaction(func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		execution, err = getExecutionTx(tx, executionID)
		if err != nil || execution == nil {
			return ErrExecutionNotFound
		}
		if execution.ExecutorID == nil || *execution.ExecutorID != executorID ||
			execution.ClaimTokenHash != claimHash || execution.Status != "running" {
			return ErrClaimLost
		}
		if execution.LeaseExpiresAt != nil && *execution.LeaseExpiresAt < now {
			return ErrClaimLost
		}
		if _, err := tx.Exec(
			`UPDATE ai_task_executions SET lease_expires_at = ? WHERE id = ?`,
			now+lease.Milliseconds(), executionID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE ai_executors SET last_seen_at = ?, updated_at = ? WHERE id = ?`,
			now, now, executorID,
		); err != nil {
			return err
		}
		execution, err = getExecutionTx(tx, executionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return execution, nil
}

// FinishAITaskExecution records success and the adapter session.
func FinishAITaskExecution(executorID, executionID int64, claimHash, sessionID string, exitCode int, durationMs int64, outputTail, result, comment string) (*AITaskExecutionRow, *AITaskRow, error) {
	var (
		execution *AITaskExecutionRow
		task      *AITaskRow
	)
	var err error
	err = Transaction(func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		execution, err = getExecutionTx(tx, executionID)
		if err != nil || execution == nil {
			return ErrExecutionNotFound
		}
		if execution.Status == "succeeded" {
			task, err = getAITaskTx(tx, execution.TaskID)
			return err
		}
		if execution.ExecutorID == nil || *execution.ExecutorID != executorID ||
			execution.ClaimTokenHash != claimHash || execution.Status != "running" {
			return ErrClaimLost
		}
		if execution.LeaseExpiresAt != nil && *execution.LeaseExpiresAt < now {
			return ErrClaimLost
		}
		task, err = getAITaskTx(tx, execution.TaskID)
		if err != nil || task == nil {
			return ErrExecutionNotFound
		}
		if task.Status == AITaskStatusDiscarded {
			return ErrAITaskDiscarded
		}
		if task.Status == AITaskStatusFailed {
			return ErrAITaskFailed
		}
		if sessionID != "" {
			if _, err := tx.Exec(
				`UPDATE ai_tasks SET session_id = ?, session_executor_id = ?, updated_at = ? WHERE id = ?`,
				sessionID, executorID, now, task.ID,
			); err != nil {
				return err
			}
		}
		finishedStatus := AITaskStatusFinished
		var resultPtr, commentPtr *string
		if result != "" && task.LastResult == nil {
			resultPtr = &result
		}
		if comment != "" {
			commentPtr = &comment
		}
		if _, _, err := appendRunTx(tx, task, AITaskRunInput{
			TaskID:  task.ID,
			Kind:    "executor_result",
			Status:  &finishedStatus,
			Result:  resultPtr,
			Comment: commentPtr,
			Source:  "executor",
			Actor:   derefString(execution.ExecutorName),
		}, now); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE ai_task_executions SET status = 'succeeded', session_id = NULLIF(?, ''),
			 exit_code = ?, duration_ms = ?, output_tail = NULLIF(?, ''),
			 lease_expires_at = NULL, finished_at = ? WHERE id = ?`,
			sessionID, exitCode, durationMs, outputTail, now, executionID,
		); err != nil {
			return err
		}
		execution, err = getExecutionTx(tx, executionID)
		if err != nil {
			return err
		}
		task, err = getAITaskTx(tx, execution.TaskID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return execution, task, nil
}

// FailAITaskExecution records a failed attempt and marks the task failed.
func FailAITaskExecution(executorID, executionID int64, claimHash, errText string, exitCode int, durationMs int64, outputTail string) (*AITaskExecutionRow, *AITaskRow, error) {
	var (
		execution *AITaskExecutionRow
		task      *AITaskRow
	)
	var err error
	err = Transaction(func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		execution, err = getExecutionTx(tx, executionID)
		if err != nil || execution == nil {
			return ErrExecutionNotFound
		}
		if execution.Status == "failed" {
			task, err = getAITaskTx(tx, execution.TaskID)
			return err
		}
		if execution.ExecutorID == nil || *execution.ExecutorID != executorID ||
			execution.ClaimTokenHash != claimHash || execution.Status != "running" {
			return ErrClaimLost
		}
		task, err = getAITaskTx(tx, execution.TaskID)
		if err != nil || task == nil {
			return ErrExecutionNotFound
		}
		if task.Status == AITaskStatusDiscarded {
			return ErrAITaskDiscarded
		}
		if task.Status != AITaskStatusRunning {
			return ErrClaimLost
		}
		failedStatus := AITaskStatusFailed
		var commentPtr *string
		if errText != "" {
			commentPtr = &errText
		}
		var resultPtr *string
		if outputTail != "" {
			resultPtr = &outputTail
		} else if errText != "" {
			resultPtr = &errText
		}
		if _, _, err := appendRunTx(tx, task, AITaskRunInput{
			TaskID:  task.ID,
			Kind:    "executor_error",
			Status:  &failedStatus,
			Result:  resultPtr,
			Comment: commentPtr,
			Source:  "executor",
			Actor:   derefString(execution.ExecutorName),
		}, now); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE ai_task_executions SET status = 'failed', error = NULLIF(?, ''),
			 exit_code = ?, duration_ms = ?, output_tail = NULLIF(?, ''),
			 lease_expires_at = NULL, finished_at = ? WHERE id = ?`,
			errText, exitCode, durationMs, outputTail, now, executionID,
		); err != nil {
			return err
		}
		execution, err = getExecutionTx(tx, executionID)
		if err != nil {
			return err
		}
		task, err = getAITaskTx(tx, execution.TaskID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return execution, task, nil
}

// ReleaseAITaskExecution returns a task to the queue without counting it as a
// failure (graceful executor shutdown).
func ReleaseAITaskExecution(executorID, executionID int64, claimHash, reason string) (*AITaskExecutionRow, *AITaskRow, error) {
	var (
		execution *AITaskExecutionRow
		task      *AITaskRow
	)
	var err error
	err = Transaction(func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		execution, err = getExecutionTx(tx, executionID)
		if err != nil || execution == nil {
			return ErrExecutionNotFound
		}
		if execution.ExecutorID == nil || *execution.ExecutorID != executorID ||
			execution.ClaimTokenHash != claimHash || execution.Status != "running" {
			return ErrClaimLost
		}
		task, err = getAITaskTx(tx, execution.TaskID)
		if err != nil || task == nil {
			return ErrExecutionNotFound
		}
		initStatus := AITaskStatusInit
		var commentPtr *string
		if reason != "" {
			commentPtr = &reason
		}
		if _, _, err := appendRunTx(tx, task, AITaskRunInput{
			TaskID:  task.ID,
			Kind:    "executor_release",
			Status:  &initStatus,
			Comment: commentPtr,
			Source:  "executor",
			Actor:   derefString(execution.ExecutorName),
		}, now); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE ai_task_executions SET status = 'cancelled', error = NULLIF(?, ''),
			 lease_expires_at = NULL, finished_at = ? WHERE id = ?`,
			reason, now, executionID,
		); err != nil {
			return err
		}
		execution, err = getExecutionTx(tx, executionID)
		if err != nil {
			return err
		}
		task, err = getAITaskTx(tx, execution.TaskID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return execution, task, nil
}

// SweepExpiredAITaskExecutions marks expired claims lost and failed.
func SweepExpiredAITaskExecutions() (int, error) {
	now := time.Now().UnixMilli()
	rows, err := Read().Query(
		`SELECT id FROM ai_task_executions WHERE status = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at < ?`,
		now,
	)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	count := 0
	for _, id := range ids {
		ok, err := expireExecution(id, now)
		if err != nil {
			return count, err
		}
		if ok {
			count++
		}
	}
	return count, nil
}

// ResetStaleExecutions runs once at startup: no execution from a previous
// process can still be running.
func ResetStaleExecutions() (int, error) {
	now := time.Now().UnixMilli()
	rows, err := Read().Query(`SELECT id FROM ai_task_executions WHERE status = 'running'`)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	count := 0
	for _, id := range ids {
		ok, err := expireExecution(id, now)
		if err != nil {
			return count, err
		}
		if ok {
			count++
		}
	}
	return count, nil
}

func expireExecution(executionID int64, now int64) (bool, error) {
	changed := false
	err := Transaction(func(tx *sql.Tx) error {
		execution, err := getExecutionTx(tx, executionID)
		if err != nil || execution == nil || execution.Status != "running" {
			return err
		}
		task, err := getAITaskTx(tx, execution.TaskID)
		if err != nil || task == nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE ai_task_executions SET status = 'lost', error = 'lease expired',
			 lease_expires_at = NULL, finished_at = ? WHERE id = ?`,
			now, executionID,
		); err != nil {
			return err
		}
		if task.Status == AITaskStatusRunning {
			message := "executor lost or lease expired"
			failed := AITaskStatusFailed
			if _, _, err := appendRunTx(tx, task, AITaskRunInput{
				TaskID:  task.ID,
				Kind:    "executor_lost",
				Status:  &failed,
				Comment: &message,
				Source:  "system",
				Actor:   derefString(execution.ExecutorName),
			}, now); err != nil {
				return err
			}
		}
		changed = true
		return nil
	})
	return changed, err
}

// CancelAITaskExecution is the admin force-cancel path.
func CancelAITaskExecution(executionID int64, reason string) (*AITaskExecutionRow, *AITaskRow, error) {
	var (
		execution *AITaskExecutionRow
		task      *AITaskRow
	)
	var err error
	err = Transaction(func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		execution, err = getExecutionTx(tx, executionID)
		if err != nil || execution == nil {
			return ErrExecutionNotFound
		}
		task, err = getAITaskTx(tx, execution.TaskID)
		if err != nil || task == nil {
			return ErrExecutionNotFound
		}
		if execution.Status != "running" {
			return nil
		}
		failed := AITaskStatusFailed
		var comment *string
		if reason != "" {
			comment = &reason
		}
		if task.Status == AITaskStatusRunning {
			if _, _, err := appendRunTx(tx, task, AITaskRunInput{
				TaskID:  task.ID,
				Kind:    "executor_cancelled",
				Status:  &failed,
				Comment: comment,
				Source:  "admin",
			}, now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(
			`UPDATE ai_task_executions SET status = 'cancelled', error = NULLIF(?, ''),
			 lease_expires_at = NULL, finished_at = ? WHERE id = ?`,
			reason, now, executionID,
		); err != nil {
			return err
		}
		execution, err = getExecutionTx(tx, executionID)
		if err != nil {
			return err
		}
		task, err = getAITaskTx(tx, task.ID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return execution, task, nil
}

// StartExecutorLeaseSweeper periodically expires running claims. The callback
// lets the HTTP layer wake SSE/WS waiters after a task is requeued.
func StartExecutorLeaseSweeper(onSweep func(int)) func() {
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if count, err := SweepExpiredAITaskExecutions(); err != nil {
					slog.Warn("executor lease sweep failed", "error", err)
				} else if count > 0 && onSweep != nil {
					onSweep(count)
				}
			case <-stop:
				return
			}
		}
	}()
	return func() { once.Do(func() { close(stop) }) }
}

// ListAITaskExecutions returns execution history newest first.
func ListAITaskExecutions(taskID int64, limit int) ([]AITaskExecutionRow, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := Read().Query(
		`SELECT `+aiTaskExecutionColumns+` FROM ai_task_executions WHERE task_id = ? ORDER BY id DESC LIMIT ?`,
		taskID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AITaskExecutionRow
	for rows.Next() {
		row, err := scanAIExecution(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *row)
	}
	return out, rows.Err()
}

// GetAITaskExecution loads one execution.
func GetAITaskExecution(id int64) (*AITaskExecutionRow, error) {
	return scanAIExecution(Read().QueryRow(
		`SELECT `+aiTaskExecutionColumns+` FROM ai_task_executions WHERE id = ?`, id,
	))
}

func getExecutionTx(tx *sql.Tx, id int64) (*AITaskExecutionRow, error) {
	return scanAIExecution(tx.QueryRow(
		`SELECT `+aiTaskExecutionColumns+` FROM ai_task_executions WHERE id = ?`, id,
	))
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
