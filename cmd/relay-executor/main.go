// Command relay-executor claims AI tasks from a relay-api server and runs them
// with a configurable adapter (opencode by default).
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"relay-api/internal/executor"
)

func main() {
	var (
		configPath   = flag.String("config", "", "path to executor JSON config")
		server       = flag.String("server", "", "relay-api base URL")
		token        = flag.String("token", "", "executor token (aex_...)")
		tokenFile    = flag.String("token-file", "", "file containing the executor token")
		enroll       = flag.String("enroll-token", "", "enrollment token (aer_...) for first registration")
		enrollAlt    = flag.String("enrollment-token", "", "alias for --enroll-token")
		enrollFile   = flag.String("enroll-token-file", "", "file containing the enrollment token")
		name         = flag.String("name", "", "executor name")
		group        = flag.String("group", "", "executor group (default: default)")
		adapter      = flag.String("adapter", "", "adapter name (opencode or codex)")
		transport    = flag.String("transport", "", "h2, websocket or poll")
		poll         = flag.String("poll-interval", "", "poll interval, e.g. 5s")
		maxConc      = flag.Int("max-concurrency", 0, "maximum concurrent tasks (default 1)")
		workdir      = flag.String("workdir-root", "", "allowed project workdir root")
		stateFile    = flag.String("state-file", "", "local state file")
		openBin      = flag.String("opencode-bin", "", "opencode executable")
		codexBin     = flag.String("codex-bin", "", "codex executable")
		codexSandbox = flag.String("codex-sandbox", "", "codex sandbox: read-only, workspace-write or danger-full-access")
		codexBypass  = flag.Bool("codex-bypass-sandbox", false, "codex: dangerously bypass approvals and sandbox")
		model        = flag.String("model", "", "model for the configured adapter")
		agent        = flag.String("agent", "", "opencode agent")
		noAuto       = flag.Bool("no-auto", false, "disable opencode --auto")
		standalone   = flag.Bool("standalone", false, "run opencode with --standalone")
		logLevel     = flag.String("log-level", "", "debug, info, warn or error")
		once         = flag.Bool("once", false, "claim and run one task, then exit")
		version      = flag.Bool("version", false, "print version")
	)
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	if err := flag.CommandLine.Parse(args); err != nil {
		fatal(err)
	}
	if *version {
		fmt.Println(executor.Version)
		return
	}

	cfg, err := executor.Load(*configPath)
	if err != nil {
		fatal(err)
	}
	visited := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if visited["server"] {
		cfg.ServerURL = *server
	}
	if visited["token"] {
		cfg.Token = *token
	}
	if visited["token-file"] {
		cfg.TokenFile = *tokenFile
	}
	if visited["enroll-token"] || visited["enrollment-token"] {
		if *enroll != "" {
			cfg.EnrollmentToken = *enroll
		} else {
			cfg.EnrollmentToken = *enrollAlt
		}
	}
	if visited["enroll-token-file"] {
		cfg.EnrollmentFile = *enrollFile
	}
	if visited["name"] {
		cfg.Name = *name
	}
	if visited["group"] {
		cfg.Group = *group
	}
	if visited["adapter"] {
		cfg.Adapter = *adapter
	}
	if visited["transport"] {
		cfg.Transport = *transport
	}
	if visited["poll-interval"] {
		if d, err := time.ParseDuration(*poll); err == nil {
			cfg.PollInterval = d
		} else {
			fatal(fmt.Errorf("invalid poll interval: %w", err))
		}
	}
	if visited["max-concurrency"] {
		cfg.MaxConcurrency = *maxConc
	}
	if visited["workdir-root"] {
		cfg.WorkdirRoot = *workdir
	}
	if visited["state-file"] {
		cfg.StateFile = *stateFile
	}
	if visited["opencode-bin"] {
		cfg.Opencode.Bin = *openBin
	}
	if visited["codex-bin"] {
		cfg.Codex.Bin = *codexBin
	}
	if visited["codex-sandbox"] {
		cfg.Codex.Sandbox = *codexSandbox
	}
	if visited["codex-bypass-sandbox"] {
		cfg.Codex.BypassSandbox = *codexBypass
	}
	if visited["model"] {
		cfg.Model = *model
		cfg.Opencode.Model = *model
		cfg.Codex.Model = *model
	}
	if visited["agent"] {
		cfg.Opencode.Agent = *agent
	}
	if visited["no-auto"] {
		value := !*noAuto
		cfg.Opencode.Auto = &value
	}
	if visited["standalone"] {
		cfg.Opencode.Standalone = *standalone
	}
	if visited["log-level"] {
		cfg.LogLevel = *logLevel
	}
	setupLogger(cfg.LogLevel)

	runner, err := executor.NewRunner(cfg, *once)
	if err != nil {
		fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runner.Run(ctx); err != nil {
		fatal(err)
	}
}

func setupLogger(level string) {
	var slogLevel slog.Level
	switch level {
	case "debug":
		slogLevel = slog.LevelDebug
	case "warn":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	default:
		slogLevel = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slogLevel})))
}

func fatal(err error) {
	slog.Error("relay-executor", "error", err)
	os.Exit(1)
}
