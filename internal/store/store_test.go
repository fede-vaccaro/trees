package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenMigrateAndSnapshots(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Reopen exercises idempotent migrations.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	h1, err := s.PutSnapshot([]byte("hello doc"))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := s.PutSnapshot([]byte("hello doc"))
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 || len(h1) != 64 {
		t.Fatalf("snapshot hashes %q %q", h1, h2)
	}
	if n, _ := s.SnapshotCount(); n != 1 {
		t.Errorf("snapshot dedup count = %d, want 1", n)
	}
	got, err := s.GetSnapshot(h1)
	if err != nil || string(got) != "hello doc" {
		t.Fatalf("get snapshot = %q %v", got, err)
	}
	if _, err := s.GetSnapshot(strings.Repeat("0", 64)); !errors.Is(err, ErrNoSnapshot) {
		t.Errorf("missing snapshot err = %v", err)
	}
}

func TestSessionReposAndTransactions(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sess, err := s.GetOrCreateSession("/repo/doc.md", "/repo", "opencode")
	if err != nil {
		t.Fatal(err)
	}
	same, err := s.GetOrCreateSession("/repo/doc.md", "/repo", "opencode")
	if err != nil || same.ID != sess.ID {
		t.Fatalf("session not reused: %+v %v", same, err)
	}
	if err := s.SetRepos(sess.ID, []Repo{{Path: "/refs/a", Alias: "a"}}); err != nil {
		t.Fatal(err)
	}
	repos, err := s.ListRepos(sess.ID)
	if err != nil || len(repos) != 1 || repos[0].Alias != "a" {
		t.Fatalf("repos = %+v %v", repos, err)
	}
	hash, _ := s.PutSnapshot([]byte("doc v1"))
	rev, err := s.RecordRevision(sess.ID, "", hash, "external", "", "", "initial", nil)
	if err != nil {
		t.Fatal(err)
	}

	th, msg, item, err := s.CreateComment(sess.ID, `{"quote":"x"}`, "fix x", rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if th.Status != "open" || msg.Author != "user" || item.State != "queued" {
		t.Fatalf("created = %+v %+v %+v", th, msg, item)
	}
	if !strings.HasPrefix(item.AgentMessageID, "msg_") {
		t.Errorf("stable message id = %q", item.AgentMessageID)
	}
	// Follow-up in same thread creates another queue item.
	msg2, item2, err := s.AddReply(th.ID, "follow up", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if msg2.ThreadID != th.ID || item2.State != "queued" {
		t.Fatalf("reply = %+v %+v", msg2, item2)
	}

	// Only one active item per session.
	running, err := s.StartQueueRun(item.ID, rev.ID, item.AgentMessageID)
	if err != nil {
		t.Fatal(err)
	}
	if running.State != "running" || running.BaseRevisionID != rev.ID || running.AgentMessageID != item.AgentMessageID {
		t.Fatalf("running item = %+v", running)
	}
	if _, err := s.StartQueueRun(item2.ID, rev.ID, item2.AgentMessageID); !errors.Is(err, ErrActiveItem) {
		t.Fatalf("second active item err = %v, want ErrActiveItem", err)
	}

	// Simulate interrupted run: close and reopen; unfinished item is still running.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(s.DataDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	unfinished, err := s.ListUnfinishedQueueItems(sess.ID)
	if err != nil || len(unfinished) != 2 || unfinished[0].ID != item.ID || unfinished[0].State != "running" {
		t.Fatalf("unfinished after reopen = %+v %v", unfinished, err)
	}

	// Finish item with a new revision and an anchor update atomically.
	h2, _ := s.PutSnapshot([]byte("doc v2"))
	upd := ThreadAnchorUpdate{ThreadID: th.ID, AnchorJSON: `{"quote":"y"}`, LastResolvedRevision: "rev_next"}
	amsg, newRev, err := s.FinishRun(FinishRunInput{
		QueueItemID: item.ID,
		ThreadID:    th.ID,
		AgentBody:   "Done editing",
		Revision: &NewRevision{
			SessionID:            sess.ID,
			ParentID:             rev.ID,
			ContentHash:          h2,
			Source:               "agent",
			ProducingQueueItemID: item.ID,
			Summary:              "changed x to y",
		},
		AnchorUpdates: []ThreadAnchorUpdate{upd},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = newRev
	// FinishRun inserted revision with a generated ID; update anchor revision
	// in test isn't matching, but thread anchor JSON was applied.
	if amsg == nil || amsg.Author != "agent" || amsg.RevisionID == "" {
		t.Fatalf("agent message = %+v", amsg)
	}
	gotItem, _ := s.GetQueueItem(item.ID)
	if gotItem.State != "done" || gotItem.ResultRevisionID == "" {
		t.Fatalf("finished item = %+v", gotItem)
	}
	msgs, _ := s.ListMessages(th.ID)
	if len(msgs) != 3 || msgs[2].Author != "agent" {
		t.Fatalf("messages = %+v", msgs)
	}
	found, _ := s.GetThread(th.ID)
	if found.AnchorJSON != `{"quote":"y"}` || found.LastResolvedRevision != "rev_next" {
		t.Fatalf("thread anchor not updated: %+v", found)
	}

	// Now item2 can run, then fail and retry with the same message id.
	if _, err := s.StartQueueRun(item2.ID, rev.ID, item2.AgentMessageID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetQueueFailed(item2.ID, "boom"); err != nil {
		t.Fatal(err)
	}
	failed, _ := s.GetQueueItem(item2.ID)
	if failed.State != "failed" || failed.AgentMessageID != item2.AgentMessageID || failed.Error != "boom" {
		t.Fatalf("failed item = %+v", failed)
	}
	if err := s.RetryQueueItem(item2.ID); err != nil {
		t.Fatal(err)
	}
	retried, _ := s.GetQueueItem(item2.ID)
	if retried.State != "queued" || retried.AgentMessageID != item2.AgentMessageID || retried.Error != "" {
		t.Fatalf("retried item = %+v", retried)
	}
	// Editing a comment updates the linked user message.
	if err := s.UpdateQueueComment(item.ID, "edited comment"); err != nil {
		t.Fatal(err)
	}
	msgs, _ = s.ListMessages(th.ID)
	if msgs[0].Body != "edited comment" {
		t.Errorf("user message not edited: %+v", msgs[0])
	}
}

func TestAgentSettingsAndHistoryFlag(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sess, err := s.GetOrCreateSession("/repo/doc.md", "/repo", "opencode")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAgentSettings(sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing settings err = %v", err)
	}
	if err := s.SetAgentSettings(sess.ID, "cubbit", "vllm/mimir", "high"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAgentSettings(sess.ID)
	if err != nil || got.ProviderID != "cubbit" || got.ModelID != "vllm/mimir" || got.Variant != "high" {
		t.Fatalf("settings = %+v %v", got, err)
	}
	if err := s.SetAgentSettings(sess.ID, "fake", "model-b", ""); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetAgentSettings(sess.ID)
	if got.ProviderID != "fake" || got.ModelID != "model-b" || got.Variant != "" {
		t.Fatalf("updated settings = %+v", got)
	}

	hash, _ := s.PutSnapshot([]byte("doc"))
	rev, err := s.RecordRevision(sess.ID, "", hash, "external", "", "", "initial", nil)
	if err != nil {
		t.Fatal(err)
	}
	th, _, item, err := s.CreateComment(sess.ID, `{"quote":"x"}`, "fix x", rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	running, err := s.StartQueueRunWithHistory(item.ID, rev.ID, item.AgentMessageID, true, "full prompt")
	if err != nil || !running.HistoryIncluded || running.AgentPrompt != "full prompt" {
		t.Fatalf("running with history = %+v %v", running, err)
	}
	byMsg, err := s.GetQueueItemByAgentMessageID(sess.ID, item.AgentMessageID)
	if err != nil || byMsg.ID != item.ID {
		t.Fatalf("queue item by agent message id = %+v %v", byMsg, err)
	}
	if err := s.SetQueueFailed(item.ID, "boom"); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryQueueItem(item.ID); err != nil {
		t.Fatal(err)
	}
	retried, _ := s.GetQueueItem(item.ID)
	if retried.HistoryIncluded {
		t.Errorf("retry should clear history_included: %+v", retried)
	}
	_ = th
}

func TestSessionHistoryMigrationAndClear(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "trees.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"0001_init.sql", "0002_agent_context.sql", "0003_chat.sql"} {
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
	_, err = db.Exec(`INSERT INTO sessions(id, document_path, primary_root, opencode_session_id, created_at, updated_at) VALUES('ses_old','/repo/doc.md','/repo','ses_oc',1000,1000)`)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`INSERT INTO repos(session_id, path, alias) VALUES('ses_old','/refs/a','a')`)
	_, _ = db.Exec(`INSERT INTO revisions(id, session_id, content_hash, source, created_at) VALUES('rev_1','ses_old','hash1','external',1000)`)
	_, _ = db.Exec(`INSERT INTO threads(id, session_id, status, anchor_json, created_at, updated_at) VALUES('thr_1','ses_old','open','{}',1000,1000)`)
	_, _ = db.Exec(`INSERT INTO messages(id, thread_id, author, body, created_at) VALUES('msg_1','thr_1','user','old comment',1000)`)
	_, _ = db.Exec(`INSERT INTO session_agent_settings(session_id, provider_id, model_id, variant, updated_at) VALUES('ses_old','fake','model-a','high',1000)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old, err := s.GetSession("ses_old")
	if err != nil || !old.ArchivedAt.IsZero() || old.AgentSessionID != "ses_oc" {
		t.Fatalf("migrated session = %+v %v", old, err)
	}
	history, err := s.ListSessionSummariesByDocument("/repo/doc.md")
	if err != nil || len(history) != 1 || !history[0].Active || history[0].CommentCount != 1 {
		t.Fatalf("history after migration = %+v %v", history, err)
	}
	fresh, err := s.ArchiveAndCreateSession("ses_old")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ID == old.ID || fresh.AgentSessionID != "" || !fresh.ArchivedAt.IsZero() {
		t.Fatalf("fresh session = %+v", fresh)
	}
	oldArchived, _ := s.GetSession("ses_old")
	if oldArchived.ArchivedAt.IsZero() {
		t.Error("old session was not archived")
	}
	if repos, _ := s.ListRepos(fresh.ID); len(repos) != 1 || repos[0].Alias != "a" {
		t.Errorf("copied repos = %+v", repos)
	}
	if settings, err := s.GetAgentSettings(fresh.ID); err != nil || settings.ModelID != "model-a" || settings.Variant != "high" {
		t.Errorf("copied settings = %+v %v", settings, err)
	}
	if threads, _ := s.ListThreads("ses_old"); len(threads) != 1 {
		t.Errorf("old threads lost = %+v", threads)
	}
	if threads, _ := s.ListThreads(fresh.ID); len(threads) != 0 {
		t.Errorf("fresh session inherited threads = %+v", threads)
	}
	history, _ = s.ListSessionSummariesByDocument("/repo/doc.md")
	if len(history) != 2 || !history[0].Active || history[0].ID != fresh.ID || history[1].Active || history[1].CommentCount != 1 {
		t.Errorf("history after clear = %+v", history)
	}
	activated, err := s.ActivateSession("ses_old")
	if err != nil || !activated.ArchivedAt.IsZero() || activated.ID != "ses_old" {
		t.Fatalf("activated = %+v %v", activated, err)
	}
	history, _ = s.ListSessionSummariesByDocument("/repo/doc.md")
	if len(history) != 2 || history[0].Active != (history[0].ID == "ses_old") || history[1].Active != (history[1].ID == "ses_old") {
		t.Errorf("history after activate = %+v", history)
	}
}

func TestCommentDraftsPersistAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := s.GetOrCreateSession("/repo/doc.md", "/repo", "opencode")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCommentDraft(sess.ID, 2, 6, "first"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCommentDraft(sess.ID, 2, 6, "updated"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCommentDraft(sess.ID, 10, 14, "second"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCommentDraft(sess.ID, 20, 24, "remove me"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteCommentDraft(sess.ID, 20, 24); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	drafts, err := s.ListCommentDrafts(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 2 || drafts[0].Start != 2 || drafts[0].End != 6 || drafts[0].Text != "updated" || drafts[1].Text != "second" {
		t.Fatalf("drafts after reopen = %+v", drafts)
	}
}
