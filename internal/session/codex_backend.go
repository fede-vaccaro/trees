package session

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"trees/internal/codexagent"
	"trees/internal/store"
)

// CodexBackend keeps one isolated app-server thread per open review. Codex
// requires these threads to be ephemeral, so the persisted conversation ID
// belongs to trees and the live thread ID belongs to the subprocess.
type CodexBackend struct {
	store           *store.Store
	binary, dataDir string
	mu              sync.Mutex
	sessions        map[string]*codexSession
}

type codexSession struct {
	id     string
	events chan Event
	runs   *runStateStore
	// Serialize commands separately from notifications. The stdout reader
	// must be able to dispatch notifications while a command awaits a reply.
	commands                 sync.Mutex
	models                   []ModelOption
	defaults                 map[string]string
	selected                 ModelSelection
	mu                       sync.Mutex
	client                   *codexagent.Client
	workspace                codexagent.Workspace
	instructions             string
	history                  string
	active                   map[string]bool
	usage                    AgentContextUsage
	compacting               bool
	runID, turnID, finalText string
	checkpoint               string
}

func NewCodexBackend(st *store.Store, dataDir string) *CodexBackend {
	binary := os.Getenv("TREES_CODEX_BIN")
	if binary == "" {
		binary = "codex"
	}
	return &CodexBackend{store: st, binary: binary, dataDir: filepath.Join(dataDir, "agents", "codex"), sessions: map[string]*codexSession{}}
}

func (b *CodexBackend) session(id string) *codexSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessions[id] == nil {
		b.sessions[id] = &codexSession{id: id, events: make(chan Event, 256), runs: newRunStateStore(), checkpoint: filepath.Join(b.dataDir, fileHash([]byte(id))+".json")}
	}
	return b.sessions[id]
}

// Restore at most 64 KiB of complete exchanges. The worker restores older
// conversations on demand using ActiveContextIDs, as it does after compaction.
func (b *CodexBackend) history(sess *store.Session) (string, map[string]bool, error) {
	active := map[string]bool{}
	if sess.AgentSessionID == "" {
		return "", active, nil
	}
	exchanges, err := b.store.RecentAgentExchanges(sess.ID, 64)
	if err != nil {
		return "", nil, err
	}
	var parts []string
	remaining := 64 * 1024
	for _, e := range exchanges {
		part := "[User]\n" + e.Prompt + "\n[Agent]\n" + e.Reply
		remaining -= len(part) + 2
		if remaining < 0 {
			break
		}
		active[e.MessageID] = true
		parts = append(parts, part)
	}
	slices.Reverse(parts)
	return strings.Join(parts, "\n\n"), active, nil
}

// connect is called with commands held.
func (b *CodexBackend) connect(ctx context.Context, s *codexSession) (*codexagent.Client, error) {
	sess, err := b.store.GetSession(s.id)
	if err != nil {
		return nil, err
	}
	repos, err := b.store.ListRepos(s.id)
	if err != nil {
		return nil, err
	}
	w := codexagent.Workspace{Document: sess.DocumentPath, Roots: []string{sess.PrimaryRoot}}
	instructions := DefaultStandingInstructions(w.Document) + "\nPrimary repository: " + sess.PrimaryRoot
	for _, r := range repos {
		w.Roots = append(w.Roots, r.Path)
		instructions += "\nRead-only reference " + r.Alias + ": " + r.Path
	}
	s.mu.Lock()
	old := s.client
	if old != nil && s.instructions == instructions {
		select {
		case <-old.Done():
		default:
			s.mu.Unlock()
			return old, nil
		}
	}
	s.client = nil
	s.mu.Unlock()
	if old != nil {
		old.Close()
		s.runs.clearAll("Codex session restarted")
	}
	if err := os.MkdirAll(b.dataDir, 0700); err != nil {
		return nil, err
	}
	history, active, err := b.history(sess)
	if err != nil {
		return nil, err
	}
	c, err := codexagent.Start(ctx, b.binary, sess.PrimaryRoot, instructions, s.handleFrame)
	if err != nil {
		return nil, err
	}
	s.models = nil
	s.mu.Lock()
	s.workspace = w
	s.instructions = instructions
	s.client = c
	s.runID, s.turnID, s.finalText = "", "", ""
	s.usage = AgentContextUsage{}
	s.compacting = false
	s.history, s.active = history, active
	s.mu.Unlock()
	go func() {
		<-c.Done()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.client != c {
			return
		}
		s.client = nil
		if s.compacting {
			s.endCompaction("Codex exited during compaction")
		}
		s.runs.clearAll("Codex exited: " + strings.TrimSpace(c.StderrTail()))
		emitEvent(s.events, "session.execution.failed", s.id)
	}()
	return c, nil
}

func (b *CodexBackend) EnsureSession(ctx context.Context, id, existing, title string) (string, error) {
	s := b.session(id)
	s.commands.Lock()
	defer s.commands.Unlock()
	if _, err := b.connect(ctx, s); err != nil {
		return "", err
	}
	sess, err := b.store.GetSession(id)
	if err != nil {
		return "", err
	}
	if sess.AgentSessionID != "" {
		return sess.AgentSessionID, nil
	}
	if existing == "" {
		existing = newUUIDv4()
	}
	return existing, b.store.SetAgentSessionID(id, existing)
}

func (b *CodexBackend) Submit(ctx context.Context, id, agentID, messageID, prompt string) error {
	s := b.session(id)
	s.commands.Lock()
	defer s.commands.Unlock()
	c, err := b.connect(ctx, s)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.runID != "" || s.compacting {
		s.mu.Unlock()
		return ErrBusy
	}
	if s.history != "" {
		prompt = "Previous review conversation (for context only):\n\n" + s.history + "\n\nCurrent request:\n" + prompt
	}
	s.runID, s.turnID, s.finalText = messageID, "", ""
	s.runs.setRunning(messageID)
	s.mu.Unlock()
	params := map[string]any{"threadId": c.ThreadID, "clientUserMessageId": messageID, "input": []map[string]string{{"type": "text", "text": prompt}}}
	if sel := s.selected; sel.ModelID != "" {
		params["model"] = sel.ModelID
		effort := sel.Variant
		if effort == "" {
			effort = s.defaults[sel.ModelID]
		}
		if effort != "" {
			params["effort"] = effort
		}
	}
	var result struct{ Turn codexagent.Turn }
	err = c.Call(ctx, "turn/start", params, &result)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.runID = ""
		s.runs.drop(messageID)
		return err
	}
	if s.runID == messageID {
		s.turnID = result.Turn.ID
	}
	return nil
}

func (s *codexSession) handleFrame(c *codexagent.Client, f codexagent.Frame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := f.Params
	if f.ID != nil {
		if f.Method != "item/tool/call" || s.client != c || s.runID == "" || p.ThreadID != c.ThreadID || (s.turnID != "" && p.TurnID != s.turnID) {
			c.Reject(f.ID)
			return
		}
		text, err := s.workspace.Call(p.Tool, p.Arguments)
		c.Respond(f.ID, text, err)
		return
	}
	if s.client != c || p.ThreadID != c.ThreadID {
		return
	}
	switch f.Method {
	case "thread/tokenUsage/updated":
		s.usage.Available = true
		s.usage.Used = p.TokenUsage.Last.TotalTokens
		s.usage.Max = p.TokenUsage.ModelContextWindow
		emitEvent(s.events, "session.context.updated", s.id)
	case "item/completed":
		// Automatic compaction is part of an ordinary turn. Manual
		// compaction has its own turn, which must finish before the next run.
		if p.Item.Type == "contextCompaction" && !s.compacting {
			s.endCompaction("")
		}
		if s.runID != "" && (s.turnID == "" || p.TurnID == s.turnID) && p.Item.Type == "agentMessage" && p.Item.Phase != "commentary" {
			s.finalText = p.Item.Text
		}
	case "turn/completed":
		if s.compacting {
			message := ""
			if p.Turn.Status != "completed" {
				message = "Codex compaction failed"
				if p.Turn.Error != nil {
					message = p.Turn.Error.Message
				}
			}
			s.endCompaction(message)
			return
		}
		if s.runID == "" || (s.turnID != "" && p.Turn.ID != s.turnID) {
			return
		}
		s.finishTurn(p.Turn)
	}
}

func (s *codexSession) endCompaction(message string) {
	s.compacting = false
	if message == "" {
		s.usage.Compacted = true
		s.usage.CompactionCount++
		s.active = map[string]bool{}
		s.history = ""
	}
	select {
	case s.events <- Event{Type: "session.next.compaction.ended", SessionID: s.id, Error: message}:
	default:
	}
}

func (s *codexSession) finishTurn(turn codexagent.Turn) {
	runID := s.runID
	s.runID = ""
	event := "session.execution.failed"
	switch turn.Status {
	case "completed":
		for _, item := range turn.Items {
			if item.Type == "agentMessage" && item.Phase != "commentary" {
				s.finalText = item.Text
			}
		}
		s.history = ""
		s.active[runID] = true
		// Only one queue item can be running. Preserve its reply across a
		// shutdown between turn/completed and the SQLite finish transaction.
		data, _ := json.Marshal(codexReply{runID, s.finalText})
		if err := atomicWriteFile(s.checkpoint, data); err != nil {
			s.runs.setFailed(runID, err.Error())
		} else {
			s.runs.setCompleted(runID, s.finalText)
			event = "session.execution.succeeded"
		}
	case "interrupted":
		s.runs.setInterrupted(runID)
	default:
		message := "Codex turn failed"
		if turn.Error != nil {
			message = turn.Error.Message
		}
		s.runs.setFailed(runID, message)
	}
	emitEvent(s.events, event, s.id)
}

type codexReply struct{ MessageID, Text string }

func (b *CodexBackend) Status(ctx context.Context, id, agentID, messageID string) (RunStatus, error) {
	s := b.session(id)
	if status, ok := s.runs.get(messageID); ok {
		return status, nil
	}
	data, err := os.ReadFile(s.checkpoint)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return RunStatus{}, err
	}
	var reply codexReply
	if json.Unmarshal(data, &reply) == nil && reply.MessageID == messageID {
		return RunStatus{State: RunCompleted, FinalText: reply.Text}, nil
	}
	item, err := b.store.GetQueueItemByAgentMessageID(id, messageID)
	if err == nil && item.State == "done" {
		msgs, err := b.store.ListMessages(item.ThreadID)
		if err != nil {
			return RunStatus{}, err
		}
		for _, m := range msgs {
			if m.QueueItemID == item.ID && m.Author == "agent" {
				return RunStatus{State: RunCompleted, FinalText: m.Body}, nil
			}
		}
	}
	return RunStatus{State: RunMissing}, nil
}

// Only the scoped trees tools are enabled. All other requests are rejected.
func (b *CodexBackend) Permissions(context.Context, string, string) ([]PermissionRequest, error) {
	return nil, nil
}
func (b *CodexBackend) ReplyPermission(context.Context, string, string, string, bool) error {
	return errors.New("no pending Codex permission")
}

func (b *CodexBackend) Interrupt(ctx context.Context, id, agentID string) error {
	s := b.session(id)
	s.commands.Lock()
	defer s.commands.Unlock()
	s.mu.Lock()
	c, turnID, running := s.client, s.turnID, s.runID != ""
	s.mu.Unlock()
	if !running || c == nil {
		return nil
	}
	return c.Call(ctx, "turn/interrupt", map[string]string{"threadId": c.ThreadID, "turnId": turnID}, nil)
}

func (b *CodexBackend) models(ctx context.Context, s *codexSession) ([]ModelOption, error) {
	c, err := b.connect(ctx, s)
	if err != nil {
		return nil, err
	}
	if s.models == nil {
		catalog, err := c.Models(ctx)
		if err != nil {
			return nil, err
		}
		s.defaults = map[string]string{}
		s.models = []ModelOption{}
		for _, m := range catalog {
			if m.Hidden || m.Model == "" {
				continue
			}
			opt := ModelOption{ProviderID: "codex", ModelID: m.Model, Name: m.DisplayName, Variants: []string{}}
			if opt.Name == "" {
				opt.Name = m.Model
			}
			for _, effort := range m.SupportedReasoningEfforts {
				opt.Variants = append(opt.Variants, effort.ReasoningEffort)
			}
			s.defaults[m.Model] = m.DefaultReasoningEffort
			s.models = append(s.models, opt)
		}
		// Custom providers can supply a configured model absent from model/list.
		if _, ok := findModel(s.models, "codex", c.Model); !ok && c.Model != "" {
			s.models = append(s.models, ModelOption{ProviderID: "codex", ModelID: c.Model, Name: c.Model, Variants: []string{}})
		}
	}
	return slices.Clone(s.models), nil
}

func (b *CodexBackend) Models(ctx context.Context, id string) ([]ModelOption, error) {
	s := b.session(id)
	s.commands.Lock()
	defer s.commands.Unlock()
	return b.models(ctx, s)
}

func (b *CodexBackend) DefaultModel(ctx context.Context, id string) (*ModelOption, error) {
	s := b.session(id)
	s.commands.Lock()
	defer s.commands.Unlock()
	models, err := b.models(ctx, s)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		if m, ok := findModel(models, "codex", s.client.Model); ok {
			return &m, nil
		}
	}
	return nil, nil
}

func (b *CodexBackend) SwitchModel(ctx context.Context, id, agentID string, sel ModelSelection) error {
	s := b.session(id)
	s.commands.Lock()
	defer s.commands.Unlock()
	models, err := b.models(ctx, s)
	if err != nil {
		return err
	}
	m, ok := findModel(models, sel.ProviderID, sel.ModelID)
	if !ok || sel.Variant != "" && !slices.Contains(m.Variants, sel.Variant) {
		return ErrInvalidModel
	}
	s.selected = sel
	return nil
}

func (b *CodexBackend) Compact(ctx context.Context, id, agentID string) error {
	s := b.session(id)
	s.commands.Lock()
	defer s.commands.Unlock()
	c, err := b.connect(ctx, s)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.runID != "" || s.compacting {
		s.mu.Unlock()
		return ErrBusy
	}
	s.compacting = true
	s.mu.Unlock()
	err = c.Call(ctx, "thread/compact/start", map[string]string{"threadId": c.ThreadID}, nil)
	if err != nil {
		s.mu.Lock()
		s.compacting = false
		s.mu.Unlock()
	}
	return err
}

func (b *CodexBackend) ContextUsage(ctx context.Context, id, agentID string) (*AgentContextUsage, error) {
	s := b.session(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.usage
	return &u, nil
}

func (b *CodexBackend) ActiveContextIDs(ctx context.Context, id, agentID string) (map[string]bool, error) {
	s := b.session(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.active), nil
}

func (b *CodexBackend) Events(id string) <-chan Event { return b.session(id).events }

func (b *CodexBackend) StopServer(id string) error {
	s := b.session(id)
	s.commands.Lock()
	defer s.commands.Unlock()
	s.mu.Lock()
	c := s.client
	s.client = nil
	s.runs.clearAll("Codex stopped")
	s.mu.Unlock()
	if c != nil {
		c.Close()
	}
	return nil
}

func (b *CodexBackend) Close(ctx context.Context) error {
	b.mu.Lock()
	ids := slices.Collect(maps.Keys(b.sessions))
	b.mu.Unlock()
	for _, id := range ids {
		b.StopServer(id)
	}
	return nil
}

var _ AgentBackend = (*CodexBackend)(nil)
