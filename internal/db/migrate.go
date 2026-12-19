package db

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
)

// schema is the full baseline, transcribed from the reference gateway's
// src/db/migrate.ts. Column names, types and the epoch-millisecond timestamp
// convention are kept identical so an existing gateway.db can be reused as-is.
const schema = `
CREATE TABLE IF NOT EXISTS providers (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE,
  type TEXT NOT NULL,
  base_url TEXT NOT NULL,
  api_key TEXT,
  /* Extra upstream headers as a JSON object; values may reference client
     headers with ${name} and the resolved identity with ${_ai_session}. */
  headers TEXT,
  /* Opt-in: remember this provider's reasoning and re-attach it when the
     client drops it from the next request (see providers/reasoning.go). */
  reasoning_replay INTEGER NOT NULL DEFAULT 0,
  enabled INTEGER DEFAULT 1,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS models (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE,
  provider_id INTEGER NOT NULL,
  upstream_model TEXT NOT NULL,
  enabled INTEGER DEFAULT 1,
  priority INTEGER DEFAULT 100,
  created_at INTEGER NOT NULL,
  FOREIGN KEY(provider_id) REFERENCES providers(id)
);

CREATE TABLE IF NOT EXISTS model_routes (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  model_name TEXT NOT NULL,
  provider_id INTEGER NOT NULL,
  upstream_model TEXT NOT NULL,
  priority INTEGER DEFAULT 100,
  weight INTEGER DEFAULT 100,
  enabled INTEGER DEFAULT 1
);

CREATE TABLE IF NOT EXISTS api_keys (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  prefix TEXT NOT NULL,
  key_hash TEXT NOT NULL UNIQUE,
  scope TEXT DEFAULT 'both',
  allowed_models TEXT,
  allowed_apis TEXT,
  rate_limit INTEGER DEFAULT 60,
  daily_request_limit INTEGER NOT NULL DEFAULT 0,
  daily_token_limit INTEGER NOT NULL DEFAULT 0,
  weekly_request_limit INTEGER NOT NULL DEFAULT 0,
  weekly_token_limit INTEGER NOT NULL DEFAULT 0,
  monthly_request_limit INTEGER NOT NULL DEFAULT 0,
  monthly_token_limit INTEGER NOT NULL DEFAULT 0,
  enabled INTEGER DEFAULT 1,
  expires_at INTEGER,
  created_at INTEGER NOT NULL,
  last_used_at INTEGER
);

CREATE TABLE IF NOT EXISTS api_configs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE,
  description TEXT,
  method TEXT DEFAULT 'POST',
  url TEXT NOT NULL,
  headers TEXT,
  request_template TEXT,
  response_template TEXT,
  api_key TEXT,
  timeout_ms INTEGER DEFAULT 15000,
  /* Limits for the /free streaming tunnel only. stream_timeout_ms is an
     inactivity limit (header wait, then gap between body chunks), not a total
     duration. 0 means unlimited. Keep the defaults in sync with
     DefaultStreamTimeoutMs / DefaultStreamMaxBodyMb in resources.go. */
  stream_timeout_ms INTEGER NOT NULL DEFAULT 300000,
  stream_max_body_mb INTEGER NOT NULL DEFAULT 8,
  /* Opt-in: send http:// upstream requests as cleartext HTTP/2 (h2c). */
  upstream_h2c INTEGER NOT NULL DEFAULT 0,
  /* Opt-in: forward every client header (Authorization, Cookie, ...) on /free. */
  pass_through_headers INTEGER NOT NULL DEFAULT 0,
  /* Mount point: 'open' (API key required) or 'free' (public). */
  route TEXT DEFAULT 'open',
  enabled INTEGER DEFAULT 1,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS usage_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  request_id TEXT NOT NULL,
  api_key_id INTEGER,
  kind TEXT DEFAULT 'ai',
  model TEXT,
  provider TEXT,
  api_config_id INTEGER,
  /* Upstream URL an API-config request was forwarded to, without query. */
  target_url TEXT,
  /* Caller address, resolving CF-Connecting-IP / X-Forwarded-For first. */
  client_ip TEXT,
  input_tokens INTEGER DEFAULT 0,
  output_tokens INTEGER DEFAULT 0,
  total_tokens INTEGER DEFAULT 0,
  latency_ms INTEGER,
  status INTEGER,
  stream INTEGER DEFAULT 0,
  error TEXT,
  /* JSON snapshots for the usage-log detail view; secrets are redacted. */
  request_headers TEXT,
  upstream_headers TEXT,
  created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS audit_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  action TEXT NOT NULL,
  target TEXT NOT NULL,
  source_ip TEXT,
  created_at INTEGER NOT NULL
);

/* Per-key, per-local-day usage rollup. Quota accounting reads this table
   instead of usage_logs, so purging logs cannot shrink weekly/monthly usage.
   day is YYYYMMDD; tokens include the same total_tokens the log row stored. */
CREATE TABLE IF NOT EXISTS api_key_daily_usage (
  day INTEGER NOT NULL,
  api_key_id INTEGER NOT NULL,
  requests INTEGER NOT NULL DEFAULT 0,
  tokens INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, api_key_id)
);

CREATE TABLE IF NOT EXISTS admin_users (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  username TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,
  enabled INTEGER DEFAULT 1,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  last_login_at INTEGER
);

CREATE TABLE IF NOT EXISTS admin_sessions (
  token_hash TEXT PRIMARY KEY,
  admin_user_id INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  FOREIGN KEY(admin_user_id) REFERENCES admin_users(id)
);

/* Gateway IP access rules. Both lists are JSON arrays of single addresses or
   CIDR prefixes. Empty means "no rule"; loopback callers are never filtered
   (enforced by the middleware, not this table). */
CREATE TABLE IF NOT EXISTS ip_access_settings (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  whitelist TEXT NOT NULL DEFAULT '[]',
  blacklist TEXT NOT NULL DEFAULT '[]',
  updated_at INTEGER NOT NULL DEFAULT 0
);

INSERT OR IGNORE INTO ip_access_settings (id, whitelist, blacklist, updated_at)
VALUES (1, '[]', '[]', 0);

CREATE INDEX IF NOT EXISTS idx_usage_created ON usage_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_usage_model ON usage_logs(model);
CREATE INDEX IF NOT EXISTS idx_usage_key_created ON usage_logs(api_key_id, created_at);
-- Status-code filter on the usage page: rare codes (5xx) otherwise scan the
-- whole table newest-first before finding a match.
CREATE INDEX IF NOT EXISTS idx_usage_status_created ON usage_logs(status, created_at, id);
-- Per-key day-range scans for the weekly/monthly quota windows.
CREATE INDEX IF NOT EXISTS idx_key_daily_key ON api_key_daily_usage(api_key_id, day);
-- Covers the all-time per-config aggregate (configs page): every selected
-- column lives in the index, so SQLite never touches the table rows.
CREATE INDEX IF NOT EXISTS idx_usage_config_cover ON usage_logs(kind, api_config_id, status, latency_ms);

/* ------------------------------------------------------------ AI task platform
   Projects own tasks; tasks own an opaque execution token and a log of runs.
   Status: 0 init, 1 running, 2 finished, 3 discarded. Timestamps are epoch ms. */
CREATE TABLE IF NOT EXISTS ai_projects (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  code TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  workdir TEXT NOT NULL,
  default_executor_group TEXT NOT NULL DEFAULT 'default',
  description TEXT,
  prompt_template TEXT,
  verify_prompt_template TEXT,
  enabled INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS ai_tasks (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id INTEGER NOT NULL,
  title TEXT NOT NULL,
  content TEXT NOT NULL,
  prompt_override_enc TEXT,
  status INTEGER NOT NULL DEFAULT 0 CHECK(status IN (0, 1, 2, 3, 4)),
  queued INTEGER NOT NULL DEFAULT 0,
  priority INTEGER NOT NULL DEFAULT 100,
  token_hash TEXT NOT NULL UNIQUE,
  token_enc TEXT NOT NULL,
  token_prefix TEXT NOT NULL,
  token_rotated_at INTEGER NOT NULL,
  last_result TEXT,
  last_comment TEXT,
  score INTEGER,
  run_count INTEGER NOT NULL DEFAULT 0,
  executor_id INTEGER,
  executor_group TEXT NOT NULL DEFAULT 'default',
  current_execution_id INTEGER,
  session_id TEXT,
  session_executor_id INTEGER,
  executor_attempts INTEGER NOT NULL DEFAULT 0,
  created_by INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  started_at INTEGER,
  finished_at INTEGER,
  archived_at INTEGER,
  FOREIGN KEY(project_id) REFERENCES ai_projects(id)
);

CREATE TABLE IF NOT EXISTS ai_task_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL,
  kind TEXT NOT NULL DEFAULT 'result',
  status_before INTEGER NOT NULL,
  status_after INTEGER NOT NULL,
  result TEXT,
  comment TEXT,
  score INTEGER,
  source TEXT NOT NULL DEFAULT 'ai',
  actor TEXT,
  request_id TEXT,
  idempotency_key TEXT,
  created_at INTEGER NOT NULL,
  FOREIGN KEY(task_id) REFERENCES ai_tasks(id)
);

` + aiTasksIndexSQL + `
CREATE INDEX IF NOT EXISTS idx_ai_task_runs_task
  ON ai_task_runs(task_id, created_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_ai_task_runs_idem
  ON ai_task_runs(task_id, idempotency_key)
  WHERE idempotency_key IS NOT NULL;

/* ------------------------------------------------------------ AI executors
   Executors are independent agents that claim tasks over HTTP/2 SSE, WebSocket
   or polling. group_name is a startup-only label; changing it requires an
   executor restart. */
CREATE TABLE IF NOT EXISTS ai_executors (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE,
  group_name TEXT NOT NULL DEFAULT 'default',
  adapter TEXT NOT NULL DEFAULT 'opencode',
  model TEXT,
  transport TEXT NOT NULL DEFAULT 'h2',
  poll_interval_ms INTEGER NOT NULL DEFAULT 5000,
  max_concurrency INTEGER NOT NULL DEFAULT 1,
  enabled INTEGER NOT NULL DEFAULT 1,
  instance_id TEXT,
  registered_via TEXT NOT NULL DEFAULT 'admin',
  token_hash TEXT NOT NULL UNIQUE,
  token_enc TEXT NOT NULL,
  token_prefix TEXT NOT NULL,
  token_rotated_at INTEGER NOT NULL,
  token_expires_at INTEGER NOT NULL DEFAULT 0,
  config_path TEXT NOT NULL DEFAULT '/etc/relay-executor/executor.json',
  state_file TEXT NOT NULL DEFAULT '/var/lib/relay-executor/state.json',
  hostname TEXT,
  version TEXT,
  labels TEXT,
  last_seen_at INTEGER,
  last_error TEXT,
  created_by INTEGER,
  registered_at INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_ai_executors_instance
  ON ai_executors(instance_id) WHERE instance_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_ai_executors_group
  ON ai_executors(group_name, enabled, last_seen_at);
CREATE INDEX IF NOT EXISTS idx_ai_executors_enabled
  ON ai_executors(enabled, last_seen_at);

CREATE TABLE IF NOT EXISTS ai_task_executions (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL,
  executor_id INTEGER,
  executor_name TEXT,
  claim_token_hash TEXT NOT NULL,
  adapter TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'running'
    CHECK(status IN ('running','succeeded','failed','lost','cancelled')),
  session_id TEXT,
  exit_code INTEGER,
  duration_ms INTEGER,
  output_tail TEXT,
  error TEXT,
  lease_expires_at INTEGER,
  started_at INTEGER NOT NULL,
  finished_at INTEGER,
  created_at INTEGER NOT NULL,
  FOREIGN KEY(task_id) REFERENCES ai_tasks(id),
  FOREIGN KEY(executor_id) REFERENCES ai_executors(id) ON DELETE SET NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_ai_task_exec_one_running
  ON ai_task_executions(task_id) WHERE status = 'running';
CREATE INDEX IF NOT EXISTS idx_ai_task_exec_executor
  ON ai_task_executions(executor_id, status, lease_expires_at);
CREATE INDEX IF NOT EXISTS idx_ai_task_exec_lease
  ON ai_task_executions(status, lease_expires_at);

CREATE TABLE IF NOT EXISTS ai_executor_settings (
  id INTEGER PRIMARY KEY CHECK(id = 1),
  enroll_token_hash TEXT NOT NULL,
  enroll_token_enc TEXT NOT NULL,
  enroll_token_prefix TEXT NOT NULL,
  enroll_expires_at INTEGER NOT NULL DEFAULT 0,
  enroll_updated_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_ai_tasks_claim
  ON ai_tasks(status, executor_group, executor_id, priority, created_at);
`

// aiTasksIndexSQL holds the ai_tasks indexes. The status-4 rebuild drops the
// table, which drops its indexes, so both schema creation and the rebuild run
// this same definition.
const aiTasksIndexSQL = `
CREATE INDEX IF NOT EXISTS idx_ai_tasks_project_status
  ON ai_tasks(project_id, status, updated_at);
CREATE INDEX IF NOT EXISTS idx_ai_tasks_status_updated
  ON ai_tasks(status, updated_at);
CREATE INDEX IF NOT EXISTS idx_ai_tasks_claim
  ON ai_tasks(status, executor_group, executor_id, priority, created_at);
`

// Migrate creates the schema and applies the incremental column additions that
// existing databases from the reference gateway need. SQLite has no
// ADD COLUMN IF NOT EXISTS, so ensureColumn checks PRAGMA table_info first.
func Migrate(db *sql.DB) error {
	// SQLite cannot alter a CHECK constraint in place. Rebuild ai_tasks once
	// when upgrading a database that still only allows status 0..3.
	if err := rebuildAITasksStatusCheck(db); err != nil {
		return err
	}
	if err := Transaction(func(tx *sql.Tx) error {
		if _, err := tx.Exec(schema); err != nil {
			return fmt.Errorf("create schema: %w", err)
		}

		// Per-key quota columns: 0 means "no limit" for every period.
		for _, column := range []string{
			"daily_request_limit",
			"daily_token_limit",
			"weekly_request_limit",
			"weekly_token_limit",
			"monthly_request_limit",
			"monthly_token_limit",
		} {
			if err := ensureColumn(tx, "api_keys", column, "INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}

		// Added with provider custom headers.
		if err := ensureColumn(tx, "providers", "headers", "TEXT"); err != nil {
			return err
		}
		// Added with the opt-in reasoning replay (default off).
		if err := ensureColumn(tx, "providers", "reasoning_replay", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		// Added with the forwarding usage column.
		if err := ensureColumn(tx, "usage_logs", "target_url", "TEXT"); err != nil {
			return err
		}
		// Added so usage rows can show where each caller came from.
		if err := ensureColumn(tx, "usage_logs", "client_ip", "TEXT"); err != nil {
			return err
		}
		// Added with request-header snapshots in the usage details view.
		if err := ensureColumn(tx, "usage_logs", "request_headers", "TEXT"); err != nil {
			return err
		}
		if err := ensureColumn(tx, "usage_logs", "upstream_headers", "TEXT"); err != nil {
			return err
		}
		// Added with the /free mount: pre-existing configs were all /open.
		if err := ensureColumn(tx, "api_configs", "route", "TEXT DEFAULT 'open'"); err != nil {
			return err
		}
		// Added with the /free streaming tunnel.
		if err := ensureColumn(tx, "api_configs", "stream_timeout_ms", "INTEGER NOT NULL DEFAULT 300000"); err != nil {
			return err
		}
		if err := ensureColumn(tx, "api_configs", "stream_max_body_mb", "INTEGER NOT NULL DEFAULT 8"); err != nil {
			return err
		}
		// Added with the per-config h2c upstream option (default off).
		if err := ensureColumn(tx, "api_configs", "upstream_h2c", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		// Added with the opt-in /free client-header passthrough (default off:
		// the relay's header filter keeps Authorization/Cookie away from the
		// upstream unless a config explicitly asks for them).
		if err := ensureColumn(tx, "api_configs", "pass_through_headers", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		// Added with account roles; pre-existing accounts were full admins.
		if err := ensureColumn(tx, "admin_users", "role", "TEXT NOT NULL DEFAULT 'admin'"); err != nil {
			return err
		}
		// Per-project default executor group used when creating tasks.
		if err := ensureColumn(tx, "ai_projects", "default_executor_group", "TEXT NOT NULL DEFAULT 'default'"); err != nil {
			return err
		}
		// AI executor fields added on top of the original AI task platform.
		for column, definition := range map[string]string{
			"prompt_override_enc":  "TEXT",
			"executor_id":          "INTEGER",
			"executor_group":       "TEXT NOT NULL DEFAULT 'default'",
			"queued":               "INTEGER NOT NULL DEFAULT 0",
			"current_execution_id": "INTEGER",
			"session_id":           "TEXT",
			"session_executor_id":  "INTEGER",
			"executor_attempts":    "INTEGER NOT NULL DEFAULT 0",
		} {
			if err := ensureColumn(tx, "ai_tasks", column, definition); err != nil {
				return err
			}
		}
		if err := ensureColumn(tx, "ai_executor_settings", "enroll_expires_at", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		if err := ensureColumn(tx, "ai_executors", "model", "TEXT"); err != nil {
			return err
		}
		if err := ensureColumn(tx, "ai_executors", "token_expires_at", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		if err := ensureColumn(tx, "ai_executors", "config_path", "TEXT NOT NULL DEFAULT '/etc/relay-executor/executor.json'"); err != nil {
			return err
		}
		if err := ensureColumn(tx, "ai_executors", "state_file", "TEXT NOT NULL DEFAULT '/var/lib/relay-executor/state.json'"); err != nil {
			return err
		}
		// Added with the bounded /free defaults.
		if err := backfillTunnelDefaults(tx); err != nil {
			return err
		}
		return dropRedundantUsageIndex(tx)
	}); err != nil {
		return err
	}

	// Seed api_key_daily_usage from existing logs on the first start after the
	// rollup was introduced, so quotas keep working without waiting a day.
	if err := backfillDailyUsage(); err != nil {
		slog.Warn("backfill daily key usage", "error", err)
	}

	// Seed the in-memory dashboard counters only after the schema exists: Open
	// runs before Migrate on a fresh database. A failed seed is not fatal, the
	// stats endpoints fall back to SQL.
	if err := initLiveStats(); err != nil {
		slog.Warn("seed live usage stats", "error", err)
	}
	return nil
}

// aiTasksTableSQL is the current ai_tasks definition, reused by the status-4
// rebuild so the copy target has every column added since the original schema.
const aiTasksTableSQL = `
CREATE TABLE ai_tasks_new (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id INTEGER NOT NULL,
  title TEXT NOT NULL,
  content TEXT NOT NULL,
  prompt_override_enc TEXT,
  status INTEGER NOT NULL DEFAULT 0 CHECK(status IN (0, 1, 2, 3, 4)),
  queued INTEGER NOT NULL DEFAULT 0,
  priority INTEGER NOT NULL DEFAULT 100,
  token_hash TEXT NOT NULL UNIQUE,
  token_enc TEXT NOT NULL,
  token_prefix TEXT NOT NULL,
  token_rotated_at INTEGER NOT NULL,
  last_result TEXT,
  last_comment TEXT,
  score INTEGER,
  run_count INTEGER NOT NULL DEFAULT 0,
  executor_id INTEGER,
  executor_group TEXT NOT NULL DEFAULT 'default',
  current_execution_id INTEGER,
  session_id TEXT,
  session_executor_id INTEGER,
  executor_attempts INTEGER NOT NULL DEFAULT 0,
  created_by INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  started_at INTEGER,
  finished_at INTEGER,
  archived_at INTEGER,
  FOREIGN KEY(project_id) REFERENCES ai_projects(id)
)`

var oldAITaskStatusCheck = regexp.MustCompile(`(?is)status\s+IN\s*\(\s*0\s*,\s*1\s*,\s*2\s*,\s*3\s*\)`)

// rebuildAITasksStatusCheck upgrades the original CHECK(status IN (0,1,2,3))
// constraint. It must run outside Migrate's transaction because SQLite ignores
// PRAGMA foreign_keys changes inside one.
func rebuildAITasksStatusCheck(db *sql.DB) error {
	var tableSQL string
	err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='ai_tasks'`).Scan(&tableSQL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect ai_tasks schema: %w", err)
	}
	if !oldAITaskStatusCheck.MatchString(tableSQL) {
		return nil
	}

	rows, err := db.Query(`PRAGMA table_info(ai_tasks)`)
	if err != nil {
		return fmt.Errorf("inspect ai_tasks columns: %w", err)
	}
	present := map[string]bool{}
	for rows.Next() {
		var (
			cid, notNull, pk int
			name, typ        string
			dflt             sql.NullString
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan ai_tasks columns: %w", err)
		}
		present[name] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	targetColumns := []string{
		"id", "project_id", "title", "content", "status", "priority",
		"token_hash", "token_enc", "token_prefix", "token_rotated_at",
		"last_result", "last_comment", "score", "run_count", "executor_id",
		"executor_group", "queued", "current_execution_id", "session_id",
		"session_executor_id", "executor_attempts", "created_by",
		"created_at", "updated_at", "started_at", "finished_at", "archived_at",
	}
	copyColumns := make([]string, 0, len(targetColumns))
	for _, column := range targetColumns {
		if present[column] {
			copyColumns = append(copyColumns, column)
		}
	}
	if len(copyColumns) == 0 {
		return errors.New("ai_tasks rebuild: no columns to copy")
	}

	if _, err := db.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		return fmt.Errorf("disable foreign keys: %w", err)
	}
	defer func() { _, _ = db.Exec(`PRAGMA foreign_keys=ON`) }()

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if _, err := tx.Exec(`DROP TABLE IF EXISTS ai_tasks_new`); err != nil {
		return fmt.Errorf("drop old rebuild table: %w", err)
	}
	if _, err := tx.Exec(aiTasksTableSQL); err != nil {
		return fmt.Errorf("create ai_tasks_new: %w", err)
	}
	quoted := make([]string, len(copyColumns))
	for i, column := range copyColumns {
		quoted[i] = `"` + column + `"`
	}
	copySQL := fmt.Sprintf(
		`INSERT INTO ai_tasks_new (%s) SELECT %s FROM ai_tasks`,
		strings.Join(quoted, ", "), strings.Join(quoted, ", "),
	)
	if _, err := tx.Exec(copySQL); err != nil {
		return fmt.Errorf("copy ai_tasks: %w", err)
	}
	if _, err := tx.Exec(`DROP TABLE ai_tasks`); err != nil {
		return fmt.Errorf("drop old ai_tasks: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE ai_tasks_new RENAME TO ai_tasks`); err != nil {
		return fmt.Errorf("rename ai_tasks: %w", err)
	}
	if _, err := tx.Exec(aiTasksIndexSQL); err != nil {
		return fmt.Errorf("recreate ai_tasks indexes: %w", err)
	}
	checkRows, err := tx.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("foreign_key_check: %w", err)
	}
	hasViolation := checkRows.Next()
	_ = checkRows.Close()
	if hasViolation {
		return errors.New("ai_tasks rebuild: foreign key violation")
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	slog.Info("rebuilt ai_tasks for failed status")
	return nil
}

// switch from "unlimited by default" to bounded /free tunnel limits. Keeping it
// in user_version means a deliberate 0 (unlimited, set through the admin UI
// after this migration) survives restarts instead of being overwritten.
const tunnelDefaultsVersion = 1

// backfillTunnelDefaults gives configs created before the bounded defaults
// (which stored the then-default 0, i.e. "no timeout" and "no body cap") the
// new protective values once. Runs at most once per database.
func backfillTunnelDefaults(tx *sql.Tx) error {
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if version >= tunnelDefaultsVersion {
		return nil
	}
	if _, err := tx.Exec(
		`UPDATE api_configs SET stream_timeout_ms = ? WHERE route = 'free' AND stream_timeout_ms <= 0`,
		DefaultStreamTimeoutMs,
	); err != nil {
		return fmt.Errorf("backfill stream_timeout_ms: %w", err)
	}
	if _, err := tx.Exec(
		`UPDATE api_configs SET stream_max_body_mb = ? WHERE route = 'free' AND stream_max_body_mb <= 0`,
		DefaultStreamMaxBodyMb,
	); err != nil {
		return fmt.Errorf("backfill stream_max_body_mb: %w", err)
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", tunnelDefaultsVersion)); err != nil {
		return fmt.Errorf("set user_version: %w", err)
	}
	return nil
}

// dropRedundantUsageIndex removes idx_usage_config, which is a leading-column
// subset of idx_usage_config_cover. Every query it could serve is answered by
// the cover index, and dropping it saves one index update per usage write.
// DROP INDEX IF EXISTS is idempotent, so no version marker is needed; the
// version slot in user_version is already used by backfillTunnelDefaults.
func dropRedundantUsageIndex(tx *sql.Tx) error {
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_usage_config`); err != nil {
		return fmt.Errorf("drop redundant idx_usage_config: %w", err)
	}
	return nil
}

// ensureColumn adds a column when it is missing.
func ensureColumn(tx *sql.Tx, table, column, definition string) error {
	rows, err := tx.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("inspect %s: %w", table, err)
	}
	type tableInfo struct {
		CID       int
		Name      string
		Type      string
		NotNull   int
		DfltValue sql.NullString
		PK        int
	}
	present := false
	for rows.Next() {
		var info tableInfo
		if err := rows.Scan(&info.CID, &info.Name, &info.Type, &info.NotNull, &info.DfltValue, &info.PK); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan %s columns: %w", table, err)
		}
		if info.Name == column {
			present = true
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if present {
		return nil
	}
	if _, err := tx.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition)); err != nil {
		return fmt.Errorf("add %s.%s: %w", table, column, err)
	}
	return nil
}
