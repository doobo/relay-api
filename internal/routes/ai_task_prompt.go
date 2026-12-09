package routes

import (
	"errors"
	"strconv"
	"strings"

	"relay-api/internal/db"
	"relay-api/internal/taskprompt"
	"relay-api/internal/util"
)

var errUnknownPromptKind = errors.New("unknown prompt kind")

type aiPromptPayload struct {
	Prefix      string
	CallbackURL string
	TaskURL     string
	CommentURL  string
	Token       string
	Prompt      string
}

// buildAITaskPrompt renders the execution/continue/verify prompt shared by the
// admin copy endpoint and the executor claim endpoint.
func buildAITaskPrompt(secrets *util.SecretBox, project db.AIProjectRow, task db.AITaskRow, kind, baseURL string) (aiPromptPayload, error) {
	if kind != taskprompt.KindExecute && kind != taskprompt.KindContinue && kind != taskprompt.KindVerify {
		return aiPromptPayload{}, errUnknownPromptKind
	}
	token, err := secrets.Decrypt(task.TokenEnc)
	if err != nil {
		return aiPromptPayload{}, err
	}
	taskURL := strings.TrimRight(baseURL, "/") + "/api/ai/tasks/" + strconv.FormatInt(task.ID, 10)
	payload := aiPromptPayload{
		Prefix:      taskprompt.Prefix(project.Code, task.ID),
		CallbackURL: taskURL + "/results",
		TaskURL:     taskURL,
		CommentURL:  taskURL + "/comments",
		Token:       token,
	}
	data := taskprompt.Data{
		ProjectCode: project.Code,
		ProjectName: project.Name,
		Workdir:     project.Workdir,
		TaskID:      task.ID,
		TaskPrefix:  payload.Prefix,
		TaskTitle:   task.Title,
		TaskContent: task.Content,
		TaskStatus:  task.Status,
		CallbackURL: payload.CallbackURL,
		TaskURL:     taskURL,
		CommentURL:  payload.CommentURL,
		Token:       token,
		LastResult:  derefString(task.LastResult),
		LastComment: derefString(task.LastComment),
	}
	custom := ""
	switch kind {
	case taskprompt.KindExecute, taskprompt.KindContinue:
		custom = derefString(project.PromptTemplate)
	case taskprompt.KindVerify:
		custom = derefString(project.VerifyPromptTemplate)
	}
	prompt, err := taskprompt.Render(kind, custom, data)
	if err != nil {
		return aiPromptPayload{}, err
	}
	payload.Prompt = prompt
	return payload, nil
}

// promptKind chooses continue when the task already has a session owned by the
// same executor, otherwise execute.
func promptKind(task db.AITaskRow, executorID int64) string {
	if task.SessionID != nil && task.SessionExecutorID != nil && *task.SessionExecutorID == executorID {
		return taskprompt.KindContinue
	}
	return taskprompt.KindExecute
}
