package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Client talks to the relay executor control plane.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

func NewClient(cfg Config) *Client {
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	if strings.HasPrefix(strings.ToLower(cfg.ServerURL), "http://") && cfg.Transport == "h2" {
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		transport.Protocols = protocols
	}
	if strings.HasPrefix(strings.ToLower(cfg.ServerURL), "https://") && cfg.Transport != "websocket" {
		transport.ForceAttemptHTTP2 = true
	}
	return &Client{
		baseURL: strings.TrimRight(cfg.ServerURL, "/"),
		token:   cfg.Token,
		http:    &http.Client{Transport: transport},
	}
}

func (c *Client) SetToken(token string) { c.token = token }

func (c *Client) doJSON(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}
	if res.StatusCode == http.StatusNoContent {
		return nil
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("relay returned %d: %s", res.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

type RegisterRequest struct {
	InstanceID     string `json:"instanceId"`
	Name           string `json:"name"`
	Group          string `json:"group"`
	Adapter        string `json:"adapter"`
	Model          string `json:"model"`
	Transport      string `json:"transport"`
	Version        string `json:"version"`
	Hostname       string `json:"hostname"`
	MaxConcurrency int    `json:"maxConcurrency"`
}

type RegisterResponse struct {
	ExecutorID       int64  `json:"executorId"`
	Name             string `json:"name"`
	Group            string `json:"group"`
	Token            string `json:"token"`
	HeartbeatSeconds int    `json:"heartbeatSeconds"`
	LeaseSeconds     int    `json:"leaseSeconds"`
	PollIntervalMs   int    `json:"pollIntervalMs"`
}

func (c *Client) Register(ctx context.Context, enrollmentToken string, req RegisterRequest) (RegisterResponse, error) {
	var out RegisterResponse
	data, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/ai/executors/register", bytes.NewReader(data))
	if err != nil {
		return out, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+enrollmentToken)
	httpReq.Header.Set("X-Executor-Instance", req.InstanceID)
	res, err := c.http.Do(httpReq)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return out, fmt.Errorf("register %d: %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, err
	}
	if out.Token != "" {
		c.token = out.Token
	}
	return out, nil
}

type HelloRequest struct {
	Version        string `json:"version"`
	Hostname       string `json:"hostname"`
	Group          string `json:"group"`
	Adapter        string `json:"adapter"`
	Model          string `json:"model"`
	Transport      string `json:"transport"`
	MaxConcurrency int    `json:"maxConcurrency"`
}

type HelloResponse struct {
	ExecutorID       int64  `json:"executorId"`
	Group            string `json:"group"`
	HeartbeatSeconds int    `json:"heartbeatSeconds"`
	LeaseSeconds     int    `json:"leaseSeconds"`
	PollIntervalMs   int    `json:"pollIntervalMs"`
}

func (c *Client) Hello(ctx context.Context, req HelloRequest) (HelloResponse, error) {
	var out HelloResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/ai/executors/hello", req, &out)
	return out, err
}

type ClaimedTask struct {
	Task struct {
		ID      int64 `json:"id"`
		Project struct {
			Code    string `json:"code"`
			Name    string `json:"name"`
			Workdir string `json:"workdir"`
		} `json:"project"`
		Title         string  `json:"title"`
		ExecutorGroup string  `json:"executorGroup"`
		Kind          string  `json:"kind"`
		Prompt        string  `json:"prompt"`
		SessionID     *string `json:"sessionId"`
	} `json:"task"`
	ExecutionID    int64  `json:"executionId"`
	ClaimToken     string `json:"claimToken"`
	LeaseExpiresAt *int64 `json:"leaseExpiresAt"`
}

func (c *Client) Claim(ctx context.Context, wait time.Duration) (*ClaimedTask, error) {
	var task ClaimedTask
	var bodyBuffer [32]byte
	payload := append(bodyBuffer[:0], `{"waitSeconds":`...)
	payload = strconv.AppendInt(payload, int64(wait/time.Second), 10)
	payload = append(payload, '}')
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/ai/executors/claim", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.http.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("claim %d: %s", res.StatusCode, strings.TrimSpace(string(data)))
	}
	if err := json.Unmarshal(data, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

type HeartbeatRequest struct {
	ExecutionID int64  `json:"executionId"`
	ClaimToken  string `json:"claimToken"`
	Progress    string `json:"progress,omitempty"`
}

func (c *Client) Heartbeat(ctx context.Context, req HeartbeatRequest) error {
	return c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/ai/executors/tasks/%d/heartbeat", req.ExecutionID), req, nil)
}

type ResultRequest struct {
	ExecutionID int64  `json:"executionId"`
	ClaimToken  string `json:"claimToken"`
	Status      int    `json:"status"`
	SessionID   string `json:"sessionId,omitempty"`
	ExitCode    int    `json:"exitCode"`
	DurationMs  int64  `json:"durationMs"`
	Result      string `json:"result,omitempty"`
	Comment     string `json:"comment,omitempty"`
	OutputTail  string `json:"outputTail,omitempty"`
}

func (c *Client) Result(ctx context.Context, req ResultRequest) error {
	req.Status = 2
	return c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/ai/executors/tasks/%d/result", req.ExecutionID), req, nil)
}

type FailRequest struct {
	ExecutionID int64  `json:"executionId"`
	ClaimToken  string `json:"claimToken"`
	Error       string `json:"error"`
	ExitCode    int    `json:"exitCode"`
	DurationMs  int64  `json:"durationMs"`
	OutputTail  string `json:"outputTail,omitempty"`
}

func (c *Client) Fail(ctx context.Context, req FailRequest) error {
	return c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/ai/executors/tasks/%d/fail", req.ExecutionID), req, nil)
}

type ReleaseRequest struct {
	ExecutionID int64  `json:"executionId"`
	ClaimToken  string `json:"claimToken"`
	Reason      string `json:"reason,omitempty"`
}

func (c *Client) Release(ctx context.Context, req ReleaseRequest) error {
	return c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/ai/executors/tasks/%d/release", req.ExecutionID), req, nil)
}

// Events consumes the SSE stream, calling onTask for each task. It returns when
// the stream closes or ctx is done.
func (c *Client) Events(ctx context.Context, onTask func(*ClaimedTask)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/ai/executors/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("events %d: %s", res.StatusCode, strings.TrimSpace(string(data)))
	}
	scanner := bufio.NewScanner(res.Body)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	event := ""
	var data strings.Builder
	flush := func() {
		if event == "task" && data.Len() > 0 {
			var task ClaimedTask
			if err := json.Unmarshal([]byte(data.String()), &task); err == nil {
				onTask(&task)
			}
		}
		event = ""
		data.Reset()
	}
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	return scanner.Err()
}

// WS consumes the WebSocket push channel. Control calls still use HTTP.
func (c *Client) WS(ctx context.Context, onTask func(*ClaimedTask)) error {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/ai/executors/ws"
	headers := http.Header{}
	if c.token != "" {
		headers.Set("Authorization", "Bearer "+c.token)
	}
	conn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: c.http, HTTPHeader: headers})
	if err != nil {
		return err
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var envelope struct {
			Type string `json:"type"`
			*ClaimedTask
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			continue
		}
		switch envelope.Type {
		case "task":
			onTask(envelope.ClaimedTask)
		case "offline":
			return fmt.Errorf("executor offline")
		}
	}
}
