package piagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"trees/internal/agentproc"
)

// SpawnConfig describes one pi/omp subprocess for a review session.
type SpawnConfig struct {
	Flavor               string // "pi" or "omp"
	Binary               string
	DataDir              string
	ReviewSessionID      string
	SessionID            string
	PrimaryRoot          string
	DocumentPath         string
	AllowedRoots         []string
	StandingInstructions string
	Tools                string // overrides the flavor's default tool allowlist
}

// Proc is one running pi/omp RPC subprocess.
type Proc struct {
	Flavor  string
	Proc    *agentproc.Process
	session string
	chunks  *ChunkAssembler
}

// Options carries hooks used around process startup.
type Options struct {
	WriteGate       func(dataDir string) (string, error)
	WriteGateConfig func(dataDir, reviewSessionID, documentPath string, roots []string) (string, error)
	OnFrame         func(json.RawMessage)
}

// Start spawns the flavor CLI, performs the protocol handshake and returns a
// live Proc.
func Start(ctx context.Context, cfg SpawnConfig, opts Options) (*Proc, error) {
	if cfg.Flavor != "pi" && cfg.Flavor != "omp" {
		return nil, fmt.Errorf("unknown pi-agent flavor %q", cfg.Flavor)
	}
	if cfg.SessionID == "" {
		return nil, errors.New("piagent: session id is required")
	}
	gatePath, err := opts.WriteGate(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	gateCfgPath, err := opts.WriteGateConfig(cfg.DataDir, cfg.ReviewSessionID, cfg.DocumentPath, cfg.AllowedRoots)
	if err != nil {
		return nil, err
	}
	sessionDir := filepath.Join(cfg.DataDir, "agents", cfg.Flavor, "sessions", cfg.ReviewSessionID)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return nil, err
	}
	args := flavorArgs(cfg, sessionDir, gatePath)
	env := append(os.Environ(), "TREES_AGENT_GATE_CONFIG="+gateCfgPath)

	readyCh := make(chan struct{})
	anyFrame := make(chan struct{})
	var readyOnce bool
	frameHook := func(raw json.RawMessage) {
		if !readyOnce {
			var head struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(raw, &head); err == nil && head.Type == "ready" {
				readyOnce = true
				close(readyCh)
				return
			}
		}
		select {
		case <-anyFrame:
		default:
			close(anyFrame)
		}
		if opts.OnFrame != nil {
			opts.OnFrame(raw)
		}
	}
	p, err := agentproc.Start(cfg.Binary, args, env, cfg.PrimaryRoot, frameHook)
	if err != nil {
		return nil, err
	}
	pr := &Proc{Flavor: cfg.Flavor, Proc: p, session: cfg.SessionID, chunks: NewChunkAssembler()}
	if err := pr.handshake(ctx, readyCh, anyFrame); err != nil {
		p.Close()
		return nil, err
	}
	return pr, nil
}

func flavorArgs(cfg SpawnConfig, sessionDir, gatePath string) []string {
	tools := cfg.Tools
	if cfg.Flavor == "pi" {
		if tools == "" {
			tools = "read,grep,find,ls,edit,write"
		}
		return []string{
			"--mode", "rpc",
			"--session-dir", sessionDir,
			"--session-id", cfg.SessionID,
			"--no-extensions",
			"--no-skills",
			"--no-prompt-templates",
			"--no-context-files",
			"--no-mcp",
			"-e", gatePath,
			"--tools", tools,
			"--append-system-prompt", cfg.StandingInstructions,
		}
	}
	if tools == "" {
		tools = "read,grep,glob,find,ls,edit,write"
	}
	return []string{
		"--mode", "rpc",
		"--no-ui",
		"--session-dir", sessionDir,
		"--session-id", cfg.SessionID,
		"--no-extensions",
		"--no-skills",
		"--no-rules",
		"--no-context-files",
		"--no-lsp",
		"--no-title",
		"--only-mcp=",
		"-e", gatePath,
		"--tools", tools,
		"--append-system-prompt", cfg.StandingInstructions,
		"--approval-mode", "yolo",
	}
}

func (p *Proc) handshake(ctx context.Context, readyCh, anyFrame <-chan struct{}) error {
	if p.Flavor == "omp" {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		select {
		case <-readyCh:
			if err := p.negotiate(ctx); err != nil {
				return err
			}
			return nil
		case <-anyFrame:
			// No ready frame; continue without protocol negotiation/chunking.
			return nil
		case <-p.Proc.Done():
			return fmt.Errorf("omp exited during startup: %s", p.Proc.StderrTail())
		case <-timer.C:
			return fmt.Errorf("timed out waiting for omp ready frame: %s", p.Proc.StderrTail())
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// pi: no ready frame; require get_state success.
	raw, err := p.Send(ctx, map[string]any{"type": "get_state"}, true)
	if err != nil {
		return err
	}
	env, ok := ParseResponse(raw)
	if !ok {
		return fmt.Errorf("pi get_state: invalid response")
	}
	if err := env.ResponseError(); err != nil {
		return fmt.Errorf("pi get_state: %w", err)
	}
	return nil
}

func (p *Proc) negotiate(ctx context.Context) error {
	raw, err := p.Send(ctx, map[string]any{"type": "negotiate_protocol", "protocolVersion": 2}, true)
	if err != nil {
		return nil // continue without chunking
	}
	env, ok := ParseResponse(raw)
	if !ok || !env.Success {
		return nil
	}
	var data struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || data.ProtocolVersion != 2 {
		return nil
	}
	p.Proc.SetTransform(func(frame json.RawMessage) json.RawMessage {
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(frame, &head); err != nil || head.Type != "rpc_chunk" {
			return frame
		}
		out, err := p.chunks.Add(frame)
		if err != nil {
			p.Proc.AppendStderr(err.Error() + "\n")
			return nil
		}
		return out
	})
	return nil
}

// Send writes a command and optionally waits for its response.
func (p *Proc) Send(ctx context.Context, cmd any, wantResponse bool) (json.RawMessage, error) {
	return p.Proc.Send(ctx, cmd, wantResponse)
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
