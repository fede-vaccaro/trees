// Package session owns review sessions, comments, anchors, revisions, the
// serial queue worker and the prompt sent to the agent.
package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"trees/internal/anchor"
)

// RunState mirrors the states of an OpenCode prompt run we care about.
type RunState string

const (
	RunMissing     RunState = "missing"
	RunRunning     RunState = "running"
	RunCompleted   RunState = "completed"
	RunFailed      RunState = "failed"
	RunInterrupted RunState = "interrupted"
)

// RunStatus is the observed state of one submitted prompt.
type RunStatus struct {
	State     RunState
	FinalText string
	Error     string
}

// PermissionRequest is one pending permission request shown in a thread.
type PermissionRequest struct {
	ID        string          `json:"id"`
	SessionID string          `json:"sessionID"`
	Action    string          `json:"action"`
	Resources []string        `json:"resources"`
	Save      []string        `json:"save,omitempty"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	Source    json.RawMessage `json:"source,omitempty"`
	Message   string          `json:"message,omitempty"`
}

// Event is a wake-up from the agent backend's event stream.
type Event struct {
	Type      string
	SessionID string
	Error     string
}

// ModelOption is one selectable agent model and its reasoning-effort variants.
type ModelOption struct {
	ProviderID   string   `json:"providerId"`
	ModelID      string   `json:"modelId"`
	Name         string   `json:"name"`
	ContextLimit int64    `json:"contextLimit"`
	OutputLimit  int64    `json:"outputLimit,omitempty"`
	Variants     []string `json:"variants"`
}

// ModelSelection is the model and optional effort variant chosen for a session.
type ModelSelection struct {
	ProviderID string `json:"providerId"`
	ModelID    string `json:"modelId"`
	Variant    string `json:"variant,omitempty"`
}

// AgentContextUsage is the session's context occupancy and compaction state.
type AgentContextUsage struct {
	Available         bool  `json:"available"`
	Used              int64 `json:"used"`
	Max               int64 `json:"max"`
	CompactionTrigger int64 `json:"compactionTrigger,omitempty"`
	Reserved          int64 `json:"reserved,omitempty"`
	Measured          int64 `json:"measured,omitempty"`
	Compacted         bool  `json:"compacted"`
	CompactionCount   int   `json:"compactionCount"`
}

// AgentBackend abstracts OpenCode (or a test fake) from the queue worker and
// the agent context controls.
type AgentBackend interface {
	EnsureSession(ctx context.Context, reviewSessionID, existingOCSessionID, title string) (string, error)
	Submit(ctx context.Context, reviewSessionID, ocSessionID, messageID, prompt string) error
	Status(ctx context.Context, reviewSessionID, ocSessionID, messageID string) (RunStatus, error)
	Permissions(ctx context.Context, reviewSessionID, ocSessionID string) ([]PermissionRequest, error)
	ReplyPermission(ctx context.Context, reviewSessionID, ocSessionID, requestID string, allow bool) error
	Interrupt(ctx context.Context, reviewSessionID, ocSessionID string) error
	Models(ctx context.Context, reviewSessionID string) ([]ModelOption, error)
	DefaultModel(ctx context.Context, reviewSessionID string) (*ModelOption, error)
	SwitchModel(ctx context.Context, reviewSessionID, ocSessionID string, sel ModelSelection) error
	Compact(ctx context.Context, reviewSessionID, ocSessionID string) error
	ContextUsage(ctx context.Context, reviewSessionID, ocSessionID string) (*AgentContextUsage, error)
	ActiveContextIDs(ctx context.Context, reviewSessionID, ocSessionID string) (map[string]bool, error)
	Events(reviewSessionID string) <-chan Event
	Close(ctx context.Context) error
}

// Attention describes why a queue item is parked in needs_attention.
type Attention struct {
	Kind        string              `json:"kind"` // "anchor" or "permission"
	Message     string              `json:"message,omitempty"`
	Permissions []PermissionRequest `json:"permissions,omitempty"`
}

// PromptHistoryMessage is one earlier message restored into a compacted
// thread's prompt.
type PromptHistoryMessage struct {
	Author string
	Body   string
}

// BuildPrompt builds the message sent to the agent for one queue item.
func BuildPrompt(documentPath string, a anchor.Anchor, comment string) string {
	return BuildPromptWithHistory(documentPath, a, comment, nil)
}

// BuildPromptWithHistory builds a prompt and, when a thread's earlier
// conversation was removed from the model context by compaction, prepends the
// full prior exchange in chronological order.
func BuildPromptWithHistory(documentPath string, a anchor.Anchor, comment string, history []PromptHistoryMessage) string {
	pre := collapseContext(a.Prefix)
	suf := collapseContext(a.Suffix)
	parts := []string{"[...]"}
	if pre != "" {
		parts = append(parts, pre)
	}
	parts = append(parts, a.Quote)
	if suf != "" {
		parts = append(parts, suf)
	}
	parts = append(parts, "[...]")
	contextLine := strings.Join(parts, " ")
	header := fmt.Sprintf("Document: %s\nHighlighted: %s\nContext: %s", documentPath, a.Quote, contextLine)
	return buildPromptWithHeader(header, "Comment", "comment", "this thread", comment, history)
}

// BuildChatPrompt builds a chat message prompt for the document's session.
func BuildChatPrompt(documentPath, message string) string {
	return BuildChatPromptWithHistory(documentPath, message, nil)
}

// BuildChatPromptWithHistory builds a chat prompt and prepends its restored
// conversation when compaction dropped it from the model context.
func BuildChatPromptWithHistory(documentPath, message string, history []PromptHistoryMessage) string {
	return buildPromptWithHeader("Document: "+documentPath, "Chat message", "chat message", "this chat", message, history)
}

func buildPromptWithHeader(header, label, kind, scope, message string, history []PromptHistoryMessage) string {
	if len(history) == 0 {
		return fmt.Sprintf(
			"%s\n%s: %s\n\nReply in this session. Edit the document only if the %s calls for a change.",
			header, label, message, kind,
		)
	}
	var transcript strings.Builder
	for i, msg := range history {
		if i > 0 {
			transcript.WriteString("\n\n")
		}
		role := "User"
		if msg.Author == "agent" {
			role = "Agent"
		}
		fmt.Fprintf(&transcript, "[%s]\n%s", role, strings.TrimSpace(msg.Body))
	}
	return fmt.Sprintf(
		"%s\n\nEarlier conversation in %s (the model context was compacted; here is the full previous exchange):\n\n%s\n\nNew %s: %s\n\nReply in this session. Edit the document only if the %s calls for a change.",
		header, scope, transcript.String(), kind, message, kind,
	)
}

func collapseContext(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	// Collapse whitespace so the prompt's context stays one readable line.
	return strings.Join(strings.Fields(s), " ")
}
