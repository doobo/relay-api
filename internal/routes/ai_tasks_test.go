package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"relay-api/internal/config"
	"relay-api/internal/db"
	"relay-api/internal/httperr"
	"relay-api/internal/middleware"
	"relay-api/internal/util"
)

type aiTaskHarness struct {
	handler http.Handler
	secrets *util.SecretBox
	cfg     config.Config
}

func newAITaskHarness(t *testing.T) aiTaskHarness {
	t.Helper()
	t.Setenv("SECRET_KEY_FILE", filepath.Join(t.TempDir(), ".secret-key"))
	t.Setenv("SECRET_ENCRYPTION_KEY", "")

	if _, err := db.Open(filepath.Join(t.TempDir(), "ai-routes.db")); err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(db.Get()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	secrets, err := util.NewSecretBox()
	if err != nil {
		t.Fatalf("secret box: %v", err)
	}
	cfg := config.Config{
		PublicBaseURL:        "https://relay.test",
		AITaskTokenRateLimit: 0,
		AITaskBodyLimitBytes: 1 << 20,
	}
	limiter := middleware.NewRateLimiter()

	adminMux := http.NewServeMux()
	NewAITaskAdmin(secrets, cfg).Register(adminMux)
	adminHandler := middleware.NewAdminAuthMiddleware("test-admin").Handler(adminMux)

	aiMux := http.NewServeMux()
	NewAITaskAPI(cfg).Register(aiMux)
	aiMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { httperr.NotFound(w) })
	aiHandler := middleware.AITaskTokenAuth(limiter, 0)(aiMux)

	root := http.NewServeMux()
	root.Handle("/admin/", adminHandler)
	root.Handle("/api/ai/", aiHandler)
	return aiTaskHarness{handler: root, secrets: secrets, cfg: cfg}
}

func (h aiTaskHarness) call(t *testing.T, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, request)
	return recorder
}

func TestAITaskAdminAndCallbackFlow(t *testing.T) {
	harness := newAITaskHarness(t)

	// Create a project.
	recorder := harness.call(t, http.MethodPost, "/admin/ai-projects", "test-admin",
		`{"code":"ai-dev","name":"AI Dev","workdir":"/srv/ai-dev","enabled":true}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create project status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var project aiProjectDTO
	decodeInto(t, recorder, &project)
	if project.Code != "AI-DEV" {
		t.Fatalf("project code = %q, want normalized AI-DEV", project.Code)
	}

	// Create a task and inspect the generated prompt.
	recorder = harness.call(t, http.MethodPost, "/admin/ai-tasks", "test-admin",
		`{"projectId":`+strconv.FormatInt(project.ID, 10)+`,"title":"Fix login","content":"Fix the timeout"}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create task status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var created struct {
		Task        aiTaskDTO `json:"task"`
		Token       string    `json:"token"`
		CallbackURL string    `json:"callback_url"`
		Prompt      string    `json:"prompt"`
	}
	decodeInto(t, recorder, &created)
	if created.Token == "" || !strings.HasPrefix(created.Token, "att_") {
		t.Fatalf("token = %q", created.Token)
	}
	if created.CallbackURL != "https://relay.test/api/ai/tasks/"+strconv.FormatInt(created.Task.ID, 10)+"/results" {
		t.Fatalf("callback = %q", created.CallbackURL)
	}
	if !strings.Contains(created.Prompt, created.Token) || !strings.Contains(created.Prompt, created.CallbackURL) ||
		!strings.Contains(created.Prompt, "/srv/ai-dev") {
		t.Fatalf("prompt missing task data:\n%s", created.Prompt)
	}

	// The task token reads its own task.
	recorder = harness.call(t, http.MethodGet, "/api/ai/tasks/"+strconv.FormatInt(created.Task.ID, 10), created.Token, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("task read status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var read struct {
		Task aiTaskDTO `json:"task"`
	}
	decodeInto(t, recorder, &read)
	if read.Task.ProjectCode != "AI-DEV" || read.Task.Status != db.AITaskStatusInit {
		t.Fatalf("task read = %+v", read.Task)
	}

	// A token cannot read another task id.
	other := harness.call(t, http.MethodGet, "/api/ai/tasks/"+
		strconv.FormatInt(created.Task.ID+1, 10), created.Token, "")
	if other.Code != http.StatusNotFound {
		t.Fatalf("cross-task read status = %d, want 404", other.Code)
	}

	// Callback appends a result and finishes the task.
	recorder = harness.call(t, http.MethodPost, "/api/ai/tasks/"+strconv.FormatInt(created.Task.ID, 10)+"/results",
		created.Token, `{"result":"fixed","comment":"tests pass","score":95,"status":2}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("callback status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	recorder = harness.call(t, http.MethodGet, "/api/ai/tasks/"+strconv.FormatInt(created.Task.ID, 10), created.Token, "")
	decodeInto(t, recorder, &read)
	if read.Task.Status != db.AITaskStatusFinished || read.Task.Score == nil || *read.Task.Score != 95 {
		t.Fatalf("task after callback = %+v", read.Task)
	}

	// Verification comment uses the same task token but records verifier source.
	recorder = harness.call(t, http.MethodPost, "/api/ai/tasks/"+strconv.FormatInt(created.Task.ID, 10)+"/comments",
		created.Token, `{"comment":"verified","score":90}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("comment status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	runs, err := db.ListAITaskRuns(created.Task.ID, 10, 0)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 2 || runs[0].Source != "verifier" || runs[1].Source != "ai" {
		t.Fatalf("runs = %+v", runs)
	}

	// The prompt endpoint requires admin rights and contains the current token.
	recorder = harness.call(t, http.MethodGet, "/admin/ai-tasks/"+strconv.FormatInt(created.Task.ID, 10)+"/prompt?kind=verify", "", "")
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated prompt status = %d, want 401", recorder.Code)
	}
	recorder = harness.call(t, http.MethodGet, "/admin/ai-tasks/"+strconv.FormatInt(created.Task.ID, 10)+"/prompt?kind=verify", "test-admin", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("prompt status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var prompt struct {
		Prompt string `json:"prompt"`
	}
	decodeInto(t, recorder, &prompt)
	if !strings.Contains(prompt.Prompt, created.Token) {
		t.Fatalf("verify prompt missing token:\n%s", prompt.Prompt)
	}

	// Token reset invalidates the old value.
	recorder = harness.call(t, http.MethodPost, "/admin/ai-tasks/"+strconv.FormatInt(created.Task.ID, 10)+"/token/reset", "test-admin", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("reset status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var reset struct {
		Token string `json:"token"`
	}
	decodeInto(t, recorder, &reset)
	if reset.Token == "" || reset.Token == created.Token {
		t.Fatalf("reset token = %q", reset.Token)
	}
	old := harness.call(t, http.MethodGet, "/api/ai/tasks/"+strconv.FormatInt(created.Task.ID, 10), created.Token, "")
	if old.Code != http.StatusUnauthorized {
		t.Fatalf("old token status = %d, want 401", old.Code)
	}
	fresh := harness.call(t, http.MethodGet, "/api/ai/tasks/"+strconv.FormatInt(created.Task.ID, 10), reset.Token, "")
	if fresh.Code != http.StatusOK {
		t.Fatalf("new token status = %d, body = %s", fresh.Code, fresh.Body.String())
	}
}

func TestAITaskProjectDefaultExecutorGroup(t *testing.T) {
	harness := newAITaskHarness(t)

	// Defaults to "default" when omitted.
	recorder := harness.call(t, http.MethodPost, "/admin/ai-projects", "test-admin",
		`{"code":"plain","name":"Plain","workdir":"/tmp/plain","enabled":true}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create plain project status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var plain aiProjectDTO
	decodeInto(t, recorder, &plain)
	if plain.DefaultExecutorGroup != "default" {
		t.Fatalf("plain default group = %q, want default", plain.DefaultExecutorGroup)
	}

	// A configured project default is returned and inherited by new tasks.
	recorder = harness.call(t, http.MethodPost, "/admin/ai-projects", "test-admin",
		`{"code":"ops","name":"Ops","workdir":"/tmp/ops","defaultExecutorGroup":"ops","enabled":true}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create ops project status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var ops aiProjectDTO
	decodeInto(t, recorder, &ops)
	if ops.DefaultExecutorGroup != "ops" {
		t.Fatalf("ops default group = %q, want ops", ops.DefaultExecutorGroup)
	}

	recorder = harness.call(t, http.MethodPost, "/admin/ai-tasks", "test-admin",
		`{"projectId":`+strconv.FormatInt(ops.ID, 10)+`,"title":"t","content":"c"}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create inherited task status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var created struct {
		Task  aiTaskDTO `json:"task"`
		Token string    `json:"token"`
	}
	decodeInto(t, recorder, &created)
	if created.Task.ExecutorGroup != "ops" {
		t.Fatalf("inherited task group = %q, want ops", created.Task.ExecutorGroup)
	}

	// An explicit task group overrides the project default.
	recorder = harness.call(t, http.MethodPost, "/admin/ai-tasks", "test-admin",
		`{"projectId":`+strconv.FormatInt(ops.ID, 10)+`,"title":"t2","content":"c2","executorGroup":"custom"}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create explicit task status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var explicit struct {
		Task aiTaskDTO `json:"task"`
	}
	decodeInto(t, recorder, &explicit)
	if explicit.Task.ExecutorGroup != "custom" {
		t.Fatalf("explicit task group = %q, want custom", explicit.Task.ExecutorGroup)
	}

	// Updating the project default affects later task creation.
	recorder = harness.call(t, http.MethodPut, "/admin/ai-projects/"+strconv.FormatInt(ops.ID, 10), "test-admin",
		`{"defaultExecutorGroup":"release"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("update project status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var updated aiProjectDTO
	decodeInto(t, recorder, &updated)
	if updated.DefaultExecutorGroup != "release" {
		t.Fatalf("updated default group = %q, want release", updated.DefaultExecutorGroup)
	}
	recorder = harness.call(t, http.MethodPost, "/admin/ai-tasks", "test-admin",
		`{"projectId":`+strconv.FormatInt(ops.ID, 10)+`,"title":"t3","content":"c3"}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create task after update status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var afterUpdate struct {
		Task aiTaskDTO `json:"task"`
	}
	decodeInto(t, recorder, &afterUpdate)
	if afterUpdate.Task.ExecutorGroup != "release" {
		t.Fatalf("task group after update = %q, want release", afterUpdate.Task.ExecutorGroup)
	}

	// Invalid group names are rejected.
	recorder = harness.call(t, http.MethodPost, "/admin/ai-projects", "test-admin",
		`{"code":"bad","name":"Bad","workdir":"/tmp/bad","defaultExecutorGroup":"bad group"}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid default group status = %d, want 400, body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestAITaskAICannotReopenAndAuthRequired(t *testing.T) {
	harness := newAITaskHarness(t)
	recorder := harness.call(t, http.MethodPost, "/admin/ai-projects", "test-admin",
		`{"code":"P","name":"P","workdir":"/tmp/p"}`)
	var project aiProjectDTO
	decodeInto(t, recorder, &project)
	recorder = harness.call(t, http.MethodPost, "/admin/ai-tasks", "test-admin",
		`{"projectId":`+strconv.FormatInt(project.ID, 10)+`,"title":"t","content":"c"}`)
	var created struct {
		Task  aiTaskDTO `json:"task"`
		Token string    `json:"token"`
	}
	decodeInto(t, recorder, &created)
	taskPath := "/api/ai/tasks/" + strconv.FormatInt(created.Task.ID, 10)

	if recorder := harness.call(t, http.MethodGet, taskPath, "", ""); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", recorder.Code)
	}
	if recorder := harness.call(t, http.MethodGet, taskPath, "att_wrong", ""); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", recorder.Code)
	}

	if recorder := harness.call(t, http.MethodPost, taskPath+"/results", created.Token, `{"result":"ok","status":2}`); recorder.Code != http.StatusOK {
		t.Fatalf("finish status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if recorder := harness.call(t, http.MethodPost, taskPath+"/results", created.Token, `{"status":1}`); recorder.Code != http.StatusConflict {
		t.Fatalf("AI reopen status = %d, want 409, body = %s", recorder.Code, recorder.Body.String())
	}
	if recorder := harness.call(t, http.MethodPost, taskPath+"/results", created.Token, `{"status":3}`); recorder.Code != http.StatusBadRequest {
		t.Fatalf("AI discard status = %d, want 400, body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestAITaskQueueStoresEncryptedPromptOverride(t *testing.T) {
	harness := newAITaskHarness(t)

	recorder := harness.call(t, http.MethodPost, "/admin/ai-projects", "test-admin",
		`{"code":"ai-dev","name":"AI Dev","workdir":"/srv/ai-dev","enabled":true}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create project status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var project aiProjectDTO
	decodeInto(t, recorder, &project)

	recorder = harness.call(t, http.MethodPost, "/admin/ai-tasks", "test-admin",
		`{"projectId":`+strconv.FormatInt(project.ID, 10)+`,"title":"Fix login","content":"Fix the timeout"}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create task status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var created struct {
		Task aiTaskDTO `json:"task"`
	}
	decodeInto(t, recorder, &created)

	const custom = "Run only the login smoke test."
	recorder = harness.call(t, http.MethodPost,
		"/admin/ai-tasks/"+strconv.FormatInt(created.Task.ID, 10)+"/queue", "test-admin",
		`{"prompt":"`+custom+`"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("queue status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	queued, err := db.GetAITask(created.Task.ID)
	if err != nil || queued == nil {
		t.Fatalf("queued task: %+v, %v", queued, err)
	}
	if !queued.Queued {
		t.Fatal("task was not queued")
	}
	if queued.PromptOverrideEnc == nil || strings.Contains(*queued.PromptOverrideEnc, custom) {
		t.Fatalf("override was not encrypted: %v", queued.PromptOverrideEnc)
	}
	decrypted, err := harness.secrets.Decrypt(*queued.PromptOverrideEnc)
	if err != nil || decrypted != custom {
		t.Fatalf("decrypted override = %q, %v", decrypted, err)
	}

	// An explicitly empty prompt clears the override, so a later queue uses the
	// generated prompt again.
	recorder = harness.call(t, http.MethodPost,
		"/admin/ai-tasks/"+strconv.FormatInt(created.Task.ID, 10)+"/queue", "test-admin", `{"prompt":""}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("queue clear status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	cleared, err := db.GetAITask(created.Task.ID)
	if err != nil || cleared == nil {
		t.Fatalf("cleared task: %+v, %v", cleared, err)
	}
	if cleared.PromptOverrideEnc != nil {
		t.Fatalf("override was not cleared: %q", *cleared.PromptOverrideEnc)
	}

	// Requeue accepts the same edited prompt as queue.
	const requeued = "Use the task content edited inside the prompt."
	recorder = harness.call(t, http.MethodPost,
		"/admin/ai-tasks/"+strconv.FormatInt(created.Task.ID, 10)+"/requeue", "test-admin",
		`{"prompt":"`+requeued+`"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("requeue status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	afterRequeue, err := db.GetAITask(created.Task.ID)
	if err != nil || afterRequeue == nil {
		t.Fatalf("requeued task: %+v, %v", afterRequeue, err)
	}
	if afterRequeue.PromptOverrideEnc == nil {
		t.Fatal("requeue did not store the prompt override")
	}
	decrypted, err = harness.secrets.Decrypt(*afterRequeue.PromptOverrideEnc)
	if err != nil || decrypted != requeued {
		t.Fatalf("requeue override = %q, %v", decrypted, err)
	}
}

func TestAITaskPromptValidationAndProjectDeleteCascade(t *testing.T) {
	harness := newAITaskHarness(t)
	recorder := harness.call(t, http.MethodPost, "/admin/ai-projects", "test-admin",
		`{"code":"P","name":"P","workdir":"/tmp/p","promptTemplate":"{{.NoSuchField}}"}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid template status = %d, want 400: %s", recorder.Code, recorder.Body.String())
	}
	recorder = harness.call(t, http.MethodPost, "/admin/ai-projects", "test-admin",
		`{"code":"P","name":"P","workdir":"/tmp/p"}`)
	var project aiProjectDTO
	decodeInto(t, recorder, &project)
	recorder = harness.call(t, http.MethodPost, "/admin/ai-tasks", "test-admin",
		`{"projectId":`+strconv.FormatInt(project.ID, 10)+`,"title":"t","content":"c"}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create task status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var created struct {
		Task aiTaskDTO `json:"task"`
	}
	decodeInto(t, recorder, &created)
	recorder = harness.call(t, http.MethodDelete, "/admin/ai-projects/"+strconv.FormatInt(project.ID, 10), "test-admin", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("delete project with tasks status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if recorder := harness.call(t, http.MethodGet, "/admin/ai-projects/"+strconv.FormatInt(project.ID, 10), "test-admin", ""); recorder.Code != http.StatusNotFound {
		t.Fatalf("deleted project GET status = %d, want 404: %s", recorder.Code, recorder.Body.String())
	}
	if recorder := harness.call(t, http.MethodGet, "/admin/ai-tasks/"+strconv.FormatInt(created.Task.ID, 10), "test-admin", ""); recorder.Code != http.StatusNotFound {
		t.Fatalf("cascaded task GET status = %d, want 404: %s", recorder.Code, recorder.Body.String())
	}
}

func TestAITaskPermanentDeleteRemovesTaskHistory(t *testing.T) {
	harness := newAITaskHarness(t)
	recorder := harness.call(t, http.MethodPost, "/admin/ai-projects", "test-admin",
		`{"code":"P","name":"P","workdir":"/tmp/p"}`)
	var project aiProjectDTO
	decodeInto(t, recorder, &project)
	recorder = harness.call(t, http.MethodPost, "/admin/ai-tasks", "test-admin",
		`{"projectId":`+strconv.FormatInt(project.ID, 10)+`,"title":"t","content":"c"}`)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create task status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var created struct {
		Task aiTaskDTO `json:"task"`
	}
	decodeInto(t, recorder, &created)
	comment := "task history"
	if _, _, err := db.AppendAITaskRun(db.AITaskRunInput{
		TaskID:  created.Task.ID,
		Kind:    "comment",
		Source:  "admin",
		Comment: &comment,
	}); err != nil {
		t.Fatalf("append task history: %v", err)
	}

	recorder = harness.call(t, http.MethodDelete,
		"/admin/ai-tasks/"+strconv.FormatInt(created.Task.ID, 10)+"/delete", "test-admin", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("permanent delete status = %d: %s", recorder.Code, recorder.Body.String())
	}
	if recorder := harness.call(t, http.MethodGet,
		"/admin/ai-tasks/"+strconv.FormatInt(created.Task.ID, 10), "test-admin", ""); recorder.Code != http.StatusNotFound {
		t.Fatalf("deleted task GET status = %d, want 404: %s", recorder.Code, recorder.Body.String())
	}
	runs, err := db.ListAITaskRuns(created.Task.ID, 10, 0)
	if err != nil {
		t.Fatalf("list deleted task history: %v", err)
	}
	if len(runs) != 0 {
		t.Fatalf("task history rows after delete = %d, want 0", len(runs))
	}
}

func TestAITaskIdempotencyKey(t *testing.T) {
	harness := newAITaskHarness(t)
	recorder := harness.call(t, http.MethodPost, "/admin/ai-projects", "test-admin",
		`{"code":"P","name":"P","workdir":"/tmp/p"}`)
	var project aiProjectDTO
	decodeInto(t, recorder, &project)
	recorder = harness.call(t, http.MethodPost, "/admin/ai-tasks", "test-admin",
		`{"projectId":`+strconv.FormatInt(project.ID, 10)+`,"title":"t","content":"c"}`)
	var created struct {
		Task  aiTaskDTO `json:"task"`
		Token string    `json:"token"`
	}
	decodeInto(t, recorder, &created)
	path := "/api/ai/tasks/" + strconv.FormatInt(created.Task.ID, 10) + "/results"

	first := harness.call(t, http.MethodPost, path, created.Token, `{"result":"ok","status":2}`)
	// Reuse the same key through a manual header, since call() does not accept headers.
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"result":"ok","status":2}`))
	request.Header.Set("Authorization", "Bearer "+created.Token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "same-key")
	recorder = httptest.NewRecorder()
	harness.handler.ServeHTTP(recorder, request)
	_ = first

	runsBefore, _ := db.ListAITaskRuns(created.Task.ID, 10, 0)

	request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"result":"ok","status":2}`))
	request.Header.Set("Authorization", "Bearer "+created.Token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "same-key")
	second := httptest.NewRecorder()
	harness.handler.ServeHTTP(second, request)
	if second.Code != http.StatusOK {
		t.Fatalf("idempotent callback status = %d: %s", second.Code, second.Body.String())
	}
	var body struct {
		Duplicate bool `json:"duplicate"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Duplicate {
		t.Fatalf("second callback was not marked duplicate: %s", second.Body.String())
	}
	runsAfter, _ := db.ListAITaskRuns(created.Task.ID, 10, 0)
	if len(runsAfter) != len(runsBefore) {
		t.Fatalf("idempotency added a run: %d -> %d", len(runsBefore), len(runsAfter))
	}
}
