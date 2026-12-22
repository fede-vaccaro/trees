// Package opencode adapts the local OpenCode HTTP API for trees: a client
// for sessions, prompts, messages, permissions and events, plus a managed
// server process configured per review session.
package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// HTTPError is a non-2xx response from OpenCode.
type HTTPError struct {
	StatusCode int
	Tag        string
	Message    string
	Body       string
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("opencode HTTP %d: %s", e.StatusCode, e.Message)
	}
	if e.Body != "" {
		return fmt.Sprintf("opencode HTTP %d: %s", e.StatusCode, strings.TrimSpace(e.Body))
	}
	return fmt.Sprintf("opencode HTTP %d", e.StatusCode)
}

func IsNotFound(err error) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.StatusCode == http.StatusNotFound
	}
	return errors.Is(err, ErrNotFound)
}

func IsConflict(err error) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.StatusCode == http.StatusConflict
	}
	return false
}

var (
	ErrNotFound = errors.New("opencode: not found")
	ErrConflict = errors.New("opencode: conflict")
)

// ModelRef identifies a model and optional reasoning-effort variant.
type ModelRef struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Variant    string `json:"variant,omitempty"`
}

// ModelLimit contains the advertised context and output limits.
type ModelLimit struct {
	Context int64 `json:"context"`
	Input   int64 `json:"input"`
	Output  int64 `json:"output"`
}

// ModelVariant is one reasoning-effort variant exposed by a model.
type ModelVariant struct {
	ID string `json:"id"`
}

// ModelInfo is one available chat model.
type ModelInfo struct {
	ID         string         `json:"id"`
	ModelID    string         `json:"modelID"`
	ProviderID string         `json:"providerID"`
	Name       string         `json:"name"`
	Limit      ModelLimit     `json:"limit"`
	Variants   []ModelVariant `json:"variants"`
	Status     string         `json:"status"`
	Enabled    bool           `json:"enabled"`
}

// ContextUsage is OpenCode's context occupancy report for a session.
type ContextUsage struct {
	SessionID       string `json:"sessionID"`
	EstimatedTotal  int64  `json:"estimatedTotal"`
	Compacted       bool   `json:"compacted"`
	CompactionCount int    `json:"compactionCount"`
	Window          struct {
		Measured          int64     `json:"measured"`
		Limit             int64     `json:"limit"`
		CompactionTrigger int64     `json:"compactionTrigger"`
		Reserve           int64     `json:"reserve"`
		LastOutput        int64     `json:"lastOutput"`
		LastReasoning     int64     `json:"lastReasoning"`
		Model             *ModelRef `json:"model"`
	} `json:"window"`
}

// SessionInfo is the subset of an OpenCode session response we use.
type SessionInfo struct {
	ID       string    `json:"id"`
	Agent    string    `json:"agent"`
	Title    string    `json:"title"`
	Model    *ModelRef `json:"model"`
	Location struct {
		Directory string `json:"directory"`
	} `json:"location"`
}

// MessageTime holds message timestamps (Unix milliseconds).
type MessageTime struct {
	Created    int64 `json:"created"`
	FirstToken int64 `json:"firstToken"`
	Streamed   int64 `json:"streamed"`
	Completed  int64 `json:"completed"`
}

// ContentPart is one assistant content part.
type ContentPart struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	State json.RawMessage `json:"state"`
}

// TokenUsage is the token breakdown attached to an assistant message.
type TokenUsage struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	Reasoning int64 `json:"reasoning"`
	Cache     struct {
		Read  int64 `json:"read"`
		Write int64 `json:"write"`
	} `json:"cache"`
}

func (t TokenUsage) contextTotal() int64 {
	return t.Input + t.Output + t.Reasoning + t.Cache.Read + t.Cache.Write
}

// Message is one stored session message. Fields not relevant to a type are
// empty.
type Message struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Time    MessageTime     `json:"time"`
	Text    string          `json:"text"`
	Content []ContentPart   `json:"content"`
	Outcome string          `json:"outcome"`
	Finish  string          `json:"finish"`
	Error   json.RawMessage `json:"error"`
	Tokens  *TokenUsage     `json:"tokens,omitempty"`
}

// AssistantText joins the text parts of an assistant message.
func (m Message) AssistantText() string {
	if m.Type != "assistant" {
		return ""
	}
	var parts []string
	for _, p := range m.Content {
		if p.Type == "text" && p.Text != "" {
			parts = append(parts, p.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// RunState describes the state of a prompt run observed from stored messages.
type RunState string

const (
	RunMissing     RunState = "missing"
	RunRunning     RunState = "running"
	RunCompleted   RunState = "completed"
	RunFailed      RunState = "failed"
	RunInterrupted RunState = "interrupted"
)

// RunStatus is the result of checking stored session messages for a prompt.
type RunStatus struct {
	State     RunState
	FinalText string
	Error     string
	IdleID    string
}

// AnalyzeRun determines the status of the run started by userMessageID from
// stored messages. Completion is confirmed from the idle message (or, as a
// fallback, a completed final assistant message) stored after our user message.
func AnalyzeRun(messages []Message, userMessageID string) RunStatus {
	idx := -1
	for i, m := range messages {
		if m.ID == userMessageID && m.Type == "user" {
			idx = i
			break
		}
	}
	if idx < 0 {
		return RunStatus{State: RunMissing}
	}
	var assistants []Message
	for i := idx + 1; i < len(messages); i++ {
		m := messages[i]
		switch m.Type {
		case "assistant":
			assistants = append(assistants, m)
		case "idle":
			st := RunStatus{IdleID: m.ID, FinalText: finalTextFromAssistants(assistants)}
			switch m.Outcome {
			case "succeeded", "":
				st.State = RunCompleted
			case "failed":
				st.State = RunFailed
				st.Error = errorMessage(m.Error)
			case "interrupted":
				st.State = RunInterrupted
				st.Error = "interrupted"
			default:
				st.State = RunFailed
				st.Error = m.Outcome
			}
			return st
		case "user":
			// Another user message bounds this run when no idle message was
			// stored (e.g. a fake server or a lossy store).
			if len(assistants) > 0 && assistantFinished(assistants[len(assistants)-1]) {
				return RunStatus{State: RunCompleted, FinalText: finalTextFromAssistants(assistants)}
			}
			return RunStatus{State: RunRunning}
		}
	}
	// No idle message yet. If the final assistant message explicitly finished
	// and completed, treat the run as complete even without an idle message.
	// Intermediate assistant messages that only requested tool calls are not
	// final: they finish with "tool-calls" before the model's answer exists.
	if len(assistants) > 0 {
		last := assistants[len(assistants)-1]
		if assistantFinished(last) {
			if last.Finish == "error" {
				return RunStatus{State: RunFailed, Error: errorMessage(last.Error)}
			}
			return RunStatus{State: RunCompleted, FinalText: finalTextFromAssistants(assistants)}
		}
	}
	return RunStatus{State: RunRunning}
}

// assistantFinished reports whether an assistant message is a terminal reply
// for its turn. Tool-call steps also carry a finish reason and a completion
// time, but the turn continues with another assistant message.
func assistantFinished(m Message) bool {
	if m.Time.Completed <= 0 || m.Finish == "" {
		return false
	}
	switch strings.ToLower(m.Finish) {
	case "tool-calls", "tool_calls", "tool-call", "tool_call":
		return false
	}
	return true
}

func finalTextFromAssistants(assistants []Message) string {
	for i := len(assistants) - 1; i >= 0; i-- {
		if txt := assistants[i].AssistantText(); txt != "" {
			return txt
		}
	}
	return ""
}

func errorMessage(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil {
		if s, ok := obj["message"].(string); ok && s != "" {
			return s
		}
		if s, ok := obj["type"].(string); ok && s != "" {
			return s
		}
	}
	return strings.TrimSpace(string(raw))
}

// PermissionRequest is one pending permission request.
type PermissionRequest struct {
	ID        string          `json:"id"`
	SessionID string          `json:"sessionID"`
	Action    string          `json:"action"`
	Resources []string        `json:"resources"`
	Save      []string        `json:"save"`
	Metadata  json.RawMessage `json:"metadata"`
	Source    json.RawMessage `json:"source"`
	Message   string          `json:"message"`
}

// Event is one OpenCode event-stream event.
type Event struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	SessionID string          `json:"sessionID"`
	Created   int64           `json:"created"`
	Data      json.RawMessage `json:"data"`
}

// Client is an HTTP client for one managed OpenCode server.
type Client struct {
	baseURL  string
	password string
	hc       *http.Client
	streamHC *http.Client

	eventsMu sync.Mutex
	events   chan Event
	evOnce   sync.Once
	evCancel context.CancelFunc
}

// NewClient creates a client for baseURL protected by password.
func NewClient(baseURL, password string) *Client {
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		password: password,
		hc:       &http.Client{Timeout: 30 * time.Second},
		streamHC: &http.Client{},
		events:   make(chan Event, 256),
	}
}

func (c *Client) newRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, r)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("opencode", c.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		he := &HTTPError{StatusCode: resp.StatusCode, Body: string(raw)}
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			if s, ok := obj["message"].(string); ok {
				he.Message = s
			}
			if s, ok := obj["_tag"].(string); ok {
				he.Tag = s
			}
		}
		return he
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return nil
}

// CreateSession creates a session with a caller-chosen id, or returns the
// existing one (idempotent per OpenCode's API).
func (c *Client) CreateSession(ctx context.Context, id, title, agent string) (*SessionInfo, error) {
	body := map[string]any{"title": title}
	if id != "" {
		body["id"] = id
	}
	if agent != "" {
		body["agent"] = agent
	}
	var resp struct {
		Data SessionInfo `json:"data"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/session", body, &resp); err != nil {
		return nil, err
	}
	return &resp.Data, nil
}

// GetSession fetches a session.
func (c *Client) GetSession(ctx context.Context, id string) (*SessionInfo, error) {
	var resp struct {
		Data SessionInfo `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(id), nil, &resp); err != nil {
		return nil, err
	}
	return &resp.Data, nil
}

func locationQuery(directory string) string {
	if directory == "" {
		return ""
	}
	q := url.Values{}
	q.Set("location[directory]", directory)
	return "?" + q.Encode()
}

// Models lists available chat models for the directory.
func (c *Client) Models(ctx context.Context, directory string) ([]ModelInfo, error) {
	var resp struct {
		Data []ModelInfo `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/model"+locationQuery(directory), nil, &resp); err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// DefaultModel returns the model used when a session has no explicit model.
func (c *Client) DefaultModel(ctx context.Context, directory string) (*ModelInfo, error) {
	var resp struct {
		Data *ModelInfo `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/model/default"+locationQuery(directory), nil, &resp); err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// SwitchModel changes the model/variant used by the session from its next
// model call on.
func (c *Client) SwitchModel(ctx context.Context, sessionID string, ref ModelRef) error {
	body := map[string]any{"model": ref}
	return c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/model", body, nil)
}

// Compact queues a compaction summary for the session. OpenCode requires an
// object body; an empty object uses the default steer delivery.
func (c *Client) Compact(ctx context.Context, sessionID string) error {
	return c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/compact", map[string]any{}, nil)
}

// ContextUsage fetches the active context occupancy for a session. Newer
// OpenCode servers dropped the experimental usage endpoint; when it is absent,
// derive occupancy from the active context messages and the session model.
func (c *Client) ContextUsage(ctx context.Context, sessionID string) (*ContextUsage, error) {
	var resp struct {
		Data ContextUsage `json:"data"`
	}
	err := c.do(ctx, http.MethodGet, "/api/experimental/session/"+url.PathEscape(sessionID)+"/context/usage", nil, &resp)
	if err == nil {
		return &resp.Data, nil
	}
	if !IsNotFound(err) {
		return nil, err
	}
	return c.contextUsageFromMessages(ctx, sessionID)
}

func (c *Client) contextUsageFromMessages(ctx context.Context, sessionID string) (*ContextUsage, error) {
	var resp struct {
		Data []Message `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/context", nil, &resp); err != nil {
		return nil, err
	}
	usage := &ContextUsage{SessionID: sessionID}
	var last *TokenUsage
	for i := range resp.Data {
		m := &resp.Data[i]
		if m.Type == "assistant" && m.Tokens != nil {
			last = m.Tokens
		}
		if strings.HasPrefix(m.Type, "compaction") {
			usage.CompactionCount++
		}
	}
	if last != nil {
		usage.EstimatedTotal = last.contextTotal()
		usage.Window.Measured = usage.EstimatedTotal
		usage.Window.LastOutput = last.Output
		usage.Window.LastReasoning = last.Reasoning
	}
	usage.Compacted = usage.CompactionCount > 0
	if sess, err := c.GetSession(ctx, sessionID); err == nil && sess.Model != nil {
		usage.Window.Model = sess.Model
		if models, err := c.Models(ctx, sess.Location.Directory); err == nil {
			for _, m := range models {
				if m.ProviderID == sess.Model.ProviderID && m.ModelID == sess.Model.ID {
					usage.Window.Limit = m.Limit.Context
					break
				}
			}
		}
	}
	return usage, nil
}

// ActiveContextIDs returns the ids of messages still present in the active
// context after the most recent compaction.
func (c *Client) ActiveContextIDs(ctx context.Context, sessionID string) (map[string]bool, error) {
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/context", nil, &resp); err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(resp.Data))
	for _, m := range resp.Data {
		if m.ID != "" {
			ids[m.ID] = true
		}
	}
	return ids, nil
}

// Prompt submits text with the caller-supplied idempotent message id.
func (c *Client) Prompt(ctx context.Context, sessionID, messageID, text string) error {
	body := map[string]any{
		"id":       messageID,
		"text":     text,
		"delivery": "queue",
	}
	return c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/prompt", body, nil)
}

// Messages fetches all stored session messages in ascending order.
func (c *Client) Messages(ctx context.Context, sessionID string) ([]Message, error) {
	var all []Message
	cursor := ""
	seen := map[string]bool{}
	for page := 0; page < 1000; page++ {
		q := url.Values{}
		q.Set("limit", "200")
		if cursor == "" {
			q.Set("order", "asc")
		} else {
			q.Set("cursor", cursor)
			if seen[cursor] {
				break
			}
			seen[cursor] = true
		}
		var resp struct {
			Data   []Message `json:"data"`
			Cursor struct {
				Previous string `json:"previous"`
				Next     string `json:"next"`
			} `json:"cursor"`
		}
		path := "/api/session/" + url.PathEscape(sessionID) + "/message?" + q.Encode()
		if err := c.do(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Data...)
		if resp.Cursor.Next == "" {
			break
		}
		cursor = resp.Cursor.Next
	}
	return all, nil
}

// RunStatus fetches stored messages and analyzes the run for messageID.
func (c *Client) RunStatus(ctx context.Context, sessionID, messageID string) (RunStatus, error) {
	msgs, err := c.Messages(ctx, sessionID)
	if err != nil {
		return RunStatus{State: RunMissing}, err
	}
	return AnalyzeRun(msgs, messageID), nil
}

// GetMessage fetches one stored message.
func (c *Client) GetMessage(ctx context.Context, sessionID, messageID string) (*Message, error) {
	var resp struct {
		Data Message `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/message/"+url.PathEscape(messageID), nil, &resp); err != nil {
		return nil, err
	}
	return &resp.Data, nil
}

// Permissions lists pending permission requests for a session.
func (c *Client) Permissions(ctx context.Context, sessionID string) ([]PermissionRequest, error) {
	var resp struct {
		Data []PermissionRequest `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/permission", nil, &resp); err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// ReplyPermission answers a pending permission request once or rejects it.
func (c *Client) ReplyPermission(ctx context.Context, sessionID, requestID, decision string) error {
	body := map[string]any{"decision": decision}
	return c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/permission/"+url.PathEscape(requestID)+"/reply", body, nil)
}

// Interrupt stops an active session run.
func (c *Client) Interrupt(ctx context.Context, sessionID string) error {
	return c.do(ctx, http.MethodPost, "/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil, nil)
}

// SessionActive reports whether a session is currently executing.
func (c *Client) SessionActive(ctx context.Context, sessionID string) (bool, error) {
	var resp struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/session/active", nil, &resp); err != nil {
		return false, err
	}
	_, ok := resp.Data[sessionID]
	return ok, nil
}

// AgentIDs lists available agents (used to wait for config overlay loading).
func (c *Client) AgentIDs(ctx context.Context) ([]string, error) {
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/agent", nil, &resp); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(resp.Data))
	for _, a := range resp.Data {
		ids = append(ids, a.ID)
	}
	return ids, nil
}

// ReferenceNames lists configured reference names.
func (c *Client) ReferenceNames(ctx context.Context) ([]string, error) {
	var resp struct {
		Data []struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/reference", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(resp.Data))
	for _, r := range resp.Data {
		out = append(out, r.Name)
	}
	return out, nil
}

// Events returns the channel fed by the background event subscription. Call
// StartEvents before reading it.
func (c *Client) Events() <-chan Event { return c.events }

// StartEvents connects to /api/event and keeps reconnecting until ctx is
// canceled. The stream is treated as lossy; events are wake-ups, not state.
func (c *Client) StartEvents(ctx context.Context) <-chan Event {
	c.evOnce.Do(func() {
		evCtx, cancel := context.WithCancel(ctx)
		c.evCancel = cancel
		go c.eventLoop(evCtx)
	})
	return c.events
}

// StopEvents stops the event subscription.
func (c *Client) StopEvents() {
	c.eventsMu.Lock()
	cancel := c.evCancel
	c.eventsMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *Client) eventLoop(ctx context.Context) {
	backoff := 150 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		connected, err := c.subscribeOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if connected {
			backoff = 150 * time.Millisecond
		} else if err != nil {
			// Back off on connection failures.
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 2*time.Second {
				backoff *= 2
			}
			continue
		}
		// Reconnect promptly after a dropped stream, with a small floor.
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c *Client) subscribeOnce(ctx context.Context) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/event", nil)
	if err != nil {
		return false, err
	}
	req.SetBasicAuth("opencode", c.password)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.streamHC.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		io.Copy(io.Discard, resp.Body)
		return false, fmt.Errorf("event stream HTTP %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var dataLines []string
	dispatch := func() {
		if len(dataLines) == 0 {
			return
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = nil
		ev, ok := parseEvent([]byte(payload))
		if !ok {
			return
		}
		select {
		case c.events <- ev:
		default:
			// Lossy: drop if the consumer is far behind; polling reconciles.
		}
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			dispatch()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			d := strings.TrimPrefix(line, "data:")
			d = strings.TrimPrefix(d, " ")
			dataLines = append(dataLines, d)
		}
	}
	dispatch()
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return true, err
	}
	return true, nil
}

func parseEvent(payload []byte) (Event, bool) {
	var raw struct {
		ID      string          `json:"id"`
		Type    string          `json:"type"`
		Created int64           `json:"created"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil || raw.Type == "" {
		return Event{}, false
	}
	ev := Event{ID: raw.ID, Type: raw.Type, Created: raw.Created, Data: raw.Data}
	var data struct {
		SessionID  string `json:"sessionID"`
		SessionID2 string `json:"sessionId"`
	}
	_ = json.Unmarshal(raw.Data, &data)
	if data.SessionID != "" {
		ev.SessionID = data.SessionID
	} else {
		ev.SessionID = data.SessionID2
	}
	return ev, true
}
