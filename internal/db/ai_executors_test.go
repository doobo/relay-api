package db

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func newTestExecutor(t *testing.T, name, group string) *AIExecutorRow {
	t.Helper()
	row, _, err := RegisterAIExecutor(NewAIExecutor{
		Name: name, GroupName: group, Adapter: "opencode", Transport: "h2",
		PollIntervalMs: 5000, MaxConcurrency: 1, Enabled: true,
		TokenHash: name + "-hash", TokenEnc: "enc", TokenPrefix: name,
		TokenRotatedAt: 1, RegisteredVia: "admin",
	})
	if err != nil {
		t.Fatalf("create executor %s: %v", name, err)
	}
	return row
}

func queueTestTask(t *testing.T, id int64) {
	t.Helper()
	queued := true
	if _, err := UpdateAITask(id, AITaskPatch{Queued: &queued}); err != nil {
		t.Fatalf("queue task %d: %v", id, err)
	}
}

func TestUpdateAIExecutorSettings(t *testing.T) {
	openAITaskTestDB(t)
	executor := newTestExecutor(t, "editable", "default")
	expiresAt := time.Now().Add(24 * time.Hour).UnixMilli()
	group := "gpu-workers"
	model := "relay_proxy/test-model"
	configPath := "/tmp/custom executor.json"
	stateFile := "/tmp/custom executor-state.json"
	updated, err := UpdateAIExecutor(executor.ID, AIExecutorPatch{
		GroupName:      &group,
		TokenExpiresAt: &expiresAt,
		Model:          &model,
		ConfigPath:     &configPath,
		StateFile:      &stateFile,
	})
	if err != nil {
		t.Fatalf("update executor: %v", err)
	}
	if updated == nil {
		t.Fatal("updated executor is nil")
	}
	if updated.GroupName != group || updated.TokenExpiresAt != expiresAt || updated.Model != model || updated.ConfigPath != configPath || updated.StateFile != stateFile {
		t.Fatalf("updated fields = group %q, expiry %d, model %q, config path %q, state file %q", updated.GroupName, updated.TokenExpiresAt, updated.Model, updated.ConfigPath, updated.StateFile)
	}
}

func TestClaimIsExclusiveAndBusy(t *testing.T) {
	openAITaskTestDB(t)
	project, err := CreateAIProject(NewAIProject{Code: "P", Name: "P", Workdir: "/tmp", Enabled: true})
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	task, err := CreateAITask(NewAITask{
		ProjectID: project.ID, Title: "t", Content: "c", Priority: 100,
		ExecutorGroup: "default", TokenHash: "th", TokenEnc: "te", TokenPrefix: "att_x", TokenRotated: 1,
	})
	if err != nil {
		t.Fatalf("task: %v", err)
	}
	queueTestTask(t, task.ID)
	a := newTestExecutor(t, "a", "default")
	b := newTestExecutor(t, "b", "default")

	var wg sync.WaitGroup
	results := make(chan *ClaimedTask, 2)
	for _, executor := range []*AIExecutorRow{a, b} {
		wg.Add(1)
		go func(executor *AIExecutorRow) {
			defer wg.Done()
			claimed, err := ClaimAITask(executor, executor.Name+"-claim", "opencode", time.Minute)
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			results <- claimed
		}(executor)
	}
	wg.Wait()
	close(results)
	var got *ClaimedTask
	count := 0
	for claimed := range results {
		if claimed != nil {
			count++
			got = claimed
		}
	}
	if count != 1 || got == nil {
		t.Fatalf("claims = %d, got %+v; want exactly one", count, got)
	}
	// The busy executor must not receive a second task.
	second, err := ClaimAITask(a, "a-second", "opencode", time.Minute)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if second != nil {
		t.Fatalf("busy executor claimed another task: %+v", second)
	}
	// Finish the task, then it can be claimed again only after requeue.
	if _, _, err := FinishAITaskExecution(
		mustExecutorID(got), got.Execution.ID, mustClaimHash(got), "ses_1", 0, 5, "", "ok", "",
	); err != nil {
		t.Fatalf("finish: %v", err)
	}
	finished, _ := GetAITask(task.ID)
	if finished.Status != AITaskStatusFinished || finished.SessionID == nil || *finished.SessionID != "ses_1" {
		t.Fatalf("finished = %+v", finished)
	}
}

func TestClaimConsumesPromptOverride(t *testing.T) {
	openAITaskTestDB(t)
	project, err := CreateAIProject(NewAIProject{Code: "P", Name: "P", Workdir: "/tmp", Enabled: true})
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	task, err := CreateAITask(NewAITask{
		ProjectID: project.ID, Title: "t", Content: "c", Priority: 100,
		ExecutorGroup: "default", TokenHash: "th", TokenEnc: "te", TokenPrefix: "att_x", TokenRotated: 1,
	})
	if err != nil {
		t.Fatalf("task: %v", err)
	}
	override := "encrypted custom prompt"
	queued := true
	if _, err := UpdateAITask(task.ID, AITaskPatch{
		Queued: &queued, PromptOverrideEnc: &override, PromptOverrideEncSet: true,
	}); err != nil {
		t.Fatalf("queue with override: %v", err)
	}
	executor := newTestExecutor(t, "override", "default")
	claimed, err := ClaimAITask(executor, "override-claim", "opencode", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if claimed.PromptOverrideEnc == nil || *claimed.PromptOverrideEnc != override {
		t.Fatalf("claimed override = %v, want %q", claimed.PromptOverrideEnc, override)
	}
	reloaded, err := GetAITask(task.ID)
	if err != nil {
		t.Fatalf("reload task: %v", err)
	}
	if reloaded.PromptOverrideEnc != nil {
		t.Fatalf("override was not consumed: %q", *reloaded.PromptOverrideEnc)
	}
}

func mustExecutorID(claimed *ClaimedTask) int64 {
	if claimed.Execution.ExecutorID == nil {
		return 0
	}
	return *claimed.Execution.ExecutorID
}

func mustClaimHash(claimed *ClaimedTask) string {
	// The test cannot know the raw token; the DB stores the hash. Use a helper
	// query through the execution row instead of guessing.
	execution, err := GetAITaskExecution(claimed.Execution.ID)
	if err != nil || execution == nil {
		return ""
	}
	return execution.ClaimTokenHash
}

func TestExecutorGroupAndSpecificAssignment(t *testing.T) {
	openAITaskTestDB(t)
	project, _ := CreateAIProject(NewAIProject{Code: "P", Name: "P", Workdir: "/tmp", Enabled: true})
	a := newTestExecutor(t, "a", "frontend")
	b := newTestExecutor(t, "b", "backend")
	groupTask, _ := CreateAITask(NewAITask{
		ProjectID: project.ID, Title: "group", Content: "c", Priority: 100,
		ExecutorGroup: "frontend", TokenHash: "g", TokenEnc: "e", TokenPrefix: "att_g", TokenRotated: 1,
	})
	queueTestTask(t, groupTask.ID)
	// b is the wrong group.
	claimed, err := ClaimAITask(b, "bh", "opencode", time.Minute)
	if err != nil {
		t.Fatalf("b claim: %v", err)
	}
	if claimed != nil {
		t.Fatalf("wrong group claimed %+v", claimed)
	}
	claimed, err = ClaimAITask(a, "ah", "opencode", time.Minute)
	if err != nil || claimed == nil || claimed.Task.ID != groupTask.ID {
		t.Fatalf("right group claim = %+v, %v", claimed, err)
	}
	// A specific executor must also match the task group.
	specificTask, _ := CreateAITask(NewAITask{
		ProjectID: project.ID, Title: "specific", Content: "c", Priority: 100,
		ExecutorID: &a.ID, ExecutorGroup: "backend", TokenHash: "s", TokenEnc: "e", TokenPrefix: "att_s", TokenRotated: 1,
	})
	queueTestTask(t, specificTask.ID)
	claimed, err = ClaimAITask(a, "ah2", "opencode", time.Minute)
	if err != nil {
		t.Fatalf("specific claim: %v", err)
	}
	if claimed != nil && claimed.Task.ID == specificTask.ID {
		t.Fatal("specific task with mismatched group was claimed")
	}
}

func TestTaskQueueRequiredForClaim(t *testing.T) {
	openAITaskTestDB(t)
	project, _ := CreateAIProject(NewAIProject{Code: "P", Name: "P", Workdir: "/tmp", Enabled: true})
	task, _ := CreateAITask(NewAITask{
		ProjectID: project.ID, Title: "draft", Content: "c", Priority: 100,
		ExecutorGroup: "default", TokenHash: "q", TokenEnc: "e", TokenPrefix: "att_q", TokenRotated: 1,
	})
	executor := newTestExecutor(t, "queue", "default")
	claimed, err := ClaimAITask(executor, "hash", "opencode", time.Minute)
	if err != nil {
		t.Fatalf("claim draft: %v", err)
	}
	if claimed != nil {
		t.Fatalf("draft task was claimed before queue: %+v", claimed)
	}
	queueTestTask(t, task.ID)
	claimed, err = ClaimAITask(executor, "hash", "opencode", time.Minute)
	if err != nil || claimed == nil || claimed.Task.ID != task.ID {
		t.Fatalf("queued claim = %+v, %v", claimed, err)
	}
}

func TestOldAITaskStatusRebuild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	_, err = raw.Exec(`
		CREATE TABLE ai_projects (id INTEGER PRIMARY KEY, code TEXT, name TEXT, workdir TEXT,
			description TEXT, prompt_template TEXT, verify_prompt_template TEXT,
			enabled INTEGER, created_at INTEGER, updated_at INTEGER);
		CREATE TABLE ai_tasks (
			id INTEGER PRIMARY KEY AUTOINCREMENT, project_id INTEGER NOT NULL,
			title TEXT NOT NULL, content TEXT NOT NULL,
			status INTEGER NOT NULL DEFAULT 0 CHECK(status IN (0, 1, 2, 3)),
			priority INTEGER NOT NULL DEFAULT 100, token_hash TEXT NOT NULL UNIQUE,
			token_enc TEXT NOT NULL, token_prefix TEXT NOT NULL,
			token_rotated_at INTEGER NOT NULL, last_result TEXT, last_comment TEXT,
			score INTEGER, run_count INTEGER NOT NULL DEFAULT 0, created_by INTEGER,
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
			started_at INTEGER, finished_at INTEGER, archived_at INTEGER,
			FOREIGN KEY(project_id) REFERENCES ai_projects(id)
		);
		CREATE TABLE ai_task_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT, task_id INTEGER NOT NULL,
			kind TEXT NOT NULL DEFAULT 'result', status_before INTEGER NOT NULL,
			status_after INTEGER NOT NULL, result TEXT, comment TEXT, score INTEGER,
			source TEXT NOT NULL DEFAULT 'ai', actor TEXT, request_id TEXT,
			idempotency_key TEXT, created_at INTEGER NOT NULL,
			FOREIGN KEY(task_id) REFERENCES ai_tasks(id)
		);
		INSERT INTO ai_projects VALUES (1,'OLD','Old','/tmp',NULL,NULL,NULL,1,1,1);
		INSERT INTO ai_tasks (project_id,title,content,status,token_hash,token_enc,token_prefix,token_rotated_at,created_at,updated_at)
		VALUES (1,'old task','c',0,'h','e','att_o',1,1,1);
		INSERT INTO ai_task_runs (task_id,kind,status_before,status_after,result,source,created_at)
		VALUES (1,'result',0,2,'old result','ai',1);
	`)
	if err != nil {
		t.Fatalf("seed old schema: %v", err)
	}
	_ = raw.Close()

	if _, err := Open(path); err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = Close() })
	if err := Migrate(Get()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old, err := GetAITask(1)
	if err != nil || old == nil {
		t.Fatalf("old task: %+v, %v", old, err)
	}
	if old.ExecutorGroup != "default" {
		t.Fatalf("new column default = %q", old.ExecutorGroup)
	}
	oldProject, err := GetAIProject(1)
	if err != nil || oldProject == nil {
		t.Fatalf("old project: %+v, %v", oldProject, err)
	}
	if oldProject.DefaultExecutorGroup != "default" {
		t.Fatalf("project default_executor_group migration = %q", oldProject.DefaultExecutorGroup)
	}
	if _, err := Get().Exec(`UPDATE ai_tasks SET status = 4 WHERE id = 1`); err != nil {
		t.Fatalf("status 4 rejected after rebuild: %v", err)
	}
}
