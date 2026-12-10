package adapter

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCodexCommandArgs(t *testing.T) {
	base := NewCodex("codex", "", "workspace-write", true, false, true, nil, "")

	if err := base.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}

	fresh := base.commandArgs(Task{Workdir: `D:\work`})
	wantFresh := []string{
		"-a", "never", "exec", "--json", "--skip-git-repo-check",
		"--sandbox", "workspace-write", "--cd", `D:\work`, "-",
	}
	if !reflect.DeepEqual(fresh, wantFresh) {
		t.Fatalf("fresh args:\n got %v\nwant %v", fresh, wantFresh)
	}

	resumed := base.commandArgs(Task{Workdir: `D:\work`, SessionID: "01a25dea-f83c-7d50-8dcf-727d0e0b8ded"})
	wantResumed := []string{
		"-a", "never", "exec", "resume", "--json", "--skip-git-repo-check",
		"01a25dea-f83c-7d50-8dcf-727d0e0b8ded", "-",
	}
	if !reflect.DeepEqual(resumed, wantResumed) {
		t.Fatalf("resume args:\n got %v\nwant %v", resumed, wantResumed)
	}

	modeled := NewCodex("C:\\bin\\codex.exe", "gpt-6-luna", "read-only", false, false, false, []string{"--color", "never"}, "")
	args := modeled.commandArgs(Task{Workdir: `D:\work`, SessionID: "abc"})
	wantModeled := []string{
		"exec", "resume", "--json", "--model", "gpt-6-luna",
		"--color", "never", "abc", "-",
	}
	if !reflect.DeepEqual(args, wantModeled) {
		t.Fatalf("modeled args:\n got %v\nwant %v", args, wantModeled)
	}

	bypass := NewCodex("codex", "", "workspace-write", true, true, true, nil, "").commandArgs(Task{Workdir: `D:\work`})
	wantBypass := []string{
		"exec", "--json", "--skip-git-repo-check",
		"--dangerously-bypass-approvals-and-sandbox", "--cd", `D:\work`, "-",
	}
	if !reflect.DeepEqual(bypass, wantBypass) {
		t.Fatalf("bypass args:\n got %v\nwant %v", bypass, wantBypass)
	}
}

func TestCodexValidateRejectsUnknownSandbox(t *testing.T) {
	adapter := NewCodex("codex", "", "no-sandbox", true, false, true, nil, "")
	if err := adapter.Validate(); err == nil {
		t.Fatal("expected invalid sandbox to be rejected")
	}
}

func TestCodexEventsParseThreadAndMessages(t *testing.T) {
	events := &codexEvents{}
	lines := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th_123"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"first"}}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"echo hi","aggregated_output":"hi\n"}}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"second"}}`,
		`{"type":"turn.completed",` + `"usage":{"input_tokens":1}}`,
	}, "\n") + "\n"

	half := len(lines) / 2
	for _, chunk := range []string{lines[:half], lines[half:]} {
		if _, err := events.Write([]byte(chunk)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	events.flush()

	if events.threadID != "th_123" {
		t.Fatalf("thread id = %q", events.threadID)
	}
	if got, want := events.transcript(), "first\n\nsecond"; got != want {
		t.Fatalf("transcript = %q, want %q", got, want)
	}

	failure := &codexEvents{}
	failure.handleLine([]byte(`{"type":"turn.failed","error":{"message":"model rejected"}}`))
	if got, want := failure.transcript(), "model rejected"; got != want {
		t.Fatalf("failure transcript = %q, want %q", got, want)
	}
}

// TestCodexRunLive exercises the real CLI. It is skipped unless
// RELAY_CODEX_LIVE=1, so `go test ./...` stays offline and free.
func TestCodexRunLive(t *testing.T) {
	if os.Getenv("RELAY_CODEX_LIVE") != "1" {
		t.Skip("set RELAY_CODEX_LIVE=1 to run the live codex adapter test")
	}
	workdir := t.TempDir()
	model := os.Getenv("RELAY_CODEX_LIVE_MODEL")
	adapter := NewCodex("codex", model, "workspace-write", true, false, true, nil, "")

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	first := adapter.Run(ctx, Task{
		TaskID: 1, ExecutionID: 1, Workdir: workdir,
		Prompt: "Reply with exactly: OK",
	})
	if first.Error != nil {
		t.Fatalf("first run failed: %v (output: %s)", first.Error, first.Output)
	}
	if first.SessionID == "" {
		t.Fatalf("first run returned no session id (output: %s)", first.Output)
	}
	if !strings.Contains(first.Output, "OK") {
		t.Fatalf("unexpected first output: %q", first.Output)
	}

	second := adapter.Run(ctx, Task{
		TaskID: 1, ExecutionID: 2, Workdir: workdir, SessionID: first.SessionID,
		Prompt: "What did you reply before? Answer with just that word.",
	})
	if second.Error != nil {
		t.Fatalf("resume failed: %v (output: %s)", second.Error, second.Output)
	}
	if second.SessionID != first.SessionID {
		t.Fatalf("resume returned session %q, want %q", second.SessionID, first.SessionID)
	}
}

func TestCodexEventWriterMatchesJSONL(t *testing.T) {
	// Guard against the parser silently drifting from the CLI's event shape.
	line, _ := json.Marshal(map[string]any{"type": "thread.started", "thread_id": "abc"})
	events := &codexEvents{}
	_, _ = events.Write(append(line, '\n'))
	if events.threadID != "abc" {
		t.Fatalf("thread id = %q", events.threadID)
	}
}
