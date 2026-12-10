package executor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config is the relay-executor runtime configuration.
type Config struct {
	ServerURL        string         `json:"server_url"`
	Token            string         `json:"token"`
	TokenFile        string         `json:"token_file"`
	EnrollmentToken  string         `json:"enrollment_token"`
	EnrollmentFile   string         `json:"enrollment_token_file"`
	Name             string         `json:"name"`
	Group            string         `json:"group"`
	Adapter          string         `json:"adapter"`
	Transport        string         `json:"transport"`
	Model            string         `json:"model"`
	PollInterval     time.Duration  `json:"-"`
	PollIntervalText string         `json:"poll_interval"`
	MaxConcurrency   int            `json:"max_concurrency"`
	WorkdirRoot      string         `json:"workdir_root"`
	Heartbeat        time.Duration  `json:"-"`
	HeartbeatText    string         `json:"heartbeat_interval"`
	TaskTimeout      time.Duration  `json:"-"`
	TaskTimeoutText  string         `json:"task_timeout"`
	StateFile        string         `json:"state_file"`
	InstanceID       string         `json:"instance_id"`
	LogLevel         string         `json:"log_level"`
	Opencode         OpencodeConfig `json:"opencode"`
	Codex            CodexConfig    `json:"codex"`
}

type OpencodeConfig struct {
	Bin        string   `json:"bin"`
	Model      string   `json:"model"`
	Agent      string   `json:"agent"`
	Auto       *bool    `json:"auto"`
	Standalone bool     `json:"standalone"`
	ExtraArgs  []string `json:"extra_args"`
}

// CodexConfig configures the codex adapter (OpenAI Codex CLI).
type CodexConfig struct {
	Bin string `json:"bin"`
	// Model overrides the top-level model for codex; when empty, the
	// top-level model is reused (and if that is empty too, the Codex CLI
	// default model applies).
	Model string `json:"model"`
	// Sandbox is the workspace policy for new threads:
	// read-only, workspace-write (default) or danger-full-access.
	Sandbox string `json:"sandbox"`
	// Auto disables approval prompts (-a never); it defaults to true.
	Auto *bool `json:"auto"`
	// BypassSandbox maps to --dangerously-bypass-approvals-and-sandbox and
	// is intended only for externally isolated environments.
	BypassSandbox bool `json:"bypass_sandbox"`
	// SkipGitRepoCheck allows working outside a Git repository (default true).
	SkipGitRepoCheck *bool    `json:"skip_git_repo_check"`
	ExtraArgs        []string `json:"extra_args"`
}

// State is persisted locally after auto-registration.
type State struct {
	InstanceID string `json:"instance_id"`
	ExecutorID int64  `json:"executor_id"`
	Token      string `json:"token"`
	Name       string `json:"name"`
	Group      string `json:"group"`
	Transport  string `json:"transport"`
}

func DefaultConfig() Config {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "executor"
	}
	return Config{
		Name:           hostname,
		Group:          "default",
		Adapter:        "opencode",
		Transport:      "h2",
		PollInterval:   5 * time.Second,
		MaxConcurrency: 1,
		Heartbeat:      30 * time.Second,
		TaskTimeout:    time.Hour,
		LogLevel:       "info",
		StateFile:      defaultStateFile(),
		Opencode:       OpencodeConfig{Bin: "opencode"},
		Codex:          CodexConfig{Bin: "codex", Sandbox: "workspace-write"},
	}
}

func defaultStateFile() string {
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "relay-executor", "state.json")
	}
	return "relay-executor-state.json"
}

// Load reads a JSON config file (optional) and applies environment overrides.
func Load(path string) (Config, error) {
	cfg := DefaultConfig()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return cfg, err
		}
		if err == nil {
			if err := json.Unmarshal(data, &cfg); err != nil {
				return cfg, fmt.Errorf("parse config %s: %w", path, err)
			}
		}
	}
	applyEnv(&cfg)
	if cfg.Model != "" {
		cfg.Opencode.Model = cfg.Model
		// The top-level model is shared: when codex.model is not set
		// explicitly, codex uses the same value.
		if cfg.Codex.Model == "" {
			cfg.Codex.Model = cfg.Model
		}
	}
	if cfg.PollIntervalText != "" {
		if d, err := time.ParseDuration(cfg.PollIntervalText); err == nil {
			cfg.PollInterval = d
		}
	}
	if cfg.HeartbeatText != "" {
		if d, err := time.ParseDuration(cfg.HeartbeatText); err == nil {
			cfg.Heartbeat = d
		}
	}
	if cfg.TaskTimeoutText != "" {
		if d, err := time.ParseDuration(cfg.TaskTimeoutText); err == nil {
			cfg.TaskTimeout = d
		}
	}
	if cfg.TokenFile != "" {
		if data, err := os.ReadFile(cfg.TokenFile); err == nil {
			cfg.Token = strings.TrimSpace(string(data))
		}
	}
	if cfg.EnrollmentFile != "" {
		if data, err := os.ReadFile(cfg.EnrollmentFile); err == nil {
			cfg.EnrollmentToken = strings.TrimSpace(string(data))
		}
	}
	return cfg, nil
}

func applyEnv(cfg *Config) {
	set := func(key string, target *string) {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			*target = value
		}
	}
	set("RELAY_SERVER_URL", &cfg.ServerURL)
	set("RELAY_EXECUTOR_TOKEN", &cfg.Token)
	set("RELAY_EXECUTOR_TOKEN_FILE", &cfg.TokenFile)
	set("RELAY_ENROLLMENT_TOKEN", &cfg.EnrollmentToken)
	set("RELAY_ENROLLMENT_TOKEN_FILE", &cfg.EnrollmentFile)
	set("RELAY_EXECUTOR_NAME", &cfg.Name)
	set("RELAY_EXECUTOR_GROUP", &cfg.Group)
	set("RELAY_ADAPTER", &cfg.Adapter)
	set("RELAY_TRANSPORT", &cfg.Transport)
	set("RELAY_MODEL", &cfg.Model)
	set("RELAY_POLL_INTERVAL", &cfg.PollIntervalText)
	set("RELAY_HEARTBEAT_INTERVAL", &cfg.HeartbeatText)
	set("RELAY_TASK_TIMEOUT", &cfg.TaskTimeoutText)
	set("RELAY_WORKDIR_ROOT", &cfg.WorkdirRoot)
	set("RELAY_STATE_FILE", &cfg.StateFile)
	set("RELAY_INSTANCE_ID", &cfg.InstanceID)
	set("RELAY_LOG_LEVEL", &cfg.LogLevel)
	set("OPENCODE_BIN", &cfg.Opencode.Bin)
	set("OPENCODE_MODEL", &cfg.Opencode.Model)
	set("OPENCODE_AGENT", &cfg.Opencode.Agent)
	set("CODEX_BIN", &cfg.Codex.Bin)
	set("CODEX_MODEL", &cfg.Codex.Model)
	set("CODEX_SANDBOX", &cfg.Codex.Sandbox)
}

// AdapterModel returns the model reported to (and used with) the configured
// adapter. The top-level "model" key is shared by both adapters; an explicit
// opencode.model / codex.model overrides it for that adapter.
func (c Config) AdapterModel() string {
	if strings.EqualFold(c.Adapter, "codex") {
		if c.Codex.Model != "" {
			return c.Codex.Model
		}
		return c.Model
	}
	return c.Opencode.Model
}

// Validate checks the fields needed before connecting.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.ServerURL) == "" {
		return errors.New("server_url is required")
	}
	if c.Token == "" && c.EnrollmentToken == "" {
		return errors.New("token or enrollment_token is required")
	}
	if c.Group == "" {
		c.Group = "default"
	}
	if !validGroup(c.Group) {
		return fmt.Errorf("invalid group %q: use [A-Za-z0-9][A-Za-z0-9_-]{0,31}", c.Group)
	}
	switch c.Transport {
	case "h2", "websocket", "poll":
	default:
		return fmt.Errorf("invalid transport %q", c.Transport)
	}
	if c.MaxConcurrency < 1 {
		c.MaxConcurrency = 1
	}
	if c.PollInterval < time.Second {
		c.PollInterval = time.Second
	}
	if c.Heartbeat < 5*time.Second {
		c.Heartbeat = 5 * time.Second
	}
	return nil
}

func validGroup(value string) bool {
	if len(value) < 1 || len(value) > 32 {
		return false
	}
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if i == 0 && !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')) {
			return false
		}
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') ||
			(ch >= '0' && ch <= '9') || ch == '_' || ch == '-') {
			return false
		}
	}
	return true
}

func LoadState(path string) (State, error) {
	var state State
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, err
	}
	return state, nil
}

func SaveState(path string, state State) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
