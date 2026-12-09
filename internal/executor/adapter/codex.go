package adapter

import (
	"context"
	"errors"
)

// Codex is reserved for a future adapter. Keeping the type here documents the
// extension point without pulling codex flags into the controller.
type Codex struct{}

func (Codex) Name() string { return "codex" }

func (Codex) Validate() error { return errors.New("codex adapter is not implemented yet") }

func (Codex) Run(context.Context, Task) Result {
	return Result{ExitCode: -1, Error: errors.New("codex adapter is not implemented yet")}
}
