// Package session owns review sessions, comments, anchors, revisions, the
// serial queue worker and the prompt sent to the agent.
package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"mdreview/internal/anchor"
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
}

// AgentBackend abstracts OpenCode (or a test fake) from the queue worker.
type AgentBackend interface {
	EnsureSession(ctx context.Context, reviewSessionID, existingOCSessionID, title string) (string, error)
	Submit(ctx context.Context, reviewSessionID, ocSessionID, messageID, prompt string) error
	Status(ctx context.Context, reviewSessionID, ocSessionID, messageID string) (RunStatus, error)
	Permissions(ctx context.Context, reviewSessionID, ocSessionID string) ([]PermissionRequest, error)
	ReplyPermission(ctx context.Context, reviewSessionID, ocSessionID, requestID string, allow bool) error
	Interrupt(ctx context.Context, reviewSessionID, ocSessionID string) error
	Events(reviewSessionID string) <-chan Event
	Close(ctx context.Context) error
}

// Attention describes why a queue item is parked in needs_attention.
type Attention struct {
	Kind        string              `json:"kind"` // "anchor" or "permission"
	Message     string              `json:"message,omitempty"`
	Permissions []PermissionRequest `json:"permissions,omitempty"`
}

// BuildPrompt builds the message sent to the agent for one queue item.
func BuildPrompt(documentPath string, a anchor.Anchor, comment string) string {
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
	return fmt.Sprintf(
		"Document: %s\nHighlighted: %s\nContext: %s\nComment: %s\n\nReply in this session. Edit the document only if the comment calls for a change.",
		documentPath, a.Quote, contextLine, comment,
	)
}

func collapseContext(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	// Collapse whitespace so the prompt's context stays one readable line.
	return strings.Join(strings.Fields(s), " ")
}
