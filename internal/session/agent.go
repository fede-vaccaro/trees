package session

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"trees/internal/store"
)

// AgentView is the UI state for model/effort selection and context management.
type AgentView struct {
	Available       bool               `json:"available"`
	Busy            bool               `json:"busy"`
	Pending         int                `json:"pending"`
	Compacting      bool               `json:"compacting"`
	CanCompact      bool               `json:"canCompact"`
	CompactReason   string             `json:"compactReason,omitempty"`
	CompactionError string             `json:"compactionError,omitempty"`
	Models          []ModelOption      `json:"models"`
	Current         *ModelSelection    `json:"current,omitempty"`
	Context         *AgentContextUsage `json:"context,omitempty"`
	Error           string             `json:"error,omitempty"`
}

// AgentState returns the current model catalog, selection, context usage and
// compaction availability for a review session.
func (m *Manager) AgentState(ctx context.Context, sessionID string) (*AgentView, error) {
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	view := &AgentView{Models: []ModelOption{}}
	if m.backend == nil {
		view.CompactReason = "Agent is not configured"
		return view, nil
	}
	view.Available = true

	rs, err := m.runtime(sessionID)
	if err != nil {
		return nil, err
	}
	unfinished, err := m.store.ListUnfinishedQueueItems(sessionID)
	if err != nil {
		return nil, err
	}
	view.Pending = len(unfinished)
	view.Busy = len(unfinished) > 0
	rs.compactMu.Lock()
	view.Compacting = rs.compacting
	view.CompactionError = rs.compactErr
	rs.compactMu.Unlock()

	models, err := m.backend.Models(ctx, sessionID)
	if err != nil {
		view.Error = err.Error()
	} else {
		view.Models = models
	}

	var current ModelSelection
	if settings, err := m.store.GetAgentSettings(sessionID); err == nil && settings.ModelID != "" {
		current = ModelSelection{ProviderID: settings.ProviderID, ModelID: settings.ModelID, Variant: settings.Variant}
	} else {
		if dm, derr := m.backend.DefaultModel(ctx, sessionID); derr == nil && dm != nil {
			current = ModelSelection{ProviderID: dm.ProviderID, ModelID: dm.ModelID}
		} else if derr != nil && view.Error == "" {
			view.Error = derr.Error()
		}
	}
	if current.ModelID != "" {
		c := current
		view.Current = &c
	}

	if sess.OpenCodeSessionID != "" {
		if usage, uerr := m.backend.ContextUsage(ctx, sessionID, sess.OpenCodeSessionID); uerr == nil && usage != nil {
			view.Context = usage
		}
	}
	modelLimit := modelContextLimit(models, current)
	if view.Context != nil && view.Context.Max == 0 && modelLimit > 0 {
		view.Context.Max = modelLimit
	}
	if view.Context == nil && modelLimit > 0 {
		view.Context = &AgentContextUsage{Available: false, Max: modelLimit}
	}

	view.CanCompact = view.Available && !view.Busy && !view.Compacting && sess.OpenCodeSessionID != ""
	switch {
	case !view.Available:
		view.CompactReason = "Agent is not configured"
	case view.Busy:
		view.CompactReason = "Wait for the agent to finish its current work"
	case view.Compacting:
		view.CompactReason = "Compaction is already running"
	case sess.OpenCodeSessionID == "":
		view.CompactReason = "Start a conversation before compacting"
	}
	return view, nil
}

func modelContextLimit(models []ModelOption, sel ModelSelection) int64 {
	for _, m := range models {
		if m.ProviderID == sel.ProviderID && m.ModelID == sel.ModelID {
			return m.ContextLimit
		}
	}
	return 0
}

// SelectModel validates and persists a model/effort choice, then switches the
// OpenCode session from its next model call on.
func (m *Manager) SelectModel(ctx context.Context, sessionID string, sel ModelSelection) (*AgentView, error) {
	if m.backend == nil {
		return nil, ErrAgentUnavailable
	}
	sel.ProviderID = strings.TrimSpace(sel.ProviderID)
	sel.ModelID = strings.TrimSpace(sel.ModelID)
	sel.Variant = strings.TrimSpace(sel.Variant)
	if sel.ProviderID == "" || sel.ModelID == "" {
		return nil, ErrInvalidModel
	}
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	if !sess.ArchivedAt.IsZero() {
		return nil, ErrArchived
	}
	models, err := m.backend.Models(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	opt, ok := findModel(models, sel.ProviderID, sel.ModelID)
	if !ok {
		return nil, ErrInvalidModel
	}
	if sel.Variant != "" && !containsString(opt.Variants, sel.Variant) {
		return nil, ErrInvalidModel
	}
	rs, err := m.runtime(sessionID)
	if err != nil {
		return nil, err
	}
	title := filepath.Base(sess.DocumentPath)
	ocID, err := m.backend.EnsureSession(ctx, sessionID, sess.OpenCodeSessionID, title)
	if err != nil {
		return nil, err
	}
	if ocID != "" && ocID != sess.OpenCodeSessionID {
		if err := m.store.SetOpenCodeSessionID(sessionID, ocID); err != nil {
			return nil, err
		}
	}
	if err := m.backend.SwitchModel(ctx, sessionID, ocID, sel); err != nil {
		return nil, err
	}
	if err := m.store.SetAgentSettings(sessionID, sel.ProviderID, sel.ModelID, sel.Variant); err != nil {
		return nil, err
	}
	rs.notifyArea("agent", "")
	return m.AgentState(ctx, sessionID)
}

func findModel(models []ModelOption, providerID, modelID string) (ModelOption, bool) {
	for _, m := range models {
		if m.ProviderID == providerID && m.ModelID == modelID {
			return m, true
		}
	}
	return ModelOption{}, false
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// CompactSession asks OpenCode to summarize the conversation. Compaction is
// serialized with the FIFO worker: it is only accepted while no comment is
// queued or running, and new comments wait until compaction finishes.
func (m *Manager) CompactSession(ctx context.Context, sessionID string) (*AgentView, error) {
	if m.backend == nil {
		return nil, ErrAgentUnavailable
	}
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	rs, err := m.runtime(sessionID)
	if err != nil {
		return nil, err
	}
	rs.compactMu.Lock()
	if rs.compacting {
		rs.compactMu.Unlock()
		return m.AgentState(ctx, sessionID)
	}
	// Set the gate before checking the queue so a comment arriving right after
	// the check waits for compaction instead of racing the worker.
	rs.compacting = true
	rs.compactErr = ""
	rs.compactMu.Unlock()
	unfinished, err := m.store.ListUnfinishedQueueItems(sessionID)
	if err != nil {
		rs.clearCompacting("")
		return nil, err
	}
	if len(unfinished) > 0 {
		rs.clearCompacting("")
		return nil, ErrBusy
	}
	// Drop any stale signal from an earlier compaction.
	select {
	case <-rs.compactSignal:
	default:
	}
	rs.notifyArea("agent", "")

	ocID, err := rs.ensureSession(ctx, sess)
	if err != nil {
		rs.clearCompacting(err.Error())
		return nil, err
	}
	if ocID != "" && sess.OpenCodeSessionID != ocID {
		_ = m.store.SetOpenCodeSessionID(sess.ID, ocID)
		sess.OpenCodeSessionID = ocID
	}
	if ocID == "" {
		rs.clearCompacting("session has no OpenCode session")
		return nil, errors.New("session has no OpenCode session")
	}
	baseline, _ := m.backend.ContextUsage(ctx, sessionID, ocID)
	if err := m.backend.Compact(ctx, sessionID, ocID); err != nil {
		rs.clearCompacting(err.Error())
		return nil, err
	}
	go rs.monitorCompaction(m.ctx, ocID, baseline)
	return m.AgentState(ctx, sessionID)
}

func (rs *runtimeSession) isCompacting() bool {
	rs.compactMu.Lock()
	defer rs.compactMu.Unlock()
	return rs.compacting
}

func (rs *runtimeSession) clearCompacting(errMsg string) {
	rs.compactMu.Lock()
	if !rs.compacting && rs.compactErr == errMsg {
		rs.compactMu.Unlock()
		return
	}
	rs.compacting = false
	rs.compactErr = errMsg
	rs.compactMu.Unlock()
	rs.notifyArea("agent", "")
	rs.wakeWorker()
}

func (rs *runtimeSession) monitorCompaction(ctx context.Context, ocID string, baseline *AgentContextUsage) {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(2 * time.Minute)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			rs.clearCompacting("")
			return
		case <-rs.compactSignal:
			rs.clearCompacting("")
			return
		case <-deadline.C:
			rs.clearCompacting("Compaction timed out")
			return
		case <-ticker.C:
			u, err := rs.mgr.backend.ContextUsage(ctx, rs.sessionID, ocID)
			if err != nil || u == nil {
				continue
			}
			if baseline != nil {
				if u.CompactionCount > baseline.CompactionCount || (!baseline.Compacted && u.Compacted) {
					rs.clearCompacting("")
					return
				}
			} else if u.Available && u.Compacted {
				rs.clearCompacting("")
				return
			}
		}
	}
}

// eventLoop is the single consumer of the backend event stream for a review
// session. It wakes the queue worker and forwards agent-related UI notices.
func (rs *runtimeSession) eventLoop(ctx context.Context) {
	events := rs.mgr.backend.Events(rs.sessionID)
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			if eventIsWake(ev.Type) {
				rs.wakeWorker()
			}
			if isCompactionEnd(ev.Type) && rs.isCompacting() {
				select {
				case rs.compactSignal <- struct{}{}:
				default:
				}
			}
			if eventAffectsAgent(ev.Type) {
				rs.notifyArea("agent", "")
			}
		}
	}
}

func isCompactionEnd(t string) bool {
	return strings.HasSuffix(t, "compaction.ended") || t == "session.compacted"
}

func eventAffectsAgent(t string) bool {
	if strings.Contains(t, "compaction") || strings.Contains(t, "context") || strings.Contains(t, "model") {
		return true
	}
	if strings.HasPrefix(t, "session.execution.") || strings.HasSuffix(t, ".idle") || t == "session.idle" || t == "session.status" {
		return true
	}
	return false
}

// promptHistory decides whether this thread's earlier conversation is no
// longer in OpenCode's active context and, if so, returns its full transcript.
// The first prompt after compaction carries the transcript; later follow-ups
// rely on that restored prompt until another compaction removes it.
func (rs *runtimeSession) promptHistory(ctx context.Context, item *store.QueueItem, th *store.Thread, ocID string) ([]PromptHistoryMessage, bool) {
	allItems, err := rs.mgr.store.ListQueueItems(item.SessionID)
	if err != nil {
		return nil, false
	}
	var completed []store.QueueItem
	for _, qi := range allItems {
		if qi.ThreadID != th.ID || qi.State != "done" || qi.OpenCodeMessageID == "" {
			continue
		}
		completed = append(completed, qi)
	}
	if len(completed) == 0 {
		return nil, false
	}

	active, activeErr := rs.mgr.backend.ActiveContextIDs(ctx, rs.sessionID, ocID)
	restore := false
	if activeErr != nil {
		// If we cannot inspect the active context, restore once for threads
		// that have never had a restored prompt.
		hasRestored := false
		for _, qi := range completed {
			if qi.HistoryIncluded {
				hasRestored = true
				break
			}
		}
		restore = !hasRestored
	} else {
		var latestRestored *store.QueueItem
		allPresent := true
		for i := range completed {
			qi := &completed[i]
			if qi.HistoryIncluded {
				latestRestored = qi
			}
			if !active[qi.OpenCodeMessageID] {
				allPresent = false
			}
		}
		if latestRestored != nil {
			restore = !active[latestRestored.OpenCodeMessageID]
		} else {
			restore = !allPresent
		}
	}
	if !restore {
		return nil, false
	}

	msgs, err := rs.mgr.store.ListMessages(th.ID)
	if err != nil {
		return nil, false
	}
	byQueue := map[string][]store.Message{}
	for _, msg := range msgs {
		if msg.QueueItemID == "" {
			continue
		}
		byQueue[msg.QueueItemID] = append(byQueue[msg.QueueItemID], msg)
	}
	var history []PromptHistoryMessage
	for _, qi := range completed {
		for _, msg := range byQueue[qi.ID] {
			body := strings.TrimSpace(msg.Body)
			if body == "" {
				if msg.Author == "agent" && msg.RevisionID != "" {
					body = "The agent edited the document without a text reply."
				} else {
					continue
				}
			}
			history = append(history, PromptHistoryMessage{Author: msg.Author, Body: body})
		}
	}
	if len(history) == 0 {
		return nil, false
	}
	return history, true
}
