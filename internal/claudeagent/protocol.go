// Package claudeagent implements the stream-json protocol for the claude CLI.
package claudeagent

import (
	"encoding/json"
	"strings"
)

// Text extracts text from a message content that may be a string or an array
// of blocks with type=="text".
func Text(content json.RawMessage) string {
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

// ResultFrame is a result frame completing a run or /compact turn.
type ResultFrame struct {
	Type           string   `json:"type"`
	Subtype        string   `json:"subtype"`
	IsError        bool     `json:"is_error"`
	Result         string   `json:"result"`
	Errors         []string `json:"errors"`
	TerminalReason string   `json:"terminal_reason"`
	StopReason     string   `json:"stop_reason"`
	SessionID      string   `json:"session_id"`
}

// ResultErrorText returns the human-readable error for a failed result.
func (r *ResultFrame) ResultErrorText() string {
	if r == nil {
		return ""
	}
	if len(r.Errors) > 0 {
		return strings.Join(r.Errors, "; ")
	}
	if r.Result != "" {
		return r.Result
	}
	if r.Subtype != "" {
		return r.Subtype
	}
	return "agent error"
}

// IsUserCancel reports whether the result represents an interrupted run.
func (r *ResultFrame) IsUserCancel() bool {
	if r == nil {
		return false
	}
	return r.TerminalReason == "user-cancel" || r.StopReason == "interrupted"
}

// ModelEntry is one entry from a list_models response.
type ModelEntry struct {
	Value                 string   `json:"value"`
	DisplayName           string   `json:"displayName"`
	SupportedEffortLevels []string `json:"supportedEffortLevels"`
	Disabled              bool     `json:"disabled"`
}

// ParseModels extracts models[] from a list_models control response.
func ParseModels(response json.RawMessage) ([]ModelEntry, error) {
	var payload struct {
		Models []ModelEntry `json:"models"`
	}
	if err := json.Unmarshal(response, &payload); err != nil {
		return nil, err
	}
	return payload.Models, nil
}

// ContextUsage is the get_context_usage response mapping.
type ContextUsage struct {
	TotalTokens  int64 `json:"totalTokens"`
	RawMaxTokens int64 `json:"rawMaxTokens"`
	MaxTokens    int64 `json:"maxTokens"`
}

// ControlResponse is a control_response frame.
type ControlResponse struct {
	Type     string `json:"type"`
	Response struct {
		Subtype      string          `json:"subtype"`
		RequestID    string          `json:"request_id"`
		RequestIDAlt string          `json:"requestId"`
		Error        string          `json:"error"`
		Response     json.RawMessage `json:"response"`
	} `json:"response"`
}

// RequestID returns the correlated request id.
func (c *ControlResponse) RequestID() string {
	if c.Response.RequestID != "" {
		return c.Response.RequestID
	}
	return c.Response.RequestIDAlt
}

// Success reports whether the control response succeeded.
func (c *ControlResponse) Success() bool {
	return c != nil && c.Response.Subtype == "success"
}

// CanUseToolRequest is the input of a control_request/can_use_tool.
type CanUseToolRequest struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype     string         `json:"subtype"`
		ToolName    string         `json:"tool_name"`
		Input       map[string]any `json:"input"`
		ToolUseID   string         `json:"tool_use_id"`
		Description string         `json:"description"`
		Permission  string         `json:"permission_suggestion"`
	} `json:"request"`
}

// TranscriptEntry is one line of the claude session transcript.
type TranscriptEntry struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	IsCompactSummary bool            `json:"isCompactSummary"`
	Timestamp        string          `json:"timestamp"`
	Message          json.RawMessage `json:"message"`
}

// TranscriptMessage is the embedded message of a user/assistant entry.
type TranscriptMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	StopReason string          `json:"stop_reason"`
}

// ParseTranscriptEntry decodes one transcript JSONL line.
func ParseTranscriptEntry(line []byte) (TranscriptEntry, bool) {
	var e TranscriptEntry
	if err := json.Unmarshal(line, &e); err != nil {
		return e, false
	}
	return e, true
}

// EntryText extracts user/assistant text from a transcript entry.
func EntryText(e TranscriptEntry) string {
	if len(e.Message) == 0 {
		return ""
	}
	var m TranscriptMessage
	if err := json.Unmarshal(e.Message, &m); err != nil {
		return ""
	}
	return Text(m.Content)
}

// EntryRole returns the transcript entry's message role.
func EntryRole(e TranscriptEntry) string {
	if len(e.Message) == 0 {
		return ""
	}
	var m TranscriptMessage
	if err := json.Unmarshal(e.Message, &m); err != nil {
		return ""
	}
	return m.Role
}

// EntryStopReason returns the transcript entry's message stop_reason.
func EntryStopReason(e TranscriptEntry) string {
	if len(e.Message) == 0 {
		return ""
	}
	var m TranscriptMessage
	if err := json.Unmarshal(e.Message, &m); err != nil {
		return ""
	}
	return m.StopReason
}
