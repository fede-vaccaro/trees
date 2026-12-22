package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"trees/internal/anchor"
	"trees/internal/store"
)

type processOutcome int

const (
	outcomeContinue processOutcome = iota
	outcomeParked
	outcomeShutdown
)

func (rs *runtimeSession) workerLoop(ctx context.Context) {
	if rs.mgr.backend == nil {
		return
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if rs.isCompacting() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		items, err := rs.mgr.store.ListUnfinishedQueueItems(rs.sessionID)
		if err != nil {
			if !sleepCtx(ctx, 500*time.Millisecond) {
				return
			}
			continue
		}
		if len(items) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-rs.wake:
			}
			continue
		}
		item := items[0]
		out := rs.processItem(ctx, &item)
		switch out {
		case outcomeParked:
			rs.waitParked(ctx, item.ID)
		case outcomeShutdown:
			return
		case outcomeContinue:
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (rs *runtimeSession) waitParked(ctx context.Context, itemID string) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		item, err := rs.mgr.store.GetQueueItem(itemID)
		if err != nil || item.State != "needs_attention" {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-rs.wake:
			// Another comment or retry may have arrived; re-check state.
		case <-ticker.C:
		}
	}
}

func (rs *runtimeSession) markFailed(ctx context.Context, item *store.QueueItem, msg string) {
	if ctx.Err() != nil {
		return
	}
	_ = rs.mgr.store.SetQueueFailed(item.ID, msg)
	rs.notifyArea("threads", "")
	rs.notifyArea("agent", "")
}

func (rs *runtimeSession) processItem(ctx context.Context, item *store.QueueItem) processOutcome {
	switch item.State {
	case "running":
		return rs.processRunning(ctx, item)
	case "resolving":
		_ = rs.mgr.store.TransitionQueueState(item.ID, "queued")
		item.State = "queued"
		return rs.processQueued(ctx, item)
	default:
		return rs.processQueued(ctx, item)
	}
}

func (rs *runtimeSession) ensureSession(ctx context.Context, sess *store.Session) (string, error) {
	title := filepath.Base(sess.DocumentPath)
	ocID, err := rs.mgr.backend.EnsureSession(ctx, sess.ID, sess.OpenCodeSessionID, title)
	if err != nil {
		return "", err
	}
	if ocID != "" {
		if settings, err := rs.mgr.store.GetAgentSettings(sess.ID); err == nil && settings.ModelID != "" {
			sel := ModelSelection{ProviderID: settings.ProviderID, ModelID: settings.ModelID, Variant: settings.Variant}
			if err := rs.mgr.backend.SwitchModel(ctx, sess.ID, ocID, sel); err != nil {
				return "", err
			}
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
	}
	return ocID, nil
}

func (rs *runtimeSession) snapshotBaseLocked(sess *store.Session) (*store.Revision, []byte, error) {
	if _, err := rs.syncExternalLocked(sess); err != nil {
		return nil, nil, err
	}
	rev, err := rs.mgr.store.LatestRevision(sess.ID)
	if err != nil {
		return nil, nil, err
	}
	content, err := rs.mgr.store.GetSnapshot(rev.ContentHash)
	if err != nil {
		return nil, nil, err
	}
	return rev, content, nil
}

func (rs *runtimeSession) processQueued(ctx context.Context, item *store.QueueItem) processOutcome {
	sess, err := rs.mgr.store.GetSession(item.SessionID)
	if err != nil {
		return outcomeContinue
	}
	// Ensure an OpenCode session before starting the item's run. Failures are
	// recorded as failed items with a retry action.
	ocID, err := rs.ensureSession(ctx, sess)
	if err != nil {
		if ctx.Err() != nil {
			return outcomeShutdown
		}
		rs.markFailed(ctx, item, err.Error())
		return outcomeContinue
	}
	if ocID != "" && sess.OpenCodeSessionID != ocID {
		_ = rs.mgr.store.SetOpenCodeSessionID(sess.ID, ocID)
		sess.OpenCodeSessionID = ocID
	}

	rs.opMu.Lock()
	sess, err = rs.mgr.store.GetSession(item.SessionID)
	if err != nil {
		rs.opMu.Unlock()
		return outcomeContinue
	}
	baseRev, content, err := rs.snapshotBaseLocked(sess)
	if err != nil {
		rs.opMu.Unlock()
		rs.markFailed(ctx, item, err.Error())
		return outcomeContinue
	}
	th, err := rs.mgr.store.GetThread(item.ThreadID)
	if err != nil {
		rs.opMu.Unlock()
		rs.markFailed(ctx, item, err.Error())
		return outcomeContinue
	}
	var resolved anchor.Anchor
	if th.Kind != "chat" {
		a, err := parseAnchorJSON(th.AnchorJSON)
		if err != nil {
			rs.opMu.Unlock()
			rs.markFailed(ctx, item, "invalid anchor: "+err.Error())
			return outcomeContinue
		}
		var ok bool
		resolved, ok = anchor.Resolve(a, content, baseRev.ID)
		var resolvedJSON string
		if ok && !resolved.Unanchored {
			resolved.Unanchored = false
			b, _ := json.Marshal(resolved)
			resolvedJSON = string(b)
			if err := rs.mgr.store.UpdateThreadAnchor(th.ID, resolvedJSON, baseRev.ID); err != nil {
				rs.opMu.Unlock()
				rs.markFailed(ctx, item, err.Error())
				return outcomeContinue
			}
		} else {
			resolved.Unanchored = true
			b, _ := json.Marshal(resolved)
			resolvedJSON = string(b)
			_ = rs.mgr.store.UpdateThreadAnchor(th.ID, resolvedJSON, th.LastResolvedRevision)
			att, _ := json.Marshal(Attention{Kind: "anchor", Message: "The highlighted text could not be identified unambiguously in the current document."})
			_ = rs.mgr.store.SetQueueAttention(item.ID, string(att))
			rs.opMu.Unlock()
			rs.notifyArea("threads", "")
			return outcomeParked
		}
	}

	history, includeHistory := rs.promptHistory(ctx, item, th, ocID)
	var prompt string
	if th.Kind == "chat" {
		prompt = BuildChatPromptWithHistory(sess.DocumentPath, item.Comment, history)
	} else {
		prompt = BuildPromptWithHistory(sess.DocumentPath, resolved, item.Comment, history)
	}
	msgID := item.OpenCodeMessageID
	if msgID == "" {
		msgID = store.StableOpenCodeMessageID(item.ID)
	}
	runItem, err := rs.mgr.store.StartQueueRunWithHistory(item.ID, baseRev.ID, msgID, includeHistory)
	if err != nil {
		rs.opMu.Unlock()
		if errors.Is(err, store.ErrActiveItem) {
			// Another active item exists; leave this queued and retry shortly.
			sleepCtx(ctx, 250*time.Millisecond)
			return outcomeContinue
		}
		rs.markFailed(ctx, item, err.Error())
		return outcomeContinue
	}
	rs.opMu.Unlock()
	rs.notifyArea("threads", "")
	rs.notifyArea("agent", "")

	// Send once with the stable message id.
	if err := rs.mgr.backend.Submit(ctx, rs.sessionID, ocID, msgID, prompt); err != nil {
		if ctx.Err() != nil {
			return outcomeShutdown
		}
		rs.markFailed(ctx, item, err.Error())
		return outcomeContinue
	}
	return rs.followRun(ctx, runItem, sess, ocID, baseRev, content)
}

func (rs *runtimeSession) processRunning(ctx context.Context, item *store.QueueItem) processOutcome {
	sess, err := rs.mgr.store.GetSession(item.SessionID)
	if err != nil {
		return outcomeContinue
	}
	ocID, err := rs.ensureSession(ctx, sess)
	if err != nil {
		if ctx.Err() != nil {
			return outcomeShutdown
		}
		rs.markFailed(ctx, item, err.Error())
		return outcomeContinue
	}
	if ocID != "" && sess.OpenCodeSessionID != ocID {
		_ = rs.mgr.store.SetOpenCodeSessionID(sess.ID, ocID)
		sess.OpenCodeSessionID = ocID
	}
	baseRev, baseContent, err := rs.baseForItem(item)
	if err != nil {
		rs.markFailed(ctx, item, err.Error())
		return outcomeContinue
	}
	if item.BaseRevisionID == "" && baseRev != nil {
		item.BaseRevisionID = baseRev.ID
	}
	// Reconcile before any new prompt is sent.
	perms, err := rs.mgr.backend.Permissions(ctx, rs.sessionID, ocID)
	if err != nil {
		if ctx.Err() != nil {
			return outcomeShutdown
		}
		rs.markFailed(ctx, item, err.Error())
		return outcomeContinue
	}
	if len(perms) > 0 {
		return rs.parkPermission(ctx, item, perms)
	}
	st, err := rs.mgr.backend.Status(ctx, rs.sessionID, ocID, item.OpenCodeMessageID)
	if err != nil {
		if ctx.Err() != nil {
			return outcomeShutdown
		}
		rs.markFailed(ctx, item, err.Error())
		return outcomeContinue
	}
	switch st.State {
	case RunMissing:
		rs.markFailed(ctx, item, "OpenCode server no longer has the queued prompt")
		return outcomeContinue
	case RunCompleted:
		if err := rs.finishRun(ctx, item, sess, baseRev, baseContent, st.FinalText); err != nil {
			rs.markFailed(ctx, item, err.Error())
		}
		return outcomeContinue
	case RunFailed, RunInterrupted:
		msg := st.Error
		if msg == "" {
			msg = string(st.State)
		}
		rs.markFailed(ctx, item, msg)
		return outcomeContinue
	default: // still running: resume following it
		return rs.followRun(ctx, item, sess, ocID, baseRev, baseContent)
	}
}

func (rs *runtimeSession) baseForItem(item *store.QueueItem) (*store.Revision, []byte, error) {
	if item.BaseRevisionID == "" {
		return nil, nil, errors.New("queue item has no base revision")
	}
	rev, err := rs.mgr.store.GetRevision(item.BaseRevisionID)
	if err != nil {
		return nil, nil, err
	}
	content, err := rs.mgr.store.GetSnapshot(rev.ContentHash)
	if err != nil {
		return nil, nil, err
	}
	return rev, content, nil
}

func (rs *runtimeSession) parkPermission(ctx context.Context, item *store.QueueItem, perms []PermissionRequest) processOutcome {
	if ctx.Err() != nil {
		return outcomeShutdown
	}
	att, _ := json.Marshal(Attention{Kind: "permission", Permissions: perms})
	if err := rs.mgr.store.SetQueueAttention(item.ID, string(att)); err != nil {
		rs.markFailed(ctx, item, err.Error())
		return outcomeContinue
	}
	rs.notifyArea("threads", "")
	return outcomeParked
}

func (rs *runtimeSession) followRun(ctx context.Context, item *store.QueueItem, sess *store.Session, ocID string, baseRev *store.Revision, baseContent []byte) processOutcome {
	ticker := time.NewTicker(rs.mgr.runPoll)
	defer ticker.Stop()
	check := func() (processOutcome, bool) {
		perms, err := rs.mgr.backend.Permissions(ctx, rs.sessionID, ocID)
		if err != nil {
			if ctx.Err() != nil {
				return outcomeShutdown, true
			}
			rs.markFailed(ctx, item, err.Error())
			return outcomeContinue, true
		}
		if len(perms) > 0 {
			return rs.parkPermission(ctx, item, perms), true
		}
		st, err := rs.mgr.backend.Status(ctx, rs.sessionID, ocID, item.OpenCodeMessageID)
		if err != nil {
			if ctx.Err() != nil {
				return outcomeShutdown, true
			}
			rs.markFailed(ctx, item, err.Error())
			return outcomeContinue, true
		}
		switch st.State {
		case RunRunning:
			return outcomeContinue, false
		case RunMissing:
			rs.markFailed(ctx, item, "OpenCode server no longer has the queued prompt")
			return outcomeContinue, true
		case RunFailed, RunInterrupted:
			msg := st.Error
			if msg == "" {
				msg = string(st.State)
			}
			rs.markFailed(ctx, item, msg)
			return outcomeContinue, true
		case RunCompleted:
			if err := rs.finishRun(ctx, item, sess, baseRev, baseContent, st.FinalText); err != nil {
				rs.markFailed(ctx, item, err.Error())
			}
			return outcomeContinue, true
		}
		return outcomeContinue, false
	}
	if out, done := check(); done {
		return out
	}
	for {
		select {
		case <-ctx.Done():
			return outcomeShutdown
		case <-rs.wake:
			if out, done := check(); done {
				return out
			}
		case <-ticker.C:
			if out, done := check(); done {
				return out
			}
		}
	}
}

func eventIsWake(t string) bool {
	if strings.HasPrefix(t, "session.execution.") {
		return true
	}
	if strings.Contains(t, "permission") {
		return true
	}
	switch t {
	case "session.inbox.delivered", "session.inbox.enqueued", "session.created":
		return true
	}
	return false
}

// finishRun collects the result, records a revision if the document changed,
// re-anchors threads and marks the item done atomically.
func (rs *runtimeSession) finishRun(ctx context.Context, item *store.QueueItem, sess *store.Session, baseRev *store.Revision, baseContent []byte, agentBody string) error {
	rs.opMu.Lock()
	defer rs.opMu.Unlock()
	current, err := os.ReadFile(sess.DocumentPath)
	if err != nil {
		return err
	}
	newHash := fileHash(current)
	input := store.FinishRunInput{
		QueueItemID: item.ID,
		ThreadID:    item.ThreadID,
		AgentBody:   agentBody,
	}
	changed := baseRev == nil || newHash != baseRev.ContentHash
	if changed {
		if _, err := rs.mgr.store.PutSnapshot(current); err != nil {
			return err
		}
		newRevID := store.NewID("rev_")
		hunks := anchor.Diff(baseContent, current)
		updates, err := rs.reanchorAllLocked(sess.ID, current, newRevID, item.ThreadID, hunks)
		if err != nil {
			return err
		}
		parentID := ""
		if baseRev != nil {
			parentID = baseRev.ID
		}
		input.Revision = &store.NewRevision{
			ID:                   newRevID,
			SessionID:            sess.ID,
			ParentID:             parentID,
			ContentHash:          newHash,
			Source:               "agent",
			ProducingQueueItemID: item.ID,
			Summary:              diffSummary(string(baseContent), string(current)),
		}
		input.AnchorUpdates = updates
	}
	if _, _, err := rs.mgr.store.FinishRun(input); err != nil {
		return err
	}
	if changed {
		rs.notifyArea("document", newHash)
	}
	rs.notifyArea("threads", newHash)
	rs.notifyArea("agent", "")
	return nil
}
