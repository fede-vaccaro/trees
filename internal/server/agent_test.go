package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"trees/internal/session"
	"trees/internal/store"
)

type stubBackend struct {
	mu           sync.Mutex
	events       chan session.Event
	models       []session.ModelOption
	defaultModel *session.ModelOption
	selection    session.ModelSelection
	switchCalls  []session.ModelSelection
	compactCalls int
	compactDelay time.Duration
	compactErr   error
	usage        session.AgentContextUsage
	active       map[string]bool
}

func newStubBackend() *stubBackend {
	a := session.ModelOption{ProviderID: "fake", ModelID: "model-a", Name: "Model A", ContextLimit: 128000, OutputLimit: 16000, Variants: []string{"low", "high"}}
	b := session.ModelOption{ProviderID: "fake", ModelID: "model-b", Name: "Model B", ContextLimit: 256000, OutputLimit: 32000}
	return &stubBackend{
		events:       make(chan session.Event, 64),
		models:       []session.ModelOption{a, b},
		defaultModel: &a,
		usage: session.AgentContextUsage{
			Available:         true,
			Used:              12000,
			Max:               128000,
			CompactionTrigger: 102400,
		},
		active: map[string]bool{},
	}
}

func (s *stubBackend) EnsureSession(ctx context.Context, reviewSessionID, existingOCSessionID, title string) (string, error) {
	if existingOCSessionID != "" {
		return existingOCSessionID, nil
	}
	return "ses_stub", nil
}

func (s *stubBackend) Submit(ctx context.Context, reviewSessionID, ocSessionID, messageID, prompt string) error {
	return nil
}

func (s *stubBackend) Status(ctx context.Context, reviewSessionID, ocSessionID, messageID string) (session.RunStatus, error) {
	return session.RunStatus{State: session.RunRunning}, nil
}

func (s *stubBackend) Permissions(ctx context.Context, reviewSessionID, ocSessionID string) ([]session.PermissionRequest, error) {
	return nil, nil
}

func (s *stubBackend) ReplyPermission(ctx context.Context, reviewSessionID, ocSessionID, requestID string, allow bool) error {
	return nil
}

func (s *stubBackend) Interrupt(ctx context.Context, reviewSessionID, ocSessionID string) error {
	return nil
}

func (s *stubBackend) Models(ctx context.Context, reviewSessionID string) ([]session.ModelOption, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]session.ModelOption, len(s.models))
	copy(out, s.models)
	for i := range out {
		out[i].Variants = append([]string(nil), out[i].Variants...)
	}
	return out, nil
}

func (s *stubBackend) DefaultModel(ctx context.Context, reviewSessionID string) (*session.ModelOption, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.defaultModel == nil {
		return nil, nil
	}
	m := *s.defaultModel
	m.Variants = append([]string(nil), m.Variants...)
	return &m, nil
}

func (s *stubBackend) SwitchModel(ctx context.Context, reviewSessionID, ocSessionID string, sel session.ModelSelection) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.selection = sel
	s.switchCalls = append(s.switchCalls, sel)
	for _, m := range s.models {
		if m.ProviderID == sel.ProviderID && m.ModelID == sel.ModelID {
			s.usage.Max = m.ContextLimit
		}
	}
	return nil
}

func (s *stubBackend) Compact(ctx context.Context, reviewSessionID, ocSessionID string) error {
	s.mu.Lock()
	s.compactCalls++
	err := s.compactErr
	delay := s.compactDelay
	s.mu.Unlock()
	if err != nil {
		return err
	}
	finish := func() {
		s.mu.Lock()
		s.usage.Compacted = true
		s.usage.CompactionCount++
		s.active = map[string]bool{}
		s.mu.Unlock()
		select {
		case s.events <- session.Event{Type: "session.next.compaction.ended", SessionID: "ses_stub"}:
		default:
		}
	}
	if delay > 0 {
		go func() {
			time.Sleep(delay)
			finish()
		}()
		return nil
	}
	finish()
	return nil
}

func (s *stubBackend) ContextUsage(ctx context.Context, reviewSessionID, ocSessionID string) (*session.AgentContextUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.usage
	return &u, nil
}

func (s *stubBackend) ActiveContextIDs(ctx context.Context, reviewSessionID, ocSessionID string) (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	for id, ok := range s.active {
		if ok {
			out[id] = true
		}
	}
	return out, nil
}

func (s *stubBackend) Events(reviewSessionID string) <-chan session.Event { return s.events }

func (s *stubBackend) Close(ctx context.Context) error { return nil }

func (s *stubBackend) selectionCopy() session.ModelSelection {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selection
}

func (s *stubBackend) compactCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.compactCalls
}

func (s *stubBackend) setCompactDelay(d time.Duration) {
	s.mu.Lock()
	s.compactDelay = d
	s.mu.Unlock()
}

func newServerTestWithBackend(t *testing.T, content string, backend session.AgentBackend) *serverTest {
	t.Helper()
	dir := t.TempDir()
	repo := t.TempDir()
	docPath := filepath.Join(repo, "docs", "guide.md")
	if err := os.MkdirAll(filepath.Dir(docPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	hub := NewEventHub()
	mgr := session.NewManager(session.Options{Store: st, Backend: backend, PollInterval: 20 * time.Millisecond, RunPollInterval: 20 * time.Millisecond, OnEvent: hub.Publish})
	ctx := context.Background()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	sess, err := mgr.OpenSession(ctx, docPath, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAgentSessionID(sess.ID, "ses_stub"); err != nil {
		t.Fatal(err)
	}
	token := "testtoken"
	srv, err := New(Options{Manager: mgr, Store: st, Hub: hub, Token: token, CurrentSession: sess.ID})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	tc := &serverTest{t: t, dir: dir, repo: repo, docPath: docPath, store: st, mgr: mgr, hub: hub, srv: srv, httpSrv: hs, sessionID: sess.ID, token: token, cookie: &http.Cookie{Name: cookieName, Value: token}}
	t.Cleanup(func() {
		hs.Close()
		_ = mgr.Close(context.Background())
		_ = st.Close()
	})
	return tc
}

func TestAgentAPI(t *testing.T) {
	stub := newStubBackend()
	tc := newServerTestWithBackend(t, "# Doc\n\nTarget text.\n", stub)

	resp, body := tc.do("GET", "/api/sessions/"+tc.sessionID+"/agent", nil, false)
	if resp.StatusCode != 200 {
		t.Fatalf("get agent status=%d body=%s", resp.StatusCode, body)
	}
	view := decode[session.AgentView](t, body)
	if !view.Available || len(view.Models) != 2 || view.Current == nil || view.Current.ModelID != "model-a" || view.Context == nil || !view.Context.Available || view.Context.Used != 12000 || view.Context.Max != 128000 || !view.CanCompact {
		t.Fatalf("agent view = %+v", view)
	}

	// Mutations require the token cookie.
	resp, _ = tc.do("PUT", "/api/sessions/"+tc.sessionID+"/agent/model", map[string]any{"providerId": "fake", "modelId": "model-b"}, false)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("model without cookie = %d", resp.StatusCode)
	}
	resp, body = tc.do("PUT", "/api/sessions/"+tc.sessionID+"/agent/model", session.ModelSelection{ProviderID: "fake", ModelID: "model-b"}, true)
	if resp.StatusCode != 200 {
		t.Fatalf("set model status=%d body=%s", resp.StatusCode, body)
	}
	view = decode[session.AgentView](t, body)
	if view.Current == nil || view.Current.ModelID != "model-b" || stub.selectionCopy().ModelID != "model-b" {
		t.Fatalf("view after switch = %+v stub=%+v", view, stub.selectionCopy())
	}
	if view.Context == nil || view.Context.Max != 256000 {
		t.Errorf("context max after switch = %+v", view.Context)
	}
	if settings, err := tc.store.GetAgentSettings(tc.sessionID); err != nil || settings.ModelID != "model-b" {
		t.Errorf("stored settings = %+v %v", settings, err)
	}
	resp, _ = tc.do("PUT", "/api/sessions/"+tc.sessionID+"/agent/model", session.ModelSelection{ProviderID: "fake", ModelID: "missing"}, true)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown model status = %d", resp.StatusCode)
	}
	resp, _ = tc.do("PUT", "/api/sessions/"+tc.sessionID+"/agent/model", session.ModelSelection{ProviderID: "fake", ModelID: "model-a", Variant: "nope"}, true)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown variant status = %d", resp.StatusCode)
	}

	// Compact asynchronously and refresh state.
	stub.setCompactDelay(80 * time.Millisecond)
	resp, _ = tc.do("POST", "/api/sessions/"+tc.sessionID+"/agent/compact", map[string]any{}, false)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("compact without cookie = %d", resp.StatusCode)
	}
	resp, body = tc.do("POST", "/api/sessions/"+tc.sessionID+"/agent/compact", map[string]any{}, true)
	if resp.StatusCode != 200 {
		t.Fatalf("compact status=%d body=%s", resp.StatusCode, body)
	}
	view = decode[session.AgentView](t, body)
	if !view.Compacting || view.CanCompact {
		t.Errorf("view during compact = %+v", view)
	}
	waitForTest(t, 2*time.Second, "compaction done", func() bool {
		_, b := tc.do("GET", "/api/sessions/"+tc.sessionID+"/agent", nil, false)
		var v session.AgentView
		if json.Unmarshal(b, &v) != nil {
			return false
		}
		return !v.Compacting && v.Context != nil && v.Context.CompactionCount == 1
	})
	if stub.compactCount() != 1 {
		t.Errorf("compact calls = %d", stub.compactCount())
	}

	// While a comment is active, compact returns 409.
	resp, body = tc.do("POST", "/api/sessions/"+tc.sessionID+"/threads", map[string]any{"start": 8, "end": 14, "comment": "Busy now"}, true)
	if resp.StatusCode != 200 {
		t.Fatalf("create comment status=%d body=%s", resp.StatusCode, body)
	}
	// Wait for the worker to finish starting the run before the cleanup
	// below marks it failed. Otherwise StartQueueRun can undo the cleanup.
	waitForTest(t, 2*time.Second, "running queue item", func() bool {
		items, _ := tc.store.ListUnfinishedQueueItems(tc.sessionID)
		return len(items) == 1 && items[0].State == "running"
	})
	resp, _ = tc.do("POST", "/api/sessions/"+tc.sessionID+"/agent/compact", map[string]any{}, true)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("compact while busy status = %d", resp.StatusCode)
	}

	// Errors from the backend surface as 500 and clear compacting.
	stub.mu.Lock()
	stub.compactErr = errors.New("boom")
	stub.mu.Unlock()
	// The queue item above is still active; clear it so compact reaches backend.
	items, _ := tc.store.ListUnfinishedQueueItems(tc.sessionID)
	for _, it := range items {
		_ = tc.store.SetQueueFailed(it.ID, "test cleanup")
	}
	resp, _ = tc.do("POST", "/api/sessions/"+tc.sessionID+"/agent/compact", map[string]any{}, true)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("compact backend error status = %d", resp.StatusCode)
	}
}

func waitForTest(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestBrowserTopbarStableLayout(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	stub := newStubBackend()
	tc := newServerTestWithBackend(t, "# Doc\n\nTarget text for the top bar.\n", stub)

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(900, 800),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 40*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "agent chip in layout", `document.getElementById('agent-chip-model').textContent === 'Model A'`, 10*time.Second)
	var box struct {
		Inner   float64 `json:"inner"`
		TopbarH float64 `json:"topbarH"`
		DocW    float64 `json:"docW"`
		DocH    float64 `json:"docH"`
		PathW   float64 `json:"pathW"`
		PathH   float64 `json:"pathH"`
		AgentH  float64 `json:"agentH"`
		RevH    float64 `json:"revH"`
		MaxR    float64 `json:"maxR"`
		PathMid float64 `json:"pathMid"`
		BarMid  float64 `json:"barMid"`
	}
	evalJSON(t, ctx, `(() => {
		const rect = (sel) => document.querySelector(sel).getBoundingClientRect();
		const tb = rect('.topbar');
		const doc = rect('.doc-title');
		const path = rect('.doc-path');
		const agent = rect('#agent-btn');
		const rev = rect('.revision-control');
		const children = [...document.querySelectorAll('.topbar > *')].filter((e) => !e.classList.contains('doc-title'));
		const maxR = Math.max(...children.map((e) => e.getBoundingClientRect().right));
		return {
			inner: window.innerWidth,
			topbarH: tb.height,
			docW: doc.width,
			docH: doc.height,
			pathW: path.width,
			pathH: path.height,
			agentH: agent.height,
			revH: rev.height,
			maxR,
			pathMid: path.top + path.height / 2,
			barMid: tb.top + tb.height / 2,
		};
	})()`, &box)
	if box.TopbarH > 66 || box.DocW < 120 || box.PathW < 100 || box.AgentH > 36 || box.RevH > 36 || box.MaxR > box.Inner+1 {
		t.Errorf("topbar layout at 900px = %+v", box)
	}
	if diff := box.PathMid - box.BarMid; diff < -2 || diff > 2 {
		t.Errorf("document path is vertically decentered by %.1fpx: %+v", diff, box)
	}
}

func TestBrowserChatTab(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	stub := newStubBackend()
	tc := newServerTestWithBackend(t, "# Doc\n\nHello chat.\n", stub)
	if _, err := tc.mgr.CreateComment(context.Background(), tc.sessionID, session.Selection{Start: 0, End: 4}, "Inline context comment"); err != nil {
		t.Fatal(err)
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1400, 900),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 45*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "comments tab", `document.getElementById('tab-comments').classList.contains('active') && !document.getElementById('comments-pane').hidden`, 10*time.Second)
	if !evalBool(t, ctx, `(() => { document.getElementById('tab-chat').click(); return true; })()`) {
		t.Fatal("could not click chat tab")
	}
	waitBrowser(t, ctx, "chat tab", `document.getElementById('tab-chat').classList.contains('active') && document.getElementById('comments-pane').hidden && !document.getElementById('chat-pane').hidden && !!document.getElementById('chat-input')`, 3*time.Second)
	waitBrowser(t, ctx, "comment context inline in chat", `!!document.querySelector('#chat-messages .chat-context-entry') && document.getElementById('chat-messages').textContent.includes('Inline context comment')`, 3*time.Second)
	if !evalBool(t, ctx, `(() => {
		const ta = document.getElementById('chat-input');
		ta.value = 'Hello from chat';
		ta.dispatchEvent(new KeyboardEvent('keydown', {key: 'Enter', bubbles: true, cancelable: true}));
		return true;
	})()`) {
		t.Fatal("could not submit chat with Enter")
	}
	waitBrowser(t, ctx, "chat message rendered", `[...document.querySelectorAll('#chat-messages .msg.user')].some((m) => m.textContent.includes('Hello from chat')) && document.getElementById('chat-input').value === ''`, 5*time.Second)
	waitBrowser(t, ctx, "chat working state", `document.getElementById('chat-messages').textContent.includes('Working…')`, 5*time.Second)
}

func TestBrowserChatDocumentEditTimelineOrder(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	stub := newStubBackend()
	tc := newServerTestWithBackend(t, "# Doc\n\nTimeline order.\n", stub)
	revs, err := tc.store.ListRevisions(tc.sessionID)
	if err != nil || len(revs) == 0 {
		t.Fatalf("revisions = %+v %v", revs, err)
	}
	base := revs[0]
	now := time.Now().UnixMilli()
	chatID := store.NewID("thr_")
	itemID := store.NewID("qi_")
	revID := store.NewID("rev_")
	db := tc.store.DB()
	if _, err := db.Exec(`INSERT INTO threads(id, session_id, kind, status, anchor_json, last_resolved_revision, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		chatID, tc.sessionID, "chat", "open", "", base.ID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO revisions(id, session_id, parent_id, content_hash, source, producing_queue_item_id, restored_from_id, summary, created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		revID, tc.sessionID, base.ID, base.ContentHash, "agent", itemID, "", "first edit", now+1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO queue_items(id, session_id, thread_id, comment, state, base_revision_id, result_revision_id, agent_message_id, created_at, updated_at, started_at, completed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		itemID, tc.sessionID, chatID, "first question", "done", base.ID, revID, "msg_stub", now+1, now+2, now+1, now+2); err != nil {
		t.Fatal(err)
	}
	msgs := []struct {
		author, body string
		at           int64
		revID        string
	}{
		{"user", "first question", now + 1, ""},
		{"agent", "first answer", now + 2, revID},
		{"user", "second question", now + 3, ""},
		{"agent", "second answer", now + 4, ""},
	}
	for _, m := range msgs {
		if _, err := db.Exec(`INSERT INTO messages(id, thread_id, author, body, queue_item_id, revision_id, created_at) VALUES(?,?,?,?,?,?,?)`,
			store.NewID("msg_"), chatID, m.author, m.body, itemID, m.revID, m.at); err != nil {
			t.Fatal(err)
		}
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1400, 900),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 45*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "comments tab", `document.getElementById('tab-comments').classList.contains('active')`, 10*time.Second)
	evalBool(t, ctx, `(() => { document.getElementById('tab-chat').click(); return true; })()`)
	waitBrowser(t, ctx, "chat timeline loaded", `document.getElementById('chat-messages').textContent.includes('second answer')`, 5*time.Second)
	waitBrowser(t, ctx, "document edit ordered after its response", `(() => {
		const kids = [...document.querySelectorAll('#chat-messages .messages > *')];
		const firstAnswer = kids.findIndex((e) => e.classList.contains('msg') && e.textContent.includes('first answer'));
		const edit = kids.findIndex((e) => e.classList.contains('edit-card') && e.textContent.includes('Document edit: first edit'));
		const secondAnswer = kids.findIndex((e) => e.classList.contains('msg') && e.textContent.includes('second answer'));
		return firstAnswer >= 0 && edit === firstAnswer + 1 && secondAnswer > edit;
	})()`, 5*time.Second)
}

func TestBrowserCommentDocumentEditTimelineOrder(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	stub := newStubBackend()
	tc := newServerTestWithBackend(t, "# Doc\n\nTimeline order.\n", stub)
	revs, err := tc.store.ListRevisions(tc.sessionID)
	if err != nil || len(revs) == 0 {
		t.Fatalf("revisions = %+v %v", revs, err)
	}
	base := revs[0]
	now := time.Now().UnixMilli()
	th, err := tc.store.CreateThread(tc.sessionID, "open", `{"start":0,"end":5,"quote":"# Doc","blockIndex":0}`, base.ID)
	if err != nil {
		t.Fatal(err)
	}
	itemID := store.NewID("qi_")
	revID := store.NewID("rev_")
	db := tc.store.DB()
	if _, err := db.Exec(`INSERT INTO revisions(id, session_id, parent_id, content_hash, source, producing_queue_item_id, restored_from_id, summary, created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		revID, tc.sessionID, base.ID, base.ContentHash, "agent", itemID, "", "comment edit", now+1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO queue_items(id, session_id, thread_id, comment, state, base_revision_id, result_revision_id, agent_message_id, created_at, updated_at, started_at, completed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		itemID, tc.sessionID, th.ID, "first comment", "done", base.ID, revID, "msg_stub", now+1, now+2, now+1, now+2); err != nil {
		t.Fatal(err)
	}
	msgs := []struct {
		author, body string
		at           int64
		revID        string
	}{
		{"user", "first comment", now + 1, ""},
		{"agent", "first reply", now + 2, revID},
		{"user", "second comment", now + 3, ""},
		{"agent", "second reply", now + 4, ""},
	}
	for _, m := range msgs {
		if _, err := db.Exec(`INSERT INTO messages(id, thread_id, author, body, queue_item_id, revision_id, created_at) VALUES(?,?,?,?,?,?,?)`,
			store.NewID("msg_"), th.ID, m.author, m.body, itemID, m.revID, m.at); err != nil {
			t.Fatal(err)
		}
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1400, 900),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 45*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "comment thread loaded", `document.getElementById('threads').textContent.includes('second reply')`, 10*time.Second)
	waitBrowser(t, ctx, "document edit ordered after its reply", `(() => {
		const card = document.querySelector('#threads .thread-card');
		if (!card) return false;
		const kids = [...card.querySelectorAll('.thread-body > .messages > *')];
		const firstReply = kids.findIndex((e) => e.classList.contains('msg') && e.textContent.includes('first reply'));
		const edit = kids.findIndex((e) => e.classList.contains('edit-card') && e.textContent.includes('Document edit: comment edit'));
		const secondReply = kids.findIndex((e) => e.classList.contains('msg') && e.textContent.includes('second reply'));
		return firstReply >= 0 && edit === firstReply + 1 && secondReply > edit;
	})()`, 5*time.Second)
}

func TestBrowserAgentContextPanel(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	stub := newStubBackend()
	stub.setCompactDelay(350 * time.Millisecond)
	tc := newServerTestWithBackend(t, "# Doc\n\nTarget text for the agent panel.\n", stub)

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1400, 900),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 45*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "agent chip", `document.getElementById('agent-chip-model').textContent === 'Model A' && document.getElementById('agent-chip-pct').textContent === '9%'`, 10*time.Second)
	if !evalBool(t, ctx, `(() => {
		const chip = document.getElementById('agent-btn');
		const effort = document.getElementById('agent-chip-effort');
		if (!chip || effort.hidden || effort.textContent !== 'default') return false;
		chip.click();
		return true;
	})()`) {
		t.Fatal("could not open agent panel")
	}
	waitBrowser(t, ctx, "agent panel", `!document.getElementById('agent-panel').hidden && !!document.getElementById('agent-model-select') && !!document.getElementById('agent-effort-select')`, 5*time.Second)
	var panel struct {
		Models   int    `json:"models"`
		Efforts  int    `json:"efforts"`
		Context  string `json:"context"`
		Disabled bool   `json:"disabled"`
		Compact  bool   `json:"compact"`
	}
	evalJSON(t, ctx, `(() => ({
		models: document.querySelectorAll('#agent-model-select option').length,
		efforts: document.querySelectorAll('#agent-effort-select option').length,
		context: document.getElementById('agent-context-value').textContent,
		disabled: document.getElementById('agent-effort-select').disabled,
		compact: document.getElementById('agent-compact-btn').disabled,
	}))()`, &panel)
	if panel.Models != 2 || panel.Efforts != 3 || panel.Disabled || panel.Compact || !strings.Contains(panel.Context, "12k / 128k") || !strings.Contains(panel.Context, "9%") {
		t.Fatalf("agent panel = %+v", panel)
	}

	// Switching models updates the chip, effort support, and max context.
	if !evalBool(t, ctx, `(() => {
		const sel = document.getElementById('agent-model-select');
		sel.value = JSON.stringify(['fake', 'model-b']);
		sel.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})()`) {
		t.Fatal("could not select model-b")
	}
	waitBrowser(t, ctx, "model b selected", `document.getElementById('agent-chip-model').textContent === 'Model B' && document.getElementById('agent-effort-select').disabled && document.getElementById('agent-context-value').textContent.includes('256k')`, 5*time.Second)
	if got := stub.selectionCopy(); got.ModelID != "model-b" {
		t.Fatalf("stub selection after model switch = %+v", got)
	}
	// Back to model A and choose high effort.
	evalBool(t, ctx, `(() => {
		const sel = document.getElementById('agent-model-select');
		sel.value = JSON.stringify(['fake', 'model-a']);
		sel.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})()`)
	waitBrowser(t, ctx, "model a reselected", `document.getElementById('agent-chip-model').textContent === 'Model A' && !document.getElementById('agent-effort-select').disabled`, 5*time.Second)
	evalBool(t, ctx, `(() => {
		const sel = document.getElementById('agent-effort-select');
		sel.value = 'high';
		sel.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})()`)
	waitBrowser(t, ctx, "high effort selected", `document.getElementById('agent-chip-effort').textContent === 'high' && document.getElementById('agent-chip-effort').hidden === false`, 5*time.Second)
	if got := stub.selectionCopy(); got.ModelID != "model-a" || got.Variant != "high" {
		t.Fatalf("stub selection after effort = %+v", got)
	}

	// Compact shows progress, then returns to enabled with updated metadata.
	if !evalBool(t, ctx, `(() => { document.getElementById('agent-compact-btn').click(); return true; })()`) {
		t.Fatal("could not click compact")
	}
	waitBrowser(t, ctx, "compacting", `document.getElementById('agent-compact-btn').disabled && document.getElementById('agent-compact-btn').textContent === 'Compacting…'`, 3*time.Second)
	waitBrowser(t, ctx, "compaction finished", `!document.getElementById('agent-compact-btn').disabled && document.getElementById('agent-compact-btn').textContent === 'Compact session' && document.getElementById('agent-context-meta').textContent.includes('1 compaction')`, 5*time.Second)
	if stub.compactCount() != 1 {
		t.Errorf("compact calls = %d", stub.compactCount())
	}

	// Escape closes the panel.
	evalBool(t, ctx, `(() => { document.dispatchEvent(new KeyboardEvent('keydown', {key: 'Escape', bubbles: true})); return true; })()`)
	waitBrowser(t, ctx, "agent panel closed", `document.getElementById('agent-panel').hidden`, 3*time.Second)
}

func TestBrowserSessionControls(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	stub := newStubBackend()
	tc := newServerTestWithBackend(t, "# Doc\n\nSession controls.\n", stub)
	revs, _ := tc.mgr.ListRevisions(context.Background(), tc.sessionID)
	if _, _, _, err := tc.store.CreateComment(tc.sessionID, `{"quote":"Doc"}`, "Archived comment", revs[0].ID); err != nil {
		t.Fatal(err)
	}
	items, _ := tc.store.ListQueueItems(tc.sessionID)
	for _, it := range items {
		_ = tc.store.SetQueueFailed(it.ID, "parked for test")
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1400, 900),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 45*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "document loaded", `document.getElementById('document').textContent.includes('Session controls')`, 10*time.Second)
	waitBrowser(t, ctx, "session controls on comments tab", `document.getElementById('tab-comments').classList.contains('active') && document.getElementById('session-select').offsetParent !== null && document.getElementById('clear-session-btn').offsetParent !== null && document.querySelectorAll('#session-select option').length === 1 && !document.getElementById('clear-session-btn').disabled`, 5*time.Second)
	if !evalBool(t, ctx, `(() => { document.getElementById('tab-chat').click(); return true; })()`) {
		t.Fatal("could not click chat tab")
	}
	waitBrowser(t, ctx, "session bar", `document.querySelectorAll('#session-select option').length === 1 && document.getElementById('session-select').selectedOptions[0].textContent.startsWith('Current') && document.getElementById('session-select').offsetParent !== null && document.getElementById('clear-session-btn').offsetParent !== null && !document.getElementById('clear-session-btn').disabled`, 5*time.Second)

	if !evalBool(t, ctx, `(() => { document.getElementById('clear-session-btn').click(); return true; })()`) {
		t.Fatal("could not click clear session")
	}
	waitBrowser(t, ctx, "clear confirmation", `!document.getElementById('modal').hidden && document.getElementById('modal-title').textContent === 'Clear session'`, 3*time.Second)
	if !evalBool(t, ctx, `(() => { document.querySelector('#modal .modal-actions .btn.primary').click(); return true; })()`) {
		t.Fatal("could not confirm clear session")
	}
	waitBrowser(t, ctx, "past session listed", `document.querySelectorAll('#session-select option').length === 2 && !!document.querySelector('#session-select optgroup[label="Past sessions"]') && document.getElementById('session-select').selectedOptions[0].textContent.startsWith('Current')`, 5*time.Second)
	waitBrowser(t, ctx, "cleared session empty", `!document.getElementById('threads').textContent.includes('Archived comment') && document.getElementById('threads').textContent.includes('Select text') && document.getElementById('chat-messages').textContent.includes('Chat with the agent')`, 5*time.Second)

	// Navigate to the past session from the Comments tab.
	if !evalBool(t, ctx, `(() => { document.getElementById('tab-comments').click(); return true; })()`) {
		t.Fatal("could not click comments tab")
	}
	waitBrowser(t, ctx, "comments tab session controls", `document.getElementById('tab-comments').classList.contains('active') && document.getElementById('session-select').offsetParent !== null && document.getElementById('clear-session-btn').offsetParent !== null`, 3*time.Second)
	oldID := tc.sessionID
	switchExpr := fmt.Sprintf(`(() => {
		const sel = document.getElementById('session-select');
		sel.value = %q;
		sel.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})()`, oldID)
	if !evalBool(t, ctx, switchExpr) {
		t.Fatal("could not select past session")
	}
	waitBrowser(t, ctx, "past session active from comments", fmt.Sprintf(`document.getElementById('tab-comments').classList.contains('active') && document.querySelector('#session-select option[value="%s"]').textContent.startsWith('Current') && document.getElementById('threads').textContent.includes('Archived comment')`, oldID), 5*time.Second)
	if !evalBool(t, ctx, `(() => { document.getElementById('tab-chat').click(); return true; })()`) {
		t.Fatal("could not return to chat tab")
	}

	// Enter still sends after switching sessions.
	if !evalBool(t, ctx, `(() => {
		const ta = document.getElementById('chat-input');
		ta.focus();
		ta.value = 'Enter sends this';
		ta.dispatchEvent(new KeyboardEvent('keydown', {key: 'Enter', bubbles: true, cancelable: true}));
		return true;
	})()`) {
		t.Fatal("could not press Enter in chat")
	}
	waitBrowser(t, ctx, "enter sent chat", `[...document.querySelectorAll('#chat-messages .msg.user')].some((m) => m.textContent.includes('Enter sends this')) && document.getElementById('chat-input').value === ''`, 5*time.Second)
}

func TestBrowserRailResize(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	stub := newStubBackend()
	tc := newServerTestWithBackend(t, "# Doc\n\nResize rail.\n", stub)

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1400, 900),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 45*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "document loaded", `document.getElementById('document').textContent.includes('Resize rail')`, 10*time.Second)
	waitBrowser(t, ctx, "resizer visible", `document.getElementById('rail-resizer').offsetParent !== null`, 5*time.Second)

	if !evalBool(t, ctx, `(() => {
		const r = document.getElementById('rail-resizer');
		const rail = document.getElementById('rail');
		const right = rail.getBoundingClientRect().right;
		r.dispatchEvent(new PointerEvent('pointerdown', {pointerId: 1, button: 0, clientX: right - 392, bubbles: true, cancelable: true}));
		r.dispatchEvent(new PointerEvent('pointermove', {pointerId: 1, clientX: right - 520, bubbles: true}));
		r.dispatchEvent(new PointerEvent('pointerup', {pointerId: 1, clientX: right - 520, bubbles: true}));
		return true;
	})()`) {
		t.Fatal("could not drag rail resizer")
	}
	waitBrowser(t, ctx, "rail dragged", `Math.round(document.getElementById('rail').getBoundingClientRect().width) === 520 && localStorage.getItem('trees-rail-width') === '520'`, 5*time.Second)

	if !evalBool(t, ctx, `(() => {
		const r = document.getElementById('rail-resizer');
		r.focus();
		r.dispatchEvent(new KeyboardEvent('keydown', {key: 'ArrowLeft', bubbles: true, cancelable: true}));
		return true;
	})()`) {
		t.Fatal("could not resize rail with keyboard")
	}
	waitBrowser(t, ctx, "rail keyboard resized", `Math.round(document.getElementById('rail').getBoundingClientRect().width) === 536 && localStorage.getItem('trees-rail-width') === '536'`, 5*time.Second)

	if !evalBool(t, ctx, `(() => { document.getElementById('tab-chat').click(); return true; })()`) {
		t.Fatal("could not click chat tab")
	}
	waitBrowser(t, ctx, "resizer on chat tab", `document.getElementById('tab-chat').classList.contains('active') && document.getElementById('rail-resizer').offsetParent !== null`, 3*time.Second)

	if _, err := chromedp.Run(ctx, chromedp.Reload()); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "rail width persisted", `document.getElementById('document').textContent.includes('Resize rail') && Math.round(document.getElementById('rail').getBoundingClientRect().width) === 536`, 10*time.Second)
}

func TestBrowserCommentDraftHighlightAndReplyEnter(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	stub := newStubBackend()
	tc := newServerTestWithBackend(t, "# Doc\n\nDraft target and reply target.\n", stub)
	if _, err := tc.mgr.CreateComment(context.Background(), tc.sessionID, session.Selection{Start: 0, End: 4}, "Existing comment"); err != nil {
		t.Fatal(err)
	}
	items, _ := tc.store.ListQueueItems(tc.sessionID)
	for _, it := range items {
		_ = tc.store.SetQueueFailed(it.ID, "parked for test")
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1400, 900),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 45*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "document loaded", `document.getElementById('document').textContent.includes('Draft target')`, 10*time.Second)

	selectText := func(text string) string {
		return fmt.Sprintf(`(() => {
			const root = document.getElementById('document');
			const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
			let node = null;
			while ((node = walker.nextNode())) {
				if (node.nodeValue.includes(%q)) break;
				node = null;
			}
			if (!node) return false;
			const start = node.nodeValue.indexOf(%q);
			const range = document.createRange();
			range.setStart(node, start);
			range.setEnd(node, start + %d);
			const sel = window.getSelection();
			sel.removeAllRanges();
			sel.addRange(range);
			root.dispatchEvent(new MouseEvent('mouseup', {bubbles: true}));
			return true;
		})()`, text, text, len(text))
	}
	if !evalBool(t, ctx, selectText("Draft target")) {
		t.Fatal("could not select draft text")
	}
	waitBrowser(t, ctx, "comment action visible", `!document.getElementById('selection-popover').hidden && document.querySelector('#selection-popover .btn.primary')?.textContent === 'Comment'`, 5*time.Second)
	if !evalBool(t, ctx, `(() => { document.querySelector('#selection-popover .btn.primary').click(); return true; })()`) {
		t.Fatal("could not open comment form")
	}
	waitBrowser(t, ctx, "draft highlight while composing", `!!document.querySelector('#selection-popover textarea') && window.CSS?.highlights?.has('trees-draft') === true && document.querySelector('#selection-popover .comment-hint')?.textContent.includes('Enter sends')`, 5*time.Second)

	if !evalBool(t, ctx, `(() => {
		const ta = document.querySelector('#selection-popover textarea');
		ta.focus();
		ta.value = 'Saved draft text';
		ta.dispatchEvent(new Event('input', {bubbles: true}));
		return true;
	})()`) {
		t.Fatal("could not type draft")
	}
	waitBrowser(t, ctx, "draft highlight while typing", `window.CSS?.highlights?.has('trees-draft') === true`, 5*time.Second)
	waitForTest(t, 3*time.Second, "draft saved in store", func() bool {
		drafts, _ := tc.store.ListCommentDrafts(tc.sessionID)
		return len(drafts) == 1 && drafts[0].Text == "Saved draft text"
	})
	if !evalBool(t, ctx, `(() => { [...document.querySelectorAll('#selection-popover .btn')].find((b) => b.textContent === 'Cancel').click(); return true; })()`) {
		t.Fatal("could not cancel draft")
	}
	waitBrowser(t, ctx, "draft saved after cancel", `document.getElementById('selection-popover').hidden && window.CSS?.highlights?.has('trees-draft') === false && Array.from(window.CSS?.highlights?.keys?.() || []).some((k) => String(k).startsWith('trees-draft'))`, 5*time.Second)
	waitForTest(t, 3*time.Second, "cancelled draft stored", func() bool {
		drafts, _ := tc.store.ListCommentDrafts(tc.sessionID)
		return len(drafts) == 1 && drafts[0].Text == "Saved draft text"
	})

	if _, err := chromedp.Run(ctx, chromedp.Reload()); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "saved draft projected after reload", `document.getElementById('document').textContent.includes('Draft target') && Array.from(window.CSS?.highlights?.keys?.() || []).some((k) => String(k).startsWith('trees-draft'))`, 10*time.Second)
	if !evalBool(t, ctx, `(() => {
		const root = document.getElementById('document');
		const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
		let node = null;
		while ((node = walker.nextNode())) {
			if (node.nodeValue.includes('Draft target')) break;
			node = null;
		}
		if (!node) return false;
		const start = node.nodeValue.indexOf('Draft target');
		const range = document.createRange();
		range.setStart(node, start);
		range.setEnd(node, start + 'Draft target'.length);
		const rect = range.getBoundingClientRect();
		const opts = {bubbles: true, clientX: rect.left + 2, clientY: rect.top + rect.height / 2};
		root.dispatchEvent(new MouseEvent('mousedown', opts));
		root.dispatchEvent(new MouseEvent('mouseup', opts));
		root.dispatchEvent(new MouseEvent('click', opts));
		return true;
	})()`) {
		t.Fatal("could not click saved draft highlight")
	}
	waitBrowser(t, ctx, "draft restored by clicking highlight", `document.querySelector('#selection-popover textarea')?.value === 'Saved draft text' && window.CSS?.highlights?.has('trees-draft') === true`, 5*time.Second)
	time.Sleep(100 * time.Millisecond)
	if !evalBool(t, ctx, `!document.getElementById('selection-popover').hidden && document.querySelector('#selection-popover textarea')?.value === 'Saved draft text' && window.CSS?.highlights?.has('trees-draft') === true`) {
		t.Fatal("draft form disappeared after clicking saved draft highlight")
	}
	if !evalBool(t, ctx, `(() => {
		const ta = document.querySelector('#selection-popover textarea');
		ta.dispatchEvent(new KeyboardEvent('keydown', {key: 'Enter', bubbles: true, cancelable: true}));
		return true;
	})()`) {
		t.Fatal("could not submit restored draft with Enter")
	}
	waitBrowser(t, ctx, "draft cleared after submit", `document.getElementById('selection-popover').hidden && !Array.from(window.CSS?.highlights?.keys?.() || []).some((k) => String(k).startsWith('trees-draft')) && document.getElementById('threads').textContent.includes('Saved draft text')`, 5*time.Second)
	waitForTest(t, 3*time.Second, "submitted draft deleted", func() bool {
		drafts, _ := tc.store.ListCommentDrafts(tc.sessionID)
		return len(drafts) == 0
	})

	if !evalBool(t, ctx, selectText("Draft target")) {
		t.Fatal("could not select text for discard")
	}
	waitBrowser(t, ctx, "comment action visible for discard", `!document.getElementById('selection-popover').hidden && document.querySelector('#selection-popover .btn.primary')?.textContent === 'Comment'`, 5*time.Second)
	if !evalBool(t, ctx, `(() => {
		document.querySelector('#selection-popover .btn.primary').click();
		const ta = document.querySelector('#selection-popover textarea');
		ta.value = 'Discard this draft';
		ta.dispatchEvent(new Event('input', {bubbles: true}));
		[...document.querySelectorAll('#selection-popover .btn')].find((b) => b.textContent === 'Discard').click();
		return true;
	})()`) {
		t.Fatal("could not discard draft")
	}
	waitBrowser(t, ctx, "draft discard clears highlight and storage", `document.getElementById('selection-popover').hidden && !Array.from(window.CSS?.highlights?.keys?.() || []).some((k) => String(k).startsWith('trees-draft'))`, 5*time.Second)
	waitForTest(t, 3*time.Second, "discarded draft deleted", func() bool {
		drafts, _ := tc.store.ListCommentDrafts(tc.sessionID)
		return len(drafts) == 0
	})

}

func TestBrowserReplyEnter(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome/Chromium available for browser test")
	}
	stub := newStubBackend()
	tc := newServerTestWithBackend(t, "# Doc\n\nReply target.\n", stub)
	if _, err := tc.mgr.CreateComment(context.Background(), tc.sessionID, session.Selection{Start: 0, End: 4}, "Existing comment"); err != nil {
		t.Fatal(err)
	}
	items, _ := tc.store.ListQueueItems(tc.sessionID)
	for _, it := range items {
		_ = tc.store.SetQueueFailed(it.ID, "parked for test")
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(chrome),
		chromedp.UserDataDir(t.TempDir()),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.WindowSize(1400, 900),
	)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 45*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Run(ctx, chromedp.Navigate(tc.httpSrv.URL)); err != nil {
		t.Fatal(err)
	}
	waitBrowser(t, ctx, "reply form visible", `!!document.querySelector('.thread-card .reply-form textarea') && document.querySelector('.thread-card .reply-form .comment-hint')?.textContent.includes('Enter sends')`, 10*time.Second)

	if !evalBool(t, ctx, `(() => {
		const ta = document.querySelector('.thread-card .reply-form textarea');
		ta.focus();
		ta.value = 'Line one';
		ta.dispatchEvent(new KeyboardEvent('keydown', {key: 'Enter', shiftKey: true, bubbles: true, cancelable: true}));
		return true;
	})()`) {
		t.Fatal("could not press Shift+Enter in reply form")
	}
	time.Sleep(150 * time.Millisecond)
	if !evalBool(t, ctx, `(() => ![...document.querySelectorAll('.thread-card .msg.user')].some((m) => m.textContent.includes('Line one')) && document.querySelector('.thread-card .reply-form textarea')?.value === 'Line one')()`) {
		t.Fatal("Shift+Enter submitted the reply instead of keeping it in the textarea")
	}
	if !evalBool(t, ctx, `(() => {
		document.querySelector('.thread-card .reply-form textarea').dispatchEvent(new KeyboardEvent('keydown', {key: 'Enter', bubbles: true, cancelable: true}));
		return true;
	})()`) {
		t.Fatal("could not press Enter in reply form")
	}
	waitBrowser(t, ctx, "reply sent with Enter", `[...document.querySelectorAll('.thread-card .msg.user')].some((m) => m.textContent.includes('Line one')) && !document.querySelector('.thread-card .reply-form textarea')?.value`, 5*time.Second)
}
