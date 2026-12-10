package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"relay-api/internal/executor/adapter"
	"relay-api/internal/util"
)

const Version = "1.0.0"

// Runner owns the executor loop.
type Runner struct {
	cfg    Config
	client *Client
	engine adapter.Adapter
	state  State
	once   bool
	runCtx context.Context
}

func NewRunner(cfg Config, once bool) (*Runner, error) {
	engine, err := newAdapter(cfg)
	if err != nil {
		return nil, err
	}
	return &Runner{cfg: cfg, engine: engine, once: once}, nil
}

func newAdapter(cfg Config) (adapter.Adapter, error) {
	switch strings.ToLower(cfg.Adapter) {
	case "", "opencode":
		auto := true
		if cfg.Opencode.Auto != nil {
			auto = *cfg.Opencode.Auto
		}
		engine := adapter.NewOpencode(cfg.Opencode.Bin, cfg.Opencode.Model, cfg.Opencode.Agent,
			auto, cfg.Opencode.Standalone, cfg.Opencode.ExtraArgs, cfg.WorkdirRoot)
		if err := engine.Validate(); err != nil {
			return nil, err
		}
		return engine, nil
	case "codex":
		auto := true
		if cfg.Codex.Auto != nil {
			auto = *cfg.Codex.Auto
		}
		skipGit := true
		if cfg.Codex.SkipGitRepoCheck != nil {
			skipGit = *cfg.Codex.SkipGitRepoCheck
		}
		engine := adapter.NewCodex(cfg.Codex.Bin, cfg.AdapterModel(), cfg.Codex.Sandbox,
			auto, cfg.Codex.BypassSandbox, skipGit, cfg.Codex.ExtraArgs, cfg.WorkdirRoot)
		if err := engine.Validate(); err != nil {
			return nil, err
		}
		return engine, nil
	default:
		return nil, fmt.Errorf("unknown adapter %q", cfg.Adapter)
	}
}

func (r *Runner) Run(ctx context.Context) error {
	r.runCtx = ctx
	state, err := LoadState(r.cfg.StateFile)
	if err != nil {
		return err
	}
	r.state = state
	if r.state.InstanceID == "" {
		if r.cfg.InstanceID != "" {
			r.state.InstanceID = r.cfg.InstanceID
		} else {
			r.state.InstanceID = util.RandomToken(24)
		}
	}
	if r.cfg.Group == "" {
		r.cfg.Group = "default"
	}
	if r.cfg.Token == "" && r.state.Token != "" {
		r.cfg.Token = r.state.Token
	}
	if err := r.cfg.Validate(); err != nil {
		return err
	}
	r.client = NewClient(r.cfg)
	token := r.cfg.Token
	if token == "" {
		token = r.state.Token
	}
	if token == "" {
		if r.cfg.EnrollmentToken == "" {
			return errors.New("no executor token and no enrollment token; copy the enrollment command from AI Tasks")
		}
		response, err := r.client.Register(ctx, r.cfg.EnrollmentToken, RegisterRequest{
			InstanceID: r.state.InstanceID, Name: r.cfg.Name, Group: r.cfg.Group,
			Adapter: r.cfg.Adapter, Model: r.cfg.AdapterModel(), Transport: r.cfg.Transport, Version: Version,
			Hostname: hostname(), MaxConcurrency: r.cfg.MaxConcurrency,
		})
		if err != nil {
			return fmt.Errorf("auto register: %w", err)
		}
		token = response.Token
		if response.Name != "" {
			r.cfg.Name = response.Name
		}
		if response.Group != "" {
			r.cfg.Group = response.Group
		}
		r.applyServerHeartbeat(response.HeartbeatSeconds)
		slog.Info("executor registered", "executor_id", response.ExecutorID, "name", r.cfg.Name, "group", r.cfg.Group)
	}
	r.client.SetToken(token)
	r.state.Token = token
	r.state.Name = r.cfg.Name
	r.state.Group = r.cfg.Group
	r.state.Transport = r.cfg.Transport
	if r.state.ExecutorID == 0 && len(r.state.Token) > 0 {
		// executor id is informational; hello returns it next.
	}
	if err := SaveState(r.cfg.StateFile, r.state); err != nil {
		slog.Warn("save executor state", "error", err)
	}
	if hello, err := r.client.Hello(ctx, HelloRequest{
		Version: Version, Hostname: hostname(), Group: r.cfg.Group,
		Adapter: r.cfg.Adapter, Model: r.cfg.AdapterModel(), Transport: r.cfg.Transport, MaxConcurrency: r.cfg.MaxConcurrency,
	}); err != nil {
		return fmt.Errorf("hello: %w", err)
	} else {
		r.state.ExecutorID = hello.ExecutorID
		if hello.Group != "" {
			r.cfg.Group = hello.Group
		}
		r.applyServerHeartbeat(hello.HeartbeatSeconds)
		r.state.Group = r.cfg.Group
		_ = SaveState(r.cfg.StateFile, r.state)
		slog.Info("executor started", "executor_id", hello.ExecutorID, "group", r.cfg.Group,
			"transport", r.cfg.Transport, "model", r.cfg.AdapterModel(),
			"heartbeat", r.cfg.Heartbeat.String())
	}
	if r.once {
		task, err := r.client.Claim(ctx, 0)
		if err != nil {
			return err
		}
		if task == nil {
			return nil
		}
		return r.execute(ctx, task)
	}
	backoff := time.Second
	for ctx.Err() == nil {
		err := r.serve(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			slog.Warn("executor transport failed", "transport", r.cfg.Transport, "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
	return nil
}

func (r *Runner) serve(ctx context.Context) error {
	switch r.cfg.Transport {
	case "websocket":
		return r.client.WS(ctx, r.handleTask)
	case "poll":
		ticker := time.NewTicker(r.cfg.PollInterval)
		defer ticker.Stop()
		for {
			task, err := r.client.Claim(ctx, 0)
			if err != nil {
				return err
			}
			if task != nil {
				if err := r.execute(ctx, task); err != nil {
					slog.Warn("execute task", "error", err)
				}
			}
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		}
	default:
		return r.client.Events(ctx, r.handleTask)
	}
}

func (r *Runner) handleTask(task *ClaimedTask) {
	if task == nil {
		return
	}
	parent := r.runCtx
	if parent == nil {
		parent = context.Background()
	}
	if err := r.execute(parent, task); err != nil {
		slog.Warn("execute task", "task_id", task.Task.ID, "error", err)
	}
}

func (r *Runner) execute(parent context.Context, claim *ClaimedTask) error {
	ctx, cancel := context.WithTimeout(parent, r.cfg.TaskTimeout)
	defer cancel()
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	defer stopHeartbeat()
	go r.heartbeatLoop(heartbeatCtx, claim)

	task := adapter.Task{
		TaskID: claim.Task.ID, ExecutionID: claim.ExecutionID,
		ProjectCode: claim.Task.Project.Code, ProjectName: claim.Task.Project.Name,
		Workdir: claim.Task.Project.Workdir, Title: claim.Task.Title,
		Prompt: claim.Task.Prompt, Timeout: r.cfg.TaskTimeout,
	}
	if claim.Task.SessionID != nil {
		task.SessionID = *claim.Task.SessionID
	}
	slog.Info("task started", "task_id", task.TaskID, "execution_id", task.ExecutionID, "session", task.SessionID)
	result := r.engine.Run(ctx, task)
	stopHeartbeat()
	if result.Error != nil {
		slog.Warn("task failed", "task_id", task.TaskID, "exit_code", result.ExitCode,
			"error", result.Error, "output_tail", tailText(result.Output, 4096))
		_ = r.client.Fail(context.Background(), FailRequest{
			ExecutionID: claim.ExecutionID, ClaimToken: claim.ClaimToken,
			Error: result.Error.Error(), ExitCode: result.ExitCode,
			DurationMs: result.Duration.Milliseconds(), OutputTail: result.Output,
		})
		return result.Error
	}
	if result.SessionID != "" && result.SessionID != task.SessionID {
		slog.Info("task session", "task_id", task.TaskID, "session", result.SessionID)
	}
	err := r.client.Result(context.Background(), ResultRequest{
		ExecutionID: claim.ExecutionID, ClaimToken: claim.ClaimToken,
		SessionID: result.SessionID, ExitCode: result.ExitCode,
		DurationMs: result.Duration.Milliseconds(), Result: result.Output,
		Comment: "opencode run completed",
	})
	if err != nil {
		return err
	}
	slog.Info("task finished", "task_id", task.TaskID, "exit_code", result.ExitCode)
	return nil
}

func (r *Runner) heartbeatLoop(ctx context.Context, claim *ClaimedTask) {
	ticker := time.NewTicker(r.cfg.Heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.client.Heartbeat(ctx, HeartbeatRequest{
				ExecutionID: claim.ExecutionID, ClaimToken: claim.ClaimToken,
			}); err != nil {
				slog.Warn("heartbeat failed", "task_id", claim.Task.ID, "error", err)
			}
		}
	}
}

func (r *Runner) applyServerHeartbeat(seconds int) {
	if seconds <= 0 {
		return
	}
	server := time.Duration(seconds) * time.Second
	// Honor a shorter locally configured interval so a failing heartbeat can
	// be noticed (and retried) well inside the server-side claim lease.
	if r.cfg.Heartbeat <= 0 || server < r.cfg.Heartbeat {
		r.cfg.Heartbeat = server
	}
}

func hostname() string {
	value, err := os.Hostname()
	if err != nil || value == "" {
		return "executor"
	}
	return value
}

func tailText(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	return value[len(value)-limit:]
}
