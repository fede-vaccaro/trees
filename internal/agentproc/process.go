// Package agentproc provides the shared JSONL subprocess plumbing for
// stdio agent backends (pi, omp, claude, codex).
package agentproc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const stderrTailLimit = 64 * 1024

// Process is one running JSONL agent subprocess.
type Process struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdinMu  sync.Mutex
	stderrMu sync.Mutex
	stderr   []byte
	done     chan struct{}
	waitErr  error
	closeMu  sync.Once

	pendingMu sync.Mutex
	pending   map[string]*pendingEntry
	order     []string
	nextID    atomic.Int64
	onFrame   func(json.RawMessage)

	transformMu sync.RWMutex
	transform   func(json.RawMessage) json.RawMessage
}

// SetTransform installs a hook that can consume (return nil) or replace
// each parsed stdout frame before response matching and onFrame dispatch.
func (p *Process) SetTransform(fn func(json.RawMessage) json.RawMessage) {
	p.transformMu.Lock()
	p.transform = fn
	p.transformMu.Unlock()
}

type pendingEntry struct {
	ch      chan json.RawMessage
	command string
}

// Start launches binary with args, env and dir and begins reading JSONL from
// stdout. Non-response frames are passed to onFrame.
func Start(binary string, args, env []string, dir string, onFrame func(json.RawMessage)) (*Process, error) {
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &Process{
		cmd:     cmd,
		stdin:   stdin,
		done:    make(chan struct{}),
		pending: map[string]*pendingEntry{},
		onFrame: onFrame,
	}
	go p.readStderr(stderr)
	go p.readStdout(stdout)
	go func() {
		p.waitErr = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *Process) readStderr(r io.Reader) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			p.stderrMu.Lock()
			p.stderr = append(p.stderr, buf[:n]...)
			if len(p.stderr) > stderrTailLimit {
				p.stderr = p.stderr[len(p.stderr)-stderrTailLimit:]
			}
			p.stderrMu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// AppendStderr records diagnostic text in the bounded stderr tail.
func (p *Process) AppendStderr(s string) {
	p.stderrMu.Lock()
	p.stderr = append(p.stderr, []byte(s)...)
	if len(p.stderr) > stderrTailLimit {
		p.stderr = p.stderr[len(p.stderr)-stderrTailLimit:]
	}
	p.stderrMu.Unlock()
}

func (p *Process) readStdout(r io.Reader) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSuffix(line, []byte("\n"))
			line = bytes.TrimSuffix(line, []byte("\r"))
			if len(bytes.TrimSpace(line)) > 0 {
				p.handleLine(line)
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *Process) handleLine(line []byte) {
	raw := append(json.RawMessage(nil), line...)
	if !json.Valid(raw) {
		p.AppendStderr("unparseable stdout line: " + string(raw) + "\n")
		return
	}
	p.transformMu.RLock()
	transform := p.transform
	p.transformMu.RUnlock()
	if transform != nil {
		raw = transform(raw)
		if len(raw) == 0 {
			return
		}
	}
	var head struct {
		Type      string `json:"type"`
		Method    string
		Result    json.RawMessage
		Error     json.RawMessage
		ID        json.RawMessage `json:"id"`
		RequestID string          `json:"request_id"`
		Command   string          `json:"command"`
		Response  *struct {
			RequestID    string `json:"request_id"`
			RequestIDAlt string `json:"requestId"`
		} `json:"response"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		p.AppendStderr("unparseable stdout line: " + string(raw) + "\n")
		return
	}
	id := decodeID(head.ID)
	if id == "" && head.RequestID != "" {
		id = head.RequestID
	}
	if id == "" && head.Response != nil {
		if head.Response.RequestID != "" {
			id = head.Response.RequestID
		} else if head.Response.RequestIDAlt != "" {
			id = head.Response.RequestIDAlt
		}
	}
	isResp := head.Type == "response" || head.Type == "control_response" || strings.HasSuffix(head.Type, "_response")
	// Codex app-server uses JSON-RPC envelopes. Server requests also carry
	// ids, but only replies have a result or error and no method.
	if head.Type == "" && head.Method == "" && id != "" && (head.Result != nil || head.Error != nil) {
		isResp = true
	}
	if isResp {
		var ch chan json.RawMessage
		p.pendingMu.Lock()
		if id != "" {
			if ent, ok := p.pending[id]; ok {
				ch = ent.ch
				delete(p.pending, id)
				removeOrder(&p.order, id)
			}
		} else if head.Command != "" {
			for _, key := range p.order {
				ent, ok := p.pending[key]
				if ok && ent.command == head.Command {
					ch = ent.ch
					delete(p.pending, key)
					removeOrder(&p.order, key)
					break
				}
			}
		}
		p.pendingMu.Unlock()
		if ch != nil {
			select {
			case ch <- raw:
			default:
			}
			return
		}
	}
	if p.onFrame != nil {
		p.onFrame(raw)
	}
}

func removeOrder(order *[]string, key string) {
	for i, k := range *order {
		if k == key {
			*order = append((*order)[:i], (*order)[i+1:]...)
			return
		}
	}
}

func decodeID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return strings.Trim(strings.TrimSpace(string(raw)), `"`)
}

// Send writes cmd as one JSON line and, when wantResponse is true, waits for
// the matching response frame. A string "id" field is assigned when absent.
func (p *Process) Send(ctx context.Context, cmd any, wantResponse bool) (json.RawMessage, error) {
	data, err := json.Marshal(cmd)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	id := ""
	if existing, ok := m["id"]; ok {
		switch v := existing.(type) {
		case string:
			id = v
		case float64:
			id = strconv.FormatInt(int64(v), 10)
		}
	}
	correlationKey := "id"
	if existing, ok := m["request_id"]; ok {
		if s, ok := existing.(string); ok && s != "" {
			id = s
			correlationKey = ""
		}
	}
	if id == "" && wantResponse {
		id = "trees-" + strconv.FormatInt(p.nextID.Add(1), 10)
		m["id"] = id
	}
	if correlationKey == "id" && wantResponse && m["id"] != nil {
		if _, ok := m["id"].(string); !ok {
			m["id"] = id
		}
	}
	data, err = json.Marshal(m)
	if err != nil {
		return nil, err
	}
	cmdName := ""
	if v, ok := m["command"].(string); ok {
		cmdName = v
	}
	if v, ok := m["type"].(string); ok && cmdName == "" {
		cmdName = v
	}
	var ch chan json.RawMessage
	if wantResponse {
		ch = make(chan json.RawMessage, 1)
		p.pendingMu.Lock()
		p.pending[id] = &pendingEntry{ch: ch, command: cmdName}
		p.order = append(p.order, id)
		p.pendingMu.Unlock()
		defer func() {
			p.pendingMu.Lock()
			delete(p.pending, id)
			removeOrder(&p.order, id)
			p.pendingMu.Unlock()
		}()
	}
	if err := p.WriteRaw(ctx, data); err != nil {
		return nil, err
	}
	if !wantResponse {
		return nil, nil
	}
	select {
	case raw := <-ch:
		return raw, nil
	case <-p.done:
		return nil, p.exitError()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// WriteRaw writes one already-encoded JSON frame followed by a newline.
func (p *Process) WriteRaw(ctx context.Context, data []byte) error {
	select {
	case <-p.done:
		return p.exitError()
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
	if _, err := p.stdin.Write(append(data, '\n')); err != nil {
		return p.exitError()
	}
	return nil
}

// SendWithID writes cmd with a caller-chosen string id without waiting.
func (p *Process) SendWithID(ctx context.Context, cmd map[string]any, id string) error {
	cmd["id"] = id
	data, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	return p.WriteRaw(ctx, data)
}

func (p *Process) exitError() error {
	stderr := strings.TrimSpace(p.StderrTail())
	if stderr != "" {
		return fmt.Errorf("process exited: %s", stderr)
	}
	if p.waitErr != nil {
		return fmt.Errorf("process exited: %v", p.waitErr)
	}
	return errors.New("process exited")
}

// StderrTail returns the last 64 KiB of stderr plus unparseable stdout lines.
func (p *Process) StderrTail() string {
	p.stderrMu.Lock()
	defer p.stderrMu.Unlock()
	return string(p.stderr)
}

// Done closes when the process exits.
func (p *Process) Done() <-chan struct{} { return p.done }

// Close closes stdin, waits up to 3s for exit, then kills the process.
func (p *Process) Close() {
	p.closeMu.Do(func() {
		p.stdinMu.Lock()
		_ = p.stdin.Close()
		p.stdinMu.Unlock()
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			if p.cmd.Process != nil {
				_ = p.cmd.Process.Kill()
			}
			<-p.done
		}
	})
}
