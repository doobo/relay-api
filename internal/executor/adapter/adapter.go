package adapter

import (
	"context"
	"time"
)

// Task is the adapter-facing view of one claimed task.
type Task struct {
	TaskID      int64
	ExecutionID int64
	ProjectCode string
	ProjectName string
	Workdir     string
	Title       string
	Prompt      string
	SessionID   string
	Timeout     time.Duration
}

// Result is returned by an adapter after the tool exits.
type Result struct {
	SessionID string
	ExitCode  int
	Duration  time.Duration
	Output    string
	Error     error
}

// Adapter runs one concrete tool (opencode, codex, ...).
type Adapter interface {
	Name() string
	Validate() error
	Run(ctx context.Context, task Task) Result
}
