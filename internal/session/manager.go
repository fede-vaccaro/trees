package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"trees/internal/anchor"
	"trees/internal/doc"
	"trees/internal/store"
)

var (
	ErrBusy             = errors.New("session is busy running an item")
	ErrEmptyComment     = errors.New("comment is empty")
	ErrNeedsPermission  = errors.New("item is waiting for a permission decision")
	ErrInvalidSelection = errors.New("invalid selection")
	ErrAgentUnavailable = errors.New("agent backend is unavailable")
	ErrInvalidModel     = errors.New("invalid model selection")
	ErrArchived         = errors.New("session is archived")
)

// Notice is emitted when session state changes (for the UI event stream).
type Notice struct {
	Type        string `json:"type"` // "document", "threads", "session"
	SessionID   string `json:"sessionId"`
	ContentHash string `json:"contentHash,omitempty"`
}

// Options configures a Manager.
type Options struct {
	Store           *store.Store
	Backend         AgentBackend
	Agent           string        // opencode | pi | omp | claude | codex (default opencode)
	PollInterval    time.Duration // file watcher interval (default 400ms)
	RunPollInterval time.Duration // run status polling interval (default 250ms)
	OnEvent         func(Notice)
}

// Selection is a source byte range in the current document.
type Selection struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// MessageView is a thread message with its body rendered as sanitized
// Markdown HTML.
type MessageView struct {
	store.Message
	HTML string `json:"html"`
}

func (m *Manager) messageViews(sessionID string, msgs []store.Message) []MessageView {
	assetBase := "/api/sessions/" + url.PathEscape(sessionID) + "/asset?path="
	opts := doc.Options{AssetURL: func(raw string) string { return assetBase + url.QueryEscape(raw) }}
	out := make([]MessageView, 0, len(msgs))
	for _, msg := range msgs {
		rendered, err := doc.RenderMarkup([]byte(msg.Body), opts)
		if err != nil {
			rendered = ""
		}
		out = append(out, MessageView{Message: msg, HTML: rendered})
	}
	return out
}

// ThreadView is a thread with its anchor, messages and queue items.
type ThreadView struct {
	ID                   string          `json:"id"`
	SessionID            string          `json:"sessionId"`
	Status               string          `json:"status"`
	Anchor               anchor.Anchor   `json:"anchor"`
	LastResolvedRevision string          `json:"lastResolvedRevision,omitempty"`
	Messages             []MessageView   `json:"messages"`
	QueueItems           []QueueItemView `json:"queueItems"`
	CreatedAt            time.Time       `json:"createdAt"`
	UpdatedAt            time.Time       `json:"updatedAt"`
}

// QueueItemView adds parsed attention detail to a queue item.
type QueueItemView struct {
	store.QueueItem
	Attention *Attention `json:"attention,omitempty"`
}

// DocumentView is the rendered current document and its source map.
type DocumentView struct {
	SessionID    string        `json:"sessionId"`
	DocumentPath string        `json:"documentPath"`
	PrimaryRoot  string        `json:"primaryRoot"`
	RevisionID   string        `json:"revisionId"`
	ContentHash  string        `json:"contentHash"`
	HTML         string        `json:"html"`
	Map          doc.SourceMap `json:"map"`
	References   []store.Repo  `json:"references"`
}

// RevisionDetail is a revision with its diff against its parent.
type RevisionDetail struct {
	Revision store.Revision  `json:"revision"`
	Parent   *store.Revision `json:"parent,omitempty"`
	Content  string          `json:"content"`
	Diff     []DiffLine      `json:"diff"`
}

// Manager owns all review sessions in one process.
type Manager struct {
	store   *store.Store
	backend AgentBackend
	agent   string
	poll    time.Duration
	runPoll time.Duration

	mu       sync.Mutex
	sessions map[string]*runtimeSession
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup

	onEvent func(Notice)
}

// NewManager creates a manager. Call Start to resume stored sessions.
func NewManager(opts Options) *Manager {
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 400 * time.Millisecond
	}
	runPoll := opts.RunPollInterval
	if runPoll <= 0 {
		runPoll = 250 * time.Millisecond
	}
	if opts.Agent == "" {
		opts.Agent = "opencode"
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		store:    opts.Store,
		backend:  opts.Backend,
		agent:    opts.Agent,
		poll:     poll,
		runPoll:  runPoll,
		sessions: map[string]*runtimeSession{},
		ctx:      ctx,
		cancel:   cancel,
		onEvent:  opts.OnEvent,
	}
}

// Store returns the underlying store.
func (m *Manager) Store() *store.Store { return m.store }

// Backend returns the agent backend (may be nil).
func (m *Manager) Backend() AgentBackend { return m.backend }

// Start loads stored sessions and starts their watchers/workers.
func (m *Manager) Start(ctx context.Context) error {
	sessions, err := m.store.ListActiveSessions()
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if _, err := m.ensureRuntime(s.ID); err != nil {
			return err
		}
	}
	return nil
}

// Close cancels watchers/workers and stops the backend.
func (m *Manager) Close(ctx context.Context) error {
	m.cancel()
	m.wg.Wait()
	var err error
	if m.backend != nil {
		err = m.backend.Close(ctx)
	}
	return err
}

type runtimeSession struct {
	mgr       *Manager
	sessionID string
	ctx       context.Context
	cancel    context.CancelFunc
	opMu      sync.Mutex
	wake      chan struct{}

	compactMu     sync.Mutex
	compacting    bool
	compactSignal chan string
	compactErr    string

	docMu    sync.Mutex
	docCache map[string]*doc.Result
	docOrder []string
}

func (m *Manager) ensureRuntime(sessionID string) (*runtimeSession, error) {
	m.mu.Lock()
	if rs, ok := m.sessions[sessionID]; ok {
		m.mu.Unlock()
		return rs, nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	rs := &runtimeSession{
		mgr:           m,
		sessionID:     sessionID,
		ctx:           ctx,
		cancel:        cancel,
		wake:          make(chan struct{}, 1),
		compactSignal: make(chan string, 1),
		docCache:      map[string]*doc.Result{},
	}
	m.sessions[sessionID] = rs
	m.mu.Unlock()

	// File watcher (external edits).
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		rs.watchLoop(ctx)
	}()
	if m.backend != nil {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			rs.workerLoop(ctx)
		}()
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			rs.eventLoop(ctx)
		}()
	}
	return rs, nil
}

func (m *Manager) stopRuntime(sessionID string) {
	m.mu.Lock()
	rs := m.sessions[sessionID]
	delete(m.sessions, sessionID)
	m.mu.Unlock()
	if rs != nil && rs.cancel != nil {
		rs.cancel()
	}
}

func (m *Manager) stopBackendServer(sessionID string) {
	if s, ok := m.backend.(interface{ StopServer(string) error }); ok {
		_ = s.StopServer(sessionID)
	}
}

func (m *Manager) runtime(sessionID string) (*runtimeSession, error) {
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	if !sess.ArchivedAt.IsZero() {
		return nil, ErrArchived
	}
	m.mu.Lock()
	rs, ok := m.sessions[sessionID]
	m.mu.Unlock()
	if ok {
		return rs, nil
	}
	return m.ensureRuntime(sessionID)
}

func (rs *runtimeSession) wakeWorker() {
	select {
	case rs.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) notify(n Notice) {
	if m.onEvent != nil {
		m.onEvent(n)
	}
}

func (rs *runtimeSession) notifyArea(area, contentHash string) {
	rs.mgr.notify(Notice{Type: area, SessionID: rs.sessionID, ContentHash: contentHash})
}

// --- Path canonicalisation ---

func canonicalFile(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("empty document path")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("document: %w", err)
	}
	st, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("document is not a regular file")
	}
	return filepath.Clean(real), nil
}

func canonicalDir(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("empty directory path")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("directory: %w", err)
	}
	st, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", errors.New("not a directory")
	}
	return filepath.Clean(real), nil
}

func isUnder(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func canonicalRefs(refs []store.Repo) ([]store.Repo, error) {
	out := make([]store.Repo, 0, len(refs))
	seen := map[string]bool{}
	for i, r := range refs {
		path, err := canonicalDir(r.Path)
		if err != nil {
			return nil, fmt.Errorf("reference %q: %w", r.Alias, err)
		}
		alias := strings.TrimSpace(r.Alias)
		if alias == "" {
			alias = filepath.Base(path)
		}
		if _, dup := seen[alias]; dup {
			// Make the alias unique rather than failing.
			base := alias
			for n := 2; ; n++ {
				cand := fmt.Sprintf("%s-%d", base, n)
				if !seen[cand] {
					alias = cand
					break
				}
			}
		}
		seen[alias] = true
		out = append(out, store.Repo{Path: path, Alias: alias, SessionID: r.SessionID})
		_ = i
	}
	return out, nil
}

// OpenSession opens (or returns) the review session for a document.
func (m *Manager) OpenSession(ctx context.Context, documentPath, primaryRoot string, refs []store.Repo) (*store.Session, error) {
	docPath, err := canonicalFile(documentPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(primaryRoot) == "" {
		primaryRoot = filepath.Dir(docPath)
	}
	root, err := canonicalDir(primaryRoot)
	if err != nil {
		return nil, err
	}
	if !isUnder(root, docPath) {
		return nil, errors.New("document must live under the primary repository root")
	}
	var canonRefs []store.Repo
	if refs != nil {
		canonRefs, err = canonicalRefs(refs)
		if err != nil {
			return nil, err
		}
	}
	sess, err := m.store.GetOrCreateSession(docPath, root, m.agent)
	if err != nil {
		return nil, err
	}
	if sess.Agent != m.agent {
		if err := m.store.SetSessionAgent(sess.ID, m.agent); err != nil {
			return nil, err
		}
		m.stopBackendServer(sess.ID)
		if sess, err = m.store.GetSession(sess.ID); err != nil {
			return nil, err
		}
	}
	if sess.PrimaryRoot != root {
		if err := m.store.UpdateSessionPrimaryRoot(sess.ID, root); err != nil {
			return nil, err
		}
	}
	if refs != nil {
		if err := m.store.SetRepos(sess.ID, canonRefs); err != nil {
			return nil, err
		}
	}
	rs, err := m.ensureRuntime(sess.ID)
	if err != nil {
		return nil, err
	}
	// Ensure the initial revision and re-resolve anchors against current disk.
	rs.opMu.Lock()
	sess, err = m.store.GetSession(sess.ID)
	if err == nil {
		_, err = rs.syncExternalLocked(sess)
	}
	rs.opMu.Unlock()
	if err != nil {
		return nil, err
	}
	rs.wakeWorker()
	fresh, err := m.store.GetSession(sess.ID)
	if err != nil {
		return nil, err
	}
	m.notify(Notice{Type: "session", SessionID: fresh.ID})
	return fresh, nil
}

// Session returns a stored session.
func (m *Manager) Session(id string) (*store.Session, error) { return m.store.GetSession(id) }

// ListSessions returns all sessions.
func (m *Manager) ListSessions() ([]store.Session, error) { return m.store.ListSessions() }

// SessionHistory lists the current and past sessions for sessionID's document.
func (m *Manager) SessionHistory(ctx context.Context, sessionID string) ([]store.SessionSummary, error) {
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	return m.store.ListSessionSummariesByDocument(sess.DocumentPath)
}

// ClearSession archives sessionID and starts a fresh active session for its
// document.
func (m *Manager) ClearSession(ctx context.Context, sessionID string) (*store.Session, error) {
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	if !sess.ArchivedAt.IsZero() {
		return nil, ErrArchived
	}
	rs, err := m.runtime(sessionID)
	if err != nil {
		return nil, err
	}
	rs.compactMu.Lock()
	compacting := rs.compacting
	rs.compactMu.Unlock()
	if compacting {
		return nil, ErrBusy
	}
	rs.opMu.Lock()
	unfinished, err := m.store.ListUnfinishedQueueItems(sessionID)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	if len(unfinished) > 0 {
		rs.opMu.Unlock()
		return nil, ErrBusy
	}
	fresh, err := m.store.ArchiveAndCreateSession(sessionID)
	rs.opMu.Unlock()
	if err != nil {
		return nil, err
	}
	m.stopRuntime(sessionID)
	m.stopBackendServer(sessionID)
	return m.resumeActiveSession(fresh)
}

// ActivateSession switches a document back to an archived session.
func (m *Manager) ActivateSession(ctx context.Context, sessionID string) (*store.Session, error) {
	target, err := m.store.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	if target.ArchivedAt.IsZero() {
		return target, nil
	}
	current, err := m.store.GetActiveSessionByDocument(target.DocumentPath)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	var activated *store.Session
	if current != nil {
		rs, err := m.runtime(current.ID)
		if err != nil {
			return nil, err
		}
		rs.compactMu.Lock()
		compacting := rs.compacting
		rs.compactMu.Unlock()
		if compacting {
			return nil, ErrBusy
		}
		rs.opMu.Lock()
		unfinished, err := m.store.ListUnfinishedQueueItems(current.ID)
		if err != nil {
			rs.opMu.Unlock()
			return nil, err
		}
		if len(unfinished) > 0 {
			rs.opMu.Unlock()
			return nil, ErrBusy
		}
		activated, err = m.store.ActivateSession(sessionID)
		rs.opMu.Unlock()
		if err != nil {
			return nil, err
		}
		m.stopRuntime(current.ID)
		m.stopBackendServer(current.ID)
	} else {
		if activated, err = m.store.ActivateSession(sessionID); err != nil {
			return nil, err
		}
	}
	return m.resumeActiveSession(activated)
}

func (m *Manager) resumeActiveSession(sess *store.Session) (*store.Session, error) {
	if sess.Agent != m.agent {
		if err := m.store.SetSessionAgent(sess.ID, m.agent); err != nil {
			return nil, err
		}
		m.stopBackendServer(sess.ID)
		fresh, err := m.store.GetSession(sess.ID)
		if err != nil {
			return nil, err
		}
		sess = fresh
	}
	rs, err := m.ensureRuntime(sess.ID)
	if err != nil {
		return nil, err
	}
	rs.opMu.Lock()
	current, err := m.store.GetSession(sess.ID)
	if err == nil {
		_, err = rs.syncExternalLocked(current)
	}
	rs.opMu.Unlock()
	if err != nil {
		return nil, err
	}
	rs.wakeWorker()
	m.notify(Notice{Type: "session", SessionID: sess.ID})
	return m.store.GetSession(sess.ID)
}

// SetRepos replaces a session's reference repositories; later runs use them.
func (m *Manager) SetRepos(ctx context.Context, sessionID string, refs []store.Repo) error {
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return err
	}
	if !sess.ArchivedAt.IsZero() {
		return ErrArchived
	}
	canon, err := canonicalRefs(refs)
	if err != nil {
		return err
	}
	if err := m.store.SetRepos(sessionID, canon); err != nil {
		return err
	}
	m.notify(Notice{Type: "session", SessionID: sessionID})
	return nil
}

// ListCommentDrafts returns saved unsent comment drafts for a session.
func (m *Manager) ListCommentDrafts(ctx context.Context, sessionID string) ([]store.CommentDraft, error) {
	if _, err := m.store.GetSession(sessionID); err != nil {
		return nil, err
	}
	return m.store.ListCommentDrafts(sessionID)
}

// SaveCommentDraft stores a draft; empty text deletes the existing draft.
func (m *Manager) SaveCommentDraft(ctx context.Context, sessionID string, sel Selection, text string) error {
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return err
	}
	if !sess.ArchivedAt.IsZero() {
		return ErrArchived
	}
	if sel.Start < 0 || sel.End <= sel.Start {
		return ErrInvalidSelection
	}
	if strings.TrimSpace(text) == "" {
		return m.store.DeleteCommentDraft(sessionID, sel.Start, sel.End)
	}
	return m.store.SaveCommentDraft(sessionID, sel.Start, sel.End, text)
}

// DeleteCommentDraft removes a saved draft from a session.
func (m *Manager) DeleteCommentDraft(ctx context.Context, sessionID string, sel Selection) error {
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return err
	}
	if !sess.ArchivedAt.IsZero() {
		return ErrArchived
	}
	if sel.Start < 0 || sel.End <= sel.Start {
		return ErrInvalidSelection
	}
	return m.store.DeleteCommentDraft(sessionID, sel.Start, sel.End)
}

// --- Document and revisions ---

func fileHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func atomicWriteFile(path string, content []byte) error {
	dir := filepath.Dir(path)
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(dir, ".trees-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(content); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func parseAnchorJSON(s string) (anchor.Anchor, error) {
	var a anchor.Anchor
	err := json.Unmarshal([]byte(s), &a)
	if err != nil {
		return a, err
	}
	if a.Start < 0 {
		a.Start = 0
	}
	if a.End < a.Start {
		a.End = a.Start
	}
	return a, nil
}

// reanchorAllLocked resolves every thread against source, optionally using
// edit-through hunks for the producing thread.
func (rs *runtimeSession) reanchorAllLocked(sessionID string, source []byte, revisionID, editThreadID string, hunks []anchor.Hunk) ([]store.ThreadAnchorUpdate, error) {
	threads, err := rs.mgr.store.ListThreads(sessionID)
	if err != nil {
		return nil, err
	}
	var updates []store.ThreadAnchorUpdate
	for _, th := range threads {
		a, err := parseAnchorJSON(th.AnchorJSON)
		if err != nil {
			continue
		}
		var resolved anchor.Anchor
		var ok bool
		if editThreadID != "" && th.ID == editThreadID && hunks != nil {
			resolved, ok = anchor.ResolveEditThrough(a, source, revisionID, hunks)
		} else {
			resolved, ok = anchor.Resolve(a, source, revisionID)
		}
		last := th.LastResolvedRevision
		if ok {
			resolved.Unanchored = false
			last = revisionID
		} else {
			resolved.Unanchored = true
		}
		b, err := json.Marshal(resolved)
		if err != nil {
			return nil, err
		}
		updates = append(updates, store.ThreadAnchorUpdate{
			ThreadID:             th.ID,
			AnchorJSON:           string(b),
			LastResolvedRevision: last,
		})
	}
	return updates, nil
}

// reanchorAfterRestoreLocked maps currently anchored threads through the
// restore diff, and re-resolves previously unanchored threads normally so a
// restored passage can be found again.
func (rs *runtimeSession) reanchorAfterRestoreLocked(sessionID string, source []byte, revisionID string, hunks []anchor.Hunk) ([]store.ThreadAnchorUpdate, error) {
	threads, err := rs.mgr.store.ListThreads(sessionID)
	if err != nil {
		return nil, err
	}
	var updates []store.ThreadAnchorUpdate
	for _, th := range threads {
		a, err := parseAnchorJSON(th.AnchorJSON)
		if err != nil {
			continue
		}
		var resolved anchor.Anchor
		var ok bool
		if !a.Unanchored {
			resolved, ok = anchor.ResolveEditThrough(a, source, revisionID, hunks)
		} else {
			resolved, ok = anchor.Resolve(a, source, revisionID)
		}
		last := th.LastResolvedRevision
		if ok {
			resolved.Unanchored = false
			last = revisionID
		} else {
			resolved.Unanchored = true
		}
		b, err := json.Marshal(resolved)
		if err != nil {
			return nil, err
		}
		updates = append(updates, store.ThreadAnchorUpdate{ThreadID: th.ID, AnchorJSON: string(b), LastResolvedRevision: last})
	}
	return updates, nil
}

// syncExternalLocked records a revision if the document on disk differs from
// the last known revision. Callers must hold opMu.
func (rs *runtimeSession) syncExternalLocked(sess *store.Session) (bool, error) {
	content, err := os.ReadFile(sess.DocumentPath)
	if err != nil {
		return false, err
	}
	hash := fileHash(content)
	latest, err := rs.mgr.store.LatestRevision(sess.ID)
	if err == nil && latest.ContentHash == hash {
		return false, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	parentID := ""
	summary := "Initial snapshot"
	if latest != nil {
		parentID = latest.ID
		summary = "External edit"
	}
	if _, err := rs.mgr.store.PutSnapshot(content); err != nil {
		return false, err
	}
	newRevID := store.NewID("rev_")
	updates, err := rs.reanchorAllLocked(sess.ID, content, newRevID, "", nil)
	if err != nil {
		return false, err
	}
	if _, err := rs.mgr.store.RecordRevisionWithID(newRevID, sess.ID, parentID, hash, "external", "", "", summary, updates); err != nil {
		return false, err
	}
	rs.notifyArea("document", hash)
	rs.notifyArea("threads", hash)
	return true, nil
}

// SyncExternalNow checks for an external edit and re-anchors threads.
func (m *Manager) SyncExternalNow(ctx context.Context, sessionID string) (bool, error) {
	rs, err := m.runtime(sessionID)
	if err != nil {
		return false, err
	}
	rs.opMu.Lock()
	defer rs.opMu.Unlock()
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return false, err
	}
	if active, _ := m.activeItem(sessionID); active != nil {
		return false, nil
	}
	return rs.syncExternalLocked(sess)
}

func (m *Manager) activeItem(sessionID string) (*store.QueueItem, error) {
	items, err := m.store.ListUnfinishedQueueItems(sessionID)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if items[i].State == "resolving" || items[i].State == "running" {
			return &items[i], nil
		}
	}
	return nil, nil
}

func (rs *runtimeSession) watchLoop(ctx context.Context) {
	ticker := time.NewTicker(rs.mgr.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			func() {
				rs.opMu.Lock()
				defer rs.opMu.Unlock()
				sess, err := rs.mgr.store.GetSession(rs.sessionID)
				if err != nil || !sess.ArchivedAt.IsZero() {
					return
				}
				if active, _ := rs.mgr.activeItem(rs.sessionID); active != nil {
					return
				}
				_, _ = rs.syncExternalLocked(sess)
			}()
		}
	}
}

// ViewDocument renders the current document with its source map.
func (m *Manager) ViewDocument(ctx context.Context, sessionID string) (*DocumentView, error) {
	rs, err := m.runtime(sessionID)
	if err != nil {
		return nil, err
	}
	rs.opMu.Lock()
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	if active, _ := m.activeItem(sessionID); active == nil {
		_, _ = rs.syncExternalLocked(sess)
	}
	content, err := os.ReadFile(sess.DocumentPath)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	hash := fileHash(content)
	revID := ""
	if rev, err := m.store.LatestRevision(sessionID); err == nil {
		revID = rev.ID
	}
	rs.opMu.Unlock()

	rs.docMu.Lock()
	cached := rs.docCache[hash]
	rs.docMu.Unlock()
	if cached == nil {
		assetBase := "/api/sessions/" + url.PathEscape(sessionID) + "/asset?path="
		res, err := doc.Render(content, doc.Options{
			AssetURL: func(raw string) string { return assetBase + url.QueryEscape(raw) },
		})
		if err != nil {
			return nil, err
		}
		cached = res
		rs.docMu.Lock()
		if _, exists := rs.docCache[hash]; !exists {
			rs.docCache[hash] = cached
			rs.docOrder = append(rs.docOrder, hash)
			if len(rs.docOrder) > 16 {
				old := rs.docOrder[0]
				rs.docOrder = rs.docOrder[1:]
				delete(rs.docCache, old)
			}
		} else {
			cached = rs.docCache[hash]
		}
		rs.docMu.Unlock()
	}
	refs, err := m.store.ListRepos(sessionID)
	if err != nil {
		return nil, err
	}
	return &DocumentView{
		SessionID:    sessionID,
		DocumentPath: sess.DocumentPath,
		PrimaryRoot:  sess.PrimaryRoot,
		RevisionID:   revID,
		ContentHash:  hash,
		HTML:         cached.HTML,
		Map:          cached.Map,
		References:   refs,
	}, nil
}

// ResolveAsset resolves a local link/image path against the session's
// repositories, refusing anything outside them.
func (m *Manager) ResolveAsset(ctx context.Context, sessionID, rawPath string) (string, error) {
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return "", err
	}
	// Strip fragment/query and URL-decode if needed.
	p := rawPath
	if i := strings.IndexAny(p, "#?"); i >= 0 {
		p = p[:i]
	}
	if p == "" {
		return "", errors.New("empty asset path")
	}
	candidates := []string{p}
	if dec, err := url.PathUnescape(p); err == nil && dec != p {
		candidates = append(candidates, dec)
	}
	roots := []string{sess.PrimaryRoot}
	refs, err := m.store.ListRepos(sessionID)
	if err != nil {
		return "", err
	}
	for _, r := range refs {
		roots = append(roots, r.Path)
	}
	var lastErr error
	for _, cand := range candidates {
		abs := cand
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(filepath.Dir(sess.DocumentPath), cand)
		}
		abs = filepath.Clean(abs)
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			lastErr = err
			continue
		}
		allowed := false
		for _, root := range roots {
			if real == root || isUnder(root, real) {
				allowed = true
				break
			}
		}
		if !allowed {
			return "", errors.New("asset is outside the session repositories")
		}
		st, err := os.Stat(real)
		if err != nil {
			lastErr = err
			continue
		}
		if !st.Mode().IsRegular() {
			return "", errors.New("asset is not a file")
		}
		return real, nil
	}
	if lastErr == nil {
		lastErr = os.ErrNotExist
	}
	return "", lastErr
}

// --- Threads and queue actions ---

func parseAttention(s string) *Attention {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var a Attention
	if err := json.Unmarshal([]byte(s), &a); err != nil {
		return nil
	}
	return &a
}

func (m *Manager) threadView(threadID string) (*ThreadView, error) {
	th, err := m.store.GetThread(threadID)
	if err != nil {
		return nil, err
	}
	a, _ := parseAnchorJSON(th.AnchorJSON)
	msgs, err := m.store.ListMessages(th.ID)
	if err != nil {
		return nil, err
	}
	items, err := m.store.ListQueueItems(th.SessionID)
	if err != nil {
		return nil, err
	}
	qviews := make([]QueueItemView, 0)
	for _, it := range items {
		if it.ThreadID != th.ID {
			continue
		}
		qviews = append(qviews, QueueItemView{QueueItem: it, Attention: parseAttention(it.AttentionJSON)})
	}
	return &ThreadView{
		ID:                   th.ID,
		SessionID:            th.SessionID,
		Status:               th.Status,
		Anchor:               a,
		LastResolvedRevision: th.LastResolvedRevision,
		Messages:             m.messageViews(th.SessionID, msgs),
		QueueItems:           qviews,
		CreatedAt:            th.CreatedAt,
		UpdatedAt:            th.UpdatedAt,
	}, nil
}

// ThreadView returns one thread view.
func (m *Manager) ThreadView(ctx context.Context, threadID string) (*ThreadView, error) {
	return m.threadView(threadID)
}

// ListThreads returns all thread views for a session in creation order.
func (m *Manager) ListThreads(ctx context.Context, sessionID string) ([]ThreadView, error) {
	threads, err := m.store.ListThreads(sessionID)
	if err != nil {
		return nil, err
	}
	items, err := m.store.ListQueueItems(sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]ThreadView, 0, len(threads))
	for _, th := range threads {
		a, _ := parseAnchorJSON(th.AnchorJSON)
		msgs, err := m.store.ListMessages(th.ID)
		if err != nil {
			return nil, err
		}
		qviews := make([]QueueItemView, 0)
		for _, it := range items {
			if it.ThreadID == th.ID {
				qviews = append(qviews, QueueItemView{QueueItem: it, Attention: parseAttention(it.AttentionJSON)})
			}
		}
		out = append(out, ThreadView{
			ID:                   th.ID,
			SessionID:            th.SessionID,
			Status:               th.Status,
			Anchor:               a,
			LastResolvedRevision: th.LastResolvedRevision,
			Messages:             m.messageViews(th.SessionID, msgs),
			QueueItems:           qviews,
			CreatedAt:            th.CreatedAt,
			UpdatedAt:            th.UpdatedAt,
		})
	}
	return out, nil
}

// QueueItemViews returns all queue items for a session with parsed attention.
func (m *Manager) QueueItemViews(ctx context.Context, sessionID string) ([]QueueItemView, error) {
	items, err := m.store.ListQueueItems(sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]QueueItemView, 0, len(items))
	for _, it := range items {
		out = append(out, QueueItemView{QueueItem: it, Attention: parseAttention(it.AttentionJSON)})
	}
	return out, nil
}

// ChatThread returns the session's chat view, empty if no chat turn exists yet.
func (m *Manager) ChatThread(ctx context.Context, sessionID string) (*ThreadView, error) {
	if _, err := m.store.GetSession(sessionID); err != nil {
		return nil, err
	}
	th, err := m.store.GetChatThread(sessionID)
	if errors.Is(err, store.ErrNotFound) {
		return &ThreadView{
			SessionID:  sessionID,
			Messages:   []MessageView{},
			QueueItems: []QueueItemView{},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	return m.threadView(th.ID)
}

// CreateChatMessage adds a message to the session's chat and queues it behind
// comments in the same FIFO worker and OpenCode session.
func (m *Manager) CreateChatMessage(ctx context.Context, sessionID, message string) (*ThreadView, error) {
	if strings.TrimSpace(message) == "" {
		return nil, ErrEmptyComment
	}
	rs, err := m.runtime(sessionID)
	if err != nil {
		return nil, err
	}
	rs.opMu.Lock()
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	if active, _ := m.activeItem(sessionID); active == nil {
		_, _ = rs.syncExternalLocked(sess)
	}
	rev, err := m.store.LatestRevision(sessionID)
	if err != nil {
		rev = nil
	}
	revID := ""
	if rev != nil {
		revID = rev.ID
	}
	_, _, _, err = m.store.CreateChatMessage(sessionID, message, revID)
	rs.opMu.Unlock()
	if err != nil {
		return nil, err
	}
	rs.notifyArea("threads", "")
	rs.wakeWorker()
	return m.ChatThread(ctx, sessionID)
}

// CreateComment creates a thread, its first user message and a queued item.
func (m *Manager) CreateComment(ctx context.Context, sessionID string, sel Selection, comment string) (*ThreadView, error) {
	if strings.TrimSpace(comment) == "" {
		return nil, ErrEmptyComment
	}
	rs, err := m.runtime(sessionID)
	if err != nil {
		return nil, err
	}
	rs.opMu.Lock()
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	if active, _ := m.activeItem(sessionID); active == nil {
		_, _ = rs.syncExternalLocked(sess)
	}
	content, err := os.ReadFile(sess.DocumentPath)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	rev, err := m.store.LatestRevision(sessionID)
	if err != nil {
		rev = nil
	}
	revID := ""
	if rev != nil {
		revID = rev.ID
	}
	a, err := anchor.Create(content, sel.Start, sel.End, revID)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	anchorJSON, err := json.Marshal(a)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	th, _, _, err := m.store.CreateComment(sessionID, string(anchorJSON), comment, revID)
	rs.opMu.Unlock()
	if err != nil {
		return nil, err
	}
	rs.notifyArea("threads", "")
	rs.wakeWorker()
	return m.threadView(th.ID)
}

// Reply adds a follow-up to a thread. If selection is non-nil it re-attaches
// the thread to that passage in the current document.
func (m *Manager) Reply(ctx context.Context, threadID, comment string, selection *Selection) (*ThreadView, error) {
	if strings.TrimSpace(comment) == "" {
		return nil, ErrEmptyComment
	}
	th, err := m.store.GetThread(threadID)
	if err != nil {
		return nil, err
	}
	rs, err := m.runtime(th.SessionID)
	if err != nil {
		return nil, err
	}
	rs.opMu.Lock()
	sess, err := m.store.GetSession(th.SessionID)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	if active, _ := m.activeItem(sess.ID); active == nil {
		_, _ = rs.syncExternalLocked(sess)
	}
	rev, err := m.store.LatestRevision(sess.ID)
	revID := ""
	if err == nil && rev != nil {
		revID = rev.ID
	}
	anchorJSON := ""
	updateAnchor := false
	if selection != nil {
		content, err := os.ReadFile(sess.DocumentPath)
		if err != nil {
			rs.opMu.Unlock()
			return nil, err
		}
		a, err := anchor.Create(content, selection.Start, selection.End, revID)
		if err != nil {
			rs.opMu.Unlock()
			return nil, err
		}
		b, _ := json.Marshal(a)
		anchorJSON = string(b)
		updateAnchor = true
	}
	_, _, err = m.store.AddReply(threadID, comment, anchorJSON, revID, updateAnchor)
	rs.opMu.Unlock()
	if err != nil {
		return nil, err
	}
	rs.notifyArea("threads", "")
	rs.wakeWorker()
	return m.threadView(threadID)
}

// ReanchorThread reattaches a thread to a new selection in the current doc.
func (m *Manager) ReanchorThread(ctx context.Context, threadID string, sel Selection) (*ThreadView, error) {
	th, err := m.store.GetThread(threadID)
	if err != nil {
		return nil, err
	}
	rs, err := m.runtime(th.SessionID)
	if err != nil {
		return nil, err
	}
	rs.opMu.Lock()
	sess, err := m.store.GetSession(th.SessionID)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	if active, _ := m.activeItem(sess.ID); active == nil {
		_, _ = rs.syncExternalLocked(sess)
	}
	content, err := os.ReadFile(sess.DocumentPath)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	rev, err := m.store.LatestRevision(sess.ID)
	revID := ""
	if err == nil && rev != nil {
		revID = rev.ID
	}
	a, err := anchor.Create(content, sel.Start, sel.End, revID)
	if err != nil {
		rs.opMu.Unlock()
		return nil, err
	}
	b, _ := json.Marshal(a)
	err = m.store.UpdateThreadAnchor(threadID, string(b), revID)
	rs.opMu.Unlock()
	if err != nil {
		return nil, err
	}
	rs.notifyArea("threads", "")
	return m.threadView(threadID)
}

// SetThreadStatus resolves or reopens a thread.
func (m *Manager) SetThreadStatus(ctx context.Context, threadID, status string) (*ThreadView, error) {
	if status != "open" && status != "resolved" {
		return nil, errors.New("invalid thread status")
	}
	th, err := m.store.GetThread(threadID)
	if err != nil {
		return nil, err
	}
	if err := m.requireActiveSession(th.SessionID); err != nil {
		return nil, err
	}
	if err := m.store.UpdateThreadStatus(threadID, status); err != nil {
		return nil, err
	}
	m.notify(Notice{Type: "threads", SessionID: th.SessionID})
	return m.threadView(threadID)
}

// EditQueueComment edits the comment of a parked item.
func (m *Manager) EditQueueComment(ctx context.Context, itemID, comment string) error {
	if strings.TrimSpace(comment) == "" {
		return ErrEmptyComment
	}
	item, err := m.store.GetQueueItem(itemID)
	if err != nil {
		return err
	}
	if err := m.requireActiveSession(item.SessionID); err != nil {
		return err
	}
	if item.State != "needs_attention" && item.State != "queued" {
		return store.ErrInvalidState
	}
	if err := m.store.UpdateQueueComment(itemID, comment); err != nil {
		return err
	}
	m.notify(Notice{Type: "threads", SessionID: item.SessionID})
	return nil
}

// RetryQueueItem requeues a failed or anchor-parked item.
func (m *Manager) RetryQueueItem(ctx context.Context, itemID string) error {
	item, err := m.store.GetQueueItem(itemID)
	if err != nil {
		return err
	}
	if err := m.requireActiveSession(item.SessionID); err != nil {
		return err
	}
	if item.State == "needs_attention" {
		if att := parseAttention(item.AttentionJSON); att != nil && att.Kind == "permission" {
			return ErrNeedsPermission
		}
	}
	if err := m.store.RetryQueueItem(itemID); err != nil {
		return err
	}
	m.notify(Notice{Type: "threads", SessionID: item.SessionID})
	if rs, err := m.runtime(item.SessionID); err == nil {
		rs.wakeWorker()
	}
	return nil
}

// RespondPermission answers a parked permission request once and resumes the
// item's run.
func (m *Manager) RespondPermission(ctx context.Context, itemID string, allow bool) error {
	item, err := m.store.GetQueueItem(itemID)
	if err != nil {
		return err
	}
	if item.State != "needs_attention" {
		return store.ErrInvalidState
	}
	att := parseAttention(item.AttentionJSON)
	if att == nil || att.Kind != "permission" || len(att.Permissions) == 0 {
		return errors.New("item has no pending permission")
	}
	sess, err := m.store.GetSession(item.SessionID)
	if err != nil {
		return err
	}
	if err := m.requireActiveSession(item.SessionID); err != nil {
		return err
	}
	if sess.AgentSessionID == "" {
		return errors.New("session has no agent session")
	}
	if m.backend == nil {
		return errors.New("no agent backend")
	}
	for _, p := range att.Permissions {
		if err := m.backend.ReplyPermission(ctx, item.SessionID, sess.AgentSessionID, p.ID, allow); err != nil {
			return err
		}
	}
	if err := m.store.TransitionQueueState(itemID, "running"); err != nil {
		return err
	}
	m.notify(Notice{Type: "threads", SessionID: item.SessionID})
	if rs, err := m.runtime(item.SessionID); err == nil {
		rs.wakeWorker()
	}
	return nil
}

func (m *Manager) requireActiveSession(sessionID string) error {
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return err
	}
	if !sess.ArchivedAt.IsZero() {
		return ErrArchived
	}
	return nil
}

// --- Revisions ---

// ListRevisions returns revisions newest first.
func (m *Manager) ListRevisions(ctx context.Context, sessionID string) ([]store.Revision, error) {
	if _, err := m.store.GetSession(sessionID); err != nil {
		return nil, err
	}
	return m.store.ListRevisions(sessionID)
}

// RevisionDetail returns a revision, its content and its diff against parent.
func (m *Manager) RevisionDetail(ctx context.Context, sessionID, revisionID string) (*RevisionDetail, error) {
	rev, err := m.store.GetRevision(revisionID)
	if err != nil {
		return nil, err
	}
	if rev.SessionID != sessionID {
		return nil, store.ErrNotFound
	}
	content, err := m.store.GetSnapshot(rev.ContentHash)
	if err != nil {
		return nil, err
	}
	detail := &RevisionDetail{Revision: *rev, Content: string(content)}
	parentText := ""
	if rev.ParentID != "" {
		if parent, err := m.store.GetRevision(rev.ParentID); err == nil {
			detail.Parent = parent
			if pb, err := m.store.GetSnapshot(parent.ContentHash); err == nil {
				parentText = string(pb)
			}
		}
	}
	detail.Diff = LineDiff(parentText, detail.Content)
	return detail, nil
}

// RestoreRevision writes an older revision back as a new revision and
// re-anchors all threads.
func (m *Manager) RestoreRevision(ctx context.Context, sessionID, revisionID string) (*store.Revision, error) {
	target, err := m.store.GetRevision(revisionID)
	if err != nil {
		return nil, err
	}
	if target.SessionID != sessionID {
		return nil, store.ErrNotFound
	}
	rs, err := m.runtime(sessionID)
	if err != nil {
		return nil, err
	}
	rs.opMu.Lock()
	defer rs.opMu.Unlock()
	sess, err := m.store.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	if active, _ := m.activeItem(sessionID); active != nil {
		return nil, ErrBusy
	}
	if _, err := rs.syncExternalLocked(sess); err != nil {
		return nil, err
	}
	latest, err := m.store.LatestRevision(sessionID)
	if err != nil {
		return nil, err
	}
	if latest.ID == target.ID {
		return latest, nil
	}
	content, err := m.store.GetSnapshot(target.ContentHash)
	if err != nil {
		return nil, err
	}
	latestContent, err := m.store.GetSnapshot(latest.ContentHash)
	if err != nil {
		return nil, err
	}
	hunks := anchor.Diff(latestContent, content)
	if err := atomicWriteFile(sess.DocumentPath, content); err != nil {
		return nil, err
	}
	newRevID := store.NewID("rev_")
	updates, err := rs.reanchorAfterRestoreLocked(sessionID, content, newRevID, hunks)
	if err != nil {
		return nil, err
	}
	rev, err := m.store.RecordRevisionWithID(newRevID, sessionID, latest.ID, target.ContentHash, "external", "", target.ID, "Restored "+target.ID, updates)
	if err != nil {
		return nil, err
	}
	rs.notifyArea("document", target.ContentHash)
	rs.notifyArea("threads", target.ContentHash)
	return rev, nil
}
