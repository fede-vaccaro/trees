package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestMigration0005To0006(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "trees.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	names := []string{
		"0001_init.sql", "0002_agent_context.sql", "0003_chat.sql",
		"0004_session_history.sql", "0005_comment_drafts.sql",
	}
	for i, name := range names {
		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(body)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := db.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, i+1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO sessions(id, document_path, primary_root, opencode_session_id, created_at, updated_at) VALUES('ses_old','/repo/doc.md','/repo','ses_oc',1000,1000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO revisions(id, session_id, content_hash, source, created_at) VALUES('rev_1','ses_old','hash1','external',1000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO threads(id, session_id, status, anchor_json, created_at, updated_at) VALUES('thr_1','ses_old','open','{}',1000,1000)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO queue_items(id, session_id, thread_id, comment, state, opencode_message_id, created_at, updated_at) VALUES('qi_old','ses_old','thr_1','old comment','queued','msg_trsold',1000,1000)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sess, err := s.GetSession("ses_old")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Agent != "opencode" {
		t.Errorf("agent = %q, want opencode", sess.Agent)
	}
	if sess.AgentSessionID != "ses_oc" {
		t.Errorf("agent session id = %q, want ses_oc", sess.AgentSessionID)
	}
	if !sess.AgentSessionCreatedAt.IsZero() {
		t.Errorf("agent session created at = %v, want zero", sess.AgentSessionCreatedAt)
	}
	item, err := s.GetQueueItem("qi_old")
	if err != nil {
		t.Fatal(err)
	}
	if item.AgentMessageID != "msg_trsold" {
		t.Errorf("agent message id = %q, want msg_trsold", item.AgentMessageID)
	}
	if item.AgentPrompt != "" {
		t.Errorf("agent prompt = %q, want empty", item.AgentPrompt)
	}
	byMsg, err := s.GetQueueItemByAgentMessageID("ses_old", "msg_trsold")
	if err != nil || byMsg.ID != "qi_old" {
		t.Fatalf("by agent message id = %+v %v", byMsg, err)
	}
}

func TestSetAgentSessionIDCreatedAt(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sess, err := s.GetOrCreateSession("/repo/doc.md", "/repo", "pi")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Agent != "pi" {
		t.Errorf("agent = %q", sess.Agent)
	}
	if err := s.SetAgentSessionID(sess.ID, "agent-1"); err != nil {
		t.Fatal(err)
	}
	first, _ := s.GetSession(sess.ID)
	if first.AgentSessionID != "agent-1" || first.AgentSessionCreatedAt.IsZero() {
		t.Fatalf("after first set = %+v", first)
	}
	time.Sleep(15 * time.Millisecond)
	// Reusing the same id keeps created-at.
	if err := s.SetAgentSessionID(sess.ID, "agent-1"); err != nil {
		t.Fatal(err)
	}
	second, _ := s.GetSession(sess.ID)
	if !second.AgentSessionCreatedAt.Equal(first.AgentSessionCreatedAt) {
		t.Errorf("created-at changed on same id: %v -> %v", first.AgentSessionCreatedAt, second.AgentSessionCreatedAt)
	}
	time.Sleep(15 * time.Millisecond)
	// A new id advances created-at.
	if err := s.SetAgentSessionID(sess.ID, "agent-2"); err != nil {
		t.Fatal(err)
	}
	third, _ := s.GetSession(sess.ID)
	if third.AgentSessionID != "agent-2" || !third.AgentSessionCreatedAt.After(first.AgentSessionCreatedAt) {
		t.Errorf("created-at did not advance: %v -> %v", first.AgentSessionCreatedAt, third.AgentSessionCreatedAt)
	}
}

func TestSetSessionAgentClearsSessionAndSettings(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sess, err := s.GetOrCreateSession("/repo/doc.md", "/repo", "pi")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetAgentSessionID(sess.ID, "pi-session"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAgentSettings(sess.ID, "fake", "model-a", "high"); err != nil {
		t.Fatal(err)
	}
	hash, _ := s.PutSnapshot([]byte("doc"))
	rev, err := s.RecordRevision(sess.ID, "", hash, "external", "", "", "initial", nil)
	if err != nil {
		t.Fatal(err)
	}
	th, _, _, err := s.CreateComment(sess.ID, `{"quote":"x"}`, "fix x", rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionAgent(sess.ID, "claude"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetSession(sess.ID)
	if got.Agent != "claude" || got.AgentSessionID != "" || !got.AgentSessionCreatedAt.IsZero() {
		t.Errorf("session after switch = %+v", got)
	}
	if _, err := s.GetAgentSettings(sess.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("settings should be deleted, err = %v", err)
	}
	if threads, _ := s.ListThreads(sess.ID); len(threads) != 1 || threads[0].ID != th.ID {
		t.Errorf("threads should remain: %+v", threads)
	}
	if revs, _ := s.ListRevisions(sess.ID); len(revs) != 1 {
		t.Errorf("revisions should remain: %+v", revs)
	}
	if err := s.SetSessionAgent("ses_missing", "pi"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing session err = %v", err)
	}
}
