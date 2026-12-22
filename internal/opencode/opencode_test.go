package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAnalyzeRun(t *testing.T) {
	user := Message{ID: "msg_u1", Type: "user", Text: "hello"}
	a1 := Message{ID: "msg_a1", Type: "assistant", Content: []ContentPart{{Type: "text", Text: "working"}}}
	a2 := Message{ID: "msg_a2", Type: "assistant", Content: []ContentPart{{Type: "text", Text: "final answer"}}, Finish: "stop", Time: MessageTime{Completed: 1}}
	if st := AnalyzeRun([]Message{}, "msg_u1"); st.State != RunMissing {
		t.Errorf("missing = %+v", st)
	}
	if st := AnalyzeRun([]Message{user, a1}, "msg_u1"); st.State != RunRunning {
		t.Errorf("running = %+v", st)
	}
	st := AnalyzeRun([]Message{user, a1, a2, {ID: "msg_i", Type: "idle", Outcome: "succeeded"}}, "msg_u1")
	if st.State != RunCompleted || st.FinalText != "final answer" {
		t.Errorf("completed = %+v", st)
	}
	st = AnalyzeRun([]Message{user, a1, a2, {ID: "msg_i", Type: "idle", Outcome: "failed", Error: json.RawMessage(`{"message":"boom"}`)}}, "msg_u1")
	if st.State != RunFailed || st.Error != "boom" {
		t.Errorf("failed = %+v", st)
	}
	st = AnalyzeRun([]Message{user, {ID: "msg_i", Type: "idle", Outcome: "interrupted"}}, "msg_u1")
	if st.State != RunInterrupted {
		t.Errorf("interrupted = %+v", st)
	}
	// Fallback completion without an idle message.
	st = AnalyzeRun([]Message{user, a2}, "msg_u1")
	if st.State != RunCompleted || st.FinalText != "final answer" {
		t.Errorf("fallback completed = %+v", st)
	}
	// A completed tool-call step is not the end of the run: the final text
	// has not been stored yet.
	tc := Message{ID: "msg_tc", Type: "assistant", Content: []ContentPart{{Type: "tool", Name: "grep"}}, Finish: "tool-calls", Time: MessageTime{Completed: 1}}
	if st := AnalyzeRun([]Message{user, tc}, "msg_u1"); st.State != RunRunning {
		t.Errorf("tool-call step treated as final: %+v", st)
	}
	if st := AnalyzeRun([]Message{user, tc, a2}, "msg_u1"); st.State != RunCompleted || st.FinalText != "final answer" {
		t.Errorf("completed after tool call = %+v", st)
	}
	// Same for the fallback bounded by a later user message.
	st = AnalyzeRun([]Message{user, tc, {ID: "msg_u2", Type: "user"}}, "msg_u1")
	if st.State != RunRunning {
		t.Errorf("tool-call step bounded by later user message: %+v", st)
	}
}

func TestBuildConfigOverlay(t *testing.T) {
	cfg := ServerConfig{
		PrimaryRoot:          "/repo",
		DocumentPath:         "/repo/docs/guide.md",
		References:           []Reference{{Alias: "lib", Path: "/refs/lib", Description: "Reference lib"}},
		StandingInstructions: "Review carefully.",
	}
	o, err := BuildConfigOverlay(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if o.DefaultAgent != "trees" {
		t.Errorf("default agent = %q", o.DefaultAgent)
	}
	if o.References["lib"].Path != "/refs/lib" {
		t.Errorf("reference = %+v", o.References)
	}
	agent := o.Agents["trees"]
	if agent.System != "Review carefully." {
		t.Errorf("system = %q", agent.System)
	}
	var sawEdit, sawDenyEdit, sawRead, sawRefExternal, sawBroadExternalDeny bool
	for _, r := range agent.Permissions {
		if r.Action == "edit" && r.Resource == "docs/guide.md" && r.Effect == "allow" {
			sawEdit = true
		}
		if r.Action == "read" && r.Resource == "*" && r.Effect == "allow" {
			sawRead = true
		}
		if r.Action == "external_directory" && r.Resource == "/refs/lib/*" && r.Effect == "allow" {
			sawRefExternal = true
		}
		if r.Action == "external_directory" && r.Resource == "*" && r.Effect == "deny" {
			sawBroadExternalDeny = true
		}
		if r.Action == "*" && r.Resource == "*" && r.Effect == "deny" {
			sawDenyEdit = true
		}
	}
	if !sawEdit || !sawRead || !sawDenyEdit || !sawRefExternal || sawBroadExternalDeny {
		t.Errorf("permission rules = %+v", agent.Permissions)
	}
	// Document outside primary root is rejected.
	if _, err := BuildConfigOverlay(ServerConfig{PrimaryRoot: "/repo", DocumentPath: "/elsewhere/doc.md"}); err == nil {
		t.Error("expected error for document outside primary root")
	}
}

type fakeServer struct {
	mu           sync.Mutex
	password     string
	sessions     map[string]SessionInfo
	messages     map[string][]Message
	permissions  map[string][]PermissionRequest
	eventStreams map[string]chan string
	connCount    int
	promptCalls  map[string]int
	runDelay     time.Duration
	paginate     int
	closeAfter   int // close SSE stream after this many events for reconnect test
	srv          *httptest.Server

	models        []ModelInfo
	defaultModel  *ModelInfo
	contextUsage    ContextUsage
	contextMessages []Message
	activeIDs       []string
	modelLocation string
	lastModelRef  *ModelRef
	compactCalls  int
}

func newFakeServer(t *testing.T) *fakeServer {
	f := &fakeServer{
		password:     "pw",
		sessions:     map[string]SessionInfo{},
		messages:     map[string][]Message{},
		permissions:  map[string][]PermissionRequest{},
		eventStreams: map[string]chan string{},
		promptCalls:  map[string]int{},
		runDelay:     30 * time.Millisecond,
		paginate:     2,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) handle(w http.ResponseWriter, r *http.Request) {
	u, p, ok := r.BasicAuth()
	if !ok || u != "opencode" || p != f.password {
		http.Error(w, `{"message":"Authentication required"}`, http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/api/agent":
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "trees"}}})
		return
	case r.Method == http.MethodGet && path == "/api/model":
		f.modelLocation = r.URL.Query().Get("location[directory]")
		json.NewEncoder(w).Encode(map[string]any{"data": f.models})
		return
	case r.Method == http.MethodGet && path == "/api/model/default":
		f.modelLocation = r.URL.Query().Get("location[directory]")
		json.NewEncoder(w).Encode(map[string]any{"data": f.defaultModel})
		return
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/experimental/session/") && strings.HasSuffix(path, "/context/usage"):
		if f.contextUsage.SessionID == "" {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"message":"not found"}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": f.contextUsage})
		return
	case r.Method == http.MethodPost && path == "/api/session":
		var body struct{ ID, Title, Agent string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.ID == "" {
			body.ID = fmt.Sprintf("ses_gen%d", len(f.sessions)+1)
		}
		if _, exists := f.sessions[body.ID]; !exists {
			f.sessions[body.ID] = SessionInfo{ID: body.ID, Title: body.Title, Agent: body.Agent}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": f.sessions[body.ID]})
		return
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/session/") && strings.Count(path, "/") == 3:
		id := strings.TrimPrefix(path, "/api/session/")
		s, ok := f.sessions[id]
		if !ok {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"_tag":"SessionNotFoundError","message":"no session"}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": s})
		return
	case r.Method == http.MethodGet && path == "/api/event":
		f.connCount++
		ch := make(chan string, 16)
		f.eventStreams[fmt.Sprintf("c%d", f.connCount)] = ch
		connNo := f.connCount
		f.mu.Unlock()
		defer f.mu.Lock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		sent := 0
		for {
			select {
			case <-r.Context().Done():
				return
			case msg, open := <-ch:
				if !open {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", msg)
				if fl != nil {
					fl.Flush()
				}
				sent++
				if f.closeAfter > 0 && sent >= f.closeAfter && connNo == 1 {
					return
				}
			}
		}
	}
	// session-scoped paths
	rest := strings.TrimPrefix(path, "/api/session/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	sessionID := parts[0]
	if _, ok := f.sessions[sessionID]; !ok {
		w.WriteHeader(404)
		fmt.Fprint(w, `{"_tag":"SessionNotFoundError","message":"no session"}`)
		return
	}
	switch {
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "prompt":
		var body struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.promptCalls[body.ID]++
		already := false
		for _, m := range f.messages[sessionID] {
			if m.ID == body.ID {
				already = true
				break
			}
		}
		if !already {
			f.messages[sessionID] = append(f.messages[sessionID], Message{ID: body.ID, Type: "user", Text: body.Text, Time: MessageTime{Created: time.Now().UnixMilli()}})
			delay := f.runDelay
			go f.completeRun(sessionID, body.ID, body.Text, delay)
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": body.ID, "sessionID": sessionID, "type": "user", "payload": map[string]any{"text": body.Text}}})
		return
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "message":
		msgs := append([]Message(nil), f.messages[sessionID]...)
		start := 0
		if c := r.URL.Query().Get("cursor"); c != "" {
			fmt.Sscanf(c, "p%d", &start)
		}
		end := start + f.paginate
		if end > len(msgs) {
			end = len(msgs)
		}
		var page []Message
		if start < len(msgs) {
			page = msgs[start:end]
		}
		next := ""
		if end < len(msgs) {
			next = fmt.Sprintf("p%d", end)
		}
		json.NewEncoder(w).Encode(map[string]any{"data": page, "cursor": map[string]any{"next": next}})
		return
	case r.Method == http.MethodGet && len(parts) == 3 && parts[1] == "message":
		for _, m := range f.messages[sessionID] {
			if m.ID == parts[2] {
				json.NewEncoder(w).Encode(map[string]any{"data": m})
				return
			}
		}
		w.WriteHeader(404)
		fmt.Fprint(w, `{"_tag":"MessageNotFoundError","message":"no message"}`)
		return
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "permission":
		json.NewEncoder(w).Encode(map[string]any{"data": f.permissions[sessionID]})
		return
	case r.Method == http.MethodPost && len(parts) == 4 && parts[1] == "permission" && parts[3] == "reply":
		f.permissions[sessionID] = nil
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "interrupt":
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}})
		return
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "model":
		var body struct {
			Model ModelRef `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, `{"message":"bad body"}`, http.StatusBadRequest)
			return
		}
		f.lastModelRef = &body.Model
		sess := f.sessions[sessionID]
		m := body.Model
		sess.Model = &m
		f.sessions[sessionID] = sess
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "compact":
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, `{"message":"Expected object"}`, http.StatusBadRequest)
			return
		}
		f.compactCalls++
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "msg_comp", "sessionID": sessionID, "type": "compaction"}})
		return
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "context":
		if f.contextMessages != nil {
			json.NewEncoder(w).Encode(map[string]any{"data": f.contextMessages})
			return
		}
		data := make([]map[string]any, 0, len(f.activeIDs))
		for _, id := range f.activeIDs {
			data = append(data, map[string]any{"id": id, "type": "user"})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
		return
	}
	http.NotFound(w, r)
}

func (f *fakeServer) completeRun(sessionID, userID, text string, delay time.Duration) {
	time.Sleep(delay)
	f.mu.Lock()
	for _, m := range f.messages[sessionID] {
		if m.Type == "idle" {
			// already done (idempotent resend should not duplicate)
			f.mu.Unlock()
			return
		}
	}
	now := time.Now().UnixMilli()
	a := Message{ID: "msg_a_" + userID, Type: "assistant", Content: []ContentPart{{Type: "text", Text: "Answer to: " + text}}, Time: MessageTime{Created: now, Completed: now}, Finish: "stop"}
	idle := Message{ID: "msg_i_" + userID, Type: "idle", Outcome: "succeeded", Time: MessageTime{Created: now}}
	f.messages[sessionID] = append(f.messages[sessionID], a, idle)
	f.mu.Unlock()
	f.broadcast(sessionID, fmt.Sprintf(`{"id":"evt_1","type":"session.execution.succeeded","data":{"sessionID":%q}}`, sessionID))
}

func (f *fakeServer) broadcast(sessionID, payload string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.eventStreams {
		select {
		case ch <- payload:
		default:
		}
	}
}

func TestClientAPI(t *testing.T) {
	f := newFakeServer(t)
	c := NewClient(f.srv.URL, f.password)
	ctx := context.Background()
	s1, err := c.CreateSession(ctx, "ses_test1", "doc", "trees")
	if err != nil || s1.ID != "ses_test1" {
		t.Fatalf("create session = %+v %v", s1, err)
	}
	// Idempotent create.
	s2, err := c.CreateSession(ctx, "ses_test1", "changed title", "trees")
	if err != nil || s2.ID != "ses_test1" || s2.Title != "doc" {
		t.Fatalf("idempotent create = %+v %v", s2, err)
	}
	if _, err := c.GetSession(ctx, "ses_missing"); !IsNotFound(err) {
		t.Errorf("missing session err = %v", err)
	}
	// Prompt with stable id; resend is idempotent.
	if err := c.Prompt(ctx, s1.ID, "msg_trstest", "Hello"); err != nil {
		t.Fatal(err)
	}
	if err := c.Prompt(ctx, s1.ID, "msg_trstest", "Hello again"); err != nil {
		t.Fatal(err)
	}
	// Wait for completion and check paginated Messages.
	deadline := time.Now().Add(2 * time.Second)
	var st RunStatus
	for time.Now().Before(deadline) {
		st, err = c.RunStatus(ctx, s1.ID, "msg_trstest")
		if err != nil {
			t.Fatal(err)
		}
		if st.State == RunCompleted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st.State != RunCompleted || st.FinalText != "Answer to: Hello" {
		t.Fatalf("run status = %+v", st)
	}
	msgs, err := c.Messages(ctx, s1.ID)
	if err != nil || len(msgs) != 3 {
		t.Fatalf("messages len=%d err=%v msgs=%+v", len(msgs), err, msgs)
	}
	if _, ok := f.promptCalls["msg_trstest"]; !ok {
		t.Error("prompt not tracked")
	}
	// Missing stable message id -> RunMissing.
	st, err = c.RunStatus(ctx, s1.ID, "msg_missing")
	if err != nil || st.State != RunMissing {
		t.Errorf("missing run = %+v %v", st, err)
	}
	// Permissions list and reply.
	f.mu.Lock()
	f.permissions[s1.ID] = []PermissionRequest{{ID: "per_1", SessionID: s1.ID, Action: "edit", Resources: []string{"doc.md"}}}
	f.mu.Unlock()
	perms, err := c.Permissions(ctx, s1.ID)
	if err != nil || len(perms) != 1 || perms[0].Action != "edit" {
		t.Fatalf("permissions = %+v %v", perms, err)
	}
	if err := c.ReplyPermission(ctx, s1.ID, "per_1", "once"); err != nil {
		t.Fatal(err)
	}
	perms, _ = c.Permissions(ctx, s1.ID)
	if len(perms) != 0 {
		t.Errorf("permission not cleared: %+v", perms)
	}
	// Interrupt
	if err := c.Interrupt(ctx, s1.ID); err != nil {
		t.Errorf("interrupt: %v", err)
	}
	// AgentIDs readiness.
	ids, err := c.AgentIDs(ctx)
	if err != nil || len(ids) != 1 || ids[0] != "trees" {
		t.Errorf("agent ids = %v %v", ids, err)
	}
}

func TestContextUsageFallbackFromActiveContext(t *testing.T) {
	f := newFakeServer(t)
	f.models = []ModelInfo{{ID: "vllm/mimir", ModelID: "vllm/mimir", ProviderID: "cubbit", Limit: ModelLimit{Context: 917504}}}
	sess := SessionInfo{ID: "ses_ctx", Model: &ModelRef{ID: "vllm/mimir", ProviderID: "cubbit", Variant: "high"}}
	sess.Location.Directory = "/repo"
	f.sessions["ses_ctx"] = sess
	var tokens TokenUsage
	tokens.Input = 100
	tokens.Output = 20
	tokens.Reasoning = 5
	tokens.Cache.Read = 1000
	tokens.Cache.Write = 10
	f.contextMessages = []Message{
		{ID: "msg_u", Type: "user", Text: "hello"},
		{ID: "msg_a", Type: "assistant", Tokens: &tokens},
		{ID: "msg_c", Type: "compaction.completed"},
	}
	c := NewClient(f.srv.URL, f.password)
	usage, err := c.ContextUsage(context.Background(), "ses_ctx")
	if err != nil {
		t.Fatal(err)
	}
	if usage.EstimatedTotal != 1135 || usage.Window.Measured != 1135 || usage.Window.Limit != 917504 || usage.Window.LastOutput != 20 || usage.Window.LastReasoning != 5 || !usage.Compacted || usage.CompactionCount != 1 || usage.Window.Model == nil || usage.Window.Model.Variant != "high" {
		t.Fatalf("fallback usage = %+v", usage)
	}
	if f.modelLocation != "/repo" {
		t.Errorf("model location query = %q", f.modelLocation)
	}
}

func TestClientModelsContextCompaction(t *testing.T) {
	f := newFakeServer(t)
	f.models = []ModelInfo{
		{
			ID: "vllm/mimir", ModelID: "vllm/mimir", ProviderID: "cubbit", Name: "Mimir",
			Limit:    ModelLimit{Context: 917504, Output: 131072},
			Variants: []ModelVariant{{ID: "none"}, {ID: "high"}},
		},
	}
	f.defaultModel = &f.models[0]
	f.contextUsage = ContextUsage{
		SessionID:       "ses_ctx",
		EstimatedTotal:  12000,
		Compacted:       true,
		CompactionCount: 2,
	}
	f.contextUsage.Window.Measured = 11000
	f.contextUsage.Window.Limit = 917504
	f.contextUsage.Window.CompactionTrigger = 779879
	f.contextUsage.Window.Reserve = 137625
	f.contextUsage.Window.Model = &ModelRef{ID: "vllm/mimir", ProviderID: "cubbit", Variant: "high"}
	f.activeIDs = []string{"msg_u1", "msg_a1"}
	c := NewClient(f.srv.URL, f.password)
	ctx := context.Background()

	models, err := c.Models(ctx, "/repo")
	if err != nil || len(models) != 1 || models[0].Name != "Mimir" || len(models[0].Variants) != 2 || models[0].Limit.Context != 917504 {
		t.Fatalf("models = %+v err=%v", models, err)
	}
	if f.modelLocation != "/repo" {
		t.Errorf("model location query = %q", f.modelLocation)
	}
	dm, err := c.DefaultModel(ctx, "/repo")
	if err != nil || dm == nil || dm.ID != "vllm/mimir" {
		t.Fatalf("default model = %+v err=%v", dm, err)
	}

	// Create a session, switch its model/variant, then query context and compact.
	if _, err := c.CreateSession(ctx, "ses_ctx", "doc", "trees"); err != nil {
		t.Fatal(err)
	}
	if err := c.SwitchModel(ctx, "ses_ctx", ModelRef{ID: "vllm/mimir", ProviderID: "cubbit", Variant: "high"}); err != nil {
		t.Fatal(err)
	}
	if f.lastModelRef == nil || f.lastModelRef.ID != "vllm/mimir" || f.lastModelRef.ProviderID != "cubbit" || f.lastModelRef.Variant != "high" {
		t.Errorf("switch model ref = %+v", f.lastModelRef)
	}
	usage, err := c.ContextUsage(ctx, "ses_ctx")
	if err != nil || usage.EstimatedTotal != 12000 || usage.Window.Limit != 917504 || !usage.Compacted || usage.CompactionCount != 2 || usage.Window.Model.Variant != "high" {
		t.Fatalf("usage = %+v err=%v", usage, err)
	}
	ids, err := c.ActiveContextIDs(ctx, "ses_ctx")
	if err != nil || len(ids) != 2 || !ids["msg_u1"] || !ids["msg_a1"] {
		t.Fatalf("active ids = %+v err=%v", ids, err)
	}
	if err := c.Compact(ctx, "ses_ctx"); err != nil {
		t.Fatal(err)
	}
	if f.compactCalls != 1 {
		t.Errorf("compact calls = %d", f.compactCalls)
	}
}

func TestEventsReconnectAndLossyWake(t *testing.T) {
	f := newFakeServer(t)
	f.closeAfter = 1
	c := NewClient(f.srv.URL, f.password)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := c.StartEvents(ctx)
	// Wait for first connection.
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		n := f.connCount
		f.mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("event stream never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.broadcast("ses_x", `{"id":"evt_a","type":"session.execution.started","data":{"sessionID":"ses_x"}}`)
	select {
	case ev := <-events:
		if ev.Type != "session.execution.started" || ev.SessionID != "ses_x" {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no first event")
	}
	// First connection closes after one event; client should reconnect.
	deadline = time.Now().Add(3 * time.Second)
	for {
		f.mu.Lock()
		n := f.connCount
		f.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("event stream never reconnected")
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.broadcast("ses_x", `{"id":"evt_b","type":"session.execution.succeeded","data":{"sessionID":"ses_x"}}`)
	select {
	case ev := <-events:
		if ev.Type != "session.execution.succeeded" {
			t.Fatalf("second event = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no second event after reconnect")
	}
}

func TestCompleteWhileAppDown(t *testing.T) {
	f := newFakeServer(t)
	f.runDelay = 10 * time.Millisecond
	c1 := NewClient(f.srv.URL, f.password)
	ctx := context.Background()
	if _, err := c1.CreateSession(ctx, "ses_down", "doc", "trees"); err != nil {
		t.Fatal(err)
	}
	if err := c1.Prompt(ctx, "ses_down", "msg_down", "question"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // app "down" while run completes
	c2 := NewClient(f.srv.URL, f.password)
	st, err := c2.RunStatus(ctx, "ses_down", "msg_down")
	if err != nil || st.State != RunCompleted || !strings.Contains(st.FinalText, "question") {
		t.Fatalf("reconciled status = %+v %v", st, err)
	}
}
