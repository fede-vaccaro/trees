// Package store persists review sessions, threads, queue items, messages,
// revisions and content-addressed document snapshots in SQLite.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

var (
	ErrNotFound      = errors.New("not found")
	ErrActiveItem    = errors.New("another queue item is active for this session")
	ErrInvalidState  = errors.New("invalid queue state")
	ErrNoSnapshot    = errors.New("snapshot not found")
	ErrInvalidSource = errors.New("invalid revision source")
)

// Session is one document review session.
type Session struct {
	ID                    string    `json:"id"`
	DocumentPath          string    `json:"documentPath"`
	PrimaryRoot           string    `json:"primaryRoot"`
	Agent                 string    `json:"agent"`
	AgentSessionID        string    `json:"agentSessionId,omitempty"`
	AgentSessionCreatedAt time.Time `json:"agentSessionCreatedAt,omitempty"`
	ArchivedAt            time.Time `json:"archivedAt,omitempty"`
	CreatedAt             time.Time `json:"createdAt"`
	UpdatedAt             time.Time `json:"updatedAt"`
}

// SessionSummary is a history-list entry for a document's session.
type SessionSummary struct {
	Session
	Active       bool `json:"active"`
	CommentCount int  `json:"commentCount"`
	ChatCount    int  `json:"chatCount"`
}

// Repo is a reference repository attached to a session.
type Repo struct {
	SessionID string `json:"sessionId,omitempty"`
	Path      string `json:"path"`
	Alias     string `json:"alias"`
}

// CommentDraft is an unsent comment draft anchored to a source byte range.
type CommentDraft struct {
	Start int    `json:"start"`
	End   int    `json:"end"`
	Text  string `json:"text"`
}

// Thread groups a conversation about one anchor, or the session's chat.
type Thread struct {
	ID                   string    `json:"id"`
	SessionID            string    `json:"sessionId"`
	Kind                 string    `json:"kind"`
	Status               string    `json:"status"`
	AnchorJSON           string    `json:"anchor,omitempty"` // raw JSON
	LastResolvedRevision string    `json:"lastResolvedRevision,omitempty"`
	CreatedAt            time.Time `json:"createdAt"`
	UpdatedAt            time.Time `json:"updatedAt"`
}

// Message is one message in a thread.
type Message struct {
	ID          string    `json:"id"`
	ThreadID    string    `json:"threadId"`
	Author      string    `json:"author"`
	Body        string    `json:"body"`
	QueueItemID string    `json:"queueItemId,omitempty"`
	RevisionID  string    `json:"revisionId,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

// QueueItem is one queued comment or follow-up.
type QueueItem struct {
	ID               string    `json:"id"`
	SessionID        string    `json:"sessionId"`
	ThreadID         string    `json:"threadId"`
	Comment          string    `json:"comment"`
	State            string    `json:"state"`
	BaseRevisionID   string    `json:"baseRevisionId,omitempty"`
	ResultRevisionID string    `json:"resultRevisionId,omitempty"`
	AgentMessageID   string    `json:"agentMessageId,omitempty"`
	AgentPrompt      string    `json:"agentPrompt,omitempty"`
	Error            string    `json:"error,omitempty"`
	AttentionJSON    string    `json:"attentionJson,omitempty"`
	HistoryIncluded  bool      `json:"historyIncluded,omitempty"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
	StartedAt        time.Time `json:"startedAt,omitempty"`
	CompletedAt      time.Time `json:"completedAt,omitempty"`
}

// AgentSettings is the per-session explicit model/effort selection.
type AgentSettings struct {
	SessionID  string    `json:"sessionId,omitempty"`
	ProviderID string    `json:"providerId"`
	ModelID    string    `json:"modelId"`
	Variant    string    `json:"variant,omitempty"`
	UpdatedAt  time.Time `json:"updatedAt,omitempty"`
}

// Revision is one recorded content snapshot of a document.
type Revision struct {
	ID                   string    `json:"id"`
	SessionID            string    `json:"sessionId"`
	ParentID             string    `json:"parentId,omitempty"`
	ContentHash          string    `json:"contentHash"`
	Source               string    `json:"source"`
	ProducingQueueItemID string    `json:"producingQueueItemId,omitempty"`
	RestoredFromID       string    `json:"restoredFromId,omitempty"`
	Summary              string    `json:"summary,omitempty"`
	CreatedAt            time.Time `json:"createdAt"`
}

// ThreadAnchorUpdate is used to atomically re-anchor threads with a revision.
type ThreadAnchorUpdate struct {
	ThreadID             string
	AnchorJSON           string
	LastResolvedRevision string
}

// FinishRunInput atomically records the end of a queue item run.
type FinishRunInput struct {
	QueueItemID   string
	ThreadID      string
	AgentBody     string
	Revision      *NewRevision
	AnchorUpdates []ThreadAnchorUpdate
}

// NewRevision describes a revision to insert.
type NewRevision struct {
	ID                   string // optional; generated if empty
	SessionID            string
	ParentID             string
	ContentHash          string
	Source               string
	ProducingQueueItemID string
	RestoredFromID       string
	Summary              string
}

// Store wraps the SQLite database and snapshot directory.
type Store struct {
	db        *sql.DB
	dataDir   string
	snapshots string
}

// Open opens (creating if needed) the database and applies migrations.
func Open(dataDir string) (*Store, error) {
	if dataDir == "" {
		return nil, errors.New("empty data directory")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	snapDir := filepath.Join(dataDir, "snapshots")
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dataDir, "trees.db")
	dsn := "file:" + dbPath + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dataDir: dataDir, snapshots: snapDir}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// DataDir returns the application data directory.
func (s *Store) DataDir() string { return s.dataDir }

// DB exposes the database for tests.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate() error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return err
	}
	// Table rebuilds must run with foreign keys disabled so dropping a parent
	// table does not cascade into its children.
	if _, err := s.db.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	type mig struct {
		ver  int
		name string
	}
	var migs []mig
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		prefix := strings.SplitN(e.Name(), "_", 2)[0]
		v, err := strconv.Atoi(prefix)
		if err != nil {
			return fmt.Errorf("bad migration name %s: %w", e.Name(), err)
		}
		migs = append(migs, mig{ver: v, name: e.Name()})
	}
	sort.Slice(migs, func(i, j int) bool { return migs[i].ver < migs[j].ver })
	for _, m := range migs {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version=?`, m.ver).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		body, err := migrationFS.ReadFile("migrations/" + m.name)
		if err != nil {
			return err
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, m.ver, nowMs()); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		return err
	}
	rows, err := s.db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return errors.New("foreign key check failed after migrations")
	}
	return rows.Err()
}

func nowMs() int64 { return time.Now().UnixMilli() }

func fromMs(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// NewID returns a random prefixed identifier.
func NewID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return prefix + hex.EncodeToString(b[:])
}

// --- Snapshots ---

// PutSnapshot stores content by SHA-256 and returns the hex hash.
func (s *Store) PutSnapshot(content []byte) (string, error) {
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	dir := filepath.Join(s.snapshots, hash[:2])
	path := filepath.Join(dir, hash)
	if _, err := os.Stat(path); err == nil {
		return hash, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, hash+".tmp*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		if _, statErr := os.Stat(path); statErr == nil {
			os.Remove(tmpName)
			return hash, nil
		}
		os.Remove(tmpName)
		return "", err
	}
	return hash, nil
}

// GetSnapshot loads a snapshot by hash.
func (s *Store) GetSnapshot(hash string) ([]byte, error) {
	if len(hash) < 2 {
		return nil, ErrNoSnapshot
	}
	b, err := os.ReadFile(filepath.Join(s.snapshots, hash[:2], hash))
	if os.IsNotExist(err) {
		return nil, ErrNoSnapshot
	}
	return b, err
}

// SnapshotCount returns the number of stored snapshot files (useful in tests).
func (s *Store) SnapshotCount() (int, error) {
	n := 0
	err := filepath.Walk(s.snapshots, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && !strings.Contains(info.Name(), ".tmp") {
			n++
		}
		return nil
	})
	return n, err
}

// --- Sessions ---

const sessionCols = `id, document_path, primary_root, agent, agent_session_id, agent_session_created_at, archived_at, created_at, updated_at`

// GetOrCreateSession returns the active session for documentPath or creates it.
func (s *Store) GetOrCreateSession(documentPath, primaryRoot, agent string) (*Session, error) {
	if existing, err := s.GetActiveSessionByDocument(documentPath); err == nil {
		return existing, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if agent == "" {
		agent = "opencode"
	}
	id := NewID("ses_")
	now := nowMs()
	_, err := s.db.Exec(`INSERT INTO sessions(id, document_path, primary_root, agent, created_at, updated_at) VALUES(?,?,?,?,?,?)`,
		id, documentPath, primaryRoot, agent, now, now)
	if err != nil {
		// A concurrent insert may have won the unique active-session constraint.
		if existing, err2 := s.GetActiveSessionByDocument(documentPath); err2 == nil {
			return existing, nil
		}
		return nil, err
	}
	return s.GetSession(id)
}

func scanSession(sc interface{ Scan(...any) error }) (*Session, error) {
	var x Session
	var agentCreated, archived, created, updated int64
	if err := sc.Scan(&x.ID, &x.DocumentPath, &x.PrimaryRoot, &x.Agent, &x.AgentSessionID, &agentCreated, &archived, &created, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	x.AgentSessionCreatedAt = fromMs(agentCreated)
	x.ArchivedAt = fromMs(archived)
	x.CreatedAt = fromMs(created)
	x.UpdatedAt = fromMs(updated)
	return &x, nil
}

func getSessionQ(q queryer, id string) (*Session, error) {
	return scanSession(q.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE id=?`, id))
}

func listSessionsQ(q queryer, query string, args ...any) ([]Session, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		x, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *x)
	}
	return out, rows.Err()
}

// GetSession loads a session by id.
func (s *Store) GetSession(id string) (*Session, error) {
	return getSessionQ(s.db, id)
}

// GetActiveSessionByDocument loads the active session for a canonical document path.
func (s *Store) GetActiveSessionByDocument(path string) (*Session, error) {
	row := s.db.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE document_path=? AND archived_at=0`, path)
	return scanSession(row)
}

// ListSessions returns all sessions ordered by creation.
func (s *Store) ListSessions() ([]Session, error) {
	return listSessionsQ(s.db, `SELECT `+sessionCols+` FROM sessions ORDER BY created_at, id`)
}

// ListActiveSessions returns non-archived sessions ordered by creation.
func (s *Store) ListActiveSessions() ([]Session, error) {
	return listSessionsQ(s.db, `SELECT `+sessionCols+` FROM sessions WHERE archived_at=0 ORDER BY created_at, id`)
}

// ListSessionsByDocument returns all sessions for a document, newest first.
func (s *Store) ListSessionsByDocument(path string) ([]Session, error) {
	return listSessionsQ(s.db, `SELECT `+sessionCols+` FROM sessions WHERE document_path=? ORDER BY created_at DESC, id DESC`, path)
}

// ListSessionSummariesByDocument returns history-list entries for a document.
func (s *Store) ListSessionSummariesByDocument(path string) ([]SessionSummary, error) {
	sessions, err := s.ListSessionsByDocument(path)
	if err != nil {
		return nil, err
	}
	out := make([]SessionSummary, 0, len(sessions))
	for _, sess := range sessions {
		var comments, chat int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM threads WHERE session_id=? AND kind='comment'`, sess.ID).Scan(&comments); err != nil {
			return nil, err
		}
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages m JOIN threads t ON m.thread_id=t.id WHERE t.session_id=? AND t.kind='chat'`, sess.ID).Scan(&chat); err != nil {
			return nil, err
		}
		out = append(out, SessionSummary{Session: sess, Active: sess.ArchivedAt.IsZero(), CommentCount: comments, ChatCount: chat})
	}
	return out, nil
}

// ArchiveAndCreateSession archives the active session and creates a fresh one
// for the same document, carrying over references and model settings.
func (s *Store) ArchiveAndCreateSession(oldSessionID string) (*Session, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	old, err := getSessionQ(tx, oldSessionID)
	if err != nil {
		return nil, err
	}
	if !old.ArchivedAt.IsZero() {
		return nil, ErrInvalidState
	}
	now := nowMs()
	res, err := tx.Exec(`UPDATE sessions SET archived_at=?, updated_at=? WHERE id=? AND archived_at=0`, now, now, oldSessionID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrInvalidState
	}
	newID := NewID("ses_")
	if _, err := tx.Exec(`INSERT INTO sessions(id, document_path, primary_root, agent, agent_session_id, agent_session_created_at, archived_at, created_at, updated_at) VALUES(?,?,?,?,'',0,0,?,?)`,
		newID, old.DocumentPath, old.PrimaryRoot, old.Agent, now, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO repos(session_id, path, alias) SELECT ?, path, alias FROM repos WHERE session_id=?`, newID, oldSessionID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO session_agent_settings(session_id, provider_id, model_id, variant, updated_at) SELECT ?, provider_id, model_id, variant, ? FROM session_agent_settings WHERE session_id=?`,
		newID, now, oldSessionID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetSession(newID)
}

// ActivateSession makes sessionID the active session for its document.
func (s *Store) ActivateSession(sessionID string) (*Session, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	target, err := getSessionQ(tx, sessionID)
	if err != nil {
		return nil, err
	}
	if target.ArchivedAt.IsZero() {
		return target, nil
	}
	now := nowMs()
	if _, err := tx.Exec(`UPDATE sessions SET archived_at=?, updated_at=? WHERE document_path=? AND archived_at=0`, now, now, target.DocumentPath); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE sessions SET archived_at=0, updated_at=? WHERE id=?`, now, sessionID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetSession(sessionID)
}

// SetAgentSessionID stores the agent conversation id for a session and
// records when a new conversation started.
func (s *Store) SetAgentSessionID(sessionID, agentSessionID string) error {
	now := nowMs()
	res, err := s.db.Exec(`UPDATE sessions SET agent_session_created_at=CASE WHEN agent_session_id != ? OR agent_session_created_at = 0 THEN ? ELSE agent_session_created_at END, agent_session_id=?, updated_at=? WHERE id=?`,
		agentSessionID, now, agentSessionID, now, sessionID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetSessionAgent switches a session to a different agent backend, clearing
// its agent conversation id and model settings while keeping threads and
// revisions.
func (s *Store) SetSessionAgent(sessionID, agent string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := nowMs()
	res, err := tx.Exec(`UPDATE sessions SET agent=?, agent_session_id='', agent_session_created_at=0, updated_at=? WHERE id=?`, agent, now, sessionID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(`DELETE FROM session_agent_settings WHERE session_id=?`, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// GetAgentSettings returns the explicit model/effort selection for a session.
func (s *Store) GetAgentSettings(sessionID string) (*AgentSettings, error) {
	var a AgentSettings
	var updated int64
	err := s.db.QueryRow(`SELECT session_id, provider_id, model_id, variant, updated_at FROM session_agent_settings WHERE session_id=?`, sessionID).
		Scan(&a.SessionID, &a.ProviderID, &a.ModelID, &a.Variant, &updated)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	a.UpdatedAt = fromMs(updated)
	return &a, nil
}

// SetAgentSettings stores the explicit model/effort selection for a session.
func (s *Store) SetAgentSettings(sessionID, providerID, modelID, variant string) error {
	now := nowMs()
	_, err := s.db.Exec(`INSERT INTO session_agent_settings(session_id, provider_id, model_id, variant, updated_at)
		VALUES(?,?,?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET provider_id=excluded.provider_id, model_id=excluded.model_id, variant=excluded.variant, updated_at=excluded.updated_at`,
		sessionID, providerID, modelID, variant, now)
	if err != nil {
		return err
	}
	return nil
}

// UpdateSessionPrimaryRoot changes a session's primary repository root.
func (s *Store) UpdateSessionPrimaryRoot(sessionID, root string) error {
	res, err := s.db.Exec(`UPDATE sessions SET primary_root=?, updated_at=? WHERE id=?`, root, nowMs(), sessionID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetRepos replaces the reference repositories for a session.
func (s *Store) SetRepos(sessionID string, repos []Repo) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM repos WHERE session_id=?`, sessionID); err != nil {
		return err
	}
	for _, r := range repos {
		if _, err := tx.Exec(`INSERT INTO repos(session_id, path, alias) VALUES(?,?,?)`, sessionID, r.Path, r.Alias); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE sessions SET updated_at=? WHERE id=?`, nowMs(), sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// ListRepos returns the reference repositories for a session.
func (s *Store) ListRepos(sessionID string) ([]Repo, error) {
	rows, err := s.db.Query(`SELECT session_id, path, alias FROM repos WHERE session_id=? ORDER BY alias`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		var r Repo
		if err := rows.Scan(&r.SessionID, &r.Path, &r.Alias); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListCommentDrafts returns a session's saved comment drafts in source order.
func (s *Store) ListCommentDrafts(sessionID string) ([]CommentDraft, error) {
	rows, err := s.db.Query(`SELECT start_offset, end_offset, text FROM comment_drafts WHERE session_id=? ORDER BY start_offset, end_offset`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]CommentDraft, 0)
	for rows.Next() {
		var d CommentDraft
		if err := rows.Scan(&d.Start, &d.End, &d.Text); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SaveCommentDraft inserts or updates a draft for a session and source range.
func (s *Store) SaveCommentDraft(sessionID string, start, end int, text string) error {
	now := nowMs()
	_, err := s.db.Exec(`INSERT INTO comment_drafts(session_id, start_offset, end_offset, text, created_at, updated_at)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(session_id, start_offset, end_offset) DO UPDATE SET text=excluded.text, updated_at=excluded.updated_at`,
		sessionID, start, end, text, now, now)
	return err
}

// DeleteCommentDraft removes a draft for a session and source range.
func (s *Store) DeleteCommentDraft(sessionID string, start, end int) error {
	_, err := s.db.Exec(`DELETE FROM comment_drafts WHERE session_id=? AND start_offset=? AND end_offset=?`, sessionID, start, end)
	return err
}

// ReposForSessions? not needed.

// ReplaceRepos returns current repos and updates them.
func (s *Store) ReplaceRepos(sessionID string, repos []Repo) error {
	return s.SetRepos(sessionID, repos)
}

// --- Threads and Messages ---

func scanThread(sc interface{ Scan(...any) error }) (*Thread, error) {
	var t Thread
	var created, updated int64
	if err := sc.Scan(&t.ID, &t.SessionID, &t.Kind, &t.Status, &t.AnchorJSON, &t.LastResolvedRevision, &created, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	t.CreatedAt = fromMs(created)
	t.UpdatedAt = fromMs(updated)
	return &t, nil
}

const threadCols = `id, session_id, kind, status, anchor_json, last_resolved_revision, created_at, updated_at`

func getThreadQ(q queryer, id string) (*Thread, error) {
	return scanThread(q.QueryRow(`SELECT `+threadCols+` FROM threads WHERE id=?`, id))
}

func getChatThreadQ(q queryer, sessionID string) (*Thread, error) {
	return scanThread(q.QueryRow(`SELECT `+threadCols+` FROM threads WHERE session_id=? AND kind='chat'`, sessionID))
}

type queryer interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
}

// GetThread loads a thread.
func (s *Store) GetThread(id string) (*Thread, error) { return getThreadQ(s.db, id) }

// GetChatThread loads the session's chat thread.
func (s *Store) GetChatThread(sessionID string) (*Thread, error) {
	return getChatThreadQ(s.db, sessionID)
}

// ListThreads lists a session's comment threads in creation order.
func (s *Store) ListThreads(sessionID string) ([]Thread, error) {
	rows, err := s.db.Query(`SELECT `+threadCols+` FROM threads WHERE session_id=? AND kind='comment' ORDER BY created_at, id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Thread
	for rows.Next() {
		t, err := scanThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// CreateThread inserts a thread (without messages/queue).
func (s *Store) CreateThread(sessionID, status, anchorJSON, lastResolvedRevision string) (*Thread, error) {
	id := NewID("thr_")
	now := nowMs()
	if _, err := s.db.Exec(`INSERT INTO threads(id, session_id, status, anchor_json, last_resolved_revision, created_at, updated_at) VALUES(?,?,?,?,?,?,?)`,
		id, sessionID, status, anchorJSON, lastResolvedRevision, now, now); err != nil {
		return nil, err
	}
	return s.GetThread(id)
}

// UpdateThreadAnchor updates a thread's anchor and last resolved revision.
func (s *Store) UpdateThreadAnchor(threadID, anchorJSON, lastResolvedRevision string) error {
	res, err := s.db.Exec(`UPDATE threads SET anchor_json=?, last_resolved_revision=?, updated_at=? WHERE id=?`, anchorJSON, lastResolvedRevision, nowMs(), threadID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateThreadStatus sets open/resolved status.
func (s *Store) UpdateThreadStatus(threadID, status string) error {
	res, err := s.db.Exec(`UPDATE threads SET status=?, updated_at=? WHERE id=?`, status, nowMs(), threadID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanMessage(sc interface{ Scan(...any) error }) (*Message, error) {
	var m Message
	var created int64
	if err := sc.Scan(&m.ID, &m.ThreadID, &m.Author, &m.Body, &m.QueueItemID, &m.RevisionID, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	m.CreatedAt = fromMs(created)
	return &m, nil
}

func addMessageQ(q queryer, threadID, author, body, queueItemID, revisionID string, now int64) (*Message, error) {
	id := NewID("msg_")
	if _, err := q.Exec(`INSERT INTO messages(id, thread_id, author, body, queue_item_id, revision_id, created_at) VALUES(?,?,?,?,?,?,?)`,
		id, threadID, author, body, queueItemID, revisionID, now); err != nil {
		return nil, err
	}
	row := q.QueryRow(`SELECT id, thread_id, author, body, queue_item_id, revision_id, created_at FROM messages WHERE id=?`, id)
	return scanMessage(row)
}

// AddMessage inserts a message.
func (s *Store) AddMessage(threadID, author, body, queueItemID, revisionID string) (*Message, error) {
	return addMessageQ(s.db, threadID, author, body, queueItemID, revisionID, nowMs())
}

// ListMessages returns a thread's messages in order.
func (s *Store) ListMessages(threadID string) ([]Message, error) {
	return listMessagesQ(s.db, threadID)
}

func listMessagesQ(q queryer, threadID string) ([]Message, error) {
	rows, err := q.Query(`SELECT id, thread_id, author, body, queue_item_id, revision_id, created_at FROM messages WHERE thread_id=? ORDER BY created_at, rowid`, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

// --- Queue ---

func scanQueue(sc interface{ Scan(...any) error }) (*QueueItem, error) {
	var q QueueItem
	var created, updated, started, completed int64
	var historyIncluded int
	if err := sc.Scan(&q.ID, &q.SessionID, &q.ThreadID, &q.Comment, &q.State, &q.BaseRevisionID, &q.ResultRevisionID, &q.AgentMessageID, &q.AgentPrompt, &q.Error, &q.AttentionJSON, &created, &updated, &started, &completed, &historyIncluded); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	q.HistoryIncluded = historyIncluded != 0
	q.CreatedAt = fromMs(created)
	q.UpdatedAt = fromMs(updated)
	q.StartedAt = fromMs(started)
	q.CompletedAt = fromMs(completed)
	return &q, nil
}

const queueCols = `id, session_id, thread_id, comment, state, base_revision_id, result_revision_id, agent_message_id, agent_prompt, error, attention_json, created_at, updated_at, started_at, completed_at, history_included`

func getQueueQ(q queryer, id string) (*QueueItem, error) {
	return scanQueue(q.QueryRow(`SELECT `+queueCols+` FROM queue_items WHERE id=?`, id))
}

// GetQueueItem loads a queue item.
func (s *Store) GetQueueItem(id string) (*QueueItem, error) { return getQueueQ(s.db, id) }

// GetQueueItemByAgentMessageID loads the queue item for a session's agent
// message id.
func (s *Store) GetQueueItemByAgentMessageID(sessionID, agentMessageID string) (*QueueItem, error) {
	return scanQueue(s.db.QueryRow(`SELECT `+queueCols+` FROM queue_items WHERE session_id=? AND agent_message_id=? ORDER BY created_at DESC, rowid DESC LIMIT 1`, sessionID, agentMessageID))
}

// ListQueueItems lists queue items for a session in FIFO order.
func (s *Store) ListQueueItems(sessionID string) ([]QueueItem, error) {
	return listQueueQ(s.db, sessionID, false)
}

// ListUnfinishedQueueItems lists queued/resolving/running items in FIFO order.
func (s *Store) ListUnfinishedQueueItems(sessionID string) ([]QueueItem, error) {
	return listQueueQ(s.db, sessionID, true)
}

func listQueueQ(q queryer, sessionID string, unfinished bool) ([]QueueItem, error) {
	query := `SELECT ` + queueCols + ` FROM queue_items WHERE session_id=?`
	if unfinished {
		query += ` AND state IN ('queued','resolving','running')`
	}
	query += ` ORDER BY created_at, rowid`
	rows, err := q.Query(query, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueueItem
	for rows.Next() {
		item, err := scanQueue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *item)
	}
	return out, rows.Err()
}

// CreateComment atomically creates a thread, its first user message and a
// queued item.
func (s *Store) CreateComment(sessionID, anchorJSON, comment, revisionID string) (*Thread, *Message, *QueueItem, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, nil, err
	}
	defer tx.Rollback()
	now := nowMs()
	threadID := NewID("thr_")
	if _, err := tx.Exec(`INSERT INTO threads(id, session_id, status, anchor_json, last_resolved_revision, created_at, updated_at) VALUES(?,?,?,?,?,?,?)`,
		threadID, sessionID, "open", anchorJSON, revisionID, now, now); err != nil {
		return nil, nil, nil, err
	}
	itemID := NewID("qi_")
	msgID := NewID("msg_")
	stableID := StableAgentMessageID(itemID)
	if _, err := tx.Exec(`INSERT INTO queue_items(id, session_id, thread_id, comment, state, base_revision_id, agent_message_id, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		itemID, sessionID, threadID, comment, "queued", revisionID, stableID, now, now); err != nil {
		return nil, nil, nil, err
	}
	if _, err := tx.Exec(`INSERT INTO messages(id, thread_id, author, body, queue_item_id, created_at) VALUES(?,?,?,?,?,?)`,
		msgID, threadID, "user", comment, itemID, now); err != nil {
		return nil, nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, nil, err
	}
	th, err := s.GetThread(threadID)
	if err != nil {
		return nil, nil, nil, err
	}
	msg, err := s.GetMessage(msgID)
	if err != nil {
		return nil, nil, nil, err
	}
	item, err := s.GetQueueItem(itemID)
	if err != nil {
		return nil, nil, nil, err
	}
	return th, msg, item, nil
}

// CreateChatMessage atomically ensures the session's chat thread and adds a
// user message plus a queued item.
func (s *Store) CreateChatMessage(sessionID, message, revisionID string) (*Thread, *Message, *QueueItem, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, nil, err
	}
	defer tx.Rollback()
	now := nowMs()
	th, err := getChatThreadQ(tx, sessionID)
	if errors.Is(err, ErrNotFound) {
		threadID := NewID("thr_")
		if _, err := tx.Exec(`INSERT INTO threads(id, session_id, kind, status, anchor_json, last_resolved_revision, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?)`,
			threadID, sessionID, "chat", "open", "", revisionID, now, now); err != nil {
			return nil, nil, nil, err
		}
		th, err = getThreadQ(tx, threadID)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	itemID := NewID("qi_")
	msgID := NewID("msg_")
	stableID := StableAgentMessageID(itemID)
	if _, err := tx.Exec(`INSERT INTO queue_items(id, session_id, thread_id, comment, state, base_revision_id, agent_message_id, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		itemID, sessionID, th.ID, message, "queued", revisionID, stableID, now, now); err != nil {
		return nil, nil, nil, err
	}
	if _, err := tx.Exec(`INSERT INTO messages(id, thread_id, author, body, queue_item_id, created_at) VALUES(?,?,?,?,?,?)`,
		msgID, th.ID, "user", message, itemID, now); err != nil {
		return nil, nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, nil, err
	}
	msg, err := s.GetMessage(msgID)
	if err != nil {
		return nil, nil, nil, err
	}
	item, err := s.GetQueueItem(itemID)
	if err != nil {
		return nil, nil, nil, err
	}
	return th, msg, item, nil
}

// StableAgentMessageID derives the idempotent agent message id from a queue
// item id.
func StableAgentMessageID(queueItemID string) string {
	base := strings.TrimPrefix(queueItemID, "qi_")
	base = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'f') || (r >= '0' && r <= '9') {
			return r
		}
		return -1
	}, strings.ToLower(base))
	if base == "" {
		base = "0"
	}
	return "msg_trs" + base
}

// GetMessage loads a message by id.
func (s *Store) GetMessage(id string) (*Message, error) {
	row := s.db.QueryRow(`SELECT id, thread_id, author, body, queue_item_id, revision_id, created_at FROM messages WHERE id=?`, id)
	return scanMessage(row)
}

// AddReply atomically adds a user reply message and queues a follow-up. If
// updateAnchor is true, the thread anchor is replaced in the same transaction.
func (s *Store) AddReply(threadID, comment, anchorJSON, revisionID string, updateAnchor bool) (*Message, *QueueItem, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	th, err := getThreadQ(tx, threadID)
	if err != nil {
		return nil, nil, err
	}
	now := nowMs()
	if updateAnchor {
		if _, err := tx.Exec(`UPDATE threads SET anchor_json=?, last_resolved_revision=?, updated_at=? WHERE id=?`, anchorJSON, revisionID, now, threadID); err != nil {
			return nil, nil, err
		}
	}
	itemID := NewID("qi_")
	msgID := NewID("msg_")
	stableID := StableAgentMessageID(itemID)
	if _, err := tx.Exec(`INSERT INTO queue_items(id, session_id, thread_id, comment, state, base_revision_id, agent_message_id, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		itemID, th.SessionID, threadID, comment, "queued", revisionID, stableID, now, now); err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(`INSERT INTO messages(id, thread_id, author, body, queue_item_id, created_at) VALUES(?,?,?,?,?,?)`,
		msgID, threadID, "user", comment, itemID, now); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	msg, err := s.GetMessage(msgID)
	if err != nil {
		return nil, nil, err
	}
	item, err := s.GetQueueItem(itemID)
	if err != nil {
		return nil, nil, err
	}
	return msg, item, nil
}

// UpdateQueueComment edits a queued/needs_attention item's comment and its
// linked user message.
func (s *Store) UpdateQueueComment(itemID, comment string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := nowMs()
	res, err := tx.Exec(`UPDATE queue_items SET comment=?, updated_at=? WHERE id=?`, comment, now, itemID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(`UPDATE messages SET body=? WHERE queue_item_id=? AND author='user'`, comment, itemID); err != nil {
		return err
	}
	return tx.Commit()
}

// TransitionQueueState performs a simple state change, enforcing the one
// active item per session rule through the database index.
func (s *Store) TransitionQueueState(itemID, state string) error {
	if !validState(state) {
		return ErrInvalidState
	}
	now := nowMs()
	var startedAt, completedAt int64
	switch state {
	case "running", "resolving":
		startedAt = now
	case "done":
		completedAt = now
	}
	res, err := s.db.Exec(`UPDATE queue_items SET state=?, updated_at=?, started_at=CASE WHEN ? > 0 THEN ? ELSE started_at END, completed_at=CASE WHEN ? > 0 THEN ? ELSE completed_at END WHERE id=?`,
		state, now, startedAt, startedAt, completedAt, completedAt, itemID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return ErrActiveItem
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func validState(st string) bool {
	switch st {
	case "queued", "resolving", "running", "done", "needs_attention", "failed":
		return true
	}
	return false
}

// StartQueueRun transitions to resolving then running, recording base revision
// and stable agent message id atomically.
func (s *Store) StartQueueRun(itemID, baseRevisionID, agentMessageID string) (*QueueItem, error) {
	return s.StartQueueRunWithHistory(itemID, baseRevisionID, agentMessageID, false, "")
}

// StartQueueRunWithHistory is StartQueueRun plus whether the prompt includes
// restored thread history after a context compaction, and the exact prompt
// sent to the agent.
func (s *Store) StartQueueRunWithHistory(itemID, baseRevisionID, agentMessageID string, historyIncluded bool, agentPrompt string) (*QueueItem, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := nowMs()
	history := 0
	if historyIncluded {
		history = 1
	}
	// First resolving.
	res, err := tx.Exec(`UPDATE queue_items SET state='resolving', updated_at=? WHERE id=? AND state IN ('queued','needs_attention','failed')`, now, itemID)
	if err != nil {
		return nil, mapQueueErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if item, err2 := getQueueQ(tx, itemID); err2 != nil {
			return nil, err2
		} else if item.State == "running" {
			return nil, ErrActiveItem
		} else {
			return nil, ErrInvalidState
		}
	}
	res, err = tx.Exec(`UPDATE queue_items SET state='running', base_revision_id=?, agent_message_id=?, agent_prompt=?, history_included=?, error='', attention_json='', started_at=?, updated_at=? WHERE id=?`,
		baseRevisionID, agentMessageID, agentPrompt, history, now, now, itemID)
	if err != nil {
		return nil, mapQueueErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	item, err := getQueueQ(tx, itemID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return item, nil
}

func mapQueueErr(err error) error {
	if strings.Contains(strings.ToLower(err.Error()), "unique") {
		return ErrActiveItem
	}
	return err
}

// SetQueueAttention parks an item as needs_attention with optional detail.
func (s *Store) SetQueueAttention(itemID, attentionJSON string) error {
	res, err := s.db.Exec(`UPDATE queue_items SET state='needs_attention', attention_json=?, updated_at=? WHERE id=?`, attentionJSON, nowMs(), itemID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetQueueFailed marks an item failed with an error message.
func (s *Store) SetQueueFailed(itemID, errMsg string) error {
	res, err := s.db.Exec(`UPDATE queue_items SET state='failed', error=?, updated_at=? WHERE id=?`, errMsg, nowMs(), itemID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RetryQueueItem resets a parked/failed item to queued, preserving its stable
// agent message id so a resend is idempotent.
func (s *Store) RetryQueueItem(itemID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	item, err := getQueueQ(tx, itemID)
	if err != nil {
		return err
	}
	if item.State != "failed" && item.State != "needs_attention" {
		return ErrInvalidState
	}
	now := nowMs()
	if _, err := tx.Exec(`UPDATE queue_items SET state='queued', error='', attention_json='', base_revision_id='', result_revision_id='', history_included=0, updated_at=?, started_at=0, completed_at=0 WHERE id=?`, now, itemID); err != nil {
		return mapQueueErr(err)
	}
	return tx.Commit()
}

// FinishRun atomically records a completed run: optional revision, agent
// message, thread anchor updates and queue item completion.
func (s *Store) FinishRun(in FinishRunInput) (*Message, *Revision, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	now := nowMs()
	var rev *Revision
	if in.Revision != nil {
		nr := in.Revision
		if nr.Source != "external" && nr.Source != "agent" {
			return nil, nil, ErrInvalidSource
		}
		revID := nr.ID
		if revID == "" {
			revID = NewID("rev_")
		}
		if _, err := tx.Exec(`INSERT INTO revisions(id, session_id, parent_id, content_hash, source, producing_queue_item_id, restored_from_id, summary, created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
			revID, nr.SessionID, nr.ParentID, nr.ContentHash, nr.Source, nr.ProducingQueueItemID, nr.RestoredFromID, nr.Summary, now); err != nil {
			return nil, nil, err
		}
		var created int64
		row := tx.QueryRow(`SELECT id, session_id, parent_id, content_hash, source, producing_queue_item_id, restored_from_id, summary, created_at FROM revisions WHERE id=?`, revID)
		r, err := scanRevision(row)
		if err != nil {
			return nil, nil, err
		}
		_ = created
		rev = r
	}
	var msg *Message
	if strings.TrimSpace(in.AgentBody) != "" || rev != nil {
		revID := ""
		if rev != nil {
			revID = rev.ID
		}
		m, err := addMessageQ(tx, in.ThreadID, "agent", in.AgentBody, in.QueueItemID, revID, now)
		if err != nil {
			return nil, nil, err
		}
		msg = m
	}
	for _, u := range in.AnchorUpdates {
		if _, err := tx.Exec(`UPDATE threads SET anchor_json=?, last_resolved_revision=?, updated_at=? WHERE id=?`, u.AnchorJSON, u.LastResolvedRevision, now, u.ThreadID); err != nil {
			return nil, nil, err
		}
	}
	resultRev := ""
	if rev != nil {
		resultRev = rev.ID
	}
	res, err := tx.Exec(`UPDATE queue_items SET state='done', result_revision_id=?, error='', attention_json='', completed_at=?, updated_at=? WHERE id=?`,
		resultRev, now, now, in.QueueItemID)
	if err != nil {
		return nil, nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return msg, rev, nil
}

// --- Revisions ---

func scanRevision(sc interface{ Scan(...any) error }) (*Revision, error) {
	var r Revision
	var created int64
	if err := sc.Scan(&r.ID, &r.SessionID, &r.ParentID, &r.ContentHash, &r.Source, &r.ProducingQueueItemID, &r.RestoredFromID, &r.Summary, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	r.CreatedAt = fromMs(created)
	return &r, nil
}

const revCols = `id, session_id, parent_id, content_hash, source, producing_queue_item_id, restored_from_id, summary, created_at`

// GetRevision loads a revision.
func (s *Store) GetRevision(id string) (*Revision, error) {
	return scanRevision(s.db.QueryRow(`SELECT `+revCols+` FROM revisions WHERE id=?`, id))
}

// LatestRevision returns the newest revision for a session.
func (s *Store) LatestRevision(sessionID string) (*Revision, error) {
	row := s.db.QueryRow(`SELECT `+revCols+` FROM revisions WHERE session_id=? ORDER BY created_at DESC, rowid DESC LIMIT 1`, sessionID)
	return scanRevision(row)
}

// ListRevisions lists revisions newest first.
func (s *Store) ListRevisions(sessionID string) ([]Revision, error) {
	rows, err := s.db.Query(`SELECT `+revCols+` FROM revisions WHERE session_id=? ORDER BY created_at DESC, rowid DESC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		r, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// RecordRevision atomically inserts a revision (e.g. external edit or restore)
// and updates thread anchors.
func (s *Store) RecordRevision(sessionID, parentID, contentHash, source, producingQueueItemID, restoredFromID, summary string, updates []ThreadAnchorUpdate) (*Revision, error) {
	return s.RecordRevisionWithID(NewID("rev_"), sessionID, parentID, contentHash, source, producingQueueItemID, restoredFromID, summary, updates)
}

// RecordRevisionWithID is RecordRevision with a caller-chosen revision id so
// anchor updates can reference the new revision in the same transaction.
func (s *Store) RecordRevisionWithID(revID, sessionID, parentID, contentHash, source, producingQueueItemID, restoredFromID, summary string, updates []ThreadAnchorUpdate) (*Revision, error) {
	if source != "external" && source != "agent" {
		return nil, ErrInvalidSource
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := nowMs()
	id := revID
	if id == "" {
		id = NewID("rev_")
	}
	if _, err := tx.Exec(`INSERT INTO revisions(id, session_id, parent_id, content_hash, source, producing_queue_item_id, restored_from_id, summary, created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		id, sessionID, parentID, contentHash, source, producingQueueItemID, restoredFromID, summary, now); err != nil {
		return nil, err
	}
	for _, u := range updates {
		if _, err := tx.Exec(`UPDATE threads SET anchor_json=?, last_resolved_revision=?, updated_at=? WHERE id=?`, u.AnchorJSON, u.LastResolvedRevision, now, u.ThreadID); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`UPDATE sessions SET updated_at=? WHERE id=?`, now, sessionID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetRevision(id)
}

// AgentExchange is a completed prompt and reply from a review's current agent.
type AgentExchange struct{ MessageID, Prompt, Reply string }

// RecentAgentExchanges returns recent exchanges newest first, across comments
// and chat. Exclude earlier backends when rebuilding an ephemeral conversation.
func (s *Store) RecentAgentExchanges(sessionID string, limit int) ([]AgentExchange, error) {
	rows, err := s.db.Query(`SELECT q.agent_message_id, q.agent_prompt, m.body
 FROM queue_items q JOIN sessions s ON s.id=q.session_id
 JOIN messages m ON m.queue_item_id=q.id AND m.author='agent'
 WHERE q.session_id=? AND q.state='done' AND q.completed_at>=s.agent_session_created_at
 ORDER BY q.completed_at DESC, q.rowid DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []AgentExchange
	for rows.Next() {
		var e AgentExchange
		if err := rows.Scan(&e.MessageID, &e.Prompt, &e.Reply); err != nil {
			return nil, err
		}
		result = append(result, e)
	}
	return result, rows.Err()
}
