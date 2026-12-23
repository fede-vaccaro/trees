package claudeagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"trees/internal/agentproc"
)

// SpawnConfig describes one claude subprocess for a review session.
type SpawnConfig struct {
	Binary               string
	SessionID            string
	Resume               bool
	PrimaryRoot          string
	StandingInstructions string
}

// Proc is one running claude stream-json subprocess.
type Proc struct {
	Proc *agentproc.Process
}

// Options carries frame hooks.
type Options struct {
	OnFrame func(json.RawMessage)
}

// BuildArgs returns the claude CLI arguments for cfg.
func BuildArgs(cfg SpawnConfig) []string {
	args := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--safe-mode",
		"--setting-sources", "user",
		"--permission-mode", "default",
		"--permission-prompt-tool", "stdio",
		"--tools", "Read,Edit,Write,Glob,Grep",
		"--append-system-prompt", cfg.StandingInstructions,
	}
	if cfg.Resume {
		args = append(args, "--resume", cfg.SessionID)
	} else {
		args = append(args, "--session-id", cfg.SessionID)
	}
	return args
}

// Start spawns claude and waits for the first system/init frame. It returns
// the Proc and the session id reported by init (or cfg.SessionID).
func Start(ctx context.Context, cfg SpawnConfig, opts Options) (*Proc, error) {
	if cfg.SessionID == "" {
		return nil, errors.New("claudeagent: session id is required")
	}
	initCh := make(chan string, 1)
	earlyResult := make(chan ResultFrame, 1)
	earlyExit := make(chan struct{}, 1)
	frameHook := func(raw json.RawMessage) {
		var head struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
		}
		if err := json.Unmarshal(raw, &head); err == nil {
			if head.Type == "system" && head.Subtype == "init" {
				var initFrame struct {
					SessionID string `json:"session_id"`
				}
				_ = json.Unmarshal(raw, &initFrame)
				select {
				case initCh <- initFrame.SessionID:
				default:
				}
				return
			}
			if head.Type == "result" {
				var rf ResultFrame
				if err := json.Unmarshal(raw, &rf); err == nil && rf.IsError {
					select {
					case earlyResult <- rf:
					default:
					}
				}
			}
		}
		if opts.OnFrame != nil {
			opts.OnFrame(raw)
		}
	}
	env := append(os.Environ(), "CLAUDE_CODE_ENTRYPOINT=cli")
	p, err := agentproc.Start(cfg.Binary, BuildArgs(cfg), env, cfg.PrimaryRoot, frameHook)
	if err != nil {
		return nil, err
	}
	pr := &Proc{Proc: p}
	// Announce the SDK host so claude routes tool permission checks through
	// control_request/can_use_tool instead of failing them silently.
	initDone := make(chan struct{})
	go func() {
		defer close(initDone)
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		raw, err := p.Send(reqCtx, map[string]any{
			"type":       "control_request",
			"request_id": "trees-init",
			"request":    map[string]any{"subtype": "initialize"},
		}, true)
		if err != nil {
			return
		}
		var head struct {
			Type     string `json:"type"`
			Response struct {
				Subtype string `json:"subtype"`
			} `json:"response"`
		}
		if json.Unmarshal(raw, &head) == nil && head.Type == "control_response" && head.Response.Subtype == "error" {
			p.AppendStderr("claude initialize failed\n")
		}
	}()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-initCh:
			return pr, nil
		case <-initDone:
			return pr, nil
		case rf := <-earlyResult:
			p.Close()
			return nil, &StartError{ResumeConflict: cfg.Resume, NoConversation: strings.Contains(rf.ResultErrorText(), "No conversation found with session ID"), Message: rf.ResultErrorText()}
		case <-p.Done():
			tail := p.StderrTail()
			closeEarly(earlyExit)
			msg := strings.TrimSpace(tail)
			if msg == "" {
				msg = "claude exited during startup"
			}
			return nil, &StartError{
				ResumeConflict: cfg.Resume,
				NoConversation: strings.Contains(msg, "No conversation found with session ID"),
				Message:        msg,
			}
		case <-timer.C:
			p.Close()
			return nil, fmt.Errorf("timed out waiting for claude init: %s", p.StderrTail())
		case <-ctx.Done():
			p.Close()
			return nil, ctx.Err()
		}
	}
}

func closeEarly(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// StartError reports a startup failure with recovery hints.
type StartError struct {
	NoConversation bool
	ResumeConflict bool
	Message        string
}

func (e *StartError) Error() string { return e.Message }

// Send writes a frame to stdin.
func (p *Proc) Send(ctx context.Context, frame any) error {
	_, err := p.Proc.Send(ctx, frame, false)
	return err
}

// Request sends a control_request and waits for its control_response.
func (p *Proc) Request(ctx context.Context, requestID string, request map[string]any) (json.RawMessage, error) {
	raw, err := p.Proc.Send(ctx, map[string]any{
		"type":       "control_request",
		"request_id": requestID,
		"request":    request,
	}, true)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// Close stops the subprocess.
func (p *Proc) Close() {
	if p != nil && p.Proc != nil {
		p.Proc.Close()
	}
}

// Done closes when the subprocess exits.
func (p *Proc) Done() <-chan struct{} { return p.Proc.Done() }

// StderrTail returns captured stderr.
func (p *Proc) StderrTail() string { return p.Proc.StderrTail() }
