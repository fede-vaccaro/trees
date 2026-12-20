package server

import (
	"context"
	"encoding/json"
	"errors"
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
	if err := st.SetOpenCodeSessionID(sess.ID, "ses_stub"); err != nil {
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
	waitForTest(t, 2*time.Second, "busy queue item", func() bool {
		items, _ := tc.store.ListUnfinishedQueueItems(tc.sessionID)
		return len(items) > 0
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
