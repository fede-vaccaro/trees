package store

import (
	"errors"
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
	sess, err := s.GetOrCreateSession("/repo/doc.md", "/repo")
	if err != nil {
		t.Fatal(err)
	}
	same, err := s.GetOrCreateSession("/repo/doc.md", "/repo")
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
	if !strings.HasPrefix(item.OpenCodeMessageID, "msg_") {
		t.Errorf("stable message id = %q", item.OpenCodeMessageID)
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
	running, err := s.StartQueueRun(item.ID, rev.ID, item.OpenCodeMessageID)
	if err != nil {
		t.Fatal(err)
	}
	if running.State != "running" || running.BaseRevisionID != rev.ID || running.OpenCodeMessageID != item.OpenCodeMessageID {
		t.Fatalf("running item = %+v", running)
	}
	if _, err := s.StartQueueRun(item2.ID, rev.ID, item2.OpenCodeMessageID); !errors.Is(err, ErrActiveItem) {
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
	if _, err := s.StartQueueRun(item2.ID, rev.ID, item2.OpenCodeMessageID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetQueueFailed(item2.ID, "boom"); err != nil {
		t.Fatal(err)
	}
	failed, _ := s.GetQueueItem(item2.ID)
	if failed.State != "failed" || failed.OpenCodeMessageID != item2.OpenCodeMessageID || failed.Error != "boom" {
		t.Fatalf("failed item = %+v", failed)
	}
	if err := s.RetryQueueItem(item2.ID); err != nil {
		t.Fatal(err)
	}
	retried, _ := s.GetQueueItem(item2.ID)
	if retried.State != "queued" || retried.OpenCodeMessageID != item2.OpenCodeMessageID || retried.Error != "" {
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
	sess, err := s.GetOrCreateSession("/repo/doc.md", "/repo")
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
	running, err := s.StartQueueRunWithHistory(item.ID, rev.ID, item.OpenCodeMessageID, true)
	if err != nil || !running.HistoryIncluded {
		t.Fatalf("running with history = %+v %v", running, err)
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
