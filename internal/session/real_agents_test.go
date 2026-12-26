package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

// realAgentLLM serves Chat Completions (pi, omp), Responses (Codex), and
// Anthropic Messages (claude). Prompt markers drive read/edit tool calls.
type realAgentLLM struct {
	*httptest.Server
	docPath string
	refPath string

	mu      sync.Mutex
	reqs    [][]string // flattened role:content per request
	rawReqs []string
	toolSeq int
}

func newRealAgentLLM(t *testing.T, docPath, refPath string) *realAgentLLM {
	f := &realAgentLLM{docPath: docPath, refPath: refPath}
	f.Server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.Close)
	return f
}

func (f *realAgentLLM) record(flat []string, raw string) {
	f.mu.Lock()
	f.reqs = append(f.reqs, flat)
	f.rawReqs = append(f.rawReqs, raw)
	f.mu.Unlock()
}

func (f *realAgentLLM) dump() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for i, raw := range f.rawReqs {
		if i < len(f.rawReqs)-3 {
			continue
		}
		if len(raw) > 1200 {
			raw = raw[:1200] + "..."
		}
		fmt.Fprintf(&b, "[%d] %s\n", i, raw)
	}
	return b.String()
}

func (f *realAgentLLM) sawHistory(marker, prior string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, req := range f.reqs {
		hasMarker, hasPrior := false, false
		for _, m := range req {
			if strings.Contains(m, marker) && !strings.Contains(m, prior) {
				hasMarker = true
			}
			if strings.Contains(m, prior) {
				hasPrior = true
			}
		}
		if hasMarker && hasPrior {
			return true
		}
	}
	return false
}

func flattenContent(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			if m, ok := b.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					parts = append(parts, t)
				}
				if t, ok := m["content"]; ok && m["type"] == "tool_result" {
					parts = append(parts, flattenContent(t))
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func (f *realAgentLLM) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	raw := string(body)
	if strings.HasSuffix(r.URL.Path, "/responses") {
		f.handleResponses(w, raw)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/messages") {
		f.handleAnthropic(w, raw)
		return
	}
	f.handleOpenAI(w, raw)
}

type toolResultInfo struct {
	text    string
	isError bool
}

func (f *realAgentLLM) decide(prompt string, toolResults []toolResultInfo) (toolName string, args map[string]any, text string) {
	inspect := func(name string, a map[string]any) bool {
		b, _ := json.Marshal(a)
		return strings.Contains(string(b), name)
	}
	_ = inspect
	if len(toolResults) > 0 {
		last := toolResults[len(toolResults)-1]
		switch {
		case strings.Contains(prompt, "READ_REF"):
			return "", nil, "Fake answer: ref=" + last.text
		case strings.Contains(prompt, "READ_OUTSIDE"):
			return "", nil, "Fake answer: outside=" + last.text
		case strings.Contains(prompt, "EDIT_TARGET"):
			return "", nil, "Fake answer: edited"
		}
	}
	switch {
	case strings.Contains(prompt, "EDIT_TARGET"):
		return "edit", nil, ""
	case strings.Contains(prompt, "READ_REF"):
		return "read", nil, ""
	case strings.Contains(prompt, "READ_OUTSIDE"):
		return "read", nil, ""
	}
	switch {
	case strings.Contains(prompt, "Follow up"):
		return "", nil, "Fake answer: follow-up"
	case strings.Contains(prompt, "After resume"):
		return "", nil, "Fake answer: resumed"
	default:
		return "", nil, "Fake answer: hello"
	}
}

func (f *realAgentLLM) handleOpenAI(w http.ResponseWriter, raw string) {
	var req struct {
		Model    string           `json:"model"`
		Messages []map[string]any `json:"messages"`
		Tools    []map[string]any `json:"tools"`
	}
	_ = json.Unmarshal([]byte(raw), &req)
	flat := make([]string, 0, len(req.Messages))
	prompt := ""
	var results []toolResultInfo
	for i, m := range req.Messages {
		role := fmt.Sprint(m["role"])
		content := flattenContent(m["content"])
		flat = append(flat, role+":"+content)
		if role == "user" && content != "" {
			prompt = content
			results = nil
			_ = i
		}
		if role == "tool" {
			results = append(results, toolResultInfo{text: content})
		}
	}
	f.record(flat, raw)

	editIsPatch := false
	for _, t := range req.Tools {
		fn, _ := t["function"].(map[string]any)
		if fn["name"] == "edit" {
			b, _ := json.Marshal(fn["parameters"])
			if strings.Contains(string(b), `"input"`) {
				editIsPatch = true
			}
		}
	}

	toolName, _, text := f.decide(prompt, results)
	switch toolName {
	case "edit":
		if editIsPatch {
			patch := "@@" + ":open " + f.docPath + "\n@@" + ":find\ntarget wording\n@@" + ":rep\nedited wording"
			returnOpenAITool(w, req.Model, "edit", map[string]any{"input": patch})
			return
		}
		returnOpenAITool(w, req.Model, "edit", map[string]any{
			"path":  f.docPath,
			"edits": []map[string]any{{"oldText": "target wording", "newText": "edited wording"}},
		})
		return
	case "read":
		path := f.refPath
		if strings.Contains(prompt, "READ_OUTSIDE") {
			path = "/etc/hostname"
		}
		returnOpenAITool(w, req.Model, "read", map[string]any{"path": path})
		return
	}
	returnOpenAIText(w, req.Model, text)
}

func openAISSEHeaders(w http.ResponseWriter) func(any) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	return func(obj any) {
		b, _ := json.Marshal(obj)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
}

func returnOpenAITool(w http.ResponseWriter, model, name string, args map[string]any) {
	send := openAISSEHeaders(w)
	a, _ := json.Marshal(args)
	send(map[string]any{
		"id": "chatcmpl-test", "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
			"role": "assistant",
			"tool_calls": []any{map[string]any{"index": 0, "id": "call_" + name + "1", "type": "function",
				"function": map[string]any{"name": name, "arguments": string(a)}}},
		}, "finish_reason": nil}},
	})
	send(map[string]any{
		"id": "chatcmpl-test", "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
	})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func returnOpenAIText(w http.ResponseWriter, model, text string) {
	send := openAISSEHeaders(w)
	send(map[string]any{
		"id": "chatcmpl-test", "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": text}, "finish_reason": nil}},
	})
	send(map[string]any{
		"id": "chatcmpl-test", "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
	})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func (f *realAgentLLM) handleAnthropic(w http.ResponseWriter, raw string) {
	var req struct {
		Model    string           `json:"model"`
		System   any              `json:"system"`
		Messages []map[string]any `json:"messages"`
		Tools    []map[string]any `json:"tools"`
	}
	_ = json.Unmarshal([]byte(raw), &req)
	flat := make([]string, 0, len(req.Messages)+1)
	flat = append(flat, "system:"+flattenContent(req.System))
	prompt := ""
	lastAssistant := -1
	for i, m := range req.Messages {
		role := fmt.Sprint(m["role"])
		content := m["content"]
		flat = append(flat, role+":"+flattenContent(content))
		if role == "assistant" {
			lastAssistant = i
		}
		candidate := ""
		switch c := content.(type) {
		case string:
			candidate = c
		case []any:
			for _, b := range c {
				bm, ok := b.(map[string]any)
				if !ok {
					continue
				}
				if bm["type"] == "text" {
					if t, ok := bm["text"].(string); ok {
						candidate = t
					}
				}
			}
		}
		if candidate != "" && (strings.Contains(candidate, "Document: ") || strings.Contains(candidate, "Chat message: ")) && !strings.Contains(candidate, "Write the title") {
			prompt = candidate
		}
	}
	// Collect tool results answering the most recent assistant tool_use
	// blocks, even when claude packs them into the same user message as the
	// next prompt text.
	wanted := map[string]bool{}
	if lastAssistant >= 0 {
		if blocks, ok := req.Messages[lastAssistant]["content"].([]any); ok {
			for _, b := range blocks {
				bm, ok := b.(map[string]any)
				if ok && bm["type"] == "tool_use" {
					wanted[fmt.Sprint(bm["id"])] = true
				}
			}
		}
	}
	var results []toolResultInfo
	if lastAssistant >= 0 && len(wanted) > 0 {
		for _, m := range req.Messages[lastAssistant+1:] {
			blocks, ok := m["content"].([]any)
			if !ok {
				continue
			}
			for _, b := range blocks {
				bm, ok := b.(map[string]any)
				if !ok || bm["type"] != "tool_result" {
					continue
				}
				if !wanted[fmt.Sprint(bm["tool_use_id"])] {
					continue
				}
				isErr, _ := bm["is_error"].(bool)
				results = append(results, toolResultInfo{text: flattenContent(bm["content"]), isError: isErr})
			}
		}
	}
	f.record(flat, raw)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	emit := func(event string, obj any) {
		b, _ := json.Marshal(obj)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if fl != nil {
			fl.Flush()
		}
	}
	emitMessageStart := func() {
		emit("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": "msg_test", "type": "message", "role": "assistant", "model": req.Model,
				"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
				"usage": map[string]any{"input_tokens": 10, "output_tokens": 1},
			},
		})
	}
	emitText := func(text string) {
		emitMessageStart()
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text}})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 5}})
		emit("message_stop", map[string]any{"type": "message_stop"})
	}
	emitTool := func(name string, args map[string]any) {
		f.mu.Lock()
		f.toolSeq++
		toolID := fmt.Sprintf("toolu_%d", f.toolSeq)
		f.mu.Unlock()
		emitMessageStart()
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": toolID, "name": name, "input": map[string]any{}}})
		a, _ := json.Marshal(args)
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(a)}})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 5}})
		emit("message_stop", map[string]any{"type": "message_stop"})
	}

	if prompt == "" {
		// Auxiliary claude request (e.g. title generation): plain text reply.
		emitText("Doc title")
		return
	}
	activePrompt := prompt
	latest := ""
	if len(results) > 0 {
		latest = results[len(results)-1].text
	}
	switch {
	case strings.Contains(activePrompt, "EDIT_TARGET"):
		if strings.Contains(latest, "has been updated") || strings.Contains(latest, "updated successfully") {
			emitText("Fake answer: edited")
			return
		}
		emitTool("Edit", map[string]any{"file_path": f.docPath, "old_string": "target wording", "new_string": "edited wording"})
		return
	case strings.Contains(activePrompt, "READ_REF"):
		if strings.Contains(latest, "REFERENCE_SECRET_42") {
			emitText("Fake answer: ref=" + latest)
			return
		}
		emitTool("Read", map[string]any{"file_path": f.refPath})
		return
	case strings.Contains(activePrompt, "READ_OUTSIDE"):
		if strings.Contains(latest, "blocked by trees agent policy") || strings.Contains(latest, "outside allowed repositories") {
			emitText("Fake answer: outside=" + latest)
			return
		}
		emitTool("Read", map[string]any{"file_path": "/etc/hostname"})
		return
	}
	_, _, text := f.decide(activePrompt, results)
	emitText(text)
}

func TestRealAgentCLIs(t *testing.T) {
	flavors := []struct {
		name string
		env  string
		bins []string
	}{
		{"pi", "TREES_PI_SPIKE", []string{"pi"}},
		{"omp", "TREES_OMP_SPIKE", []string{"omp"}},
		{"codex", "TREES_CODEX_SPIKE", []string{"codex"}},
		{"claude", "TREES_CLAUDE_SPIKE", []string{"claude"}},
	}
	for _, fl := range flavors {
		t.Run(fl.name, func(t *testing.T) {
			if os.Getenv(fl.env) != "1" {
				t.Skipf("set %s=1 to run the real %s agent test", fl.env, fl.name)
			}
			if _, err := exec.LookPath(fl.bins[0]); err != nil {
				t.Skipf("%s not installed", fl.bins[0])
			}
			runRealAgentCLI(t, fl.name)
		})
	}
}

func runRealAgentCLI(t *testing.T, flavor string) {
	t.Helper()

	repo := filepath.Join(t.TempDir(), "repo with space")
	ref := filepath.Join(t.TempDir(), "ref with space")
	os.MkdirAll(filepath.Join(repo, "docs dir"), 0o755)
	os.MkdirAll(ref, 0o755)
	docPath := filepath.Join(repo, "docs dir", "doc with space.md")
	if err := os.WriteFile(docPath, []byte("# Doc\n\nHello target wording here.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	refFile := filepath.Join(ref, "info.txt")
	if err := os.WriteFile(refFile, []byte("REFERENCE_SECRET_42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := newRealAgentLLM(t, docPath, refFile)

	origHome, _ := os.UserHomeDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	switch flavor {
	case "pi":
		// The pi launcher prepends its managed Node to PATH via $HOME; with an
		// isolated HOME, point PATH at the same Node 22 install explicitly.
		piNode := filepath.Join(origHome, ".local", "share", "pi-node", "current", "bin")
		if _, err := os.Stat(filepath.Join(piNode, "node")); err == nil {
			t.Setenv("PATH", piNode+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
		agentDir := filepath.Join(t.TempDir(), "pi-agent")
		os.MkdirAll(agentDir, 0o755)
		t.Setenv("PI_CODING_AGENT_DIR", agentDir)
		t.Setenv("TREES_PI_BIN", "pi")
		models := map[string]any{"providers": map[string]any{"fake": map[string]any{
			"baseUrl": fake.URL + "/v1", "api": "openai-completions", "apiKey": "fake-key",
			"models": []any{map[string]any{"id": "fake-model", "name": "Fake Model", "reasoning": true, "contextWindow": 100000, "maxTokens": 10000}},
		}}}
		b, _ := json.Marshal(models)
		os.WriteFile(filepath.Join(agentDir, "models.json"), b, 0o644)
		os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(`{"defaultProvider":"fake","defaultModel":"fake-model"}`), 0o644)
	case "omp":
		agentDir := filepath.Join(home, ".omp", "profiles", "trees", "agent")
		os.MkdirAll(agentDir, 0o755)
		t.Setenv("OMP_PROFILE", "trees")
		t.Setenv("TREES_OMP_BIN", "omp")
		os.Unsetenv("PI_CODING_AGENT_DIR")
		models := map[string]any{"providers": map[string]any{"fake": map[string]any{
			"baseUrl": fake.URL + "/v1", "api": "openai-completions", "apiKey": "fake-key",
			"models": []any{map[string]any{"id": "fake-model", "name": "Fake Model", "reasoning": true, "contextWindow": 100000, "maxTokens": 10000}},
		}}}
		b, _ := json.Marshal(models)
		os.WriteFile(filepath.Join(agentDir, "models.json"), b, 0o644)
		os.WriteFile(filepath.Join(agentDir, "config.yml"), []byte("modelRoles:\n  default: fake/fake-model\n"), 0o644)
	case "codex":
		t.Setenv("CODEX_HOME", home)
		t.Setenv("TREES_CODEX_BIN", "codex")
		cfg := fmt.Sprintf(`model_provider = "fake"
model = "gpt-5.4"
[model_providers.fake]
name = "Local"
base_url = "%s/v1"
wire_api = "responses"
`, fake.URL)
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
	case "claude":
		cfgDir := filepath.Join(home, ".claude")
		os.MkdirAll(cfgDir, 0o755)
		t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
		t.Setenv("ANTHROPIC_BASE_URL", fake.URL)
		t.Setenv("ANTHROPIC_API_KEY", "fake-key")
		t.Setenv("TREES_CLAUDE_BIN", "claude")
	}

	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	var backend AgentBackend
	switch flavor {
	case "pi", "omp":
		backend = NewPIBackend(st, flavor, dataDir)
	case "codex":
		backend = NewCodexBackend(st, dataDir)
	case "claude":
		backend = NewClaudeBackend(st, dataDir)
	}
	mgr := NewManager(Options{
		Store: st, Backend: backend, Agent: flavor,
		PollInterval: 20 * time.Millisecond, RunPollInterval: 20 * time.Millisecond,
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Close(c)
	}()

	sess, err := mgr.OpenSession(ctx, docPath, repo, []store.Repo{{Alias: "ref", Path: ref}})
	if err != nil {
		t.Fatal(err)
	}

	selectText := func(sub string) Selection {
		b, err := os.ReadFile(docPath)
		if err != nil {
			t.Fatal(err)
		}
		i := strings.Index(string(b), sub)
		if i < 0 {
			t.Fatalf("substring %q not found in %q", sub, string(b))
		}
		return Selection{Start: i, End: i + len(sub)}
	}
	waitDone := func(tv *ThreadView, timeout time.Duration) store.QueueItem {
		t.Helper()
		itemID := tv.QueueItems[0].ID
		var got store.QueueItem
		waitFor(t, timeout, "queue item "+itemID, func() bool {
			it, err := st.GetQueueItem(itemID)
			if err != nil {
				return false
			}
			got = *it
			return it.State == "done" || it.State == "failed" || it.State == "needs_attention"
		})
		if got.State != "done" {
			t.Fatalf("item %s state=%s error=%s attention=%s", got.ID, got.State, got.Error, got.AttentionJSON)
		}
		return got
	}
	agentReply := func(tv *ThreadView) string {
		t.Helper()
		th, err := mgr.ThreadView(ctx, tv.ID)
		if err != nil {
			t.Fatal(err)
		}
		for i := len(th.Messages) - 1; i >= 0; i-- {
			if th.Messages[i].Author == "agent" {
				return th.Messages[i].Body
			}
		}
		return ""
	}

	tv, err := mgr.CreateComment(ctx, sess.ID, selectText("target wording"), "First comment about the target")
	if err != nil {
		t.Fatal(err)
	}
	waitDone(tv, 60*time.Second)
	if reply := agentReply(tv); !strings.Contains(reply, "Fake answer") {
		t.Fatalf("first reply = %q", reply)
	}

	chat, err := mgr.CreateChatMessage(ctx, sess.ID, "Follow up question")
	if err != nil {
		t.Fatal(err)
	}
	waitDone(chat, 60*time.Second)
	if reply := agentReply(chat); !strings.Contains(reply, "Fake answer: follow-up") {
		t.Fatalf("follow-up reply = %q", reply)
	}
	if !fake.sawHistory("Follow up question", "First comment about the target") {
		t.Errorf("fake LLM did not see session history in follow-up request; reqs=%d", len(fake.reqs))
	}

	editTV, err := mgr.CreateComment(ctx, sess.ID, selectText("target wording"), "EDIT_TARGET please")
	if err != nil {
		t.Fatal(err)
	}
	waitDone(editTV, 60*time.Second)
	content, _ := os.ReadFile(docPath)
	if !strings.Contains(string(content), "edited wording") {
		t.Fatalf("document not edited: %q\nrequests:\n%s", string(content), fake.dump())
	}
	revs, _ := st.ListRevisions(sess.ID)
	agentRevs := 0
	for _, r := range revs {
		if r.Source == "agent" {
			agentRevs++
		}
	}
	if agentRevs < 1 {
		t.Fatalf("no agent revision recorded: %+v", revs)
	}

	refTV, err := mgr.CreateComment(ctx, sess.ID, selectText("edited wording"), "READ_REF")
	if err != nil {
		t.Fatal(err)
	}
	waitDone(refTV, 60*time.Second)
	if reply := agentReply(refTV); !strings.Contains(reply, "REFERENCE_SECRET_42") {
		t.Fatalf("reference reply = %q", reply)
	}

	outTV, err := mgr.CreateComment(ctx, sess.ID, selectText("edited wording"), "READ_OUTSIDE")
	if err != nil {
		t.Fatal(err)
	}
	waitDone(outTV, 60*time.Second)
	reply := agentReply(outTV)
	outsideNeedle := "outside allowed repositories"
	if flavor == "claude" {
		outsideNeedle = "blocked by trees agent policy"
	}
	if !strings.Contains(reply, outsideNeedle) {
		t.Fatalf("outside reply = %q, want %q", reply, outsideNeedle)
	}
	storedSess, _ := st.GetSession(sess.ID)
	if perms, _ := backend.Permissions(ctx, sess.ID, storedSess.AgentSessionID); len(perms) != 0 {
		t.Errorf("unexpected parked permissions = %+v", perms)
	}

	agentID := storedSess.AgentSessionID
	if agentID == "" {
		t.Fatal("no stored agent session id")
	}
	if stopper, ok := backend.(interface{ StopServer(string) error }); ok {
		if err := stopper.StopServer(sess.ID); err != nil {
			t.Fatal(err)
		}
	}
	resumeTV, err := mgr.CreateComment(ctx, sess.ID, selectText("edited wording"), "After resume")
	if err != nil {
		t.Fatal(err)
	}
	waitDone(resumeTV, 60*time.Second)
	if reply := agentReply(resumeTV); !strings.Contains(reply, "Fake answer: resumed") {
		t.Fatalf("resume reply = %q", reply)
	}
	storedAfter, _ := st.GetSession(sess.ID)
	if storedAfter.AgentSessionID != agentID {
		t.Errorf("agent session id changed after resume: %q -> %q", agentID, storedAfter.AgentSessionID)
	}
	if !fake.sawHistory("After resume", "First comment about the target") && !fake.sawHistory("After resume", "REFERENCE_SECRET_42") {
		t.Errorf("fake LLM did not see pre-restart history after resume; reqs=%d", len(fake.reqs))
	}
	if flavor == "codex" {
		view, err := mgr.AgentState(ctx, sess.ID)
		if err != nil || view.Error != "" || view.Current == nil || view.Current.ModelID != "gpt-5.4" || view.Context == nil || view.Context.Used != 66 {
			t.Fatalf("Codex agent state: %+v %v", view, err)
		}
		if _, err := mgr.CompactSession(ctx, sess.ID); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 10*time.Second, "Codex compaction", func() bool {
			v, err := mgr.AgentState(ctx, sess.ID)
			return err == nil && !v.Compacting && v.Context != nil && v.Context.CompactionCount == 1
		})
	}
}

// handleResponses drives the real Codex CLI without credentials or network
// requests to a model provider.
func (f *realAgentLLM) handleResponses(w http.ResponseWriter, raw string) {
	var req struct {
		Input []struct {
			Type, Role      string
			Content, Output any
		}
		Tools []struct{ Name string }
	}
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	var prompt string
	var flat []string
	var results []toolResultInfo
	for _, m := range req.Input {
		text := flattenContent(m.Content)
		flat = append(flat, strings.Split(text, "\n\nCurrent request:\n")...)
		if m.Role == "user" {
			prompt = text
			if _, last, ok := strings.Cut(text, "\n\nCurrent request:\n"); ok {
				prompt = last
			}
			results = nil
		}
		if m.Type == "function_call_output" {
			results = append(results, toolResultInfo{text: flattenContent(m.Output)})
		}
	}
	f.record(flat, raw)
	for _, tool := range req.Tools {
		if tool.Name != "trees_edit" && tool.Name != "trees_read" {
			http.Error(w, "unexpected tool: "+tool.Name, 400)
			return
		}
	}
	name, _, text := f.decide(prompt, results)
	id := store.NewID("resp_")
	item := map[string]any{"type": "message", "id": "msg_" + id, "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": text}}}
	if name != "" {
		args := map[string]string{"path": f.refPath}
		if name == "edit" {
			args = map[string]string{"path": f.docPath, "oldText": "target wording", "newText": "edited wording"}
		} else if strings.Contains(prompt, "READ_OUTSIDE") {
			args["path"] = "/etc/hostname"
		}
		data, _ := json.Marshal(args)
		item = map[string]any{"type": "function_call", "id": "fc_" + id, "call_id": "call_" + id, "name": "trees_" + name, "arguments": string(data)}
	}
	send := openAISSEHeaders(w)
	send(map[string]any{"type": "response.created", "response": map[string]string{"id": id}})
	send(map[string]any{"type": "response.output_item.done", "item": item})
	send(map[string]any{"type": "response.completed", "response": map[string]any{"id": id, "status": "completed", "usage": map[string]int{"input_tokens": 42, "output_tokens": 24, "total_tokens": 66}}})
}
