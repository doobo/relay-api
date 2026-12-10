package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Codex runs tasks with the OpenAI Codex CLI in non-interactive mode
// (`codex exec --json`). Sessions are resumed by passing the recorded thread
// id to `codex exec resume`.
type Codex struct {
	Bin              string
	Model            string
	Sandbox          string
	Auto             bool
	BypassSandbox    bool
	SkipGitRepoCheck bool
	ExtraArgs        []string
	WorkdirRoot      string
	MaxOutput        int
}

func NewCodex(bin, model, sandbox string, auto, bypassSandbox, skipGitRepoCheck bool, extra []string, workdirRoot string) *Codex {
	if bin == "" {
		bin = "codex"
	}
	if sandbox == "" {
		sandbox = "workspace-write"
	}
	return &Codex{
		Bin: bin, Model: model, Sandbox: sandbox,
		Auto: auto, BypassSandbox: bypassSandbox, SkipGitRepoCheck: skipGitRepoCheck,
		ExtraArgs: extra, WorkdirRoot: workdirRoot, MaxOutput: 64 << 10,
	}
}

func (c *Codex) Name() string { return "codex" }

func (c *Codex) Validate() error {
	if c.Bin == "" {
		return errors.New("codex.bin is required")
	}
	switch c.Sandbox {
	case "read-only", "workspace-write", "danger-full-access":
	default:
		return fmt.Errorf("invalid codex.sandbox %q: use read-only, workspace-write or danger-full-access", c.Sandbox)
	}
	return nil
}

// commandArgs builds the argv for a task. The prompt is passed on stdin with
// "-", which avoids the platform command-line length limit for long prompts.
func (c *Codex) commandArgs(task Task) []string {
	var args []string
	if c.Auto && !c.BypassSandbox {
		// -a is a top-level option in the CLI, so it has to precede the
		// "exec" subcommand.
		args = append(args, "-a", "never")
	}
	if task.SessionID != "" {
		args = append(args, "exec", "resume")
	} else {
		args = append(args, "exec")
	}
	args = append(args, "--json")
	if c.SkipGitRepoCheck {
		args = append(args, "--skip-git-repo-check")
	}
	if c.BypassSandbox {
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	} else if task.SessionID == "" {
		// The sandbox is stored with the thread, so it only has to be set
		// when the thread is created.
		args = append(args, "--sandbox", c.Sandbox)
	}
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	if task.SessionID == "" && task.Workdir != "" {
		args = append(args, "--cd", task.Workdir)
	}
	args = append(args, c.ExtraArgs...)
	if task.SessionID != "" {
		args = append(args, task.SessionID)
	}
	args = append(args, "-")
	return args
}

func (c *Codex) Run(ctx context.Context, task Task) Result {
	start := time.Now()
	if err := c.validateWorkdir(task.Workdir); err != nil {
		return Result{ExitCode: -1, Duration: time.Since(start), Error: err}
	}
	args := c.commandArgs(task)

	cmd := exec.CommandContext(ctx, c.Bin, args...)
	cmd.Dir = task.Workdir
	cmd.Env = sanitizedEnv()
	cmd.Stdin = strings.NewReader(task.Prompt)
	var stdout, stderr tailBuffer
	stdout.limit = c.MaxOutput
	stderr.limit = c.MaxOutput
	events := &codexEvents{}
	cmd.Stdout = io.MultiWriter(&stdout, events)
	cmd.Stderr = &stderr

	err := cmd.Run()
	events.flush()
	result := Result{
		Duration:  time.Since(start),
		SessionID: events.threadID,
		Output:    events.transcript(),
	}
	if result.Output == "" {
		result.Output = strings.TrimSpace(string(stdout.Bytes()))
	}
	if err != nil {
		result.ExitCode = -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		}
		detail := strings.TrimSpace(string(stderr.Bytes()))
		if detail == "" {
			detail = strings.TrimSpace(string(stdout.Bytes()))
		}
		if ctx.Err() != nil {
			result.Error = fmt.Errorf("codex timed out or cancelled: %w", ctx.Err())
		} else {
			result.Error = fmt.Errorf("codex exit %d: %s", result.ExitCode, tailString(err.Error()+"\n"+detail, 4096))
		}
	}
	return result
}

func (c *Codex) validateWorkdir(workdir string) error {
	if strings.TrimSpace(workdir) == "" {
		return errors.New("project workdir is empty")
	}
	info, err := os.Stat(workdir)
	if err != nil {
		return fmt.Errorf("project workdir: %w", err)
	}
	if !info.IsDir() {
		return errors.New("project workdir is not a directory")
	}
	if c.WorkdirRoot != "" {
		root, err := filepath.Abs(c.WorkdirRoot)
		if err != nil {
			return err
		}
		target, err := filepath.Abs(workdir)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, target)
		if err != nil || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("workdir %s is outside workdir_root %s", target, root)
		}
	}
	return nil
}

// codexEvents consumes the JSONL stream incrementally so thread.started is
// seen even when stdout exceeds the retained output tail.
type codexEvents struct {
	pending  []byte
	threadID string
	messages []string
	failures []string
}

func (e *codexEvents) Write(p []byte) (int, error) {
	e.pending = append(e.pending, p...)
	for {
		index := bytes.IndexByte(e.pending, '\n')
		if index < 0 {
			break
		}
		line := e.pending[:index]
		e.pending = e.pending[index+1:]
		e.handleLine(line)
	}
	return len(p), nil
}

func (e *codexEvents) handleLine(line []byte) {
	var event struct {
		Type     string `json:"type"`
		ThreadID string `json:"thread_id"`
		Message  string `json:"message"`
		Error    struct {
			Message string `json:"message"`
		} `json:"error"`
		Item struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"item"`
	}
	if json.Unmarshal(bytes.TrimSpace(line), &event) != nil {
		return
	}
	switch event.Type {
	case "thread.started":
		if event.ThreadID != "" {
			e.threadID = event.ThreadID
		}
	case "item.completed":
		if event.Item.Type == "agent_message" && event.Item.Text != "" {
			e.messages = append(e.messages, event.Item.Text)
		}
	case "error":
		if event.Message != "" {
			e.failures = append(e.failures, event.Message)
		}
	case "turn.failed":
		if event.Error.Message != "" {
			e.failures = append(e.failures, event.Error.Message)
		}
	}
}

func (e *codexEvents) transcript() string {
	parts := make([]string, 0, len(e.messages)+len(e.failures))
	parts = append(parts, e.messages...)
	parts = append(parts, e.failures...)
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

// flush handles a trailing line without a newline (defensive; codex always
// terminates JSONL records with a newline).
func (e *codexEvents) flush() {
	if len(bytes.TrimSpace(e.pending)) > 0 {
		e.handleLine(e.pending)
	}
	e.pending = nil
}

var _ io.Writer = (*codexEvents)(nil)
