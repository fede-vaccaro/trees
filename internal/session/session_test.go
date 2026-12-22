package session

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"trees/internal/anchor"
	"trees/internal/store"
)

func TestBuildPromptShape(t *testing.T) {
	a := anchor.Anchor{
		Quote:  "the id is the first letter of the name",
		Prefix: "\n\nTo store the user in the database, ",
		Suffix: " from the user credentials.",
	}
	got := BuildPrompt("/abs/path/to/doc.md", a, "Use the full name instead.")
	want := "Document: /abs/path/to/doc.md\n" +
		"Highlighted: the id is the first letter of the name\n" +
		"Context: [...] To store the user in the database, the id is the first letter of the name from the user credentials. [...]\n" +
		"Comment: Use the full name instead.\n\n" +
		"Reply in this session. Edit the document only if the comment calls for a change."
	if got != want {
		t.Errorf("prompt mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestBuildChatPromptShape(t *testing.T) {
	got := BuildChatPrompt("/abs/doc.md", "What changed?")
	want := "Document: /abs/doc.md\n" +
		"Chat message: What changed?\n\n" +
		"Reply in this session. Edit the document only if the chat message calls for a change."
	if got != want {
		t.Errorf("chat prompt mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

type testEnv struct {
	mgr     *Manager
	st      *store.Store
	fb      *fakeBackend
	sess    *store.Session
	docPath string
	repoDir string
	dataDir string
	ctx     context.Context

	noticeMu  sync.Mutex
	notices   []Notice
	closeOnce sync.Once
}

func startEnvAt(t *testing.T, dataDir, repoDir, docPath string, fb *fakeBackend) *testEnv {
	t.Helper()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	env := &testEnv{st: st, fb: fb, docPath: docPath, repoDir: repoDir, dataDir: dataDir, ctx: context.Background()}
	mgr := NewManager(Options{
		Store:           st,
		Backend:         fb,
		PollInterval:    10 * time.Millisecond,
		RunPollInterval: 5 * time.Millisecond,
		OnEvent: func(n Notice) {
			env.noticeMu.Lock()
			env.notices = append(env.notices, n)
			env.noticeMu.Unlock()
		},
	})
	env.mgr = mgr
	if err := mgr.Start(env.ctx); err != nil {
		t.Fatal(err)
	}
	sess, err := mgr.OpenSession(env.ctx, docPath, repoDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	env.sess = sess
	t.Cleanup(func() { env.Close() })
	return env
}

func newEnv(t *testing.T, content string) *testEnv {
	t.Helper()
	dataDir := t.TempDir()
	repoDir := t.TempDir()
	docPath := filepath.Join(repoDir, "doc.md")
	if err := os.WriteFile(docPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return startEnvAt(t, dataDir, repoDir, docPath, newFakeBackend())
}

func (e *testEnv) Close() {
	e.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = e.mgr.Close(ctx)
		_ = e.st.Close()
	})
}

func (e *testEnv) selection(t *testing.T, content, sub string) Selection {
	t.Helper()
	i := bytes.Index([]byte(content), []byte(sub))
	if i < 0 {
		t.Fatalf("substring %q not found", sub)
	}
	return Selection{Start: i, End: i + len(sub)}
}

func (e *testEnv) thread(t *testing.T, id string) *ThreadView {
	t.Helper()
	tv, err := e.mgr.ThreadView(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return tv
}

func (e *testEnv) queueState(itemID string) store.QueueItem {
	it, _ := e.st.GetQueueItem(itemID)
	if it == nil {
		return store.QueueItem{}
	}
	return *it
}

func (e *testEnv) ocSessionID() string {
	s, _ := e.st.GetSession(e.sess.ID)
	if s == nil {
		return ""
	}
	return s.OpenCodeSessionID
}

func TestQueueOrderFollowUpsOneSession(t *testing.T) {
	content := "# Doc\n\nFirst alpha target one.\n\nSecond beta target two.\n\nThird gamma target three.\n"
	env := newEnv(t, content)
	sel1 := env.selection(t, content, "alpha target")
	sel2 := env.selection(t, content, "beta target")
	sel3 := env.selection(t, content, "gamma target")

	th1, err := env.mgr.CreateComment(env.ctx, env.sess.ID, sel1, "Comment one")
	if err != nil {
		t.Fatal(err)
	}
	th2, _ := env.mgr.CreateComment(env.ctx, env.sess.ID, sel2, "Comment two")
	th3, _ := env.mgr.CreateComment(env.ctx, env.sess.ID, sel3, "Comment three")
	item1, item2, item3 := th1.QueueItems[0], th2.QueueItems[0], th3.QueueItems[0]

	waitFor(t, 2*time.Second, "first submit", func() bool { return env.fb.submitCount() == 1 })
	ocID := env.fb.submittedCopy()[0].OCSessionID
	if ocID == "" {
		t.Fatal("no OpenCode session id")
	}
	if got := env.ocSessionID(); got != ocID {
		t.Errorf("stored oc session %q != %q", got, ocID)
	}
	// Only the first item is active; the others stay queued.
	if got := env.queueState(item1.ID).State; got != "running" {
		t.Errorf("item1 state = %s", got)
	}
	if got := env.queueState(item2.ID).State; got != "queued" {
		t.Errorf("item2 state = %s", got)
	}
	if got := env.queueState(item3.ID).State; got != "queued" {
		t.Errorf("item3 state = %s", got)
	}
	p1 := env.fb.submittedCopy()[0]
	if !strings.Contains(p1.Prompt, "Document: "+env.docPath) ||
		!strings.Contains(p1.Prompt, "Highlighted: alpha target") ||
		!strings.Contains(p1.Prompt, "Comment: Comment one") {
		t.Errorf("prompt1 = %s", p1.Prompt)
	}
	env.fb.complete(ocID, item1.OpenCodeMessageID, "Answer one", nil)
	waitFor(t, 2*time.Second, "item1 done", func() bool { return env.queueState(item1.ID).State == "done" })
	tv1 := env.thread(t, th1.ID)
	if len(tv1.Messages) != 2 || tv1.Messages[1].Author != "agent" || tv1.Messages[1].Body != "Answer one" {
		t.Fatalf("thread1 messages = %+v", tv1.Messages)
	}

	waitFor(t, 2*time.Second, "second submit", func() bool { return env.fb.submitCount() == 2 })
	subs := env.fb.submittedCopy()
	if !strings.Contains(subs[1].Prompt, "Comment: Comment two") || subs[1].OCSessionID != ocID {
		t.Errorf("prompt2 = %+v", subs[1])
	}
	env.fb.complete(ocID, item2.OpenCodeMessageID, "Answer two", nil)
	waitFor(t, 2*time.Second, "item2 done", func() bool { return env.queueState(item2.ID).State == "done" })
	waitFor(t, 2*time.Second, "third submit", func() bool { return env.fb.submitCount() == 3 })
	env.fb.complete(ocID, item3.OpenCodeMessageID, "Answer three", nil)
	waitFor(t, 2*time.Second, "item3 done", func() bool { return env.queueState(item3.ID).State == "done" })

	// Follow-up in thread 1 continues the same OpenCode session.
	follow, err := env.mgr.Reply(env.ctx, th1.ID, "Please expand.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(follow.QueueItems) != 2 {
		t.Fatalf("follow-up queue items = %+v", follow.QueueItems)
	}
	waitFor(t, 2*time.Second, "fourth submit", func() bool { return env.fb.submitCount() == 4 })
	subs = env.fb.submittedCopy()
	if subs[3].OCSessionID != ocID || !strings.Contains(subs[3].Prompt, "Comment: Please expand.") ||
		!strings.Contains(subs[3].Prompt, "Highlighted: alpha target") {
		t.Errorf("follow-up prompt = %+v", subs[3])
	}
	env.fb.complete(ocID, subs[3].MessageID, "Expanded answer", nil)
	waitFor(t, 2*time.Second, "follow-up done", func() bool {
		tv := env.thread(t, th1.ID)
		return len(tv.QueueItems) == 2 && tv.QueueItems[1].State == "done"
	})
	tv1 = env.thread(t, th1.ID)
	if len(tv1.Messages) != 4 || tv1.Messages[3].Body != "Expanded answer" {
		t.Errorf("thread1 messages after follow-up = %+v", tv1.Messages)
	}
}

// helpers to get the stable OpenCode message id from a QueueItemView.
// (Store.QueueItem.OpenCodeMessageID is embedded in QueueItemView.)

func TestStaleAnchorParksAndBlocksQueue(t *testing.T) {
	content := "# Doc\n\nAlpha passage stays.\n\nBeta passage will be deleted.\n\nGamma passage replacement.\n"
	env := newEnv(t, content)
	gate := make(chan struct{})
	var mu sync.Mutex
	first := true
	env.fb.OnEnsure = func(ctx context.Context, sid string) error {
		mu.Lock()
		f := first
		first = false
		mu.Unlock()
		if f {
			select {
			case <-gate:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	th1, err := env.mgr.CreateComment(env.ctx, env.sess.ID, env.selection(t, content, "Alpha passage"), "First")
	if err != nil {
		t.Fatal(err)
	}
	// Wait until the worker is blocked in EnsureSession for item 1.
	waitFor(t, time.Second, "ensure blocked", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return !first
	})
	th2, err := env.mgr.CreateComment(env.ctx, env.sess.ID, env.selection(t, content, "Beta passage will be deleted"), "Second")
	if err != nil {
		t.Fatal(err)
	}
	item2 := th2.QueueItems[0]
	// External edit deletes the second passage before item 2 is dispatched.
	edited := strings.Replace(content, "Beta passage will be deleted.", "Completely unrelated new text.", 1)
	if err := os.WriteFile(env.docPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := env.mgr.SyncExternalNow(env.ctx, env.sess.ID); err != nil {
		t.Fatal(err)
	}
	close(gate)
	waitFor(t, 2*time.Second, "first submitted", func() bool { return env.fb.submitCount() == 1 })
	ocID := env.fb.submittedCopy()[0].OCSessionID
	env.fb.complete(ocID, env.fb.submittedCopy()[0].MessageID, "First answer", nil)
	waitFor(t, 2*time.Second, "item1 done", func() bool { return env.queueState(th1.QueueItems[0].ID).State == "done" })
	// Item 2 cannot identify its highlight and is parked; it is not sent.
	waitFor(t, 2*time.Second, "item2 needs_attention", func() bool { return env.queueState(item2.ID).State == "needs_attention" })
	att := env.thread(t, th2.ID).QueueItems[0].Attention
	if att == nil || att.Kind != "anchor" {
		t.Fatalf("attention = %+v", att)
	}
	if env.fb.submitCount() != 1 {
		t.Fatalf("stale item was sent: %+v", env.fb.submittedCopy())
	}
	// A later comment stays queued while the worker is parked.
	th3, err := env.mgr.CreateComment(env.ctx, env.sess.ID, env.selection(t, edited, "Gamma passage"), "Third")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if env.fb.submitCount() != 1 {
		t.Fatalf("later item bypassed parked item: %+v", env.fb.submittedCopy())
	}
	if got := env.queueState(th3.QueueItems[0].ID).State; got != "queued" {
		t.Errorf("third state = %s, want queued", got)
	}
	// Edit the comment, re-anchor, and retry.
	if err := env.mgr.EditQueueComment(env.ctx, item2.ID, "Second edited"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.mgr.ReanchorThread(env.ctx, th2.ID, env.selection(t, edited, "unrelated new text")); err != nil {
		t.Fatal(err)
	}
	if err := env.mgr.RetryQueueItem(env.ctx, item2.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "second submitted", func() bool { return env.fb.submitCount() == 2 })
	subs := env.fb.submittedCopy()
	if !strings.Contains(subs[1].Prompt, "Comment: Second edited") || !strings.Contains(subs[1].Prompt, "Highlighted: unrelated new text") {
		t.Errorf("retried prompt = %s", subs[1].Prompt)
	}
	env.fb.complete(ocID, subs[1].MessageID, "Second answer", nil)
	waitFor(t, 2*time.Second, "item2 done", func() bool { return env.queueState(item2.ID).State == "done" })
	waitFor(t, 2*time.Second, "third submitted", func() bool { return env.fb.submitCount() == 3 })
	env.fb.complete(ocID, env.fb.submittedCopy()[2].MessageID, "Third answer", nil)
	waitFor(t, 2*time.Second, "third done", func() bool { return env.queueState(th3.QueueItems[0].ID).State == "done" })
}

func TestAgentEditRevisionsReanchorAndRestore(t *testing.T) {
	content := "# Doc\n\n## Usage\n\nTo store the user in the database, the id is the first letter of the name from the user credentials.\n\nKeep this sentence unchanged.\n\nRemove this line.\n"
	env := newEnv(t, content)
	sel1 := env.selection(t, content, "the id is the first letter of the name")
	sel2 := env.selection(t, content, "from the user credentials.")
	sel3 := env.selection(t, content, "Remove this line.")
	th1, err := env.mgr.CreateComment(env.ctx, env.sess.ID, sel1, "Use full name")
	if err != nil {
		t.Fatal(err)
	}
	th2, _ := env.mgr.CreateComment(env.ctx, env.sess.ID, sel2, "Keep context")
	th3, _ := env.mgr.CreateComment(env.ctx, env.sess.ID, sel3, "Delete?")
	item1, item2, item3 := th1.QueueItems[0], th2.QueueItems[0], th3.QueueItems[0]

	revs0, _ := env.mgr.ListRevisions(env.ctx, env.sess.ID)
	if len(revs0) != 1 {
		t.Fatalf("initial revisions = %d", len(revs0))
	}
	initialRev := revs0[0]

	waitFor(t, 2*time.Second, "first submit", func() bool { return env.fb.submitCount() == 1 })
	ocID := env.fb.submittedCopy()[0].OCSessionID
	msg1 := env.fb.submittedCopy()[0].MessageID
	env.fb.complete(ocID, msg1, "Renamed the id.", func() error {
		data, err := os.ReadFile(env.docPath)
		if err != nil {
			return err
		}
		s := strings.Replace(string(data), "the id is the first letter of the name", "the identifier is user.name", 1)
		s = strings.Replace(s, "Remove this line.\n", "", 1)
		return os.WriteFile(env.docPath, []byte(s), 0o644)
	})
	waitFor(t, 2*time.Second, "item1 done", func() bool { return env.queueState(item1.ID).State == "done" })

	revs, _ := env.mgr.ListRevisions(env.ctx, env.sess.ID)
	if len(revs) != 2 {
		t.Fatalf("revisions after edit = %+v", revs)
	}
	newRev := revs[0]
	if newRev.Source != "agent" || newRev.ProducingQueueItemID != item1.ID || newRev.ParentID != initialRev.ID {
		t.Errorf("agent revision = %+v", newRev)
	}
	item1After := env.queueState(item1.ID)
	if item1After.ResultRevisionID != newRev.ID {
		t.Errorf("item result revision = %q, want %q", item1After.ResultRevisionID, newRev.ID)
	}
	tv1 := env.thread(t, th1.ID)
	if len(tv1.Messages) < 2 || tv1.Messages[1].Author != "agent" || tv1.Messages[1].Body != "Renamed the id." || tv1.Messages[1].RevisionID != newRev.ID {
		t.Errorf("agent message = %+v", tv1.Messages)
	}
	if !strings.Contains(tv1.Anchor.Quote, "identifier") || tv1.Anchor.Unanchored {
		t.Errorf("producing thread anchor = %+v", tv1.Anchor)
	}
	if tv1.Anchor.Revision != newRev.ID || tv1.LastResolvedRevision != newRev.ID {
		t.Errorf("producing thread resolution revision = %q / %q", tv1.Anchor.Revision, tv1.LastResolvedRevision)
	}
	// Unchanged passage moves with the edit.
	tv2 := env.thread(t, th2.ID)
	if tv2.Anchor.Quote != "from the user credentials." || tv2.Anchor.Unanchored {
		t.Errorf("unchanged thread anchor = %+v", tv2.Anchor)
	}
	// Deleted passage is unanchored until restored.
	tv3 := env.thread(t, th3.ID)
	if !tv3.Anchor.Unanchored || tv3.Anchor.Quote != "Remove this line." {
		t.Errorf("deleted thread anchor = %+v", tv3.Anchor)
	}

	// The later queued comment sees the edited document in its prompt.
	waitFor(t, 2*time.Second, "second submit", func() bool { return env.fb.submitCount() == 2 })
	subs := env.fb.submittedCopy()
	if !strings.Contains(subs[1].Prompt, "identifier") || !strings.Contains(subs[1].Prompt, "Highlighted: from the user credentials.") {
		t.Errorf("second prompt did not see edit:\n%s", subs[1].Prompt)
	}
	waitFor(t, 2*time.Second, "item2 running", func() bool { return env.queueState(item2.ID).State == "running" })
	if got := env.queueState(item2.ID).BaseRevisionID; got != newRev.ID {
		t.Errorf("item2 base revision = %q, want %q", got, newRev.ID)
	}
	env.fb.complete(ocID, subs[1].MessageID, "Context kept.", nil)
	waitFor(t, 2*time.Second, "item2 done", func() bool { return env.queueState(item2.ID).State == "done" })
	// Item 3 is anchored against deleted text and parks.
	waitFor(t, 2*time.Second, "item3 parked", func() bool { return env.queueState(item3.ID).State == "needs_attention" })
	if env.fb.submitCount() != 2 {
		t.Errorf("deleted-text item was sent")
	}

	// Diff detail for the revision.
	detail, err := env.mgr.RevisionDetail(env.ctx, env.sess.ID, newRev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail.Content, "user.name") {
		t.Errorf("revision content = %q", detail.Content)
	}
	sawAdd, sawRemove := false, false
	for _, l := range detail.Diff {
		if l.Kind == "add" && strings.Contains(l.Text, "user.name") {
			sawAdd = true
		}
		if l.Kind == "remove" && strings.Contains(l.Text, "first letter") {
			sawRemove = true
		}
	}
	if !sawAdd || !sawRemove {
		t.Errorf("diff = %+v", detail.Diff)
	}

	// Restore the initial revision: writes old contents as a new revision,
	// re-anchors threads and leaves the OpenCode session alone.
	restored, err := env.mgr.RestoreRevision(env.ctx, env.sess.ID, initialRev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.ID == initialRev.ID || restored.RestoredFromID != initialRev.ID || restored.Source != "external" {
		t.Errorf("restore revision = %+v", restored)
	}
	disk, _ := os.ReadFile(env.docPath)
	if string(disk) != content {
		t.Errorf("restored file differs:\n%s", disk)
	}
	if got := env.ocSessionID(); got != ocID {
		t.Errorf("OpenCode session changed on restore: %q -> %q", ocID, got)
	}
	tv1 = env.thread(t, th1.ID)
	tv3 = env.thread(t, th3.ID)
	if tv1.Anchor.Quote != "the id is the first letter of the name" || tv1.Anchor.Unanchored {
		t.Errorf("thread1 after restore = %+v", tv1.Anchor)
	}
	if tv3.Anchor.Quote != "Remove this line." || tv3.Anchor.Unanchored || tv3.Anchor.Revision != restored.ID {
		t.Errorf("thread3 after restore = %+v", tv3.Anchor)
	}
	// Retry the parked item; it now runs against the restored document.
	if err := env.mgr.RetryQueueItem(env.ctx, item3.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "third submit", func() bool { return env.fb.submitCount() == 3 })
	subs = env.fb.submittedCopy()
	if !strings.Contains(subs[2].Prompt, "Highlighted: Remove this line.") || subs[2].OCSessionID != ocID {
		t.Errorf("post-restore prompt = %s", subs[2].Prompt)
	}
	env.fb.complete(ocID, subs[2].MessageID, "Done.", nil)
	waitFor(t, 2*time.Second, "item3 done", func() bool { return env.queueState(item3.ID).State == "done" })
}

func TestExternalEditCommentsSurviveRestart(t *testing.T) {
	content := "Hello target world.\n"
	env := newEnv(t, content)
	th, err := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 6, End: 12}, "About target")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "submit", func() bool { return env.fb.submitCount() == 1 })
	ocID := env.fb.submittedCopy()[0].OCSessionID
	env.fb.complete(ocID, env.fb.submittedCopy()[0].MessageID, "Reply", nil)
	waitFor(t, 2*time.Second, "done", func() bool { return env.queueState(th.QueueItems[0].ID).State == "done" })

	// External edit inserts text before the quote.
	edited := "Hello big target world.\n"
	if err := os.WriteFile(env.docPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := env.mgr.SyncExternalNow(env.ctx, env.sess.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Second, "external revision", func() bool {
		revs, _ := env.mgr.ListRevisions(env.ctx, env.sess.ID)
		return len(revs) == 2
	})
	tv := env.thread(t, th.ID)
	if tv.Anchor.Quote != "target" || tv.Anchor.Unanchored || tv.Anchor.Start != bytes.Index([]byte(edited), []byte("target")) {
		t.Errorf("anchor after external edit = %+v", tv.Anchor)
	}
	if len(tv.Messages) != 2 {
		t.Errorf("messages = %+v", tv.Messages)
	}
	revs, _ := env.mgr.ListRevisions(env.ctx, env.sess.ID)
	if len(revs) != 2 || revs[0].Source != "external" {
		t.Errorf("revisions = %+v", revs)
	}

	// Close and reopen the application: same session and comments return.
	sessID := env.sess.ID
	env.Close()
	fb2 := newFakeBackend()
	env2 := startEnvAt(t, env.dataDir, env.repoDir, env.docPath, fb2)

	// Reopening another document starts a different session.
	otherPath := filepath.Join(env.repoDir, "other.md")
	_ = os.WriteFile(otherPath, []byte("Other.\n"), 0o644)
	other, err := env2.mgr.OpenSession(env2.ctx, otherPath, env.repoDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if other.ID == sessID {
		t.Error("different document reused session")
	}

	reopened, err := env2.mgr.OpenSession(env2.ctx, env.docPath, env.repoDir, nil)
	if err != nil || reopened.ID != sessID {
		t.Fatalf("reopened = %+v %v", reopened, err)
	}
	threads, err := env2.mgr.ListThreads(env2.ctx, sessID)
	if err != nil || len(threads) != 1 || threads[0].ID != th.ID {
		t.Fatalf("threads after restart = %+v %v", threads, err)
	}
	if threads[0].Anchor.Quote != "target" || len(threads[0].Messages) != 2 {
		t.Errorf("thread after restart = %+v", threads[0])
	}
	view, err := env2.mgr.ViewDocument(env2.ctx, sessID)
	if err != nil || !strings.Contains(view.HTML, "big") || len(view.Map.Leaves) == 0 {
		t.Errorf("document view after restart: %+v %v", view, err)
	}
}

func TestRestartReconciliation(t *testing.T) {
	content := "Hello target world.\n"
	// Run completes while the application is down.
	t.Run("completed while down", func(t *testing.T) {
		env := newEnv(t, content)
		th, _ := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 6, End: 12}, "Question")
		item := th.QueueItems[0].ID
		waitFor(t, 2*time.Second, "submit", func() bool { return env.fb.submitCount() == 1 })
		sub := env.fb.submittedCopy()[0]
		env.Close()
		env.fb.complete(sub.OCSessionID, sub.MessageID, "Late answer", nil)
		// Reopen the same DB with the same backend.
		fb := env.fb
		env2 := startEnvAt(t, env.dataDir, env.repoDir, env.docPath, fb)
		waitFor(t, 2*time.Second, "reconciled done", func() bool {
			it, _ := env2.st.GetQueueItem(item)
			return it != nil && it.State == "done"
		})
		if fb.submitCount() != 1 {
			t.Errorf("reconcile resent prompt; submits = %d", fb.submitCount())
		}
		tv := env2.thread(t, th.ID)
		if len(tv.Messages) != 2 || tv.Messages[1].Body != "Late answer" {
			t.Errorf("messages = %+v", tv.Messages)
		}
	})

	// Still running on restart: resume following without resending.
	t.Run("still running resumes", func(t *testing.T) {
		env := newEnv(t, content)
		th, _ := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 6, End: 12}, "Question")
		item := th.QueueItems[0].ID
		waitFor(t, 2*time.Second, "submit", func() bool { return env.fb.submitCount() == 1 })
		sub := env.fb.submittedCopy()[0]
		env.Close()
		fb := env.fb
		env2 := startEnvAt(t, env.dataDir, env.repoDir, env.docPath, fb)
		time.Sleep(60 * time.Millisecond)
		it, _ := env2.st.GetQueueItem(item)
		if it.State != "running" || fb.submitCount() != 1 {
			t.Fatalf("item state=%s submits=%d", it.State, fb.submitCount())
		}
		fb.complete(sub.OCSessionID, sub.MessageID, "Resumed answer", nil)
		waitFor(t, 2*time.Second, "resumed done", func() bool {
			it, _ := env2.st.GetQueueItem(item)
			return it != nil && it.State == "done"
		})
		tv := env2.thread(t, th.ID)
		if len(tv.Messages) != 2 || tv.Messages[1].Body != "Resumed answer" {
			t.Errorf("messages = %+v", tv.Messages)
		}
	})

	// Server no longer has the run: failed, retry resends the same stable id.
	t.Run("missing on server fails and retries idempotently", func(t *testing.T) {
		env := newEnv(t, content)
		th, _ := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 6, End: 12}, "Question")
		item := th.QueueItems[0].ID
		waitFor(t, 2*time.Second, "submit", func() bool { return env.fb.submitCount() == 1 })
		sub := env.fb.submittedCopy()[0]
		env.Close()
		fb := env.fb
		fb.forget(sub.OCSessionID, sub.MessageID)
		env2 := startEnvAt(t, env.dataDir, env.repoDir, env.docPath, fb)
		waitFor(t, 2*time.Second, "failed", func() bool {
			it, _ := env2.st.GetQueueItem(item)
			return it != nil && it.State == "failed"
		})
		failed, _ := env2.st.GetQueueItem(item)
		if failed.Error == "" || failed.OpenCodeMessageID != sub.MessageID {
			t.Errorf("failed item = %+v", failed)
		}
		if err := env2.mgr.RetryQueueItem(env2.ctx, item); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 2*time.Second, "retry submitted", func() bool { return fb.submitCount() == 2 })
		subs := fb.submittedCopy()
		if subs[1].MessageID != sub.MessageID || subs[1].Prompt != subs[0].Prompt {
			t.Errorf("retry used different stable id or prompt: %+v vs %+v", subs[1], subs[0])
		}
		fb.complete(sub.OCSessionID, sub.MessageID, "Retried answer", nil)
		waitFor(t, 2*time.Second, "retry done", func() bool {
			it, _ := env2.st.GetQueueItem(item)
			return it != nil && it.State == "done"
		})
	})
}

func TestChatSharesSessionAndQueuesWithComments(t *testing.T) {
	content := "# Doc\n\nHello target world.\n"
	env := newEnv(t, content)
	th, err := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 6, End: 12}, "What does target mean?")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "comment submit", func() bool { return env.fb.submitCount() == 1 })
	commentSub := env.fb.submittedCopy()[0]

	chat, err := env.mgr.CreateChatMessage(env.ctx, env.sess.ID, "And what did you answer?")
	if err != nil {
		t.Fatal(err)
	}
	if len(chat.Messages) != 1 || chat.Messages[0].Author != "user" {
		t.Fatalf("chat view after create = %+v", chat)
	}
	time.Sleep(40 * time.Millisecond)
	if env.fb.submitCount() != 1 {
		t.Fatal("chat ran while a comment was still running")
	}
	threads, err := env.mgr.ListThreads(env.ctx, env.sess.ID)
	if err != nil || len(threads) != 1 {
		t.Fatalf("comment threads = %+v %v", threads, err)
	}

	env.fb.complete(commentSub.OCSessionID, commentSub.MessageID, "Target is the word.", nil)
	waitFor(t, 2*time.Second, "comment done", func() bool { return env.queueState(th.QueueItems[0].ID).State == "done" })
	waitFor(t, 2*time.Second, "chat submit", func() bool { return env.fb.submitCount() == 2 })
	chatSub := env.fb.submittedCopy()[1]
	if chatSub.OCSessionID != commentSub.OCSessionID {
		t.Errorf("chat used OpenCode session %q, want shared %q", chatSub.OCSessionID, commentSub.OCSessionID)
	}
	if !strings.Contains(chatSub.Prompt, "Chat message: And what did you answer?") || !strings.Contains(chatSub.Prompt, "Document: "+env.docPath) {
		t.Errorf("chat prompt = %q", chatSub.Prompt)
	}
	chatItem := chat.QueueItems[0].ID
	env.fb.complete(chatSub.OCSessionID, chatSub.MessageID, "I said target is the word.", nil)
	waitFor(t, 2*time.Second, "chat done", func() bool { return env.queueState(chatItem).State == "done" })
	view, err := env.mgr.ChatThread(env.ctx, env.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Messages) != 2 || view.Messages[1].Author != "agent" || view.Messages[1].Body != "I said target is the word." {
		t.Errorf("chat messages = %+v", view.Messages)
	}
}

func TestPermissionParkAndResume(t *testing.T) {
	content := "Hello target world.\n"
	env := newEnv(t, content)
	th1, _ := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 6, End: 12}, "One")
	th2, _ := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 13, End: 18}, "Two")
	item1, item2 := th1.QueueItems[0].ID, th2.QueueItems[0].ID
	waitFor(t, 2*time.Second, "submit1", func() bool { return env.fb.submitCount() == 1 })
	sub := env.fb.submittedCopy()[0]
	env.fb.setPerms(sub.OCSessionID, []PermissionRequest{{ID: "per_1", SessionID: sub.OCSessionID, Action: "edit", Resources: []string{"doc.md"}, Message: "Run edit?"}})
	waitFor(t, 2*time.Second, "parked permission", func() bool { return env.queueState(item1).State == "needs_attention" })
	tv := env.thread(t, th1.ID)
	att := tv.QueueItems[0].Attention
	if att == nil || att.Kind != "permission" || len(att.Permissions) != 1 || att.Permissions[0].Action != "edit" {
		t.Fatalf("attention = %+v", att)
	}
	if _, err := os.Stat(env.docPath); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if env.fb.submitCount() != 1 {
		t.Fatal("second item ran while permission parked")
	}
	replied := make(chan bool, 2)
	env.fb.OnReply = func(ocSessionID, requestID string, allow bool) { replied <- allow }
	if err := env.mgr.RetryQueueItem(env.ctx, item1); err != ErrNeedsPermission {
		t.Errorf("RetryQueueItem on permission park err = %v", err)
	}
	if err := env.mgr.RespondPermission(env.ctx, item1, true); err != nil {
		t.Fatal(err)
	}
	select {
	case allow := <-replied:
		if !allow {
			t.Error("reply was reject, want allow")
		}
	case <-time.After(time.Second):
		t.Fatal("backend permission reply not called")
	}
	waitFor(t, 2*time.Second, "resumed running", func() bool { return env.queueState(item1).State == "running" })
	env.fb.complete(sub.OCSessionID, sub.MessageID, "Allowed answer", nil)
	waitFor(t, 2*time.Second, "item1 done", func() bool { return env.queueState(item1).State == "done" })
	waitFor(t, 2*time.Second, "submit2", func() bool { return env.fb.submitCount() == 2 })
	env.fb.complete(sub.OCSessionID, env.fb.submittedCopy()[1].MessageID, "Two answer", nil)
	waitFor(t, 2*time.Second, "item2 done", func() bool { return env.queueState(item2).State == "done" })
}

func TestFailedItemRetry(t *testing.T) {
	content := "Hello target world.\n"
	env := newEnv(t, content)
	failFirst := true
	var mu sync.Mutex
	env.fb.OnSubmit = func(ctx context.Context, p submittedPrompt) error {
		mu.Lock()
		defer mu.Unlock()
		if failFirst {
			failFirst = false
			return context.DeadlineExceeded
		}
		return nil
	}
	th, _ := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 6, End: 12}, "Question")
	item := th.QueueItems[0].ID
	waitFor(t, 2*time.Second, "failed", func() bool { return env.queueState(item).State == "failed" })
	tv := env.thread(t, th.ID)
	if tv.QueueItems[0].State != "failed" || tv.QueueItems[0].Error == "" {
		t.Errorf("failed view = %+v", tv.QueueItems[0])
	}
	if env.fb.submitCount() != 0 {
		t.Errorf("failed submit was recorded")
	}
	firstMsgID := env.queueState(item).OpenCodeMessageID
	if err := env.mgr.RetryQueueItem(env.ctx, item); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "retry submitted", func() bool { return env.fb.submitCount() == 1 })
	sub := env.fb.submittedCopy()[0]
	if sub.MessageID != firstMsgID {
		t.Errorf("retry msg id %q != %q", sub.MessageID, firstMsgID)
	}
	env.fb.complete(sub.OCSessionID, sub.MessageID, "OK", nil)
	waitFor(t, 2*time.Second, "done", func() bool { return env.queueState(item).State == "done" })
	tv = env.thread(t, th.ID)
	if len(tv.Messages) != 2 || tv.Messages[1].Body != "OK" {
		t.Errorf("messages = %+v", tv.Messages)
	}
}

func TestExternalEditDuringRunCollectedInPostRunSnapshot(t *testing.T) {
	content := "Hello target world.\n"
	env := newEnv(t, content)
	th, err := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 6, End: 12}, "Question")
	if err != nil {
		t.Fatal(err)
	}
	item := th.QueueItems[0]
	waitFor(t, 2*time.Second, "submit", func() bool { return env.fb.submitCount() == 1 })
	// External edit while the item is running is not fed to anchor resolution.
	edited := "During run.\n\nHello target universe.\n"
	if err := os.WriteFile(env.docPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	// Explicit sync is skipped while an item is active, and the watcher too.
	changed, err := env.mgr.SyncExternalNow(env.ctx, env.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Error("SyncExternalNow recorded a revision during an active run")
	}
	time.Sleep(40 * time.Millisecond)
	revsBefore, _ := env.mgr.ListRevisions(env.ctx, env.sess.ID)
	if len(revsBefore) != 1 {
		t.Fatalf("external edit during run created a separate revision: %+v", revsBefore)
	}
	// Agent finishes without editing the file itself.
	env.fb.complete(env.fb.submittedCopy()[0].OCSessionID, env.fb.submittedCopy()[0].MessageID, "Answered", nil)
	waitFor(t, 2*time.Second, "done", func() bool { return env.queueState(item.ID).State == "done" })
	revs, _ := env.mgr.ListRevisions(env.ctx, env.sess.ID)
	if len(revs) != 2 {
		t.Fatalf("revisions after run = %+v", revs)
	}
	post := revs[0]
	if post.Source != "agent" || post.ProducingQueueItemID != item.ID {
		t.Errorf("post-run revision = %+v", post)
	}
	snap, err := env.st.GetSnapshot(post.ContentHash)
	if err != nil || string(snap) != edited {
		t.Errorf("post-run snapshot = %q (%v), want external edit included", snap, err)
	}
	if got := env.queueState(item.ID).ResultRevisionID; got != post.ID {
		t.Errorf("result revision = %q, want %q", got, post.ID)
	}
}

func TestPathsWithSpaces(t *testing.T) {
	dataDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo with spaces")
	if err := os.MkdirAll(filepath.Join(repoDir, "sub dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	docPath := filepath.Join(repoDir, "sub dir", "my doc.md")
	content := "Hello target world.\n"
	if err := os.WriteFile(docPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	env := startEnvAt(t, dataDir, repoDir, docPath, newFakeBackend())
	th, err := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 6, End: 12}, "Question")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "submit", func() bool { return env.fb.submitCount() == 1 })
	sub := env.fb.submittedCopy()[0]
	if !strings.Contains(sub.Prompt, "Document: "+docPath) {
		t.Errorf("prompt document path = %q", sub.Prompt)
	}
	env.fb.complete(sub.OCSessionID, sub.MessageID, "Answer", nil)
	waitFor(t, 2*time.Second, "done", func() bool { return env.queueState(th.QueueItems[0].ID).State == "done" })
	// Asset resolution also handles spaces.
	asset := filepath.Join(repoDir, "sub dir", "img file.txt")
	if err := os.WriteFile(asset, []byte("asset"), 0o644); err != nil {
		t.Fatal(err)
	}
	abs, err := env.mgr.ResolveAsset(env.ctx, env.sess.ID, "img file.txt")
	if err != nil || abs != asset {
		t.Errorf("ResolveAsset = %q %v, want %q", abs, err, asset)
	}
}

func TestThreadMessagesRenderedAsMarkdown(t *testing.T) {
	env := newEnv(t, "Hello target world.\n")
	th, err := env.mgr.CreateComment(env.ctx, env.sess.ID, Selection{Start: 6, End: 12}, "Explain `target` **please**")
	if err != nil {
		t.Fatal(err)
	}
	if len(th.Messages) != 1 || !strings.Contains(th.Messages[0].HTML, "<code>target</code>") || !strings.Contains(th.Messages[0].HTML, "<strong>please</strong>") {
		t.Fatalf("user message html = %+v", th.Messages)
	}
	waitFor(t, 2*time.Second, "submit", func() bool { return env.fb.submitCount() == 1 })
	sub := env.fb.submittedCopy()[0]
	env.fb.complete(sub.OCSessionID, sub.MessageID, "**Fixed** the line\nsecond line", nil)
	waitFor(t, 2*time.Second, "done", func() bool { return env.queueState(th.QueueItems[0].ID).State == "done" })
	tv, err := env.mgr.ThreadView(env.ctx, th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tv.Messages) != 2 {
		t.Fatalf("messages = %+v", tv.Messages)
	}
	agent := tv.Messages[1]
	if !strings.Contains(agent.HTML, "<strong>Fixed</strong>") || !strings.Contains(agent.HTML, "<br") {
		t.Errorf("agent message html = %q", agent.HTML)
	}
	if strings.Contains(agent.HTML, "**Fixed**") {
		t.Errorf("agent message kept raw markdown: %q", agent.HTML)
	}
}

func TestAgentModelSelectionAndPersistence(t *testing.T) {
	content := "# Doc\n\nTarget passage for selection.\n"
	env := newEnv(t, content)

	view, err := env.mgr.AgentState(env.ctx, env.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !view.Available || len(view.Models) != 2 || view.Current == nil || view.Current.ModelID != "model-a" || view.Current.Variant != "" {
		t.Fatalf("initial agent view = %+v", view)
	}
	if view.CanCompact {
		t.Errorf("empty session should not be compactable yet: %+v", view)
	}
	if view.Context == nil || view.Context.Available || view.Context.Max != 128000 {
		t.Errorf("fallback context = %+v", view.Context)
	}

	if _, err := env.mgr.SelectModel(env.ctx, env.sess.ID, ModelSelection{ProviderID: "fake", ModelID: "missing"}); !errors.Is(err, ErrInvalidModel) {
		t.Errorf("unknown model error = %v", err)
	}
	if _, err := env.mgr.SelectModel(env.ctx, env.sess.ID, ModelSelection{ProviderID: "fake", ModelID: "model-a", Variant: "extreme"}); !errors.Is(err, ErrInvalidModel) {
		t.Errorf("invalid variant error = %v", err)
	}

	view, err = env.mgr.SelectModel(env.ctx, env.sess.ID, ModelSelection{ProviderID: "fake", ModelID: "model-b"})
	if err != nil {
		t.Fatal(err)
	}
	if view.Current == nil || view.Current.ModelID != "model-b" || view.Context == nil || view.Context.Max != 256000 {
		t.Errorf("view after model switch = %+v", view)
	}
	view, err = env.mgr.SelectModel(env.ctx, env.sess.ID, ModelSelection{ProviderID: "fake", ModelID: "model-a", Variant: "high"})
	if err != nil {
		t.Fatal(err)
	}
	if view.Current == nil || view.Current.Variant != "high" {
		t.Errorf("view after effort switch = %+v", view)
	}
	settings, err := env.st.GetAgentSettings(env.sess.ID)
	if err != nil || settings.ProviderID != "fake" || settings.ModelID != "model-a" || settings.Variant != "high" {
		t.Fatalf("stored settings = %+v %v", settings, err)
	}

	// Restarting the app and running a comment reapplies the stored model/effort.
	th, err := env.mgr.CreateComment(env.ctx, env.sess.ID, env.selection(t, content, "Target passage"), "Before restart")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "submit before restart", func() bool { return env.fb.submitCount() == 1 })
	ocID := env.fb.submittedCopy()[0].OCSessionID
	env.fb.complete(ocID, env.fb.submittedCopy()[0].MessageID, "Answer before restart", nil)
	waitFor(t, 2*time.Second, "done before restart", func() bool { return env.queueState(th.QueueItems[0].ID).State == "done" })
	sessID := env.sess.ID
	env.Close()
	fb2 := newFakeBackend()
	env2 := startEnvAt(t, env.dataDir, env.repoDir, env.docPath, fb2)
	reopened, err := env2.mgr.OpenSession(env2.ctx, env.docPath, env.repoDir, nil)
	if err != nil || reopened.ID != sessID {
		t.Fatalf("reopen = %+v %v", reopened, err)
	}
	if _, err := env2.mgr.Reply(env2.ctx, env2.thread(t, firstThreadID(t, env2)).ID, "After restart", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "submit after restart", func() bool { return fb2.submitCount() == 1 })
	sel, ok := fb2.currentSelection(fb2.submittedCopy()[0].OCSessionID)
	if !ok || sel.ProviderID != "fake" || sel.ModelID != "model-a" || sel.Variant != "high" {
		t.Errorf("reapplied selection after restart = %+v (ok=%v), calls=%+v", sel, ok, fb2.switchCallCopy())
	}
}

func firstThreadID(t *testing.T, env *testEnv) string {
	t.Helper()
	threads, err := env.st.ListThreads(env.sess.ID)
	if err != nil || len(threads) == 0 {
		t.Fatalf("threads = %+v %v", threads, err)
	}
	return threads[0].ID
}

func TestCompactSessionSerializesWithWorker(t *testing.T) {
	content := "# Doc\n\nTarget passage for compaction.\n"
	env := newEnv(t, content)
	th, err := env.mgr.CreateComment(env.ctx, env.sess.ID, env.selection(t, content, "Target passage"), "First question")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "first submit", func() bool { return env.fb.submitCount() == 1 })
	ocID := env.fb.submittedCopy()[0].OCSessionID
	env.fb.complete(ocID, env.fb.submittedCopy()[0].MessageID, "First answer", nil)
	waitFor(t, 2*time.Second, "first done", func() bool { return env.queueState(th.QueueItems[0].ID).State == "done" })

	view, err := env.mgr.AgentState(env.ctx, env.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !view.CanCompact || view.Context == nil || !view.Context.Available || view.Context.Max != 128000 {
		t.Fatalf("agent view before compact = %+v", view)
	}

	env.fb.compactDelay = 150 * time.Millisecond
	view, err = env.mgr.CompactSession(env.ctx, env.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !view.Compacting || view.CanCompact || env.fb.compactCallCount() != 1 {
		t.Fatalf("view during compact = %+v calls=%d", view, env.fb.compactCallCount())
	}
	// A reply queued during compaction waits for compaction to finish.
	if _, err := env.mgr.Reply(env.ctx, th.ID, "During compaction", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := env.fb.submitCount(); got != 1 {
		t.Fatalf("comment submitted during compaction: %d", got)
	}
	waitFor(t, 2*time.Second, "submit after compaction", func() bool { return env.fb.submitCount() == 2 })
	waitFor(t, 2*time.Second, "compaction cleared", func() bool {
		v, err := env.mgr.AgentState(env.ctx, env.sess.ID)
		return err == nil && !v.Compacting
	})
	env.fb.complete(ocID, env.fb.submittedCopy()[1].MessageID, "After compact answer", nil)
	waitFor(t, 2*time.Second, "second done", func() bool {
		tv := env.thread(t, th.ID)
		return len(tv.QueueItems) == 2 && tv.QueueItems[1].State == "done"
	})

	// Compaction is rejected while the agent is busy.
	gate := make(chan struct{})
	env.fb.OnSubmit = func(ctx context.Context, p submittedPrompt) error {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}
	if _, err := env.mgr.CreateComment(env.ctx, env.sess.ID, env.selection(t, content, "compaction"), "Busy question"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "busy item queued/running", func() bool {
		items, _ := env.st.ListUnfinishedQueueItems(env.sess.ID)
		return len(items) == 1 && items[0].State == "running"
	})
	if _, err := env.mgr.CompactSession(env.ctx, env.sess.ID); !errors.Is(err, ErrBusy) {
		t.Errorf("compact while busy error = %v, want ErrBusy", err)
	}
	close(gate)
	waitFor(t, 2*time.Second, "busy submit", func() bool { return env.fb.submitCount() == 3 })
	items, _ := env.st.ListUnfinishedQueueItems(env.sess.ID)
	env.fb.complete(ocID, items[0].OpenCodeMessageID, "Busy answer", nil)
	waitFor(t, 2*time.Second, "third done", func() bool {
		it, _ := env.st.GetQueueItem(items[0].ID)
		return it != nil && it.State == "done"
	})

	// A failed compaction request clears the compacting state with an error.
	env.fb.compactErr = errors.New("compact boom")
	if _, err := env.mgr.CompactSession(env.ctx, env.sess.ID); err == nil {
		t.Fatal("expected compact error")
	}
	view, err = env.mgr.AgentState(env.ctx, env.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Compacting || view.CompactionError != "compact boom" {
		t.Errorf("view after compact error = %+v", view)
	}
}

func TestThreadHistoryRestoredAfterCompaction(t *testing.T) {
	content := "# Doc\n\nHighlighted passage for the exchange.\n"
	env := newEnv(t, content)
	th, err := env.mgr.CreateComment(env.ctx, env.sess.ID, env.selection(t, content, "Highlighted passage"), "First question")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "submit 1", func() bool { return env.fb.submitCount() == 1 })
	ocID := env.fb.submittedCopy()[0].OCSessionID
	env.fb.complete(ocID, env.fb.submittedCopy()[0].MessageID, "First answer", nil)
	waitFor(t, 2*time.Second, "done 1", func() bool {
		return len(env.thread(t, th.ID).QueueItems) == 1 && env.thread(t, th.ID).QueueItems[0].State == "done"
	})

	if _, err := env.mgr.Reply(env.ctx, th.ID, "Second question", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "submit 2", func() bool { return env.fb.submitCount() == 2 })
	subs := env.fb.submittedCopy()
	if strings.Contains(subs[1].Prompt, "Earlier conversation in this thread") {
		t.Fatalf("follow-up before compaction unexpectedly restored history:\n%s", subs[1].Prompt)
	}
	env.fb.complete(ocID, subs[1].MessageID, "Second answer", nil)
	waitFor(t, 2*time.Second, "done 2", func() bool {
		items, _ := env.st.ListQueueItems(env.sess.ID)
		return len(items) == 2 && items[1].State == "done"
	})

	// Simulate compaction dropping the old exchanges from OpenCode's context.
	env.fb.clearActiveContext(ocID)
	if _, err := env.mgr.Reply(env.ctx, th.ID, "Third question", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "submit 3", func() bool { return env.fb.submitCount() == 3 })
	subs = env.fb.submittedCopy()
	p3 := subs[2].Prompt
	if !strings.Contains(p3, "Earlier conversation in this thread") ||
		!strings.Contains(p3, "First question") || !strings.Contains(p3, "First answer") ||
		!strings.Contains(p3, "Second question") || !strings.Contains(p3, "Second answer") ||
		!strings.Contains(p3, "New comment: Third question") {
		t.Fatalf("restored prompt missing history:\n%s", p3)
	}
	idxFirst, idxSecond, idxNew := strings.Index(p3, "First question"), strings.Index(p3, "Second question"), strings.Index(p3, "New comment: Third question")
	if !(idxFirst >= 0 && idxFirst < idxSecond && idxSecond < idxNew) {
		t.Errorf("history order wrong: first=%d second=%d new=%d\n%s", idxFirst, idxSecond, idxNew, p3)
	}
	items, _ := env.st.ListQueueItems(env.sess.ID)
	if len(items) != 3 || !items[2].HistoryIncluded {
		t.Fatalf("item 3 history flag = %+v", items)
	}
	env.fb.complete(ocID, subs[2].MessageID, "Third answer", nil)
	waitFor(t, 2*time.Second, "done 3", func() bool {
		it, _ := env.st.GetQueueItem(items[2].ID)
		return it != nil && it.State == "done"
	})

	// While the restoring prompt is still in context, do not resend history.
	if _, err := env.mgr.Reply(env.ctx, th.ID, "Fourth question", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "submit 4", func() bool { return env.fb.submitCount() == 4 })
	subs = env.fb.submittedCopy()
	if strings.Contains(subs[3].Prompt, "Earlier conversation in this thread") {
		t.Fatalf("history resent while restoring prompt is active:\n%s", subs[3].Prompt)
	}
	items, _ = env.st.ListQueueItems(env.sess.ID)
	if items[3].HistoryIncluded {
		t.Errorf("item 4 should not be marked history-included")
	}
	env.fb.complete(ocID, subs[3].MessageID, "Fourth answer", nil)
	waitFor(t, 2*time.Second, "done 4", func() bool {
		it, _ := env.st.GetQueueItem(items[3].ID)
		return it != nil && it.State == "done"
	})

	// A second compaction restores the entire thread again.
	env.fb.clearActiveContext(ocID)
	if _, err := env.mgr.Reply(env.ctx, th.ID, "Fifth question", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "submit 5", func() bool { return env.fb.submitCount() == 5 })
	subs = env.fb.submittedCopy()
	p5 := subs[4].Prompt
	if !strings.Contains(p5, "Earlier conversation in this thread") ||
		!strings.Contains(p5, "First question") || !strings.Contains(p5, "Third answer") ||
		!strings.Contains(p5, "Fourth question") || !strings.Contains(p5, "Fourth answer") {
		t.Fatalf("second restored prompt missing history:\n%s", p5)
	}
	items, _ = env.st.ListQueueItems(env.sess.ID)
	if !items[4].HistoryIncluded {
		t.Errorf("item 5 should be marked history-included")
	}
}

func TestBuildPromptWithHistory(t *testing.T) {
	a := anchor.Anchor{Quote: "quoted", Prefix: "before ", Suffix: " after"}
	history := []PromptHistoryMessage{
		{Author: "user", Body: "Old question"},
		{Author: "agent", Body: "Old answer"},
	}
	got := BuildPromptWithHistory("/doc.md", a, "New question", history)
	for _, want := range []string{
		"Document: /doc.md",
		"Highlighted: quoted",
		"Earlier conversation in this thread (the model context was compacted; here is the full previous exchange):",
		"[User]\nOld question",
		"[Agent]\nOld answer",
		"New comment: New question",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt missing %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "Old question") > strings.Index(got, "Old answer") || strings.Index(got, "Old answer") > strings.Index(got, "New comment") {
		t.Errorf("history out of order:\n%s", got)
	}
}

func TestClearAndActivateSession(t *testing.T) {
	content := "# Doc\n\nFirst passage here.\n\nSecond passage here.\n"
	env := newEnv(t, content)
	oldID := env.sess.ID

	// Old session gets a comment, a chat exchange, references and model settings.
	th, err := env.mgr.CreateComment(env.ctx, oldID, env.selection(t, content, "First passage"), "First question")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "old comment submit", func() bool { return env.fb.submitCount() == 1 })
	ocID := env.fb.submittedCopy()[0].OCSessionID
	env.fb.complete(ocID, env.fb.submittedCopy()[0].MessageID, "First answer", nil)
	waitFor(t, 2*time.Second, "old comment done", func() bool { return env.queueState(th.QueueItems[0].ID).State == "done" })

	chatView, err := env.mgr.CreateChatMessage(env.ctx, oldID, "Old chat")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "old chat submit", func() bool { return env.fb.submitCount() == 2 })
	env.fb.complete(ocID, env.fb.submittedCopy()[1].MessageID, "Old chat answer", nil)
	waitFor(t, 2*time.Second, "old chat done", func() bool { return env.queueState(chatView.QueueItems[0].ID).State == "done" })

	refDir := t.TempDir()
	if err := env.mgr.SetRepos(env.ctx, oldID, []store.Repo{{Path: refDir, Alias: "ref"}}); err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetAgentSettings(oldID, "fake", "model-a", "high"); err != nil {
		t.Fatal(err)
	}

	fresh, err := env.mgr.ClearSession(env.ctx, oldID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ID == oldID || fresh.OpenCodeSessionID != "" || !fresh.ArchivedAt.IsZero() {
		t.Fatalf("fresh session = %+v", fresh)
	}
	oldRec, _ := env.st.GetSession(oldID)
	if oldRec.ArchivedAt.IsZero() || oldRec.OpenCodeSessionID != ocID {
		t.Fatalf("old session after clear = %+v", oldRec)
	}
	if repos, _ := env.st.ListRepos(fresh.ID); len(repos) != 1 || repos[0].Alias != "ref" {
		t.Errorf("fresh repos = %+v", repos)
	}
	if settings, err := env.st.GetAgentSettings(fresh.ID); err != nil || settings.ModelID != "model-a" || settings.Variant != "high" {
		t.Errorf("fresh settings = %+v %v", settings, err)
	}
	if revs, _ := env.mgr.ListRevisions(env.ctx, fresh.ID); len(revs) != 1 {
		t.Errorf("fresh revisions = %+v", revs)
	}
	if threads, _ := env.mgr.ListThreads(env.ctx, fresh.ID); len(threads) != 0 {
		t.Errorf("fresh threads = %+v", threads)
	}
	if chat, _ := env.mgr.ChatThread(env.ctx, fresh.ID); len(chat.Messages) != 0 {
		t.Errorf("fresh chat = %+v", chat)
	}
	history, err := env.mgr.SessionHistory(env.ctx, oldID)
	if err != nil || len(history) != 2 || !history[0].Active || history[0].ID != fresh.ID || history[0].CommentCount != 0 {
		t.Fatalf("history after clear = %+v %v", history, err)
	}
	if history[1].Active || history[1].CommentCount != 1 || history[1].ChatCount != 2 {
		t.Errorf("old history entry = %+v", history[1])
	}
	oldChat, err := env.mgr.ChatThread(env.ctx, oldID)
	if err != nil || len(oldChat.Messages) != 2 {
		t.Errorf("old chat after clear = %+v %v", oldChat, err)
	}
	if _, err := env.mgr.CreateChatMessage(env.ctx, oldID, "Should fail"); !errors.Is(err, ErrArchived) {
		t.Errorf("chat on archived session err = %v, want ErrArchived", err)
	}

	// Fresh session starts with a new OpenCode session and inherited model/effort.
	freshComment, err := env.mgr.CreateComment(env.ctx, fresh.ID, env.selection(t, content, "Second passage"), "Fresh question")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "fresh comment submit", func() bool { return env.fb.submitCount() == 3 })
	freshSub := env.fb.submittedCopy()[2]
	if freshSub.OCSessionID == ocID || freshSub.OCSessionID == "" {
		t.Fatalf("fresh OpenCode session = %q, old = %q", freshSub.OCSessionID, ocID)
	}
	if sel, ok := env.fb.currentSelection(freshSub.OCSessionID); !ok || sel.ModelID != "model-a" || sel.Variant != "high" {
		t.Errorf("fresh model selection = %+v (ok=%v)", sel, ok)
	}
	env.fb.complete(freshSub.OCSessionID, freshSub.MessageID, "Fresh answer", nil)
	waitFor(t, 2*time.Second, "fresh comment done", func() bool { return env.queueState(freshComment.QueueItems[0].ID).State == "done" })

	// External edit before reactivation is synced into the resumed old session.
	edited := content + "\nExtra line after clear.\n"
	if err := os.WriteFile(env.docPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	activated, err := env.mgr.ActivateSession(env.ctx, oldID)
	if err != nil {
		t.Fatal(err)
	}
	if activated.ID != oldID || !activated.ArchivedAt.IsZero() {
		t.Fatalf("activated = %+v", activated)
	}
	freshRec, _ := env.st.GetSession(fresh.ID)
	if freshRec.ArchivedAt.IsZero() {
		t.Error("fresh session was not archived on activation")
	}
	oldRevs, _ := env.mgr.ListRevisions(env.ctx, oldID)
	if len(oldRevs) < 2 || oldRevs[0].ContentHash != fileHash([]byte(edited)) {
		t.Errorf("old revisions after activation = %+v", oldRevs)
	}
	history, _ = env.mgr.SessionHistory(env.ctx, oldID)
	if len(history) != 2 || history[0].Active || !history[1].Active || history[1].ID != oldID {
		t.Errorf("history after activate = %+v", history)
	}

	// Subsequent comments resume the old OpenCode session.
	reply, err := env.mgr.Reply(env.ctx, th.ID, "Back again", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "resumed submit", func() bool { return env.fb.submitCount() == 4 })
	if got := env.fb.submittedCopy()[3].OCSessionID; got != ocID {
		t.Errorf("resumed OpenCode session = %q, want %q", got, ocID)
	}
	env.fb.complete(ocID, env.fb.submittedCopy()[3].MessageID, "Resumed answer", nil)
	waitFor(t, 2*time.Second, "resumed done", func() bool {
		return env.queueState(reply.QueueItems[1].ID).State == "done"
	})

	// Restart reopens the last active session without its OpenCode history.
	env.Close()
	env2 := startEnvAt(t, env.dataDir, env.repoDir, env.docPath, newFakeBackend())
	reopened, err := env2.mgr.OpenSession(env2.ctx, env.docPath, env.repoDir, nil)
	if err != nil || reopened.ID != oldID {
		t.Fatalf("reopened = %+v %v", reopened, err)
	}
}

func TestClearAndActivateBlockedWhileBusy(t *testing.T) {
	content := "# Doc\n\nBusy passage here.\n"
	env := newEnv(t, content)
	oldID := env.sess.ID
	fresh, err := env.mgr.ClearSession(env.ctx, oldID)
	if err != nil {
		t.Fatal(err)
	}
	th, err := env.mgr.CreateComment(env.ctx, fresh.ID, env.selection(t, content, "Busy passage"), "Busy now")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "busy submit", func() bool { return env.fb.submitCount() == 1 })
	if _, err := env.mgr.ClearSession(env.ctx, fresh.ID); !errors.Is(err, ErrBusy) {
		t.Errorf("clear while busy err = %v, want ErrBusy", err)
	}
	if _, err := env.mgr.ActivateSession(env.ctx, oldID); !errors.Is(err, ErrBusy) {
		t.Errorf("activate while busy err = %v, want ErrBusy", err)
	}
	env.fb.complete(env.fb.submittedCopy()[0].OCSessionID, env.fb.submittedCopy()[0].MessageID, "Done", nil)
	waitFor(t, 2*time.Second, "busy done", func() bool { return env.queueState(th.QueueItems[0].ID).State == "done" })

	activated, err := env.mgr.ActivateSession(env.ctx, oldID)
	if err != nil || activated.ID != oldID {
		t.Fatalf("activate = %+v %v", activated, err)
	}
	env.fb.compactDelay = 120 * time.Millisecond
	if _, err := env.mgr.CompactSession(env.ctx, oldID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.mgr.ClearSession(env.ctx, oldID); !errors.Is(err, ErrBusy) {
		t.Errorf("clear while compacting err = %v, want ErrBusy", err)
	}
	waitFor(t, 2*time.Second, "compaction done", func() bool {
		v, err := env.mgr.AgentState(env.ctx, oldID)
		return err == nil && !v.Compacting
	})
	if _, err := env.mgr.ClearSession(env.ctx, oldID); err != nil {
		t.Fatalf("clear after compaction: %v", err)
	}
}
