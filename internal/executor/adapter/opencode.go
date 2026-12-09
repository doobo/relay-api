package adapter

import (
	"bufio"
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

// Opencode is the default adapter. It invokes `opencode run --format json`.
type Opencode struct {
	Bin         string
	Model       string
	Agent       string
	Auto        bool
	Standalone  bool
	ExtraArgs   []string
	WorkdirRoot string
	MaxOutput   int
}

func NewOpencode(bin, model, agent string, auto, standalone bool, extra []string, workdirRoot string) *Opencode {
	if bin == "" {
		bin = "opencode"
	}
	return &Opencode{Bin: bin, Model: model, Agent: agent, Auto: auto,
		Standalone: standalone, ExtraArgs: extra, WorkdirRoot: workdirRoot, MaxOutput: 64 << 10}
}

func (o *Opencode) Name() string { return "opencode" }

func (o *Opencode) Validate() error {
	if o.Bin == "" {
		return errors.New("opencode.bin is required")
	}
	return nil
}

func (o *Opencode) Run(ctx context.Context, task Task) Result {
	start := time.Now()
	if err := o.validateWorkdir(task.Workdir); err != nil {
		return Result{ExitCode: -1, Duration: time.Since(start), Error: err}
	}
	title := fmt.Sprintf("[%s#%d] %s #%d", task.ProjectCode, task.TaskID, task.Title, task.ExecutionID)
	args := []string{"run", "--format", "json"}
	if o.Auto {
		args = append(args, "--auto")
	}
	if o.Standalone {
		args = append(args, "--standalone")
	}
	if task.SessionID != "" {
		args = append(args, "--session", task.SessionID)
	}
	if o.Model != "" {
		args = append(args, "--model", o.Model)
	}
	if o.Agent != "" {
		args = append(args, "--agent", o.Agent)
	}
	args = append(args, "--title", title)
	args = append(args, o.ExtraArgs...)
	args = append(args, "--", task.Prompt)

	cmd := exec.CommandContext(ctx, o.Bin, args...)
	cmd.Dir = task.Workdir
	cmd.Env = sanitizedEnv()
	var stdout, stderr tailBuffer
	stdout.limit = o.MaxOutput
	stderr.limit = o.MaxOutput
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	result := Result{Duration: time.Since(start), Output: strings.TrimSpace(string(stdout.Bytes()) + "\n" + string(stderr.Bytes()))}
	if err != nil {
		result.ExitCode = -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		}
		if ctx.Err() != nil {
			result.Error = fmt.Errorf("opencode timed out or cancelled: %w", ctx.Err())
		} else {
			result.Error = fmt.Errorf("opencode exit %d: %s", result.ExitCode, tailString(err.Error(), 4096))
		}
	}
	result.SessionID = parseSessionID(stdout.Bytes())
	if result.SessionID == "" {
		result.SessionID = o.findSessionByTitle(ctx, task.Workdir, title)
	}
	return result
}

func (o *Opencode) validateWorkdir(workdir string) error {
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
	if o.WorkdirRoot != "" {
		root, err := filepath.Abs(o.WorkdirRoot)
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

func parseSessionID(output []byte) string {
	scanner := bufio.NewScanner(bytes.NewReader(output))
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	for scanner.Scan() {
		var value any
		if err := json.Unmarshal(scanner.Bytes(), &value); err != nil {
			continue
		}
		if id := findSession(value); id != "" {
			return id
		}
	}
	var value any
	if json.Unmarshal(output, &value) == nil {
		return findSession(value)
	}
	return ""
}

func findSession(value any) string {
	switch node := value.(type) {
	case map[string]any:
		for _, key := range []string{"sessionID", "sessionId", "session_id"} {
			if id, ok := node[key].(string); ok && id != "" {
				return id
			}
		}
		if session, ok := node["session"].(map[string]any); ok {
			if id, ok := session["id"].(string); ok && id != "" {
				return id
			}
		}
		for _, child := range node {
			if id := findSession(child); id != "" {
				return id
			}
		}
	case []any:
		for _, child := range node {
			if id := findSession(child); id != "" {
				return id
			}
		}
	}
	return ""
}

func (o *Opencode) findSessionByTitle(ctx context.Context, workdir, title string) string {
	listCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(listCtx, o.Bin, "session", "list", "--format", "json", "-n", "20")
	cmd.Dir = workdir
	cmd.Env = sanitizedEnv()
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	var value any
	if json.Unmarshal(output, &value) != nil {
		return ""
	}
	return findSessionByTitle(value, title)
}

func findSessionByTitle(value any, title string) string {
	switch node := value.(type) {
	case map[string]any:
		if nodeTitle, _ := node["title"].(string); nodeTitle == title {
			if id, _ := node["id"].(string); id != "" {
				return id
			}
		}
		for _, child := range node {
			if id := findSessionByTitle(child, title); id != "" {
				return id
			}
		}
	case []any:
		for _, child := range node {
			if id := findSessionByTitle(child, title); id != "" {
				return id
			}
		}
	}
	return ""
}

func sanitizedEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name := entry
		if index := strings.IndexByte(entry, '='); index >= 0 {
			name = entry[:index]
		}
		if strings.HasPrefix(name, "RELAY_EXECUTOR_TOKEN") ||
			strings.HasPrefix(name, "RELAY_ENROLLMENT_TOKEN") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

type tailBuffer struct {
	limit int
	buf   []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if b.limit > 0 && len(b.buf) > b.limit {
		b.buf = b.buf[len(b.buf)-b.limit:]
	}
	return len(p), nil
}

func (b *tailBuffer) Bytes() []byte { return b.buf }

func tailString(value string, limit int) string {
	if limit > 0 && len(value) > limit {
		return value[len(value)-limit:]
	}
	return value
}

var _ io.Writer = (*tailBuffer)(nil)
