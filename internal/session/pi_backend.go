package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"trees/internal/piagent"
	"trees/internal/store"
)

type piSession struct {
	mu    sync.Mutex
	proc  *piagent.Proc
	hash  string
	gen   int
	alive bool

	events chan Event
	runs   *runStateStore

	modelsCached bool
	models       []ModelOption

	perms     map[string]*piagent.ExtensionUIRequest
	permOrder []string

	activeRun string
	finalText string
	lastStop  string
	lastError string

	compactCount     int
	lastCompactionAt time.Time
}

// PIBackend implements AgentBackend for the pi and omp RPC CLIs.
type PIBackend struct {
	store   *store.Store
	flavor  string
	binary  string
	dataDir string

	mu       sync.Mutex
	sessions map[string]*piSession
}

// NewPIBackend creates a pi or omp backed AgentBackend.
func NewPIBackend(st *store.Store, flavor, dataDir string) *PIBackend {
	binary := ""
	switch flavor {
	case "omp":
		binary = os.Getenv("TREES_OMP_BIN")
		if binary == "" {
			binary = "omp"
		}
	default:
		binary = os.Getenv("TREES_PI_BIN")
		if binary == "" {
			binary = "pi"
		}
	}
	return &PIBackend{
		store:    st,
		flavor:   flavor,
		binary:   binary,
		dataDir:  dataDir,
		sessions: map[string]*piSession{},
	}
}

func (b *PIBackend) sessionState(reviewSessionID string) *piSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	ms, ok := b.sessions[reviewSessionID]
	if !ok {
		ms = &piSession{
			events: make(chan Event, 256),
			runs:   newRunStateStore(),
			perms:  map[string]*piagent.ExtensionUIRequest{},
		}
		b.sessions[reviewSessionID] = ms
	}
	return ms
}

func newUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (b *PIBackend) loadConfig(reviewSessionID, sessionID string) (piagent.SpawnConfig, string, error) {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return piagent.SpawnConfig{}, "", err
	}
	repos, err := b.store.ListRepos(reviewSessionID)
	if err != nil {
		return piagent.SpawnConfig{}, "", err
	}
	roots := []string{sess.PrimaryRoot}
	refPaths := make([]string, 0, len(repos))
	for _, r := range repos {
		roots = append(roots, r.Path)
		refPaths = append(refPaths, r.Alias+"="+r.Path)
	}
	sort.Strings(refPaths)
	cfg := piagent.SpawnConfig{
		Flavor:               b.flavor,
		Binary:               b.binary,
		DataDir:              b.dataDir,
		ReviewSessionID:      reviewSessionID,
		SessionID:            sessionID,
		PrimaryRoot:          sess.PrimaryRoot,
		DocumentPath:         sess.DocumentPath,
		AllowedRoots:         roots,
		StandingInstructions: DefaultStandingInstructions(sess.DocumentPath),
	}
	h := sha256.New()
	for _, part := range append([]string{b.flavor, sess.PrimaryRoot, sess.DocumentPath, sessionID, gateHash()}, refPaths...) {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return cfg, hex.EncodeToString(h.Sum(nil)), nil
}

// ensureProcLocked ensures ms.proc matches the session config and is alive.
// Caller holds ms.mu.
func (b *PIBackend) ensureProcLocked(ctx context.Context, reviewSessionID string, ms *piSession, sessionID string) (*piagent.Proc, error) {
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
		ms.perms = map[string]*piagent.ExtensionUIRequest{}
		ms.permOrder = nil
		ms.activeRun = ""
	}
	opts := piagent.Options{
		WriteGate:       writeGateExtension,
		WriteGateConfig: writeGateConfig,
		OnFrame: func(raw json.RawMessage) {
			b.handleFrame(reviewSessionID, ms, raw)
		},
	}
	proc, err := piagent.Start(ctx, cfg, opts)
	if err != nil && b.flavor == "omp" && (strings.Contains(err.Error(), "Unknown tool in --tools") || strings.Contains(err.Error(), "Built-in tool unavailable")) {
		// Older/newer omp builds expose a different built-in tool list; keep
		// the policy-covered subset that exists in this build.
		cfg.Tools = "read,grep,glob,edit,write"
		proc, err = piagent.Start(ctx, cfg, opts)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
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

func (b *PIBackend) watchExit(reviewSessionID string, ms *piSession, proc *piagent.Proc, gen int) {
	<-proc.Done()
	tail := strings.TrimSpace(proc.StderrTail())
	if tail == "" {
		tail = "process exited"
	}
	ms.mu.Lock()
	if ms.proc != proc || ms.gen != gen {
		// A newer process replaced this one; its state must stay intact.
		ms.mu.Unlock()
		return
	}
	ms.proc = nil
	ms.mu.Unlock()
	ms.runs.clearAll(tail)
	ms.mu.Lock()
	ms.perms = map[string]*piagent.ExtensionUIRequest{}
	ms.permOrder = nil
	ms.activeRun = ""
	ms.mu.Unlock()
	emitEvent(ms.events, "session.execution.failed", reviewSessionID)
	emitEvent(ms.events, "session.permission.updated", reviewSessionID)
}

func (b *PIBackend) handleFrame(reviewSessionID string, ms *piSession, raw json.RawMessage) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return
	}
	switch head.Type {
	case "message_end":
		var frame struct {
			Message json.RawMessage `json:"message"`
		}
		_ = json.Unmarshal(raw, &frame)
		var msg struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			StopReason string          `json:"stopReason"`
			ErrorMsg   string          `json:"errorMessage"`
		}
		if err := json.Unmarshal(frame.Message, &msg); err != nil {
			return
		}
		if msg.Role == "assistant" {
			ms.mu.Lock()
			ms.finalText = piagent.AssistantText(msg.Content)
			ms.lastStop = msg.StopReason
			ms.lastError = msg.ErrorMsg
			ms.mu.Unlock()
		}
	case "agent_settled":
		settled, ok := piagent.ParseAgentSettled(raw)
		if ok {
			b.settlePI(reviewSessionID, ms, settled.Aborted)
		}
	case "prompt_result":
		pr, ok := piagent.ParsePromptResult(raw)
		if !ok {
			return
		}
		b.settleOMP(reviewSessionID, ms, pr)
	case "compaction_end", "manual_compaction_end", "auto_compaction_end":
		if piagent.CompactionEnd(b.flavor, raw) {
			ms.mu.Lock()
			ms.compactCount++
			ms.lastCompactionAt = time.Now()
			ms.mu.Unlock()
			emitEvent(ms.events, "session.next.compaction.ended", reviewSessionID)
		}
	case "extension_ui_request":
		req, ok := piagent.ParseExtensionUIRequest(raw)
		if !ok {
			return
		}
		ms.mu.Lock()
		if _, exists := ms.perms[req.ID]; !exists {
			ms.permOrder = append(ms.permOrder, req.ID)
		}
		ms.perms[req.ID] = req
		ms.mu.Unlock()
		emitEvent(ms.events, "session.permission.updated", reviewSessionID)
	}
}

func (b *PIBackend) settlePI(reviewSessionID string, ms *piSession, aborted bool) {
	ms.mu.Lock()
	runID := ms.activeRun
	if runID == "" {
		ms.mu.Unlock()
		return
	}
	lastStop := ms.lastStop
	lastErr := ms.lastError
	finalText := ms.finalText
	proc := ms.proc
	ms.mu.Unlock()
	if proc == nil {
		return
	}
	go func() {
		text := finalText
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if raw, err := proc.Send(ctx, map[string]any{"type": "get_last_assistant_text"}, true); err == nil {
			if env, ok := piagent.ParseResponse(raw); ok && env.Success {
				var data struct {
					Text string `json:"text"`
				}
				if err := json.Unmarshal(env.Data, &data); err == nil && data.Text != "" {
					text = data.Text
				} else {
					var s string
					if err := json.Unmarshal(env.Data, &s); err == nil && s != "" {
						text = s
					}
				}
			}
		}
		ms.mu.Lock()
		if ms.activeRun == runID {
			ms.activeRun = ""
		}
		ms.mu.Unlock()
		// Ignore a settle that belongs to manual compaction, not a queue run.
		st, hasRun := ms.runs.get(runID)
		if !hasRun || st.State != RunRunning {
			return
		}
		switch {
		case aborted:
			ms.runs.setInterrupted(runID)
			emitEvent(ms.events, "session.execution.failed", reviewSessionID)
		case lastStop == "error":
			errText := lastErr
			if errText == "" {
				errText = "agent error"
			}
			ms.runs.setFailed(runID, errText)
			emitEvent(ms.events, "session.execution.failed", reviewSessionID)
		default:
			ms.runs.setCompleted(runID, text)
			emitEvent(ms.events, "session.execution.succeeded", reviewSessionID)
		}
	}()
}

func (b *PIBackend) settleOMP(reviewSessionID string, ms *piSession, pr *piagent.PromptResult) {
	id := strings.Trim(strings.TrimSpace(string(pr.ID)), `"`)
	ms.mu.Lock()
	active := ms.activeRun
	if id == "" || id != active {
		ms.mu.Unlock()
		return
	}
	ms.activeRun = ""
	proc := ms.proc
	finalText := ms.finalText
	ms.mu.Unlock()
	if proc == nil {
		return
	}
	task := func() {
		text := finalText
		if pr.Status == "completed" {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if raw, err := proc.Send(ctx, map[string]any{"type": "get_last_assistant_text"}, true); err == nil {
				if env, ok := piagent.ParseResponse(raw); ok && env.Success {
					var data struct {
						Text string `json:"text"`
					}
					if err := json.Unmarshal(env.Data, &data); err == nil && data.Text != "" {
						text = data.Text
					} else {
						var s string
						if err := json.Unmarshal(env.Data, &s); err == nil && s != "" {
							text = s
						}
					}
				}
			}
		}
		switch pr.Status {
		case "completed":
			if text == "" {
				// A new prompt explicitly tracked as active completes with empty text.
				_ = text
			}
			ms.runs.setCompleted(id, text)
			emitEvent(ms.events, "session.execution.succeeded", reviewSessionID)
		case "aborted":
			ms.runs.setInterrupted(id)
			emitEvent(ms.events, "session.execution.failed", reviewSessionID)
		case "error":
			errText := piagent.ErrorText(pr.Error)
			if errText == "" {
				errText = "agent error"
			}
			ms.runs.setFailed(id, errText)
			emitEvent(ms.events, "session.execution.failed", reviewSessionID)
		}
	}
	if pr.Status == "completed" {
		go task()
	} else {
		task()
	}
}

// EnsureSession returns the review session's agent conversation id, creating
// and persisting one when absent, and starts the subprocess on first need.
func (b *PIBackend) EnsureSession(ctx context.Context, reviewSessionID, existingSessionID, title string) (string, error) {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return "", err
	}
	id := sess.AgentSessionID
	if id == "" {
		id = existingSessionID
	}
	if id == "" {
		id = newUUIDv4()
		if err := b.store.SetAgentSessionID(reviewSessionID, id); err != nil {
			return "", err
		}
	}
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if _, err := b.ensureProcLocked(ctx, reviewSessionID, ms, id); err != nil {
		return "", err
	}
	return id, nil
}

func (b *PIBackend) Submit(ctx context.Context, reviewSessionID, agentSessionID, messageID, prompt string) error {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentSessionID)
	if err != nil {
		ms.mu.Unlock()
		return err
	}
	ms.activeRun = messageID
	ms.finalText = ""
	ms.lastStop = ""
	ms.lastError = ""
	ms.mu.Unlock()
	ms.runs.setRunning(messageID)
	failPrompt := func() {
		ms.mu.Lock()
		if ms.activeRun == messageID {
			ms.activeRun = ""
		}
		ms.mu.Unlock()
		ms.runs.drop(messageID)
	}
	raw, err := proc.Send(ctx, map[string]any{"id": messageID, "type": "prompt", "message": prompt}, true)
	if err != nil {
		failPrompt()
		return err
	}
	env, ok := piagent.ParseResponse(raw)
	if !ok {
		failPrompt()
		return errors.New("invalid prompt response")
	}
	if err := env.ResponseError(); err != nil {
		failPrompt()
		return err
	}
	if len(env.Data) > 0 {
		var data struct {
			Disposition  string `json:"disposition"`
			AgentInvoked *bool  `json:"agentInvoked"`
		}
		if err := json.Unmarshal(env.Data, &data); err == nil {
			if b.flavor == "pi" && data.Disposition == "handled" {
				failPrompt()
				return errors.New("prompt was handled without starting an agent run")
			}
			if b.flavor == "omp" && data.AgentInvoked != nil && !*data.AgentInvoked {
				failPrompt()
				return errors.New("prompt was handled without starting an agent run")
			}
		}
	}
	return nil
}

func (b *PIBackend) Status(ctx context.Context, reviewSessionID, agentSessionID, messageID string) (RunStatus, error) {
	ms := b.sessionState(reviewSessionID)
	if st, ok := ms.runs.get(messageID); ok {
		return st, nil
	}
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentSessionID)
	ms.mu.Unlock()
	if err != nil {
		return RunStatus{}, err
	}
	item, err := b.store.GetQueueItemByAgentMessageID(reviewSessionID, messageID)
	if err != nil {
		return RunStatus{State: RunMissing, Error: "the agent session no longer has a completed run for this prompt"}, nil
	}
	prompt := item.AgentPrompt
	if prompt == "" {
		return RunStatus{State: RunMissing, Error: "the agent session no longer has a completed run for this prompt"}, nil
	}
	raw, err := proc.Send(ctx, map[string]any{"type": "get_messages"}, true)
	if err != nil {
		return RunStatus{}, err
	}
	env, ok := piagent.ParseResponse(raw)
	if !ok {
		return RunStatus{}, errors.New("invalid get_messages response")
	}
	if err := env.ResponseError(); err != nil {
		return RunStatus{}, err
	}
	messages, err := parseMessages(env.Data)
	if err != nil {
		return RunStatus{}, err
	}
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.role == "user" && m.text == prompt {
			for j := i + 1; j < len(messages); j++ {
				if messages[j].role == "assistant" && messages[j].text != "" {
					return RunStatus{State: RunCompleted, FinalText: messages[j].text}, nil
				}
			}
			break
		}
	}
	return RunStatus{State: RunMissing, Error: "the agent session no longer has a completed run for this prompt"}, nil
}

type transcriptMessage struct {
	role string
	text string
}

func parseMessages(data json.RawMessage) ([]transcriptMessage, error) {
	var payload struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	out := make([]transcriptMessage, 0, len(payload.Messages))
	for _, raw := range payload.Messages {
		var m struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
			Message *struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		if m.Message != nil && m.Role == "" {
			out = append(out, transcriptMessage{role: m.Message.Role, text: piagent.AssistantText(m.Message.Content)})
		} else {
			out = append(out, transcriptMessage{role: m.Role, text: piagent.AssistantText(m.Content)})
		}
	}
	return out, nil
}

func (b *PIBackend) Permissions(ctx context.Context, reviewSessionID, agentSessionID string) ([]PermissionRequest, error) {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	defer ms.mu.Unlock()
	out := make([]PermissionRequest, 0, len(ms.permOrder))
	for _, id := range ms.permOrder {
		req := ms.perms[id]
		if req == nil {
			continue
		}
		out = append(out, PermissionRequest{
			ID:        req.ID,
			SessionID: reviewSessionID,
			Action:    req.Method,
			Resources: []string{},
			Message:   req.Title,
		})
	}
	return out, nil
}

func (b *PIBackend) ReplyPermission(ctx context.Context, reviewSessionID, agentSessionID, requestID string, allow bool) error {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	req := ms.perms[requestID]
	proc := ms.proc
	if req != nil {
		delete(ms.perms, requestID)
		for i, id := range ms.permOrder {
			if id == requestID {
				ms.permOrder = append(ms.permOrder[:i], ms.permOrder[i+1:]...)
				break
			}
		}
	}
	ms.mu.Unlock()
	if proc == nil {
		return errors.New("agent process is not running")
	}
	if req == nil {
		return nil
	}
	if req.Method == "select" {
		value := ""
		if allow {
			if len(req.Options) > 0 {
				value = req.Options[0].Value
				if value == "" {
					value = req.Options[0].Label
				}
			}
		} else if idx := piagent.DenyOptionIndex(req); idx < len(req.Options) {
			value = req.Options[idx].Value
			if value == "" {
				value = req.Options[idx].Label
			}
		}
		_, err := proc.Send(ctx, map[string]any{"type": "extension_ui_response", "id": req.ID, "value": value}, false)
		return err
	}
	_, err := proc.Send(ctx, map[string]any{"type": "extension_ui_response", "id": req.ID, "confirmed": allow}, false)
	return err
}

func (b *PIBackend) Interrupt(ctx context.Context, reviewSessionID, agentSessionID string) error {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentSessionID)
	ms.mu.Unlock()
	if err != nil {
		return err
	}
	raw, err := proc.Send(ctx, map[string]any{"type": "abort"}, true)
	if err != nil {
		return err
	}
	env, ok := piagent.ParseResponse(raw)
	if !ok {
		return errors.New("invalid abort response")
	}
	return env.ResponseError()
}

func (b *PIBackend) Models(ctx context.Context, reviewSessionID string) ([]ModelOption, error) {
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
	if ms.modelsCached {
		out := append([]ModelOption(nil), ms.models...)
		ms.mu.Unlock()
		return out, nil
	}
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentID)
	ms.mu.Unlock()
	if err != nil {
		return nil, err
	}
	raw, err := proc.Send(ctx, map[string]any{"type": "get_available_models"}, true)
	if err != nil {
		return nil, err
	}
	env, ok := piagent.ParseResponse(raw)
	if !ok {
		return nil, errors.New("invalid get_available_models response")
	}
	if err := env.ResponseError(); err != nil {
		return nil, err
	}
	entries, err := piagent.ParseModels(env.Data)
	if err != nil {
		return nil, err
	}
	out := make([]ModelOption, 0, len(entries))
	for _, e := range entries {
		name := e.Name
		if name == "" {
			name = e.ID
		}
		out = append(out, ModelOption{
			ProviderID:   e.Provider,
			ModelID:      e.ID,
			Name:         name,
			ContextLimit: e.ContextWindow,
			OutputLimit:  e.MaxTokens,
			Variants:     piagent.ModelVariants(b.flavor, e),
		})
	}
	ms.mu.Lock()
	ms.models = out
	ms.modelsCached = true
	ms.mu.Unlock()
	return append([]ModelOption(nil), out...), nil
}

func (b *PIBackend) DefaultModel(ctx context.Context, reviewSessionID string) (*ModelOption, error) {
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
	ms.mu.Unlock()
	if err != nil {
		return nil, err
	}
	raw, err := proc.Send(ctx, map[string]any{"type": "get_state"}, true)
	if err != nil {
		return nil, err
	}
	env, ok := piagent.ParseResponse(raw)
	if !ok {
		return nil, errors.New("invalid get_state response")
	}
	if err := env.ResponseError(); err != nil {
		return nil, err
	}
	var data struct {
		Model struct {
			Provider   string `json:"provider"`
			ID         string `json:"id"`
			ProviderID string `json:"providerID"`
			ModelID    string `json:"modelID"`
		} `json:"model"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, nil
	}
	provider := data.Model.Provider
	if provider == "" {
		provider = data.Model.ProviderID
	}
	modelID := data.Model.ID
	if modelID == "" {
		modelID = data.Model.ModelID
	}
	if provider == "" || modelID == "" || provider == "unknown" || modelID == "unknown" {
		return nil, nil
	}
	models, err := b.Models(ctx, reviewSessionID)
	if err != nil {
		return nil, err
	}
	for _, m := range models {
		if m.ProviderID == provider && m.ModelID == modelID {
			opt := m
			return &opt, nil
		}
	}
	return nil, nil
}

func (b *PIBackend) SwitchModel(ctx context.Context, reviewSessionID, agentSessionID string, sel ModelSelection) error {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentSessionID)
	ms.mu.Unlock()
	if err != nil {
		return err
	}
	raw, err := proc.Send(ctx, map[string]any{"type": "set_model", "provider": sel.ProviderID, "modelId": sel.ModelID}, true)
	if err != nil {
		return err
	}
	env, ok := piagent.ParseResponse(raw)
	if !ok {
		return errors.New("invalid set_model response")
	}
	if err := env.ResponseError(); err != nil {
		return err
	}
	if sel.Variant != "" {
		raw, err := proc.Send(ctx, map[string]any{"type": "set_thinking_level", "level": sel.Variant}, true)
		if err != nil {
			return err
		}
		env, ok := piagent.ParseResponse(raw)
		if !ok {
			return errors.New("invalid set_thinking_level response")
		}
		if err := env.ResponseError(); err != nil {
			return err
		}
	}
	return nil
}

func (b *PIBackend) Compact(ctx context.Context, reviewSessionID, agentSessionID string) error {
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentSessionID)
	ms.mu.Unlock()
	if err != nil {
		return err
	}
	raw, err := proc.Send(ctx, map[string]any{"type": "compact"}, true)
	if err != nil {
		return err
	}
	env, ok := piagent.ParseResponse(raw)
	if !ok {
		return errors.New("invalid compact response")
	}
	return env.ResponseError()
}

type compactionInfo struct {
	count   int
	lastAt  time.Time
	entries int
}

func (b *PIBackend) queryCompactions(ctx context.Context, proc *piagent.Proc) (compactionInfo, error) {
	var info compactionInfo
	raw, err := proc.Send(ctx, map[string]any{"type": "get_entries"}, true)
	if err != nil {
		return info, err
	}
	env, ok := piagent.ParseResponse(raw)
	if !ok {
		return info, errors.New("invalid get_entries response")
	}
	if err := env.ResponseError(); err != nil {
		return info, err
	}
	entries, err := piagent.ParseEntries(env.Data)
	if err != nil {
		return info, err
	}
	info.entries = len(entries)
	for _, e := range entries {
		match := e.Type == "compaction" || (b.flavor == "omp" && e.Type == "compaction_summary")
		if !match {
			continue
		}
		info.count++
		info.lastAt = parseEntryTime(e.Timestamp)
	}
	return info, nil
}

func parseEntryTime(raw json.RawMessage) time.Time {
	if len(raw) == 0 {
		return time.Now()
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil && s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			if n > 1e12 {
				return time.UnixMilli(n)
			}
			return time.Unix(n, 0)
		}
		return time.Now()
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		if n > 1e12 {
			return time.UnixMilli(n)
		}
		return time.Unix(n, 0)
	}
	return time.Now()
}

func (b *PIBackend) ContextUsage(ctx context.Context, reviewSessionID, agentSessionID string) (*AgentContextUsage, error) {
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
	ms.mu.Unlock()
	if err != nil {
		return nil, err
	}
	usage := &AgentContextUsage{}
	if info, err := b.queryCompactions(ctx, proc); err == nil {
		usage.CompactionCount = info.count
		usage.Compacted = info.count > 0
		ms.mu.Lock()
		if info.lastAt.After(ms.lastCompactionAt) {
			ms.lastCompactionAt = info.lastAt
		}
		ms.mu.Unlock()
	} else {
		ms.mu.Lock()
		usage.CompactionCount = ms.compactCount
		usage.Compacted = ms.compactCount > 0
		ms.mu.Unlock()
	}
	raw, err := proc.Send(ctx, map[string]any{"type": "get_session_stats"}, true)
	if err != nil {
		return usage, nil
	}
	env, ok := piagent.ParseResponse(raw)
	if !ok || !env.Success {
		return usage, nil
	}
	stats, ok := piagent.ParseContextStats(env.Data)
	if !ok || stats.Tokens == nil {
		return usage, nil
	}
	usage.Available = true
	usage.Used = *stats.Tokens
	usage.Max = stats.ContextWindow
	return usage, nil
}

func (b *PIBackend) ActiveContextIDs(ctx context.Context, reviewSessionID, agentSessionID string) (map[string]bool, error) {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return nil, err
	}
	agentID := sess.AgentSessionID
	if agentID == "" {
		agentID = agentSessionID
	}
	ms := b.sessionState(reviewSessionID)
	ms.mu.Lock()
	proc, err := b.ensureProcLocked(ctx, reviewSessionID, ms, agentID)
	ms.mu.Unlock()
	if err != nil {
		return nil, err
	}
	info, err := b.queryCompactions(ctx, proc)
	if err != nil {
		return nil, err
	}
	cutoff := sess.AgentSessionCreatedAt
	if info.lastAt.After(cutoff) {
		cutoff = info.lastAt
	}
	return activeIDsAfterCutoff(b.store, reviewSessionID, cutoff)
}

func (b *PIBackend) Events(reviewSessionID string) <-chan Event {
	return b.sessionState(reviewSessionID).events
}

// StopServer stops the subprocess, keeping the stored session id so the next
// run resumes from the persisted session directory.
func (b *PIBackend) StopServer(reviewSessionID string) error {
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
	ms.perms = map[string]*piagent.ExtensionUIRequest{}
	ms.permOrder = nil
	ms.activeRun = ""
	ms.mu.Unlock()
	if proc != nil {
		proc.Close()
	}
	return nil
}

func (b *PIBackend) Close(ctx context.Context) error {
	b.mu.Lock()
	list := make([]*piSession, 0, len(b.sessions))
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

var _ AgentBackend = (*PIBackend)(nil)
