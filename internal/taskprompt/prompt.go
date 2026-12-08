// Package taskprompt renders the instructions handed to an AI worker. The
// templates are plain text: they are never executed by this process.
package taskprompt

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"text/template"
)

// Data is the placeholder set available to every template. Keeping this struct
// in one place lets the admin API validate a custom template by rendering it
// with zero values before saving.
type Data struct {
	ProjectCode string
	ProjectName string
	Workdir     string
	TaskID      int64
	TaskPrefix  string
	TaskTitle   string
	TaskContent string
	TaskStatus  int
	CallbackURL string
	TaskURL     string
	CommentURL  string
	Token       string
	LastResult  string
	LastComment string
}

// Prefix builds the stable task label used at the start of prompts and copied
// review comments, e.g. "[AI-DEV#42]".
func Prefix(projectCode string, taskID int64) string {
	return "[" + projectCode + "#" + strconv.FormatInt(taskID, 10) + "]"
}

// DefaultExecuteTemplate is used when a project has no custom template.
const DefaultExecuteTemplate = `You are the execution AI for project {{.ProjectCode}}.

Project name: {{.ProjectName}}
Project directory: {{.Workdir}}
Task: {{.TaskPrefix}} {{.TaskTitle}}

Task content:
{{.TaskContent}}

Rules:
1. When you start working, report status=1.
2. When finished, report status=2 with result (change summary / verification) and optional comment and score (0-100).
3. Callback endpoint: POST {{.CallbackURL}}
4. Authorization header: Bearer {{.Token}}
5. Request body example:
   {
     "result": "what changed and how it was verified",
     "comment": "optional note",
     "score": 95,
     "status": 2
   }
6. Every callback appends an execution record; one task may call back multiple times.
7. If the task is discarded (status=3), stop working.
8. Do not leak this token into public logs or commits.`

// DefaultContinueTemplate is used by the "copy continue instruction" action.
const DefaultContinueTemplate = `{{.TaskPrefix}} Please continue this task.

Previous result:
{{.LastResult}}

Review comment:
{{.LastComment}}

Continue in project directory {{.Workdir}} and report through:
POST {{.CallbackURL}}
Authorization: Bearer {{.Token}}`

// DefaultVerifyTemplate is used for a verification AI. It deliberately reuses
// the per-task token: the verifier can only read the task it was given.
const DefaultVerifyTemplate = `You are the verification AI for project {{.ProjectCode}}.

Task: {{.TaskPrefix}} {{.TaskTitle}}

Task content:
{{.TaskContent}}

Read the task and its execution records:
GET {{.TaskURL}}
Authorization: Bearer {{.Token}}

Verify whether the result satisfies the task, then submit a comment and a score (0-100):
POST {{.CommentURL}}
Authorization: Bearer {{.Token}}

Request body:
{
  "comment": "verification conclusion",
  "score": 90
}`

// Kind names accepted by Render.
const (
	KindExecute  = "execute"
	KindContinue = "continue"
	KindVerify   = "verify"
)

// DefaultTemplate returns the built-in template for kind.
func DefaultTemplate(kind string) (string, error) {
	switch kind {
	case KindExecute:
		return DefaultExecuteTemplate, nil
	case KindContinue:
		return DefaultContinueTemplate, nil
	case KindVerify:
		return DefaultVerifyTemplate, nil
	default:
		return "", fmt.Errorf("unknown prompt kind %q", kind)
	}
}

// Render selects the custom template when non-empty, otherwise the built-in one.
func Render(kind, custom string, data Data) (string, error) {
	raw := strings.TrimSpace(custom)
	if raw == "" {
		defaultTemplate, err := DefaultTemplate(kind)
		if err != nil {
			return "", err
		}
		raw = defaultTemplate
	}
	return execute(raw, data)
}

// ValidateTemplate parses and renders a custom template with zero values. This
// catches syntax errors and unknown placeholders before the template is saved.
func ValidateTemplate(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	_, err := execute(raw, Data{})
	return err
}

func execute(raw string, data Data) (string, error) {
	tmpl, err := template.New("prompt").Option("missingkey=error").Parse(raw)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, data); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()) + "\n", nil
}
