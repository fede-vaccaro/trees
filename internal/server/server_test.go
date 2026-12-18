package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mdreview/internal/session"
	"mdreview/internal/store"
)

type serverTest struct {
	t         *testing.T
	dir       string
	repo      string
	docPath   string
	store     *store.Store
	mgr       *session.Manager
	hub       *EventHub
	srv       *Server
	httpSrv   *httptest.Server
	sessionID string
	token     string
	cookie    *http.Cookie
}

func newServerTest(t *testing.T, content string) *serverTest {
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
	return startServerTest(t, dir, repo, docPath)
}

func startServerTest(t *testing.T, dir, repo, docPath string) *serverTest {
	t.Helper()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	hub := NewEventHub()
	mgr := session.NewManager(session.Options{Store: st, OnEvent: hub.Publish})
	ctx := context.Background()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	sess, err := mgr.OpenSession(ctx, docPath, repo, nil)
	if err != nil {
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

func (tc *serverTest) do(method, path string, body any, withCookie bool) (*http.Response, []byte) {
	tc.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, tc.httpSrv.URL+path, r)
	if err != nil {
		tc.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withCookie {
		req.AddCookie(tc.cookie)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		tc.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func decode[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return v
}

func TestIndexTokenAndAuth(t *testing.T) {
	tc := newServerTest(t, "# Title\n\nHello world.\n")
	resp, body := tc.do("GET", "/", nil, false)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "/static/main.js") {
		t.Fatalf("index status=%d body=%s", resp.StatusCode, body)
	}
	resp, _ = tc.do("GET", "/static/main.js", nil, false)
	if resp.StatusCode != 200 {
		t.Errorf("static js status=%d", resp.StatusCode)
	}
	resp, _ = tc.do("GET", "/static/styles.css", nil, false)
	if resp.StatusCode != 200 {
		t.Errorf("static css status=%d", resp.StatusCode)
	}
	// Mutating requests need the cookie.
	resp, _ = tc.do("POST", "/api/sessions/"+tc.sessionID+"/threads", map[string]any{"start": 0, "end": 5, "comment": "x"}, false)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("mutation without token = %d", resp.StatusCode)
	}
	resp, _ = tc.do("GET", "/api/events", nil, false)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("events without token = %d", resp.StatusCode)
	}
	// Document view.
	resp, body = tc.do("GET", "/api/sessions/"+tc.sessionID+"/document", nil, false)
	if resp.StatusCode != 200 {
		t.Fatalf("doc status=%d %s", resp.StatusCode, body)
	}
	view := decode[session.DocumentView](t, body)
	if !strings.Contains(view.HTML, `data-leaf`) || len(view.Map.Leaves) == 0 || view.RevisionID == "" {
		t.Errorf("view invalid: html=%q leaves=%d rev=%q", view.HTML[:min(len(view.HTML), 80)], len(view.Map.Leaves), view.RevisionID)
	}
}

func TestThreadsAPIRevisionsAndSSE(t *testing.T) {
	content := "# Doc\n\nHello target world.\n"
	tc := newServerTest(t, content)

	// Subscribe to SSE.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	evReq, _ := http.NewRequestWithContext(ctx, "GET", tc.httpSrv.URL+"/api/events", nil)
	evReq.AddCookie(tc.cookie)
	evResp, err := http.DefaultClient.Do(evReq)
	if err != nil {
		t.Fatal(err)
	}
	defer evResp.Body.Close()
	if evResp.StatusCode != 200 {
		t.Fatalf("events status=%d", evResp.StatusCode)
	}
	evLines := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(evResp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data:") {
				select {
				case evLines <- line:
				default:
				}
			}
		}
	}()

	// Create a comment.
	start := strings.Index(content, "target")
	resp, body := tc.do("POST", "/api/sessions/"+tc.sessionID+"/threads", map[string]any{
		"start": start, "end": start + len("target"), "comment": "First comment",
	}, true)
	if resp.StatusCode != 200 {
		t.Fatalf("create comment status=%d %s", resp.StatusCode, body)
	}
	th := decode[session.ThreadView](t, body)
	if th.Anchor.Quote != "target" || len(th.QueueItems) != 1 || th.QueueItems[0].State != "queued" {
		t.Fatalf("thread = %+v", th)
	}
	// SSE should deliver a change event.
	select {
	case line := <-evLines:
		if !strings.Contains(line, tc.sessionID) && !strings.Contains(line, "hello") {
			t.Errorf("unexpected SSE line %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Error("no SSE event received")
	}
	// List threads.
	resp, body = tc.do("GET", "/api/sessions/"+tc.sessionID+"/threads", nil, false)
	threads := decode[struct{ Threads []session.ThreadView }](t, body)
	if resp.StatusCode != 200 || len(threads.Threads) != 1 {
		t.Fatalf("threads = %+v", threads)
	}
	// Reply and edit queue comment.
	resp, body = tc.do("POST", "/api/threads/"+th.ID+"/replies", map[string]any{"comment": "Follow up"}, true)
	if resp.StatusCode != 200 {
		t.Fatalf("reply status=%d %s", resp.StatusCode, body)
	}
	th2 := decode[session.ThreadView](t, body)
	if len(th2.QueueItems) != 2 {
		t.Fatalf("reply thread = %+v", th2)
	}
	resp, body = tc.do("PATCH", "/api/queue-items/"+th2.QueueItems[1].ID, map[string]any{"comment": "Edited follow up"}, true)
	if resp.StatusCode != 200 {
		t.Fatalf("edit queue comment status=%d %s", resp.StatusCode, body)
	}
	// Resolve and reopen.
	resp, body = tc.do("PATCH", "/api/threads/"+th.ID, map[string]any{"status": "resolved"}, true)
	if resp.StatusCode != 200 {
		t.Fatalf("resolve status=%d %s", resp.StatusCode, body)
	}
	if decode[session.ThreadView](t, body).Status != "resolved" {
		t.Error("thread not resolved")
	}
	resp, body = tc.do("PATCH", "/api/threads/"+th.ID, map[string]any{"status": "open"}, true)
	if resp.StatusCode != 200 || decode[session.ThreadView](t, body).Status != "open" {
		t.Errorf("reopen failed: %d %s", resp.StatusCode, body)
	}
	// Reanchor to a new selection.
	resp, body = tc.do("POST", "/api/threads/"+th.ID+"/anchor", map[string]any{"start": 0, "end": 5}, true)
	if resp.StatusCode != 200 || decode[session.ThreadView](t, body).Anchor.Quote != "Doc" {
		t.Errorf("reanchor failed: %d %s", resp.StatusCode, body)
	}

	// External edit -> new revision and anchor movement.
	edited := "# Doc\n\nHello big target world.\n"
	if err := os.WriteFile(tc.docPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := tc.mgr.SyncExternalNow(context.Background(), tc.sessionID); err != nil {
		t.Fatal(err)
	}
	resp, body = tc.do("GET", "/api/sessions/"+tc.sessionID+"/revisions", nil, false)
	revs := decode[struct{ Revisions []store.Revision }](t, body)
	if len(revs.Revisions) != 2 {
		t.Fatalf("revisions = %+v", revs)
	}
	initial := revs.Revisions[1]
	latest := revs.Revisions[0]
	if latest.Source != "external" {
		t.Errorf("external revision = %+v", latest)
	}
	resp, body = tc.do("GET", "/api/sessions/"+tc.sessionID+"/revisions/"+latest.ID, nil, false)
	detail := decode[session.RevisionDetail](t, body)
	if resp.StatusCode != 200 || !strings.Contains(detail.Content, "big") || len(detail.Diff) == 0 {
		t.Errorf("revision detail = %d %+v", resp.StatusCode, detail)
	}
	// Restore initial via API.
	resp, body = tc.do("POST", "/api/sessions/"+tc.sessionID+"/revisions/"+initial.ID+"/restore", nil, true)
	if resp.StatusCode != 200 {
		t.Fatalf("restore status=%d %s", resp.StatusCode, body)
	}
	disk, _ := os.ReadFile(tc.docPath)
	if string(disk) != content {
		t.Errorf("restored file = %q", disk)
	}
	resp, body = tc.do("GET", "/api/sessions/"+tc.sessionID+"/revisions", nil, false)
	revs = decode[struct{ Revisions []store.Revision }](t, body)
	if len(revs.Revisions) != 3 || revs.Revisions[0].RestoredFromID != initial.ID {
		t.Errorf("revisions after restore = %+v", revs)
	}
	// Open another document via API.
	otherPath := filepath.Join(tc.repo, "other.md")
	_ = os.WriteFile(otherPath, []byte("Other\n"), 0o644)
	resp, body = tc.do("POST", "/api/sessions", map[string]any{"documentPath": otherPath, "primaryRoot": tc.repo}, true)
	if resp.StatusCode != 200 {
		t.Fatalf("open other status=%d %s", resp.StatusCode, body)
	}
	opened := decode[struct{ Session store.Session }](t, body)
	if opened.Session.ID == tc.sessionID {
		t.Error("different doc reused session")
	}
}

func TestAssetsRestrictedToRepos(t *testing.T) {
	content := "![pic](img/pic.png)\n\n[local](notes/a.md)\n"
	tc := newServerTest(t, content)
	imgDir := filepath.Join(tc.repo, "docs", "img")
	_ = os.MkdirAll(imgDir, 0o755)
	_ = os.WriteFile(filepath.Join(imgDir, "pic.png"), []byte("\x89PNG\r\n"), 0o644)
	_ = os.WriteFile(filepath.Join(tc.repo, "docs", "notes.md"), []byte("note\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(tc.repo, "docs", "notes"), 0o755)
	_ = os.WriteFile(filepath.Join(tc.repo, "docs", "notes", "a.md"), []byte("a\n"), 0o644)

	resp, body := tc.do("GET", "/api/sessions/"+tc.sessionID+"/document", nil, false)
	view := decode[session.DocumentView](t, body)
	if !strings.Contains(view.HTML, "/asset?path=") {
		t.Errorf("asset URLs not rewritten: %s", view.HTML)
	}

	// Asset inside primary repo.
	resp, body = tc.do("GET", "/api/sessions/"+tc.sessionID+"/asset?path="+url.QueryEscape("img/pic.png"), nil, false)
	if resp.StatusCode != 200 || string(body) != "\x89PNG\r\n" {
		t.Errorf("local asset status=%d body=%q", resp.StatusCode, body)
	}
	// Reference repo added after open.
	refDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(refDir, "ref.txt"), []byte("reference"), 0o644)
	if err := tc.mgr.SetRepos(context.Background(), tc.sessionID, []store.Repo{{Alias: "ref", Path: refDir}}); err != nil {
		t.Fatal(err)
	}
	absRef := filepath.Join(refDir, "ref.txt")
	resp, body = tc.do("GET", "/api/sessions/"+tc.sessionID+"/asset?path="+url.QueryEscape(absRef), nil, false)
	if resp.StatusCode != 200 || string(body) != "reference" {
		t.Errorf("reference asset status=%d body=%q", resp.StatusCode, body)
	}
	// Outside all roots is refused.
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	_ = os.WriteFile(secret, []byte("secret"), 0o644)
	resp, _ = tc.do("GET", "/api/sessions/"+tc.sessionID+"/asset?path="+url.QueryEscape(secret), nil, false)
	if resp.StatusCode == 200 {
		t.Error("asset outside roots was served")
	}
	// Path traversal is refused.
	resp, _ = tc.do("GET", "/api/sessions/"+tc.sessionID+"/asset?path="+url.QueryEscape("../../../etc/passwd"), nil, false)
	if resp.StatusCode == 200 {
		t.Error("path traversal was served")
	}
	// Symlink escape is refused.
	link := filepath.Join(tc.repo, "docs", "link.txt")
	if err := os.Symlink(secret, link); err == nil {
		resp, _ = tc.do("GET", "/api/sessions/"+tc.sessionID+"/asset?path="+url.QueryEscape("link.txt"), nil, false)
		if resp.StatusCode == 200 {
			t.Error("symlink escape was served")
		}
	}
}
