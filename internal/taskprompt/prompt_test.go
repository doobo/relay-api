package taskprompt

import (
	"strings"
	"testing"
)

func TestRenderDefaultTemplates(t *testing.T) {
	data := Data{
		ProjectCode: "AI-DEV",
		ProjectName: "AI Dev",
		Workdir:     "/srv/ai-dev",
		TaskID:      42,
		TaskPrefix:  Prefix("AI-DEV", 42),
		TaskTitle:   "Fix login",
		TaskContent: "Fix the timeout",
		CallbackURL: "https://relay.test/api/ai/tasks/42/results",
		TaskURL:     "https://relay.test/api/ai/tasks/42",
		CommentURL:  "https://relay.test/api/ai/tasks/42/comments",
		Token:       "att_secret",
		LastResult:  "previous result",
		LastComment: "please add a test",
	}
	for _, kind := range []string{KindExecute, KindContinue, KindVerify} {
		prompt, err := Render(kind, "", data)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if !strings.Contains(prompt, "AI-DEV") || !strings.Contains(prompt, "42") ||
			!strings.Contains(prompt, data.Token) {
			t.Fatalf("%s prompt missing core fields:\n%s", kind, prompt)
		}
	}
	if got := Prefix("AI-DEV", 42); got != "[AI-DEV#42]" {
		t.Fatalf("prefix = %q", got)
	}
}

func TestCustomTemplateAndValidation(t *testing.T) {
	got, err := Render(KindExecute, "custom {{.TaskPrefix}} / {{.Workdir}}", Data{
		TaskPrefix: "[P#1]", Workdir: "/w",
	})
	if err != nil {
		t.Fatalf("render custom: %v", err)
	}
	if got != "custom [P#1] / /w\n" {
		t.Fatalf("custom = %q", got)
	}
	if err := ValidateTemplate("{{.NoSuchField}}"); err == nil {
		t.Fatal("unknown placeholder was accepted")
	}
	if err := ValidateTemplate("{{.TaskPrefix"); err == nil {
		t.Fatal("syntax error was accepted")
	}
}
