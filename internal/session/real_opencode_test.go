package session

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"trees/internal/store"
)

// TestRealOpenCodeSpike is an opt-in smoke test against a real installed
// OpenCode server with a fake OpenAI-compatible model. Run with:
//
//	TREES_OPENCODE_SPIKE=1 go test ./internal/session -run TestRealOpenCodeSpike -v
func TestRealOpenCodeSpike(t *testing.T) {
	if os.Getenv("TREES_OPENCODE_SPIKE") != "1" {
		t.Skip("set TREES_OPENCODE_SPIKE=1 to run the real OpenCode spike")
	}
	if _, err := exec.LookPath("opencode"); err != nil {
		t.Skip("opencode not installed")
	}

	// Temp isolated OpenCode config data directories.
	xdgConfig := t.TempDir()
	xdgData := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("OPENCODE_DISABLE_MODELS_FETCH", "1")

	repo := filepath.Join(t.TempDir(), "repo with space")
	ref := filepath.Join(t.TempDir(), "ref with space")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ref, 0o755); err != nil {
		t.Fatal(err)
	}
	docPath := filepath.Join(repo, "docs dir", "doc with space.md")
	if err := os.MkdirAll(filepath.Dir(docPath), 0o755); err != nil {
		t.Fatal(err)
	}
	original := "# Doc\n\nHello target wording here.\n"
	if err := os.WriteFile(docPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ref, "info.txt"), []byte("REFERENCE_SECRET_42\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fake := newFakeLLM(t, docPath, filepath.Join(ref, "info.txt"))

	// Write user-style provider config pointing at the fake model.
	cfgDir := filepath.Join(xdgConfig, "opencode")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"model":   map[string]any{"providerID": "fake", "model": "fake-model"},
		"providers": map[string]any{
			"fake": map[string]any{
				"name":    "Fake Local",
				"package": "@opencode/ai/providers/openai-compatible",
				"settings": map[string]any{
					"baseURL":      fake.URL + "/v1",
					"apiKey":       "fake-key",
					"timeout":      30000,
					"chunkTimeout": 30000,
				},
				"models": map[string]any{
					"fake-model": map[string]any{
						"name":         "Fake Model",
						"capabilities": map[string]any{"tools": true, "input": []string{"text"}, "output": []string{"text"}},
						"limit":        map[string]any{"context": 100000, "output": 10000},
					},
				},
			},
		},
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(filepath.Join(cfgDir, "opencode.jsonc"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	backend := NewManagedBackend(st, "opencode")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	mgr := NewManager(Options{Store: st, Backend: backend, PollInterval: 50 * time.Millisecond, RunPollInterval: 100 * time.Millisecond})
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Close(context.Background())
	sess, err := mgr.OpenSession(ctx, docPath, repo, []store.Repo{{Alias: "ref", Path: ref}})
	if err != nil {
		t.Fatal(err)
	}

	// 1. A comment gets an answer through OpenCode.
	sel := Selection{Start: strings.Index(original, "target"), End: strings.Index(original, "target") + len("target")}
	th, err := mgr.CreateComment(ctx, sess.ID, sel, "Hello agent")
	if err != nil {
		t.Fatal(err)
	}
	item := th.QueueItems[0].ID
	waitFor(t, 40*time.Second, "first item done", func() bool {
		it, _ := st.GetQueueItem(item)
		return it != nil && (it.State == "done" || it.State == "failed")
	})
	if got := envItemState(st, item); got != "done" {
		t.Fatalf("first item state=%s err=%s", got, envItemError(st, item))
	}
	tv := threadView(t, mgr, th.ID)
	if len(tv.Messages) < 2 || !strings.Contains(tv.Messages[len(tv.Messages)-1].Body, "Fake answer") {
		t.Fatalf("first answer messages = %+v", tv.Messages)
	}
	sessRec, _ := st.GetSession(sess.ID)
	ocID := sessRec.OpenCodeSessionID
	if ocID == "" {
		t.Fatal("no OpenCode session id stored")
	}

	// 2. Follow-up continues the same OpenCode session (history present).
	th2, err := mgr.Reply(ctx, th.ID, "Follow up question", nil)
	if err != nil || len(th2.QueueItems) < 2 {
		t.Fatalf("reply: %+v %v", th2, err)
	}
	followItem := th2.QueueItems[1].ID
	waitFor(t, 40*time.Second, "follow-up done", func() bool {
		it, _ := st.GetQueueItem(followItem)
		return it != nil && (it.State == "done" || it.State == "failed")
	})
	if got := envItemState(st, followItem); got != "done" {
		t.Fatalf("follow-up state=%s err=%s", got, envItemError(st, followItem))
	}
	if !fake.sawHistory("Follow up question") {
		t.Errorf("OpenCode session did not carry prior conversation history")
	}

	// 2b. Chat shares the same OpenCode session and sees the comment exchange.
	chatView, err := mgr.CreateChatMessage(ctx, sess.ID, "Chat after comment")
	if err != nil {
		t.Fatal(err)
	}
	chatItem := chatView.QueueItems[0].ID
	waitFor(t, 40*time.Second, "chat done", func() bool {
		it, _ := st.GetQueueItem(chatItem)
		return it != nil && (it.State == "done" || it.State == "failed")
	})
	if got := envItemState(st, chatItem); got != "done" {
		t.Fatalf("chat state=%s err=%s", got, envItemError(st, chatItem))
	}
	if !fake.sawHistory("Chat after comment") {
		t.Errorf("chat request did not carry prior comment context; requests:\n%s", fake.dump())
	}
	chatView, err = mgr.ChatThread(ctx, sess.ID)
	if err != nil || len(chatView.Messages) != 2 || !strings.Contains(chatView.Messages[1].Body, "Fake answer") {
		t.Fatalf("chat messages = %+v (%v)", chatView, err)
	}
	if sessRecChat, _ := st.GetSession(sess.ID); sessRecChat.OpenCodeSessionID != ocID {
		t.Errorf("chat changed OpenCode session id: %q -> %q", ocID, sessRecChat.OpenCodeSessionID)
	}

	// 3. An agent edit is applied, revisioned and re-anchored.
	th3, err := mgr.CreateComment(ctx, sess.ID, sel, "EDIT_TARGET")
	if err != nil {
		t.Fatal(err)
	}
	editItem := th3.QueueItems[0].ID
	waitFor(t, 40*time.Second, "edit item done", func() bool {
		it, _ := st.GetQueueItem(editItem)
		return it != nil && (it.State == "done" || it.State == "failed")
	})
	if got := envItemState(st, editItem); got != "done" {
		t.Fatalf("edit item state=%s err=%s", got, envItemError(st, editItem))
	}
	disk, _ := os.ReadFile(docPath)
	if !strings.Contains(string(disk), "new wording") {
		t.Fatalf("agent edit not applied to document: %q", disk)
	}
	revs, _ := mgr.ListRevisions(ctx, sess.ID)
	if len(revs) < 2 || revs[0].Source != "agent" || revs[0].ProducingQueueItemID != editItem {
		t.Errorf("revisions after edit = %+v", revs)
	}

	// 4. Reference repository read succeeds; outside read is denied, not asked.
	th4, err := mgr.CreateComment(ctx, sess.ID, sel, "READ_REF")
	if err != nil {
		t.Fatal(err)
	}
	refItem := th4.QueueItems[0].ID
	waitFor(t, 40*time.Second, "ref read done", func() bool {
		it, _ := st.GetQueueItem(refItem)
		return it != nil && (it.State == "done" || it.State == "failed")
	})
	if got := envItemState(st, refItem); got != "done" {
		t.Fatalf("ref read state=%s err=%s", got, envItemError(st, refItem))
	}
	tv4 := threadView(t, mgr, th4.ID)
	if !strings.Contains(tv4.Messages[len(tv4.Messages)-1].Body, "REFERENCE_SECRET_42") {
		t.Errorf("reference read answer = %q; messages=%+v; item=%+v", tv4.Messages[len(tv4.Messages)-1].Body, tv4.Messages, tv4.QueueItems[0])
	}
	// After edit, the old quote moved; anchor may need re-resolving; use fresh selection if needed.
	cur, _ := os.ReadFile(docPath)
	sel2 := Selection{Start: strings.Index(string(cur), "target"), End: strings.Index(string(cur), "target") + len("target")}
	if sel2.Start < 0 {
		sel2 = Selection{Start: 0, End: len("# Doc")}
	}
	th5, err := mgr.CreateComment(ctx, sess.ID, sel2, "READ_OUTSIDE")
	if err != nil {
		t.Fatal(err)
	}
	outItem := th5.QueueItems[0].ID
	waitFor(t, 40*time.Second, "outside read done", func() bool {
		it, _ := st.GetQueueItem(outItem)
		return it != nil && (it.State == "done" || it.State == "failed")
	})
	if got := envItemState(st, outItem); got != "done" {
		t.Fatalf("outside read state=%s err=%s", got, envItemError(st, outItem))
	}
	tv5 := threadView(t, mgr, th5.ID)
	if !fake.sawToolPermissionDenied("READ_OUTSIDE") {
		t.Errorf("outside read was not denied by permissions: messages=%+v item=%+v requests=%s", tv5.Messages, tv5.QueueItems[0], fake.dump())
	}
	if tv5.QueueItems[0].Attention != nil {
		t.Errorf("out-of-scope action parked for permission instead of being denied: %+v", tv5.QueueItems[0].Attention)
	}

	// 5. Stop the managed OpenCode server while idle; next comment resumes the
	// stored OpenCode session with its history.
	if err := backend.StopServer(sess.ID); err != nil {
		t.Fatal(err)
	}
	cur, _ = os.ReadFile(docPath)
	sel3 := sel2
	th6, err := mgr.CreateComment(ctx, sess.ID, sel3, "After resume")
	if err != nil {
		t.Fatal(err)
	}
	resumeItem := th6.QueueItems[0].ID
	waitFor(t, 40*time.Second, "resume item done", func() bool {
		it, _ := st.GetQueueItem(resumeItem)
		return it != nil && (it.State == "done" || it.State == "failed")
	})
	if got := envItemState(st, resumeItem); got != "done" {
		t.Fatalf("resume state=%s err=%s", got, envItemError(st, resumeItem))
	}
	sessRec2, _ := st.GetSession(sess.ID)
	if sessRec2.OpenCodeSessionID != ocID {
		t.Errorf("OpenCode session id changed after resume: %q -> %q", ocID, sessRec2.OpenCodeSessionID)
	}
	if !fake.sawHistory("After resume") {
		t.Errorf("resumed session lost conversation history")
	}
}

func envItemState(st *store.Store, id string) string {
	it, err := st.GetQueueItem(id)
	if err != nil {
		return "missing"
	}
	return it.State
}
func envItemError(st *store.Store, id string) string {
	it, err := st.GetQueueItem(id)
	if err != nil {
		return err.Error()
	}
	return it.Error
}
func threadView(t *testing.T, mgr *Manager, id string) *ThreadView {
	t.Helper()
	tv, err := mgr.ThreadView(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tv
}

// fakeLLM is a minimal OpenAI-compatible streaming server that drives OpenCode
// tools (edit, read) based on the comment text.
type fakeLLM struct {
	*httptest.Server
	docPath string
	refPath string
	mu      sync.Mutex
	reqs    [][]map[string]any
}

func newFakeLLM(t *testing.T, docPath, refPath string) *fakeLLM {
	f := &fakeLLM{docPath: docPath, refPath: refPath}
	f.Server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeLLM) sawToolPermissionDenied(marker string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, req := range f.reqs {
		lastUser := -1
		for i, m := range req {
			if m["role"] == "user" && strings.Contains(fmt.Sprint(m["content"]), marker) {
				lastUser = i
			}
		}
		if lastUser < 0 {
			continue
		}
		for _, m := range req[lastUser+1:] {
			if m["role"] == "tool" {
				c := strings.ToLower(fmt.Sprint(m["content"]))
				if strings.Contains(c, "permission") || strings.Contains(c, "denied") || strings.Contains(c, "not allowed") {
					return true
				}
			}
		}
	}
	return false
}

func (f *fakeLLM) dump() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for i, req := range f.reqs {
		fmt.Fprintf(&b, "[%d]", i)
		for _, m := range req {
			role := fmt.Sprint(m["role"])
			content := fmt.Sprint(m["content"])
			if len(content) > 160 {
				content = content[:160] + "..."
			}
			tc, _ := json.Marshal(m["tool_calls"])
			if string(tc) == "null" {
				tc = nil
			}
			fmt.Fprintf(&b, " %s(%s)", role, content)
			if tc != nil {
				fmt.Fprintf(&b, "+call(%s)", tc)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (f *fakeLLM) sawHistory(marker string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, req := range f.reqs {
		msgs := req
		var foundUser bool
		var foundAssistant bool
		var foundMarker bool
		for _, m := range msgs {
			role, _ := m["role"].(string)
			content := fmt.Sprint(m["content"])
			if role == "user" && strings.Contains(content, "First comment") || role == "user" && strings.Contains(content, "Hello agent") {
				foundUser = true
			}
			if role == "assistant" && strings.Contains(content, "Fake answer") {
				foundAssistant = true
			}
			if role == "user" && strings.Contains(content, marker) {
				foundMarker = true
			}
		}
		if foundMarker && foundUser && foundAssistant {
			return true
		}
	}
	// The marker itself may be the first user message after the system prompt in
	// a resumed session whose prior turns appear as earlier user/assistant pairs.
	for _, req := range f.reqs {
		var markerIdx, priorUserIdx, priorAssistantIdx = -1, -1, -1
		for i, m := range req {
			role, _ := m["role"].(string)
			content := fmt.Sprint(m["content"])
			if role == "user" && strings.Contains(content, marker) {
				markerIdx = i
			}
			if role == "user" && (strings.Contains(content, "Hello agent") || strings.Contains(content, "First comment") || strings.Contains(content, "EDIT_TARGET") || strings.Contains(content, "READ_")) && !strings.Contains(content, marker) {
				priorUserIdx = i
			}
			if role == "assistant" && strings.Contains(content, "Fake answer") {
				priorAssistantIdx = i
			}
		}
		if markerIdx > priorUserIdx && priorUserIdx >= 0 && priorAssistantIdx >= 0 {
			// History precedes or is included in the request containing marker.
			return true
		}
	}
	return false
}

func (f *fakeLLM) handle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string           `json:"model"`
		Messages []map[string]any `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	f.reqs = append(f.reqs, req.Messages)
	f.mu.Unlock()

	lastUser := ""
	lastUserIdx := -1
	for i, m := range req.Messages {
		if m["role"] == "user" {
			lastUser = fmt.Sprint(m["content"])
			lastUserIdx = i
		}
	}
	hasToolResult := false
	toolResult := ""
	for _, m := range req.Messages[lastUserIdx+1:] {
		if m["role"] == "tool" {
			hasToolResult = true
			toolResult = fmt.Sprint(m["content"])
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	send := func(obj any) {
		b, _ := json.Marshal(obj)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
	sendChunk := func(delta map[string]any, finish any) {
		send(map[string]any{
			"id": "chatcmpl-test", "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		})
	}
	if !hasToolResult && strings.Contains(lastUser, "Comment:") {
		commentLine := lastUser
		if i := strings.Index(commentLine, "Comment:"); i >= 0 {
			commentLine = commentLine[i:]
		}
		var name, args string
		switch {
		case strings.Contains(commentLine, "EDIT_TARGET"):
			name = "edit"
			a, _ := json.Marshal(map[string]any{"path": f.docPath, "oldString": "target wording", "newString": "new wording"})
			args = string(a)
		case strings.Contains(commentLine, "READ_REF"):
			name = "read"
			a, _ := json.Marshal(map[string]any{"path": f.refPath})
			args = string(a)
		case strings.Contains(commentLine, "READ_OUTSIDE"):
			name = "read"
			a, _ := json.Marshal(map[string]any{"path": "/etc/hostname"})
			args = string(a)
		}
		if name != "" {
			sendChunk(map[string]any{
				"role":       "assistant",
				"tool_calls": []any{map[string]any{"index": 0, "id": "call_" + name + "1", "type": "function", "function": map[string]any{"name": name, "arguments": args}}},
			}, nil)
			sendChunk(map[string]any{}, "tool_calls")
			fmt.Fprint(w, "data: [DONE]\n\n")
			if fl != nil {
				fl.Flush()
			}
			return
		}
	}
	text := "Fake answer: done"
	switch {
	case hasToolResult && strings.Contains(lastUser, "READ_REF"):
		text = "Fake answer: " + toolResult
	case hasToolResult && strings.Contains(lastUser, "READ_OUTSIDE"):
		if strings.Contains(strings.ToLower(toolResult), "permission") || strings.Contains(toolResult, "denied") || strings.Contains(toolResult, "not allowed") {
			text = "Denied"
		} else {
			text = "Unexpected tool result: " + toolResult
		}
	case hasToolResult && strings.Contains(lastUser, "EDIT_TARGET"):
		text = "Fake answer: edited"
	default:
		if strings.Contains(lastUser, "Follow up") {
			text = "Fake answer: follow-up"
		} else if strings.Contains(lastUser, "After resume") {
			text = "Fake answer: resumed"
		} else if strings.Contains(lastUser, "Hello agent") {
			text = "Fake answer: hello"
		}
	}
	sendChunk(map[string]any{"role": "assistant", "content": text}, nil)
	sendChunk(map[string]any{}, "stop")
	fmt.Fprint(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}
