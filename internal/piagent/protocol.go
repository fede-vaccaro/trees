// Package piagent implements the JSONL RPC protocol shared by the pi and omp
// agent CLIs.
package piagent

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// AssistantText extracts text from a message content field that may be a
// string or an array of blocks.
func AssistantText(content json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(content, &blocks); err == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// MessageFrame is a minimal view of an assistant/user message frame.
type MessageFrame struct {
	Role       string `json:"role"`
	Content    json.RawMessage
	StopReason string `json:"stopReason"`
	ErrorMsg   string `json:"errorMessage"`
}

// ParseMessageFrame parses a message object from a message_end frame or a
// get_messages entry.
func ParseMessageFrame(raw json.RawMessage) (MessageFrame, bool) {
	var m MessageFrame
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, false
	}
	return m, true
}

// ResponseEnvelope is a response frame for a command.
type ResponseEnvelope struct {
	Type    string          `json:"type"`
	ID      json.RawMessage `json:"id"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
	Raw     json.RawMessage `json:"-"`
}

// ParseResponse decodes a response frame.
func ParseResponse(raw json.RawMessage) (*ResponseEnvelope, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var env ResponseEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false
	}
	env.Raw = raw
	if env.Type != "response" {
		return nil, false
	}
	return &env, true
}

// ResponseError returns the error string of a failed response.
func (r *ResponseEnvelope) ResponseError() error {
	if r == nil {
		return fmt.Errorf("missing response")
	}
	if r.Success {
		return nil
	}
	if r.Error != "" {
		return fmt.Errorf("%s", r.Error)
	}
	return fmt.Errorf("%s failed", r.Command)
}

// ModelEntry is one entry from get_available_models.
type ModelEntry struct {
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	Provider         string         `json:"provider"`
	ContextWindow    int64          `json:"contextWindow"`
	MaxTokens        int64          `json:"maxTokens"`
	Reasoning        bool           `json:"reasoning"`
	ThinkingLevelMap map[string]any `json:"thinkingLevelMap"`
	Thinking         struct {
		Efforts []string `json:"efforts"`
	} `json:"thinking"`
}

// ParseModels extracts data.models from a get_available_models response.
func ParseModels(data json.RawMessage) ([]ModelEntry, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var payload struct {
		Models []ModelEntry `json:"models"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	return payload.Models, nil
}

var defaultThinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

// ModelVariants maps a model entry to the backend's selectable effort levels.
func ModelVariants(flavor string, m ModelEntry) []string {
	if flavor == "omp" {
		if len(m.Thinking.Efforts) > 0 {
			return append([]string{"off"}, m.Thinking.Efforts...)
		}
		if m.Reasoning {
			return append([]string(nil), defaultThinkingLevels...)
		}
		return []string{}
	}
	if !m.Reasoning {
		return []string{}
	}
	if len(m.ThinkingLevelMap) > 0 {
		keys := make([]string, 0, len(m.ThinkingLevelMap))
		for k := range m.ThinkingLevelMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return keys
	}
	return append([]string(nil), defaultThinkingLevels...)
}

// ChunkFrame is one rpc_chunk frame carrying part of a large response.
type ChunkFrame struct {
	Type       string `json:"type"`
	ChunkID    string `json:"chunkId"`
	Index      int    `json:"index"`
	Count      int    `json:"count"`
	ByteLength int    `json:"byteLength"`
	Data       string `json:"data"`
}

// ChunkAssembler reassembles rpc_chunk frames into the original JSON frame.
type ChunkAssembler struct {
	chunks map[string]*chunkBuffer
}

type chunkBuffer struct {
	count int
	parts map[int][]byte
}

func NewChunkAssembler() *ChunkAssembler {
	return &ChunkAssembler{chunks: map[string]*chunkBuffer{}}
}

// Add registers one chunk. It returns the fully reassembled frame when the
// last missing chunk arrives.
func (a *ChunkAssembler) Add(raw json.RawMessage) (json.RawMessage, error) {
	var c ChunkFrame
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if c.Type != "rpc_chunk" {
		return nil, fmt.Errorf("not an rpc_chunk frame")
	}
	if c.Count <= 0 || c.Index < 0 || c.Index >= c.Count {
		return nil, fmt.Errorf("invalid rpc_chunk index %d/%d", c.Index, c.Count)
	}
	buf := a.chunks[c.ChunkID]
	if buf == nil {
		buf = &chunkBuffer{count: c.Count, parts: map[int][]byte{}}
		a.chunks[c.ChunkID] = buf
	}
	if buf.count != c.Count {
		delete(a.chunks, c.ChunkID)
		return nil, fmt.Errorf("inconsistent rpc_chunk count for %s", c.ChunkID)
	}
	decoded, err := base64.StdEncoding.DecodeString(c.Data)
	if err != nil {
		delete(a.chunks, c.ChunkID)
		return nil, fmt.Errorf("decode rpc_chunk: %w", err)
	}
	buf.parts[c.Index] = decoded
	if len(buf.parts) != buf.count {
		return nil, nil
	}
	var out []byte
	for i := 0; i < buf.count; i++ {
		part, ok := buf.parts[i]
		if !ok {
			return nil, fmt.Errorf("missing rpc_chunk %d", i)
		}
		out = append(out, part...)
	}
	delete(a.chunks, c.ChunkID)
	if c.ByteLength > 0 && len(out) != c.ByteLength {
		return nil, fmt.Errorf("rpc_chunk byteLength mismatch: got %d want %d", len(out), c.ByteLength)
	}
	if !json.Valid(out) {
		return nil, fmt.Errorf("rpc_chunk payload is not valid JSON")
	}
	return json.RawMessage(out), nil
}

// PromptResult is the omp prompt_result frame.
type PromptResult struct {
	Type   string          `json:"type"`
	ID     json.RawMessage `json:"id"`
	Status string          `json:"status"`
	Error  json.RawMessage `json:"error"`
}

// ParsePromptResult decodes an omp prompt_result frame.
func ParsePromptResult(raw json.RawMessage) (*PromptResult, bool) {
	var p PromptResult
	if err := json.Unmarshal(raw, &p); err != nil || p.Type != "prompt_result" {
		return nil, false
	}
	return &p, true
}

// ErrorText returns a string from an error field that may be a string or an
// object with a message field.
func ErrorText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Message != "" {
		return obj.Message
	}
	return strings.TrimSpace(string(raw))
}

// AgentSettled is a pi agent_settled frame.
type AgentSettled struct {
	Type    string `json:"type"`
	Aborted bool   `json:"aborted"`
}

// ParseAgentSettled decodes an agent_settled frame.
func ParseAgentSettled(raw json.RawMessage) (*AgentSettled, bool) {
	var s AgentSettled
	if err := json.Unmarshal(raw, &s); err != nil || s.Type != "agent_settled" {
		return nil, false
	}
	return &s, true
}

// CompactionEnd reports whether a frame signals a finished compaction.
func CompactionEnd(flavor string, raw json.RawMessage) bool {
	var f struct {
		Type    string          `json:"type"`
		Aborted bool            `json:"aborted"`
		Skipped bool            `json:"skipped"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return false
	}
	switch flavor {
	case "pi":
		return f.Type == "compaction_end" && len(f.Result) > 0 && string(f.Result) != "null" && !f.Aborted
	case "omp":
		return (f.Type == "manual_compaction_end" || f.Type == "auto_compaction_end") && !f.Aborted && !f.Skipped
	}
	return false
}

// UIOption is one select option, accepted as a plain string (pi) or an
// object {value,label} (fixtures/omp).
type UIOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// UnmarshalJSON accepts a string or an object option.
func (o *UIOption) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		o.Value = s
		o.Label = s
		return nil
	}
	type alias UIOption
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*o = UIOption(a)
	if o.Label == "" {
		o.Label = o.Value
	}
	if o.Value == "" {
		o.Value = o.Label
	}
	return nil
}

// ExtensionUIRequest is an extension_ui_request frame.
type ExtensionUIRequest struct {
	Type    string     `json:"type"`
	ID      string     `json:"id"`
	Method  string     `json:"method"`
	Title   string     `json:"title"`
	Options []UIOption `json:"options"`
}

// ParseExtensionUIRequest decodes an extension_ui_request frame.
func ParseExtensionUIRequest(raw json.RawMessage) (*ExtensionUIRequest, bool) {
	var r ExtensionUIRequest
	if err := json.Unmarshal(raw, &r); err != nil || r.Type != "extension_ui_request" {
		return nil, false
	}
	if r.Method != "select" && r.Method != "confirm" {
		return nil, false
	}
	return &r, true
}

// DenyOptionIndex picks the option index used for a deny answer.
func DenyOptionIndex(r *ExtensionUIRequest) int {
	for i, o := range r.Options {
		l := strings.ToLower(o.Label + " " + o.Value)
		if strings.Contains(l, "deny") || strings.Contains(l, "block") || strings.Contains(l, "no") {
			return i
		}
	}
	if len(r.Options) > 0 {
		return len(r.Options) - 1
	}
	return 0
}

// ContextStats maps get_session_stats payload.
type ContextStats struct {
	Tokens        *int64   `json:"tokens"`
	ContextWindow int64    `json:"contextWindow"`
	Percent       *float64 `json:"percent"`
}

// ParseContextStats extracts data.contextUsage.
func ParseContextStats(data json.RawMessage) (*ContextStats, bool) {
	if len(data) == 0 {
		return nil, false
	}
	var payload struct {
		ContextUsage *ContextStats `json:"contextUsage"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || payload.ContextUsage == nil {
		return nil, false
	}
	return payload.ContextUsage, true
}

// Entry is one get_entries entry.
type Entry struct {
	Type      string          `json:"type"`
	Timestamp json.RawMessage `json:"timestamp"`
}

// ParseEntries extracts data.entries from a get_entries response.
func ParseEntries(data json.RawMessage) ([]Entry, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var payload struct {
		Entries []Entry `json:"entries"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	return payload.Entries, nil
}
