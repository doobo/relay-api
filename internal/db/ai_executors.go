package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"relay-api/internal/util"
)

// AIExecutorRow is one independent executor process.
type AIExecutorRow struct {
	ID             int64
	Name           string
	GroupName      string
	Adapter        string
	Model          string
	Transport      string
	PollIntervalMs int
	MaxConcurrency int
	Enabled        bool
	InstanceID     *string
	RegisteredVia  string
	TokenHash      string
	TokenEnc       string
	TokenPrefix    string
	TokenRotatedAt int64
	TokenExpiresAt int64
	ConfigPath     string
	StateFile      string
	Hostname       *string
	Version        *string
	Labels         *string
	LastSeenAt     *int64
	LastError      *string
	CreatedBy      *int64
	RegisteredAt   *int64
	CreatedAt      int64
	UpdatedAt      int64
}

const aiExecutorColumns = `id, name, group_name, adapter, model, transport, poll_interval_ms,
	max_concurrency, enabled, instance_id, registered_via, token_hash, token_enc,
	token_prefix, token_rotated_at, hostname, version, labels, last_seen_at,
	last_error, created_by, registered_at, created_at, updated_at, token_expires_at, config_path, state_file`

func scanAIExecutor(row interface{ Scan(...any) error }) (*AIExecutorRow, error) {
	var (
		executor     AIExecutorRow
		enabled      int
		model        sql.NullString
		instanceID   sql.NullString
		hostname     sql.NullString
		version      sql.NullString
		labels       sql.NullString
		lastSeen     sql.NullInt64
		lastError    sql.NullString
		createdBy    sql.NullInt64
		registeredAt sql.NullInt64
	)
	if err := row.Scan(
		&executor.ID, &executor.Name, &executor.GroupName, &executor.Adapter,
		&model, &executor.Transport, &executor.PollIntervalMs, &executor.MaxConcurrency,
		&enabled, &instanceID, &executor.RegisteredVia, &executor.TokenHash,
		&executor.TokenEnc, &executor.TokenPrefix, &executor.TokenRotatedAt,
		&hostname, &version, &labels, &lastSeen, &lastError, &createdBy,
		&registeredAt, &executor.CreatedAt, &executor.UpdatedAt,
		&executor.TokenExpiresAt, &executor.ConfigPath, &executor.StateFile,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	executor.Enabled = enabled != 0
	if model.Valid {
		executor.Model = model.String
	}
	if instanceID.Valid {
		executor.InstanceID = &instanceID.String
	}
	if hostname.Valid {
		executor.Hostname = &hostname.String
	}
	if version.Valid {
		executor.Version = &version.String
	}
	if labels.Valid {
		executor.Labels = &labels.String
	}
	if lastSeen.Valid {
		executor.LastSeenAt = &lastSeen.Int64
	}
	if lastError.Valid {
		executor.LastError = &lastError.String
	}
	if createdBy.Valid {
		executor.CreatedBy = &createdBy.Int64
	}
	if registeredAt.Valid {
		executor.RegisteredAt = &registeredAt.Int64
	}
	return &executor, nil
}

// AIExecutorStatus adds derived live state used by the admin list.
type AIExecutorStatus struct {
	AIExecutorRow
	RunningExecutions int
	CurrentTaskID     *int64
}

// NewAIExecutor is the admin/manual create payload.
type NewAIExecutor struct {
	Name           string
	GroupName      string
	Adapter        string
	Model          string
	Transport      string
	PollIntervalMs int
	MaxConcurrency int
	Enabled        bool
	InstanceID     *string
	RegisteredVia  string
	TokenHash      string
	TokenEnc       string
	TokenPrefix    string
	TokenRotatedAt int64
	Hostname       *string
	Version        *string
	CreatedBy      *int64
}

// RegisterAIExecutor creates or updates an executor for an authenticated
// enrollment request. It is idempotent by instance_id.
func RegisterAIExecutor(input NewAIExecutor) (*AIExecutorRow, bool, error) {
	var (
		executor *AIExecutorRow
		created  bool
	)
	err := Transaction(func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		if input.GroupName == "" {
			input.GroupName = "default"
		}
		if input.InstanceID != nil && *input.InstanceID != "" {
			existing, err := scanAIExecutor(tx.QueryRow(
				`SELECT `+aiExecutorColumns+` FROM ai_executors WHERE instance_id = ?`,
				*input.InstanceID,
			))
			if err != nil {
				return err
			}
			if existing != nil {
				if _, err := tx.Exec(
					`UPDATE ai_executors SET group_name = ?, adapter = ?, model = ?, transport = ?,
					 poll_interval_ms = ?, max_concurrency = ?, hostname = ?, version = ?,
					 last_seen_at = ?, updated_at = ?
					 WHERE id = ?`,
					input.GroupName, input.Adapter, emptyStringNull(input.Model), input.Transport, input.PollIntervalMs,
					input.MaxConcurrency, nullString(input.Hostname), nullString(input.Version),
					now, now, existing.ID,
				); err != nil {
					return err
				}
				if existing.GroupName != input.GroupName {
					if err := syncQueuedTaskGroupTx(tx, existing.ID, input.GroupName, now); err != nil {
						return err
					}
				}
				executor, err = scanAIExecutor(tx.QueryRow(
					`SELECT `+aiExecutorColumns+` FROM ai_executors WHERE id = ?`, existing.ID,
				))
				return err
			}
		}
		name := input.Name
		if name == "" {
			name = "executor"
		}
		name, err := uniqueExecutorNameTx(tx, name, 0)
		if err != nil {
			return err
		}
		result, err := tx.Exec(
			`INSERT INTO ai_executors
			 (name, group_name, adapter, model, transport, poll_interval_ms, max_concurrency,
			  enabled, instance_id, registered_via, token_hash, token_enc, token_prefix,
			  token_rotated_at, hostname, version, created_by, registered_at,
			  last_seen_at, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			name, input.GroupName, input.Adapter, emptyStringNull(input.Model), input.Transport, input.PollIntervalMs,
			input.MaxConcurrency, boolToInt(input.Enabled), nullString(input.InstanceID),
			input.RegisteredVia, input.TokenHash, input.TokenEnc, input.TokenPrefix,
			input.TokenRotatedAt, nullString(input.Hostname), nullString(input.Version),
			nullInt64(input.CreatedBy), now, now, now, now,
		)
		if err != nil {
			return err
		}
		id, err := result.LastInsertId()
		if err != nil {
			return err
		}
		created = true
		executor, err = scanAIExecutor(tx.QueryRow(
			`SELECT `+aiExecutorColumns+` FROM ai_executors WHERE id = ?`, id,
		))
		return err
	})
	if err != nil {
		return nil, false, err
	}
	invalidateExecutorTokenCache()
	return executor, created, nil
}

func uniqueExecutorNameTx(tx *sql.Tx, name string, ignoreID int64) (string, error) {
	base := name
	for i := 1; i < 100; i++ {
		var id int64
		err := tx.QueryRow(`SELECT id FROM ai_executors WHERE name = ?`, name).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return name, nil
		}
		if err != nil {
			return "", err
		}
		if id == ignoreID {
			return name, nil
		}
		name = fmt.Sprintf("%s-%d", base, i+1)
	}
	return "", fmt.Errorf("could not allocate unique executor name for %q", base)
}

func syncQueuedTaskGroupTx(tx *sql.Tx, executorID int64, group string, now int64) error {
	_, err := tx.Exec(
		`UPDATE ai_tasks SET executor_group = ?, updated_at = ?
		 WHERE executor_id = ? AND status = ?`,
		group, now, executorID, AITaskStatusInit,
	)
	return err
}

// CreateAIExecutor is the manual admin create path.
func CreateAIExecutor(input NewAIExecutor) (*AIExecutorRow, error) {
	row, _, err := RegisterAIExecutor(input)
	return row, err
}

// ListAIExecutors returns all executors ordered by name.
func ListAIExecutors() ([]AIExecutorRow, error) {
	rows, err := Read().Query(`SELECT ` + aiExecutorColumns + ` FROM ai_executors ORDER BY name COLLATE NOCASE, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AIExecutorRow
	for rows.Next() {
		row, err := scanAIExecutor(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *row)
	}
	return out, rows.Err()
}

// ListAIExecutorStatus adds running counts and current task ids.
func ListAIExecutorStatus() ([]AIExecutorStatus, error) {
	executors, err := ListAIExecutors()
	if err != nil {
		return nil, err
	}
	// One grouped query replaces the previous per-executor COUNT + latest
	// task lookups (2N round trips on the admin executors page). The correlated
	// subquery keeps the exact "latest running execution by id" task id.
	type runningAggregate struct {
		count  int
		taskID sql.NullInt64
	}
	aggregates := make(map[int64]runningAggregate)
	rows, err := Read().Query(
		`SELECT x.executor_id, COUNT(*),
		        (SELECT x2.task_id FROM ai_task_executions x2
		         WHERE x2.executor_id = x.executor_id AND x2.status = 'running'
		         ORDER BY x2.id DESC LIMIT 1)
		 FROM ai_task_executions x
		 WHERE x.status = 'running' AND x.executor_id IS NOT NULL
		 GROUP BY x.executor_id`,
	)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			executorID int64
			aggregate  runningAggregate
		)
		if err := rows.Scan(&executorID, &aggregate.count, &aggregate.taskID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		aggregates[executorID] = aggregate
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	out := make([]AIExecutorStatus, 0, len(executors))
	for _, executor := range executors {
		status := AIExecutorStatus{AIExecutorRow: executor}
		if aggregate, ok := aggregates[executor.ID]; ok {
			status.RunningExecutions = aggregate.count
			if aggregate.taskID.Valid {
				value := aggregate.taskID.Int64
				status.CurrentTaskID = &value
			}
		}
		out = append(out, status)
	}
	return out, nil
}

// GetAIExecutor loads one executor.
func GetAIExecutor(id int64) (*AIExecutorRow, error) {
	return scanAIExecutor(Read().QueryRow(`SELECT `+aiExecutorColumns+` FROM ai_executors WHERE id = ?`, id))
}

// GetAIExecutorByTokenHash resolves an executor token, served from the
// in-memory cache and invalidated on any executor write/token rotation.
func GetAIExecutorByTokenHash(hash string) (*AIExecutorRow, error) {
	if row, ok := cachedExecutorByToken(hash); ok {
		copy := row
		return &copy, nil
	}
	row, err := scanAIExecutor(Read().QueryRow(`SELECT `+aiExecutorColumns+` FROM ai_executors WHERE token_hash = ?`, hash))
	if err != nil || row == nil {
		return row, err
	}
	storeExecutorByToken(hash, *row)
	return row, nil
}

// AIExecutorPatch contains fields mutable by the admin API.
type AIExecutorPatch struct {
	Name           *string
	GroupName      *string
	Adapter        *string
	Model          *string
	ConfigPath     *string
	StateFile      *string
	TokenExpiresAt *int64
	Transport      *string
	PollIntervalMs *int
	MaxConcurrency *int
	Enabled        *bool
}

// UpdateAIExecutor applies a partial update.
func UpdateAIExecutor(id int64, patch AIExecutorPatch) (*AIExecutorRow, error) {
	executor, err := GetAIExecutor(id)
	if err != nil || executor == nil {
		return nil, err
	}
	previousGroup := executor.GroupName
	if patch.Name != nil {
		executor.Name = strings.TrimSpace(*patch.Name)
	}
	if patch.GroupName != nil {
		executor.GroupName = strings.TrimSpace(*patch.GroupName)
	}
	if patch.Adapter != nil {
		executor.Adapter = strings.TrimSpace(*patch.Adapter)
	}
	if patch.Model != nil {
		executor.Model = strings.TrimSpace(*patch.Model)
	}
	if patch.ConfigPath != nil {
		executor.ConfigPath = strings.TrimSpace(*patch.ConfigPath)
	}
	if patch.StateFile != nil {
		executor.StateFile = strings.TrimSpace(*patch.StateFile)
	}
	if patch.TokenExpiresAt != nil {
		executor.TokenExpiresAt = *patch.TokenExpiresAt
	}
	if patch.Transport != nil {
		executor.Transport = strings.TrimSpace(*patch.Transport)
	}
	if patch.PollIntervalMs != nil {
		executor.PollIntervalMs = *patch.PollIntervalMs
	}
	if patch.MaxConcurrency != nil {
		executor.MaxConcurrency = *patch.MaxConcurrency
	}
	if patch.Enabled != nil {
		executor.Enabled = *patch.Enabled
	}
	now := time.Now().UnixMilli()
	err = Transaction(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`UPDATE ai_executors SET name = ?, group_name = ?, adapter = ?, model = ?, config_path = ?, state_file = ?,
			 token_expires_at = ?, transport = ?, poll_interval_ms = ?, max_concurrency = ?, enabled = ?, updated_at = ?
			 WHERE id = ?`,
			executor.Name, executor.GroupName, executor.Adapter, emptyStringNull(executor.Model), executor.ConfigPath, executor.StateFile,
			executor.TokenExpiresAt, executor.Transport, executor.PollIntervalMs,
			executor.MaxConcurrency, boolToInt(executor.Enabled), now, id,
		); err != nil {
			return err
		}
		if executor.GroupName != previousGroup {
			return syncQueuedTaskGroupTx(tx, id, executor.GroupName, now)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	invalidateExecutorTokenCache()
	return GetAIExecutor(id)
}

// SetAIExecutorEnabled is the offline/online switch.
func SetAIExecutorEnabled(id int64, enabled bool) (*AIExecutorRow, error) {
	now := time.Now().UnixMilli()
	if _, err := Get().Exec(
		`UPDATE ai_executors SET enabled = ?, updated_at = ? WHERE id = ?`,
		boolToInt(enabled), now, id,
	); err != nil {
		return nil, err
	}
	invalidateExecutorTokenCache()
	return GetAIExecutor(id)
}

// ResetAIExecutorToken rotates the executor token.
func ResetAIExecutorToken(id int64, hash, enc, prefix string) (*AIExecutorRow, error) {
	now := time.Now().UnixMilli()
	if _, err := Get().Exec(
		`UPDATE ai_executors SET token_hash = ?, token_enc = ?, token_prefix = ?,
		 token_rotated_at = ?, updated_at = ? WHERE id = ?`,
		hash, enc, prefix, now, now, id,
	); err != nil {
		return nil, err
	}
	invalidateExecutorTokenCache()
	return GetAIExecutor(id)
}

// TouchAIExecutor updates presence and startup metadata. A changed group is
// applied only on register/hello (i.e. after an executor restart) and syncs
// queued tasks assigned to this executor.
func TouchAIExecutor(id int64, group, model, version, hostname, transport, lastError string) (*AIExecutorRow, error) {
	now := time.Now().UnixMilli()
	// Presence-only touches (SSE pings, claim polls) are frequent. A plain
	// single UPDATE avoids the read-update-read transaction the metadata path
	// needs, keeping heartbeat writes short on the single writer connection.
	if group == "" && model == "" && version == "" && hostname == "" && transport == "" && lastError == "" {
		result, err := Get().Exec(
			`UPDATE ai_executors SET last_seen_at = ?, updated_at = ? WHERE id = ?`,
			now, now, id,
		)
		if err != nil {
			return nil, err
		}
		if affected, err := result.RowsAffected(); err != nil || affected == 0 {
			return nil, err
		}
		// Drop the cached auth row so the next request reloads the fresh
		// last_seen_at (which drives the presence-touch throttle).
		invalidateExecutorTokenCache()
		return GetAIExecutor(id)
	}
	var updated *AIExecutorRow
	err := Transaction(func(tx *sql.Tx) error {
		current, err := scanAIExecutor(tx.QueryRow(
			`SELECT `+aiExecutorColumns+` FROM ai_executors WHERE id = ?`, id,
		))
		if err != nil {
			return err
		}
		if current == nil {
			return nil
		}
		groupChanged := group != "" && group != current.GroupName
		if _, err := tx.Exec(
			`UPDATE ai_executors SET group_name = COALESCE(NULLIF(?, ''), group_name),
			 model = COALESCE(NULLIF(?, ''), model),
			 version = COALESCE(NULLIF(?, ''), version),
			 hostname = COALESCE(NULLIF(?, ''), hostname),
			 transport = COALESCE(NULLIF(?, ''), transport),
			 last_error = NULLIF(?, ''), last_seen_at = ?, updated_at = ?
			 WHERE id = ?`,
			group, model, version, hostname, transport, lastError, now, now, id,
		); err != nil {
			return err
		}
		if groupChanged {
			if err := syncQueuedTaskGroupTx(tx, id, group, now); err != nil {
				return err
			}
		}
		updated, err = scanAIExecutor(tx.QueryRow(
			`SELECT `+aiExecutorColumns+` FROM ai_executors WHERE id = ?`, id,
		))
		return err
	})
	if err != nil {
		return nil, err
	}
	invalidateExecutorTokenCache()
	return updated, nil
}

// DeleteAIExecutor removes an executor; force releases its running executions.
func DeleteAIExecutor(id int64, force bool) (bool, error) {
	removed := false
	err := Transaction(func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM ai_executors WHERE id = ?`, id).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return nil
		}
		var running int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM ai_task_executions WHERE executor_id = ? AND status = 'running'`,
			id,
		).Scan(&running); err != nil {
			return err
		}
		if running > 0 && !force {
			return fmt.Errorf("executor has %d running execution(s)", running)
		}
		if running > 0 {
			now := time.Now().UnixMilli()
			rows, err := tx.Query(`SELECT id, task_id FROM ai_task_executions WHERE executor_id = ? AND status = 'running'`, id)
			if err != nil {
				return err
			}
			type runningExec struct{ id, taskID int64 }
			var list []runningExec
			for rows.Next() {
				var e runningExec
				if err := rows.Scan(&e.id, &e.taskID); err != nil {
					_ = rows.Close()
					return err
				}
				list = append(list, e)
			}
			_ = rows.Close()
			for _, e := range list {
				if _, err := tx.Exec(
					`UPDATE ai_task_executions SET status = 'lost', error = 'executor deleted', finished_at = ? WHERE id = ?`,
					now, e.id,
				); err != nil {
					return err
				}
				if _, err := tx.Exec(
					`UPDATE ai_tasks SET status = ?, current_execution_id = NULL, finished_at = ?, updated_at = ? WHERE id = ? AND status = ?`,
					AITaskStatusFailed, now, now, e.taskID, AITaskStatusRunning,
				); err != nil {
					return err
				}
			}
		}
		result, err := tx.Exec(`DELETE FROM ai_executors WHERE id = ?`, id)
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
	if removed {
		invalidateExecutorTokenCache()
	}
	return removed, nil
}

// ---------------------------------------------------------- enrollment token

func EnsureExecutorEnrollmentToken(secrets *util.SecretBox) (string, error) {
	var existing string
	err := Read().QueryRow(`SELECT enroll_token_enc FROM ai_executor_settings WHERE id = 1`).Scan(&existing)
	if err == nil {
		return secrets.Decrypt(existing)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return rotateExecutorEnrollmentToken(secrets, 0)
}

func GetExecutorEnrollmentToken(secrets *util.SecretBox) (string, int64, error) {
	var enc string
	var expires int64
	if err := Read().QueryRow(
		`SELECT enroll_token_enc, enroll_expires_at FROM ai_executor_settings WHERE id = 1`,
	).Scan(&enc, &expires); err != nil {
		return "", 0, err
	}
	token, err := secrets.Decrypt(enc)
	return token, expires, err
}

func SetExecutorEnrollmentExpiry(expiresAt int64) error {
	now := time.Now().UnixMilli()
	result, err := Get().Exec(
		`UPDATE ai_executor_settings SET enroll_expires_at = ?, enroll_updated_at = ? WHERE id = 1`,
		expiresAt, now,
	)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func RotateExecutorEnrollmentToken(secrets *util.SecretBox, expiresAt int64) (string, error) {
	return rotateExecutorEnrollmentToken(secrets, expiresAt)
}

func rotateExecutorEnrollmentToken(secrets *util.SecretBox, expiresAt int64) (string, error) {
	raw := "aer_" + util.RandomToken(40)
	enc, err := secrets.Encrypt(raw)
	if err != nil {
		return "", err
	}
	prefix := raw
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	now := time.Now().UnixMilli()
	if _, err := Get().Exec(
		`INSERT INTO ai_executor_settings
		 (id, enroll_token_hash, enroll_token_enc, enroll_token_prefix, enroll_expires_at, enroll_updated_at)
		 VALUES (1, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   enroll_token_hash = excluded.enroll_token_hash,
		   enroll_token_enc = excluded.enroll_token_enc,
		   enroll_token_prefix = excluded.enroll_token_prefix,
		   enroll_expires_at = excluded.enroll_expires_at,
		   enroll_updated_at = excluded.enroll_updated_at`,
		util.SHA256Hex(raw), enc, prefix, expiresAt, now,
	); err != nil {
		return "", err
	}
	return raw, nil
}

func GetExecutorEnrollmentHashAndExpiry() (string, int64, error) {
	var hash string
	var expires int64
	err := Read().QueryRow(
		`SELECT enroll_token_hash, enroll_expires_at FROM ai_executor_settings WHERE id = 1`,
	).Scan(&hash, &expires)
	return hash, expires, err
}

func emptyStringNull(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return strings.TrimSpace(value)
}
