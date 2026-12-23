package session

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"trees/internal/claudeagent"
	"trees/internal/store"
)

type pendingPermission struct {
	requestID string
	tool      string
	input     map[string]any
	message   string
}

type claudeSession struct {
	mu   sync.Mutex
	proc *claudeagent.Proc
	hash string
	gen  int

	events chan Event
	runs   *runStateStore

	modelsCached bool
	models       []ModelOption

	perms   map[string]*pendingPermission
	permOrd []string

	activeRun  string
	finalText  string
	reqCounter int
	freshID    string

	compactPending   bool
	compactCount     int
	lastCompactionAt time.Time
}

// ClaudeBackend implements AgentBackend over `claude -p` stream-json.
type ClaudeBackend struct {
	store   *store.Store
	binary  string
	dataDir string

	mu       sync.Mutex
	sessions map[string]*claudeSession
}

// NewClaudeBackend creates a claude backed AgentBackend.
func NewClaudeBackend(st *store.Store, dataDir string) *ClaudeBackend {
	binary := os.Getenv("TREES_CLAUDE_BIN")
	if binary == "" {
		binary = "claude"
	}
	return &ClaudeBackend{store: st, binary: binary, dataDir: dataDir, sessions: map[string]*claudeSession{}}
}

func (b *ClaudeBackend) sessionState(reviewSessionID string) *claudeSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	ms, ok := b.sessions[reviewSessionID]
	if !ok {
		ms = &claudeSession{
			events: make(chan Event, 256),
			runs:   newRunStateStore(),
			perms:  map[string]*pendingPermission{},
		}
		b.sessions[reviewSessionID] = ms
	}
	return ms
}

func (b *ClaudeBackend) loadConfig(reviewSessionID, sessionID string) (claudeagent.SpawnConfig, string, error) {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return claudeagent.SpawnConfig{}, "", err
	}
	repos, err := b.store.ListRepos(reviewSessionID)
	if err != nil {
		return claudeagent.SpawnConfig{}, "", err
	}
	var refPaths []string
	for _, r := range repos {
		refPaths = append(refPaths, r.Alias+"="+r.Path)
	}
	sort.Strings(refPaths)
	cfg := claudeagent.SpawnConfig{
		Binary:               b.binary,
		SessionID:            sessionID,
		PrimaryRoot:          sess.PrimaryRoot,
		StandingInstructions: DefaultStandingInstructions(sess.DocumentPath),
	}
	h := sha256.New()
	for _, part := range append([]string{"claude", sess.PrimaryRoot, sess.DocumentPath, sessionID}, refPaths...) {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return cfg, hex.EncodeToString(h.Sum(nil)), nil
}

func (b *ClaudeBackend) ensureProcLocked(ctx context.Context, reviewSessionID string, ms *claudeSession, sessionID string) (*claudeagent.Proc, error) {
	cfg, hash, err := b.loadConfig(reviewSessionID, sessionID)
	if err != nil {
		return nil, err
	}
	if ms.proc != nil {
		alive := true
		select {
		case <-ms.proc.Done():
			alive = false
		default:
		}
		if alive && ms.hash == hash {
			return ms.proc, nil
		}
		ms.proc.Close()
		ms.proc = nil
		ms.runs.clearAll("agent process restarted with new configuration")
		ms.perms = map[string]*pendingPermission{}
		ms.permOrd = nil
		ms.activeRun = ""
	}
	opts := claudeagent.Options{OnFrame: func(raw json.RawMessage) {
		b.handleFrame(reviewSessionID, ms, raw)
	}}
	cfg.Resume = sessionID != ms.freshID
	proc, err := claudeagent.Start(ctx, cfg, opts)
	if err != nil {
		var se *claudeagent.StartError
		if errors.As(err, &se) {
			if se.NoConversation && cfg.Resume {
				cfg.Resume = false
				proc, err = claudeagent.Start(ctx, cfg, opts)
			} else if strings.Contains(se.Message, "is already in use") && !cfg.Resume {
				cfg.Resume = true
				proc, err = claudeagent.Start(ctx, cfg, opts)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if ms.freshID == sessionID {
		ms.freshID = ""
	}
	ms.proc = proc
	ms.hash = hash
	ms.gen++
	ms.modelsCached = false
	ms.models = nil
	ms.activeRun = ""
	go b.watchExit(reviewSessionID, ms, proc, ms.gen)
	return proc, nil
}

func (b *ClaudeBackend) watchExit(reviewSessionID string, ms *claudeSession, proc *claudeagent.Proc, gen int) {
	<-proc.Done()
	tail := strings.TrimSpace(proc.StderrTail())
	if tail == "" {
		tail = "process exited"
	}
	ms.mu.Lock()
	if ms.proc != proc || ms.gen != gen {
		ms.mu.Unlock()
		return
	}
	ms.proc = nil
	ms.mu.Unlock()
	ms.runs.clearAll(tail)
	ms.mu.Lock()
	ms.perms = map[string]*pendingPermission{}
	ms.permOrd = nil
	ms.activeRun = ""
	ms.mu.Unlock()
	emitEvent(ms.events, "session.execution.failed", reviewSessionID)
	emitEvent(ms.events, "session.permission.updated", reviewSessionID)
}

func (b *ClaudeBackend) handleFrame(reviewSessionID string, ms *claudeSession, raw json.RawMessage) {
	var head struct {
		Type      string `json:"type"`
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Response  *struct {
			Subtype      string `json:"subtype"`
			RequestID    string `json:"request_id"`
			RequestIDAlt string `json:"requestId"`
		} `json:"response"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return
	}
	switch head.Type {
	case "assistant":
		var frame struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &frame); err == nil {
			text := claudeagent.Text(frame.Message.Content)
			if text != "" {
				ms.mu.Lock()
				ms.finalText = text
				ms.mu.Unlock()
			}
		}
	case "result":
		var rf claudeagent.ResultFrame
		if err := json.Unmarshal(raw, &rf); err != nil {
			return
		}
		b.handleResult(reviewSessionID, ms, &rf)
	case "system":
		switch head.Subtype {
		case "compact_boundary":
			ms.mu.Lock()
			ms.compactPending = false
			ms.compactCount++
			ms.lastCompactionAt = time.Now()
			ms.mu.Unlock()
			emitEvent(ms.events, "session.next.compaction.ended", reviewSessionID)
		case "status":
			var frame struct {
				CompactResult string `json:"compact_result"`
			}
			if err := json.Unmarshal(raw, &frame); err == nil && frame.CompactResult == "failed" {
				ms.mu.Lock()
				ms.compactPending = false
				ms.mu.Unlock()
			}
		}
	case "control_cancel_request":
		var frame struct {
			RequestID string `json:"request_id"`
		}
		if err := json.Unmarshal(raw, &frame); err == nil && frame.RequestID != "" {
			ms.mu.Lock()
			b.removePermLocked(ms, frame.RequestID)
			ms.mu.Unlock()
			emitEvent(ms.events, "session.permission.updated", reviewSessionID)
		}
	case "control_request":
		var cr claudeagent.CanUseToolRequest
		if err := json.Unmarshal(raw, &cr); err != nil {
			return
		}
		if cr.Request.Subtype == "can_use_tool" {
			b.handleCanUseTool(reviewSessionID, ms, &cr)
		}
	case "control_response":
		// Consumed by agentproc response correlation; nothing to do here.
	}
}

func (b *ClaudeBackend) removePermLocked(ms *claudeSession, requestID string) {
	delete(ms.perms, requestID)
	for i, id := range ms.permOrd {
		if id == requestID {
			ms.permOrd = append(ms.permOrd[:i], ms.permOrd[i+1:]...)
			break
		}
	}
}

func (b *ClaudeBackend) handleCanUseTool(reviewSessionID string, ms *claudeSession, cr *claudeagent.CanUseToolRequest) {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return
	}
	repos, err := b.store.ListRepos(reviewSessionID)
	if err != nil {
		return
	}
	roots := []string{sess.PrimaryRoot}
	for _, r := range repos {
		roots = append(roots, r.Path)
	}
	allowed, pathKnown := toolCallAllowed(sess.DocumentPath, roots, cr.Request.ToolName, cr.Request.Input)
	ms.mu.Lock()
	proc := ms.proc
	ms.mu.Unlock()
	rid := cr.RequestID
	if !pathKnown {
		ms.mu.Lock()
		if _, exists := ms.perms[rid]; !exists {
			ms.permOrd = append(ms.permOrd, rid)
		}
		ms.perms[rid] = &pendingPermission{requestID: rid, tool: cr.Request.ToolName, input: cr.Request.Input, message: cr.Request.Description}
		ms.mu.Unlock()
		emitEvent(ms.events, "session.permission.updated", reviewSessionID)
		return
	}
	if proc == nil {
		return
	}
	response := map[string]any{}
	if allowed {
		response = map[string]any{"behavior": "allow", "updatedInput": cr.Request.Input}
	} else {
		response = map[string]any{"behavior": "deny", "message": "blocked by trees agent policy"}
	}
	_ = proc.Send(context.Background(), map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": rid,
			"response":   response,
		},
	})
}

func (b *ClaudeBackend) handleResult(reviewSessionID string, ms *claudeSession, rf *claudeagent.ResultFrame) {
	ms.mu.Lock()
	if ms.compactPending {
		// Compaction turn: never completes a queue run.
		if rf.IsError {
			ms.compactPending = false
		}
		ms.mu.Unlock()
		return
	}
	runID := ms.activeRun
	finalText := ms.finalText
	proc := ms.proc
	ms.mu.Unlock()
	if runID == "" {
		return
	}
	ms.mu.Lock()
	ms.activeRun = ""
	ms.mu.Unlock()
	_ = proc
	text := rf.Result
	if text == "" {
		text = finalText
	}
	switch {
	case rf.Subtype == "success" && !rf.IsError:
		ms.runs.setCompleted(runID, text)
		emitEvent(ms.events, "session.execution.succeeded", reviewSessionID)
	case rf.IsError && rf.IsUserCancel():
		ms.runs.setInterrupted(runID)
		emitEvent(ms.events, "session.execution.failed", reviewSessionID)
	default:
		ms.runs.setFailed(runID, rf.ResultErrorText())
		emitEvent(ms.events, "session.execution.failed", reviewSessionID)
	}
}

func (b *ClaudeBackend) EnsureSession(ctx context.Context, reviewSessionID, existingSessionID, title string) (string, error) {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return "", err
	}
	id := sess.AgentSessionID
	if id == "" {
		id = existingSessionID
	}
	generated := false
	if id == "" {
		id = newUUIDv4()
		if err := b.store.SetAgentSessionID(reviewSessionID, id); err != nil {
			return "", err
		}
		generated = true
	}
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if generated {
		ms.freshID = id
	}
	if _, err := b.ensureProcLocked(ctx, reviewSessionID, ms, id); err != nil {
		ms.freshID = ""
		return "", err
	}
	return id, nil
}

func (b *ClaudeBackend) Submit(ctx context.Context, reviewSessionID, agentSessionID, messageID, prompt string) error {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentSessionID)
	if err != nil {
		ms.mu.Unlock()
		return err
	}
	ms.activeRun = messageID
	ms.finalText = ""
	ms.mu.Unlock()
	ms.runs.setRunning(messageID)
	if err := proc.Send(ctx, map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": prompt},
	}); err != nil {
		ms.mu.Lock()
		if ms.activeRun == messageID {
			ms.activeRun = ""
		}
		ms.mu.Unlock()
		ms.runs.drop(messageID)
		return err
	}
	return nil
}

func (b *ClaudeBackend) Status(ctx context.Context, reviewSessionID, agentSessionID, messageID string) (RunStatus, error) {
	ms := b.sessionState(reviewSessionID)
	if st, ok := ms.runs.get(messageID); ok {
		return st, nil
	}
	item, err := b.store.GetQueueItemByAgentMessageID(reviewSessionID, messageID)
	if err != nil || item.AgentPrompt == "" {
		return RunStatus{State: RunMissing, Error: "the agent session no longer has a completed run for this prompt"}, nil
	}
	entries, err := b.readTranscript(agentSessionID)
	if err != nil {
		return RunStatus{State: RunMissing, Error: "the agent session no longer has a completed run for this prompt"}, nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if claudeagent.EntryRole(e) != "user" || claudeagent.EntryText(e) != item.AgentPrompt {
			continue
		}
		for j := i + 1; j < len(entries); j++ {
			n := entries[j]
			if claudeagent.EntryRole(n) != "assistant" {
				continue
			}
			if claudeagent.EntryStopReason(n) == "tool_use" {
				continue
			}
			text := claudeagent.EntryText(n)
			if text != "" {
				return RunStatus{State: RunCompleted, FinalText: text}, nil
			}
		}
		break
	}
	return RunStatus{State: RunMissing, Error: "the agent session no longer has a completed run for this prompt"}, nil
}

func (b *ClaudeBackend) claudeConfigDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

func (b *ClaudeBackend) transcriptPath(agentSessionID string) string {
	cfg := b.claudeConfigDir()
	if cfg == "" || agentSessionID == "" {
		return ""
	}
	matches, err := filepath.Glob(filepath.Join(cfg, "projects", "*", agentSessionID+".jsonl"))
	if err != nil || len(matches) == 0 {
		return ""
	}
	return matches[0]
}

func (b *ClaudeBackend) readTranscript(agentSessionID string) ([]claudeagent.TranscriptEntry, error) {
	path := b.transcriptPath(agentSessionID)
	if path == "" {
		return nil, os.ErrNotExist
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []claudeagent.TranscriptEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		if e, ok := claudeagent.ParseTranscriptEntry(line); ok {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

func (b *ClaudeBackend) CompactInfo(agentSessionID string) (int, time.Time, error) {
	entries, err := b.readTranscript(agentSessionID)
	if err != nil {
		return 0, time.Time{}, err
	}
	count := 0
	var last time.Time
	for _, e := range entries {
		if e.IsCompactSummary || (e.Type == "system" && e.Subtype == "compact_boundary") {
			count++
			if t, err := time.Parse(time.RFC3339, e.Timestamp); err == nil {
				if t.After(last) {
					last = t
				}
			}
		}
	}
	return count, last, nil
}

func (b *ClaudeBackend) Permissions(ctx context.Context, reviewSessionID, agentSessionID string) ([]PermissionRequest, error) {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	defer ms.mu.Unlock()
	out := make([]PermissionRequest, 0, len(ms.permOrd))
	for _, id := range ms.permOrd {
		p := ms.perms[id]
		if p == nil {
			continue
		}
		out = append(out, PermissionRequest{
			ID:        p.requestID,
			SessionID: reviewSessionID,
			Action:    p.tool,
			Resources: []string{},
			Message:   p.message,
		})
	}
	return out, nil
}

func (b *ClaudeBackend) ReplyPermission(ctx context.Context, reviewSessionID, agentSessionID, requestID string, allow bool) error {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	p := ms.perms[requestID]
	proc := ms.proc
	b.removePermLocked(ms, requestID)
	ms.mu.Unlock()
	if proc == nil {
		return errors.New("agent process is not running")
	}
	if p == nil {
		return nil
	}
	response := map[string]any{}
	if allow {
		response = map[string]any{"behavior": "allow", "updatedInput": p.input}
	} else {
		response = map[string]any{"behavior": "deny", "message": "blocked by trees agent policy"}
	}
	return proc.Send(ctx, map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response":   response,
		},
	})
}

func (b *ClaudeBackend) Interrupt(ctx context.Context, reviewSessionID, agentSessionID string) error {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentSessionID)
	if err != nil {
		ms.mu.Unlock()
		return err
	}
	ms.reqCounter++
	rid := fmt.Sprintf("trees-int-%d", ms.reqCounter)
	ms.mu.Unlock()
	raw, err := proc.Request(ctx, rid, map[string]any{"subtype": "interrupt", "cancel_queued": true})
	if err != nil {
		return err
	}
	var cr claudeagent.ControlResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return errors.New("invalid interrupt response")
	}
	if !cr.Success() {
		if cr.Response.Error != "" {
			return errors.New(cr.Response.Error)
		}
		return errors.New("interrupt failed")
	}
	return nil
}

func (b *ClaudeBackend) agentID(ctx context.Context, reviewSessionID string) (string, error) {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return "", err
	}
	if sess.AgentSessionID != "" {
		return sess.AgentSessionID, nil
	}
	return b.EnsureSession(ctx, reviewSessionID, "", "")
}

func (b *ClaudeBackend) Models(ctx context.Context, reviewSessionID string) ([]ModelOption, error) {
	agentID, err := b.agentID(ctx, reviewSessionID)
	if err != nil {
		return nil, err
	}
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	if ms.modelsCached {
		out := append([]ModelOption(nil), ms.models...)
		ms.mu.Unlock()
		return out, nil
	}
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentID)
	if err != nil {
		ms.mu.Unlock()
		return nil, err
	}
	ms.reqCounter++
	rid := fmt.Sprintf("trees-models-%d", ms.reqCounter)
	ms.mu.Unlock()
	raw, err := proc.Request(ctx, rid, map[string]any{"subtype": "list_models"})
	if err != nil {
		return nil, err
	}
	var cr claudeagent.ControlResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return nil, errors.New("invalid list_models response")
	}
	if !cr.Success() {
		if cr.Response.Error != "" {
			return nil, errors.New(cr.Response.Error)
		}
		return nil, errors.New("list_models failed")
	}
	var payload struct {
		Models []claudeagent.ModelEntry `json:"models"`
		Result struct {
			Models []claudeagent.ModelEntry `json:"models"`
		} `json:"response"`
	}
	_ = json.Unmarshal(cr.Response.Response, &payload)
	entries := payload.Models
	if len(entries) == 0 {
		entries = payload.Result.Models
	}
	if len(entries) == 0 {
		_ = json.Unmarshal(cr.Response.Response, &struct {
			Models *[]claudeagent.ModelEntry `json:"models"`
		}{Models: &entries})
	}
	out := make([]ModelOption, 0, len(entries))
	for _, e := range entries {
		if e.Disabled || e.Value == "" {
			continue
		}
		name := e.DisplayName
		if name == "" {
			name = e.Value
		}
		variants := e.SupportedEffortLevels
		if variants == nil {
			variants = []string{}
		}
		out = append(out, ModelOption{
			ProviderID: "claude",
			ModelID:    e.Value,
			Name:       name,
			Variants:   variants,
		})
	}
	ms.mu.Lock()
	ms.models = out
	ms.modelsCached = true
	ms.mu.Unlock()
	return append([]ModelOption(nil), out...), nil
}

func (b *ClaudeBackend) DefaultModel(ctx context.Context, reviewSessionID string) (*ModelOption, error) {
	models, err := b.Models(ctx, reviewSessionID)
	if err != nil {
		return nil, err
	}
	for _, m := range models {
		if m.ModelID == "default" {
			opt := m
			return &opt, nil
		}
	}
	return nil, nil
}

func (b *ClaudeBackend) SwitchModel(ctx context.Context, reviewSessionID, agentSessionID string, sel ModelSelection) error {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentSessionID)
	if err != nil {
		ms.mu.Unlock()
		return err
	}
	ms.reqCounter++
	rid := fmt.Sprintf("trees-model-%d", ms.reqCounter)
	ms.mu.Unlock()
	raw, err := proc.Request(ctx, rid, map[string]any{"subtype": "set_model", "model": sel.ModelID})
	if err != nil {
		return err
	}
	var cr claudeagent.ControlResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return errors.New("invalid set_model response")
	}
	if !cr.Success() {
		if cr.Response.Error != "" {
			return errors.New(cr.Response.Error)
		}
		return errors.New("set_model failed")
	}
	if sel.Variant != "" {
		ms.mu.Lock()
		ms.reqCounter++
		rid2 := fmt.Sprintf("trees-effort-%d", ms.reqCounter)
		ms.mu.Unlock()
		raw, err := proc.Request(ctx, rid2, map[string]any{
			"subtype":  "apply_flag_settings",
			"settings": map[string]any{"effortLevel": sel.Variant},
		})
		if err != nil {
			return err
		}
		var cr2 claudeagent.ControlResponse
		if err := json.Unmarshal(raw, &cr2); err != nil {
			return errors.New("invalid apply_flag_settings response")
		}
		if !cr2.Success() {
			if cr2.Response.Error != "" {
				return errors.New(cr2.Response.Error)
			}
			return errors.New("apply_flag_settings failed")
		}
	}
	return nil
}

func (b *ClaudeBackend) ContextUsage(ctx context.Context, reviewSessionID, agentSessionID string) (*AgentContextUsage, error) {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return nil, err
	}
	agentID := sess.AgentSessionID
	if agentID == "" {
		agentID, err = b.EnsureSession(ctx, reviewSessionID, "", "")
		if err != nil {
			return nil, err
		}
	}
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentID)
	if err != nil {
		ms.mu.Unlock()
		return nil, err
	}
	ms.reqCounter++
	rid := fmt.Sprintf("trees-ctx-%d", ms.reqCounter)
	ms.mu.Unlock()
	usage := &AgentContextUsage{}
	if count, last, err := b.CompactInfo(agentID); err == nil {
		usage.CompactionCount = count
		usage.Compacted = count > 0
		ms.mu.Lock()
		if last.After(ms.lastCompactionAt) {
			ms.lastCompactionAt = last
		}
		ms.mu.Unlock()
	} else {
		ms.mu.Lock()
		usage.CompactionCount = ms.compactCount
		usage.Compacted = ms.compactCount > 0
		ms.mu.Unlock()
	}
	raw, err := proc.Request(ctx, rid, map[string]any{"subtype": "get_context_usage"})
	if err != nil {
		return usage, nil
	}
	var cr claudeagent.ControlResponse
	if err := json.Unmarshal(raw, &cr); err != nil || !cr.Success() {
		return usage, nil
	}
	var p struct {
		TotalTokens  int64 `json:"totalTokens"`
		RawMaxTokens int64 `json:"rawMaxTokens"`
		MaxTokens    int64 `json:"maxTokens"`
	}
	var wrapper struct {
		Usage    json.RawMessage `json:"usage"`
		Response json.RawMessage `json:"response"`
	}
	_ = json.Unmarshal(cr.Response.Response, &wrapper)
	if len(wrapper.Usage) > 0 {
		_ = json.Unmarshal(wrapper.Usage, &p)
	} else if len(wrapper.Response) > 0 {
		_ = json.Unmarshal(wrapper.Response, &p)
	} else {
		_ = json.Unmarshal(cr.Response.Response, &p)
	}
	max := p.RawMaxTokens
	if max == 0 {
		max = p.MaxTokens
	}
	usage.Available = true
	usage.Used = p.TotalTokens
	usage.Max = max
	return usage, nil
}

func (b *ClaudeBackend) Compact(ctx context.Context, reviewSessionID, agentSessionID string) error {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return err
	}
	agentID := sess.AgentSessionID
	if agentID == "" {
		agentID, err = b.EnsureSession(ctx, reviewSessionID, "", "")
		if err != nil {
			return err
		}
	}
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentID)
	if err != nil {
		ms.mu.Unlock()
		return err
	}
	ms.compactPending = true
	ms.mu.Unlock()
	return proc.Send(ctx, map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": "/compact"},
	})
}

func (b *ClaudeBackend) ActiveContextIDs(ctx context.Context, reviewSessionID, agentSessionID string) (map[string]bool, error) {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return nil, err
	}
	agentID := sess.AgentSessionID
	if agentID == "" {
		agentID = agentSessionID
	}
	count, last, err := b.CompactInfo(agentID)
	into := 0
	if err == nil {
		into = count
	} else {
		ms := b.sessionState(reviewSessionID)
		ms.mu.Lock()
		into = ms.compactCount
		if ms.lastCompactionAt.After(last) {
			last = ms.lastCompactionAt
		}
		ms.mu.Unlock()
	}
	_ = into
	cutoff := sess.AgentSessionCreatedAt
	if last.After(cutoff) {
		cutoff = last
	}
	return activeIDsAfterCutoff(b.store, reviewSessionID, cutoff)
}

func (b *ClaudeBackend) Events(reviewSessionID string) <-chan Event {
	return b.sessionState(reviewSessionID).events
}

// StopServer stops the claude process, keeping the stored session id.
func (b *ClaudeBackend) StopServer(reviewSessionID string) error {
	b.mu.Lock()
	ms := b.sessions[reviewSessionID]
	b.mu.Unlock()
	if ms == nil {
		return nil
	}
	ms.mu.Lock()
	proc := ms.proc
	ms.proc = nil
	ms.hash = ""
	ms.runs.clearAll("agent process stopped")
	ms.perms = map[string]*pendingPermission{}
	ms.permOrd = nil
	ms.activeRun = ""
	ms.mu.Unlock()
	if proc != nil {
		proc.Close()
	}
	return nil
}

func (b *ClaudeBackend) Close(ctx context.Context) error {
	b.mu.Lock()
	list := make([]*claudeSession, 0, len(b.sessions))
	for _, ms := range b.sessions {
		list = append(list, ms)
	}
	b.mu.Unlock()
	for _, ms := range list {
		ms.mu.Lock()
		proc := ms.proc
		ms.proc = nil
		ms.mu.Unlock()
		if proc != nil {
			proc.Close()
		}
	}
	return nil
}

var _ AgentBackend = (*ClaudeBackend)(nil)
