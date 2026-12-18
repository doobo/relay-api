package db

import (
	"errors"
	"path/filepath"
	"testing"
)

func openAITaskTestDB(t *testing.T) {
	t.Helper()
	if _, err := Open(filepath.Join(t.TempDir(), "ai-tasks.db")); err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = Close() })
	if err := Migrate(Get()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

func TestAITaskLifecycle(t *testing.T) {
	openAITaskTestDB(t)

	project, err := CreateAIProject(NewAIProject{
		Code: "AI-DEV", Name: "AI Dev", Workdir: "/srv/ai-dev", Enabled: true,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	task, err := CreateAITask(NewAITask{
		ProjectID: project.ID, Title: "Fix login", Content: "Fix the timeout",
		Priority: 100, TokenHash: "hash-old", TokenEnc: "enc-old", TokenPrefix: "att_old", TokenRotated: 1,
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if task.Status != AITaskStatusInit || task.RunCount != 0 {
		t.Fatalf("new task = %+v, want init/0", task)
	}

	finished := AITaskStatusFinished
	result := "fixed"
	comment := "go test passed"
	score := 95
	run, created, err := AppendAITaskRun(AITaskRunInput{
		TaskID: task.ID, Kind: "result", Status: &finished,
		Result: &result, Comment: &comment, Score: &score,
		Source: "ai", Actor: "att_old", IdempotencyKey: "idem-1",
	})
	if err != nil {
		t.Fatalf("append run: %v", err)
	}
	if !created || run.StatusAfter != AITaskStatusFinished {
		t.Fatalf("run = %+v, created = %v", run, created)
	}
	task, err = GetAITask(task.ID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if task.Status != AITaskStatusFinished || task.RunCount != 1 ||
		task.LastResult == nil || *task.LastResult != result ||
		task.Score == nil || *task.Score != score || task.FinishedAt == nil {
		t.Fatalf("task after run = %+v", task)
	}

	// A duplicate idempotency key returns the same record and does not add one.
	again, created, err := AppendAITaskRun(AITaskRunInput{
		TaskID: task.ID, Kind: "result", Status: &finished,
		Result: &result, Source: "ai", IdempotencyKey: "idem-1",
	})
	if err != nil {
		t.Fatalf("duplicate run: %v", err)
	}
	if created || again.ID != run.ID {
		t.Fatalf("duplicate = %+v, created = %v, want original %d", again, created, run.ID)
	}
	task, _ = GetAITask(task.ID)
	if task.RunCount != 1 {
		t.Fatalf("duplicate incremented run_count to %d", task.RunCount)
	}

	// AI may not reopen a finished task; an admin may.
	reopen := AITaskStatusRunning
	if _, _, err := AppendAITaskRun(AITaskRunInput{
		TaskID: task.ID, Status: &reopen, Source: "ai",
	}); !errors.Is(err, ErrInvalidAITaskTransition) {
		t.Fatalf("AI reopen error = %v, want transition error", err)
	}
	if _, err := UpdateAITask(task.ID, AITaskPatch{Status: &reopen}); err != nil {
		t.Fatalf("admin reopen: %v", err)
	}
	task, _ = GetAITask(task.ID)
	if task.Status != AITaskStatusRunning || task.FinishedAt != nil {
		t.Fatalf("reopened task = %+v", task)
	}

	// Reset token: old hash resolves to nothing, new hash resolves to the task.
	updated, err := ResetAITaskToken(task.ID, "hash-new", "enc-new", "att_new")
	if err != nil {
		t.Fatalf("reset token: %v", err)
	}
	if updated.TokenHash != "hash-new" || updated.TokenPrefix != "att_new" {
		t.Fatalf("reset task = %+v", updated)
	}
	if old, err := GetAITaskByTokenHash("hash-old"); err != nil || old != nil {
		t.Fatalf("old token lookup = %+v, %v", old, err)
	}
	if found, err := GetAITaskByTokenHash("hash-new"); err != nil || found == nil || found.ID != task.ID {
		t.Fatalf("new token lookup = %+v, %v", found, err)
	}

	// Filtering and the run list reflect the writes.
	tasks, total, err := ListAITasks(AITaskFilter{ProjectID: project.ID, Status: &reopen})
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	if total != 1 || len(tasks) != 1 || tasks[0].ID != task.ID {
		t.Fatalf("filtered tasks = %+v, total = %d", tasks, total)
	}
	runs, err := ListAITaskRuns(task.ID, 10, 0)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 3 {
		t.Fatalf("runs = %d, want result + reopen + token_reset", len(runs))
	}
}

func TestAIProjectDeleteCascade(t *testing.T) {
	openAITaskTestDB(t)
	project, err := CreateAIProject(NewAIProject{Code: "P", Name: "P", Workdir: "/tmp/p", Enabled: true})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	task, err := CreateAITask(NewAITask{
		ProjectID: project.ID, Title: "t", Content: "c", Priority: 100,
		TokenHash: "h", TokenEnc: "e", TokenPrefix: "att_x", TokenRotated: 1,
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	comment := "record"
	if _, _, err := AppendAITaskRun(AITaskRunInput{
		TaskID: task.ID, Kind: "comment", Comment: &comment, Source: "admin",
	}); err != nil {
		t.Fatalf("append run: %v", err)
	}

	removed, err := DeleteAIProject(project.ID)
	if err != nil {
		t.Fatalf("delete project: %v", err)
	}
	if !removed {
		t.Fatal("project was not removed")
	}
	if project, err := GetAIProject(project.ID); err != nil || project != nil {
		t.Fatalf("project after delete = %+v, %v", project, err)
	}
	if task, err := GetAITask(task.ID); err != nil || task != nil {
		t.Fatalf("task after delete = %+v, %v", task, err)
	}
	if runs, err := ListAITaskRuns(task.ID, 10, 0); err != nil || len(runs) != 0 {
		t.Fatalf("runs after delete = %+v, %v", runs, err)
	}
	if removed, err := DeleteAIProject(project.ID); err != nil || removed {
		t.Fatalf("delete missing project = %v, %v", removed, err)
	}
}

func TestAIProjectDefaultExecutorGroup(t *testing.T) {
	openAITaskTestDB(t)

	project, err := CreateAIProject(NewAIProject{Code: "P1", Name: "P1", Workdir: "/tmp/p1", Enabled: true})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if project.DefaultExecutorGroup != "default" {
		t.Fatalf("default group = %q, want default", project.DefaultExecutorGroup)
	}

	group := "ops"
	updated, err := UpdateAIProject(project.ID, AIProjectPatch{DefaultExecutorGroup: &group})
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if updated.DefaultExecutorGroup != "ops" {
		t.Fatalf("updated default group = %q, want ops", updated.DefaultExecutorGroup)
	}

	// A task created without an explicit group inherits the project default.
	task, err := CreateAITask(NewAITask{
		ProjectID: project.ID, Title: "t", Content: "c", Priority: 100,
		TokenHash: "h1", TokenEnc: "e1", TokenPrefix: "att_1", TokenRotated: 1,
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if task.ExecutorGroup != "ops" {
		t.Fatalf("task group = %q, want inherited ops", task.ExecutorGroup)
	}
	explicit, err := CreateAITask(NewAITask{
		ProjectID: project.ID, Title: "t2", Content: "c2", Priority: 100, ExecutorGroup: "custom",
		TokenHash: "h2", TokenEnc: "e2", TokenPrefix: "att_2", TokenRotated: 1,
	})
	if err != nil {
		t.Fatalf("create explicit task: %v", err)
	}
	if explicit.ExecutorGroup != "custom" {
		t.Fatalf("explicit task group = %q, want custom", explicit.ExecutorGroup)
	}
}

func TestValidateAITaskTransition(t *testing.T) {
	cases := []struct {
		from, to int
		source   string
		ok       bool
	}{
		{0, 1, "ai", true},
		{0, 2, "ai", true},
		{1, 2, "ai", true},
		{2, 1, "ai", false},
		{2, 1, "admin", true},
		{1, 3, "admin", true},
		{2, 0, "admin", true},
		{3, 1, "admin", false},
		{1, 2, "verifier", false},
	}
	for _, tc := range cases {
		err := ValidateAITaskTransition(tc.from, tc.to, tc.source)
		if (err == nil) != tc.ok {
			t.Fatalf("%d->%d by %s: %v, want ok=%v", tc.from, tc.to, tc.source, err, tc.ok)
		}
	}
}
