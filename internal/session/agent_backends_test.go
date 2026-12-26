package session

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"trees/internal/store"
)

type cliTestEnv struct {
	st       *store.Store
	mgr      *Manager
	backend  AgentBackend
	pi       *PIBackend
	claude   *ClaudeBackend
	docPath  string
	refPath  string
	repoDir  string
	dataDir  string
	stateDir string
	flavor   string
	ctx      context.Context
}

func setupCLITestEnv(t *testing.T, flavor string) *cliTestEnv {
	t.Helper()
	stateDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	refDir := filepath.Join(t.TempDir(), "ref")
	os.MkdirAll(repoDir, 0o755)
	os.MkdirAll(refDir, 0o755)
	docPath := filepath.Join(repoDir, "docs dir", "doc with space.md")
	os.MkdirAll(filepath.Dir(docPath), 0o755)
	if err := os.WriteFile(docPath, []byte("# Doc\n\nHello target wording here.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	refPath := filepath.Join(refDir, "info.txt")
	if err := os.WriteFile(refPath, []byte("REFERENCE_SECRET_42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	claudeCfg := filepath.Join(t.TempDir(), ".claude")
	os.MkdirAll(claudeCfg, 0o755)
	t.Setenv("TREES_FAKE_CLI_STATE", stateDir)
	t.Setenv("TREES_FAKE_DOC", docPath)
	t.Setenv("TREES_FAKE_REF", refPath)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeCfg)
	wrapper := scriptFakeCLI(t, flavor)
	switch flavor {
	case "pi":
		t.Setenv("TREES_PI_BIN", wrapper)
	case "omp":
		t.Setenv("TREES_OMP_BIN", wrapper)
	case "codex":
		t.Setenv("TREES_CODEX_BIN", wrapper)
	case "claude":
		t.Setenv("TREES_CLAUDE_BIN", wrapper)
	}
	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	env := &cliTestEnv{st: st, docPath: docPath, refPath: refPath, repoDir: repoDir, dataDir: dataDir, stateDir: stateDir, flavor: flavor, ctx: context.Background()}
	switch flavor {
	case "pi", "omp":
		env.pi = NewPIBackend(st, flavor, dataDir)
		env.backend = env.pi
	case "codex":
		env.backend = NewCodexBackend(st, dataDir)
	case "claude":
		env.claude = NewClaudeBackend(st, dataDir)
		env.backend = env.claude
	}
	env.mgr = NewManager(Options{
		Store:           st,
		Backend:         env.backend,
		Agent:           flavor,
		PollInterval:    10 * time.Millisecond,
		RunPollInterval: 5 * time.Millisecond,
	})
	if err := env.mgr.Start(env.ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = env.mgr.Close(ctx)
		_ = st.Close()
	})
	return env
}

func (e *cliTestEnv) openSession(t *testing.T) *store.Session {
	t.Helper()
	sess, err := e.mgr.OpenSession(e.ctx, e.docPath, e.repoDir, []store.Repo{{Alias: "ref", Path: filepath.Dir(e.refPath)}})
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func (e *cliTestEnv) selection(t *testing.T, content, sub string) Selection {
	t.Helper()
	i := strings.Index(content, sub)
	if i < 0 {
		t.Fatalf("substring %q not found", sub)
	}
	return Selection{Start: i, End: i + len(sub)}
}

func (e *cliTestEnv) waitItemTerminal(t *testing.T, itemID string, timeout time.Duration) store.QueueItem {
	t.Helper()
	var got store.QueueItem
	waitFor(t, timeout, "item terminal "+itemID, func() bool {
		it, err := e.st.GetQueueItem(itemID)
		if err != nil {
			return false
		}
		got = *it
		return it.State == "done" || it.State == "failed" || it.State == "needs_attention"
	})
	return got
}

func (e *cliTestEnv) createComment(t *testing.T, sessID, comment string) *ThreadView {
	t.Helper()
	content, err := os.ReadFile(e.docPath)
	if err != nil {
		t.Fatal(err)
	}
	sub := "target wording"
	if !strings.Contains(string(content), sub) {
		sub = "edited wording"
	}
	if !strings.Contains(string(content), sub) {
		sub = "Hello"
	}
	sel := e.selection(t, string(content), sub)
	tv, err := e.mgr.CreateComment(e.ctx, sessID, sel, comment)
	if err != nil {
		t.Fatal(err)
	}
	return tv
}

func (e *cliTestEnv) lastAgentMessage(t *testing.T, tv *ThreadView) string {
	t.Helper()
	th, err := e.mgr.ThreadView(e.ctx, tv.ID)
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

func argvEntries(t *testing.T, stateDir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stateDir, "argv.jsonl"))
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var e struct {
			Argv []string `json:"argv"`
		}
		if json.Unmarshal([]byte(line), &e) == nil {
			out = append(out, e.Argv...)
		}
	}
	return out
}

func containsArg(argv []string, want string) bool {
	for _, a := range argv {
		if a == want {
			return true
		}
	}
	return false
}

func TestAgentBackendFlow(t *testing.T) {
	for _, flavor := range []string{"pi", "omp"} {
		t.Run(flavor, func(t *testing.T) {
			env := setupCLITestEnv(t, flavor)
			sess := env.openSession(t)
			if sess.Agent != flavor {
				t.Fatalf("session agent = %q, want %q", sess.Agent, flavor)
			}
			agentID, err := env.backend.EnsureSession(env.ctx, sess.ID, "", "doc")
			if err != nil {
				t.Fatal(err)
			}
			if agentID == "" {
				t.Fatal("empty agent session id")
			}
			stored, _ := env.st.GetSession(sess.ID)
			if stored.AgentSessionID != agentID {
				t.Fatalf("stored agent session id = %q, want %q", stored.AgentSessionID, agentID)
			}
			argv := argvEntries(t, env.stateDir)
			for _, want := range []string{"--mode", "rpc", "--session-dir", "--session-id", "-e", "--tools", "--append-system-prompt"} {
				if !containsArg(argv, want) {
					t.Errorf("argv missing %q: %v", want, argv)
				}
			}
			if containsArg(argv, "--no-session") {
				t.Errorf("argv must not contain --no-session")
			}
			// Gate extension must be written.
			if _, err := os.Stat(filepath.Join(env.dataDir, "agents", "gate", "gate.js")); err != nil {
				t.Errorf("gate.js missing: %v", err)
			}

			// Comment -> reply.
			tv := env.createComment(t, sess.ID, "Please inspect this")
			item := env.waitItemTerminal(t, tv.QueueItems[0].ID, 10*time.Second)
			if item.State != "done" {
				t.Fatalf("comment item = %+v", item)
			}
			if body := env.lastAgentMessage(t, tv); !strings.Contains(body, "Reply: ok") {
				t.Errorf("agent reply = %q", body)
			}

			// Edit revision.
			ed := env.createComment(t, sess.ID, "EDIT_TARGET please")
			item = env.waitItemTerminal(t, ed.QueueItems[0].ID, 10*time.Second)
			if item.State != "done" {
				t.Fatalf("edit item = %+v", item)
			}
			if content, _ := os.ReadFile(env.docPath); !strings.Contains(string(content), "edited wording") {
				t.Errorf("document not edited: %s", content)
			}
			revs, _ := env.st.ListRevisions(sess.ID)
			if len(revs) < 2 {
				t.Errorf("revisions = %d, want >=2", len(revs))
			}

			// Reference read.
			rd := env.createComment(t, sess.ID, "READ_REF")
			item = env.waitItemTerminal(t, rd.QueueItems[0].ID, 10*time.Second)
			if item.State != "done" {
				t.Fatalf("ref item = %+v", item)
			}
			if body := env.lastAgentMessage(t, rd); !strings.Contains(body, "REFERENCE_SECRET_42") {
				t.Errorf("ref reply = %q", body)
			}

			// Model list / select / switch.
			models, err := env.backend.Models(env.ctx, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(models) < 2 {
				t.Fatalf("models = %+v", models)
			}
			if models[0].ProviderID != "fake" || models[0].ModelID != "model-a" || models[0].ContextLimit != 128000 {
				t.Errorf("model-a = %+v", models[0])
			}
			var variants []string
			if flavor == "pi" {
				variants = []string{"high", "low", "off"} // sorted keys of thinkingLevelMap
			} else {
				variants = []string{"off", "low", "high"}
			}
			if strings.Join(models[0].Variants, ",") != strings.Join(variants, ",") {
				t.Errorf("variants = %v, want %v", models[0].Variants, variants)
			}
			if dm, err := env.backend.DefaultModel(env.ctx, sess.ID); err != nil || dm == nil || dm.ModelID != "model-a" {
				t.Errorf("default model = %+v %v", dm, err)
			}
			view, err := env.mgr.SelectModel(env.ctx, sess.ID, ModelSelection{ProviderID: "fake", ModelID: "model-b", Variant: ""})
			if err != nil {
				t.Fatal(err)
			}
			if view.Current == nil || view.Current.ModelID != "model-b" {
				t.Errorf("current model = %+v", view.Current)
			}
			if err := env.backend.SwitchModel(env.ctx, sess.ID, agentID, ModelSelection{ProviderID: "fake", ModelID: "nonexistent"}); err == nil {
				t.Errorf("expected switch error for unknown model")
			}
			if err := env.backend.SwitchModel(env.ctx, sess.ID, agentID, ModelSelection{ProviderID: "fake", ModelID: "model-a", Variant: "high"}); err != nil {
				t.Errorf("switch with variant: %v", err)
			}

			// Compaction and context usage.
			before, _ := env.backend.ContextUsage(env.ctx, sess.ID, agentID)
			if before == nil || before.Available || before.Used != 1234 {
				// get_session_stats returns Available true with tokens 1234
				if before == nil || !before.Available || before.Used != 1234 || before.Max != 128000 {
					t.Errorf("usage before = %+v", before)
				}
			}
			if err := env.backend.Compact(env.ctx, sess.ID, agentID); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 5*time.Second, "compaction count", func() bool {
				u, err := env.backend.ContextUsage(env.ctx, sess.ID, agentID)
				return err == nil && u != nil && u.CompactionCount >= 1 && u.Compacted
			})
			active, err := env.backend.ActiveContextIDs(env.ctx, sess.ID, agentID)
			if err != nil {
				t.Fatal(err)
			}
			if len(active) != 0 {
				t.Errorf("active after compaction = %v, want empty", active)
			}

			// Interrupt.
			itv := env.createComment(t, sess.ID, "WAIT_FOR_ABORT")
			waitFor(t, 5*time.Second, "running item", func() bool {
				it, _ := env.st.GetQueueItem(itv.QueueItems[0].ID)
				return it != nil && it.State == "running"
			})
			if err := env.backend.Interrupt(env.ctx, sess.ID, agentID); err != nil {
				t.Fatal(err)
			}
			item = env.waitItemTerminal(t, itv.QueueItems[0].ID, 10*time.Second)
			if item.State != "failed" && item.State != "done" {
				t.Fatalf("interrupt item = %+v", item)
			}

			// Permission park from extension_ui_request.
			ptv := env.createComment(t, sess.ID, "PARK_ME")
			item = env.waitItemTerminal(t, ptv.QueueItems[0].ID, 10*time.Second)
			if item.State != "needs_attention" {
				t.Fatalf("park item = %+v", item)
			}
			att := parseAttention(item.AttentionJSON)
			if att == nil || att.Kind != "permission" || len(att.Permissions) != 1 || att.Permissions[0].ID != "ui-1" {
				t.Fatalf("attention = %+v", att)
			}
			if err := env.mgr.RespondPermission(env.ctx, item.ID, true); err != nil {
				t.Fatal(err)
			}
			item = env.waitItemTerminal(t, ptv.QueueItems[0].ID, 10*time.Second)
			if item.State != "done" {
				t.Fatalf("after permission item = %+v", item)
			}
			if body := env.lastAgentMessage(t, ptv); !strings.Contains(body, "Permission answer: Allow") {
				t.Errorf("permission reply = %q", body)
			}
			if perms, _ := env.backend.Permissions(env.ctx, sess.ID, agentID); len(perms) != 0 {
				t.Errorf("pending perms = %+v", perms)
			}

			// Restart reconciliation: stop process, reconcile via a fresh backend on the same store.
			if err := env.pi.StopServer(sess.ID); err != nil {
				t.Fatal(err)
			}
			fresh := NewPIBackend(env.st, flavor, env.dataDir)
			stored, _ = env.st.GetSession(sess.ID)
			if stored.AgentSessionID != agentID {
				t.Errorf("session id changed after stop: %q -> %q", agentID, stored.AgentSessionID)
			}
			// Completed while down.
			doneItem, err := env.st.GetQueueItem(ed.QueueItems[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			st, err := fresh.Status(env.ctx, sess.ID, agentID, doneItem.AgentMessageID)
			if err != nil {
				t.Fatal(err)
			}
			if st.State != RunCompleted || !strings.Contains(st.FinalText, "Edited the document.") {
				t.Errorf("reconciled status = %+v", st)
			}
			// Missing when not completed.
			st, err = fresh.Status(env.ctx, sess.ID, agentID, "msg_unknown")
			if err != nil {
				t.Fatal(err)
			}
			if st.State != RunMissing {
				t.Errorf("missing status = %+v", st)
			}
			_ = fresh.Close(env.ctx)
		})
	}
}

func TestClaudeBackendFlow(t *testing.T) {
	env := setupCLITestEnv(t, "claude")
	sess := env.openSession(t)
	agentID, err := env.backend.EnsureSession(env.ctx, sess.ID, "", "doc")
	if err != nil {
		t.Fatal(err)
	}
	if agentID == "" {
		t.Fatal("empty claude session id")
	}
	argv := argvEntries(t, env.stateDir)
	for _, want := range []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--safe-mode", "--setting-sources", "user", "--permission-mode", "default", "--tools", "Read,Edit,Write,Glob,Grep", "--append-system-prompt"} {
		if !containsArg(argv, want) {
			t.Errorf("argv missing %q: %v", want, argv)
		}
	}
	if !containsArg(argv, "--session-id") {
		t.Errorf("first spawn should use --session-id: %v", argv)
	}

	// Prompt/result reply.
	tv := env.createComment(t, sess.ID, "Please inspect this")
	item := env.waitItemTerminal(t, tv.QueueItems[0].ID, 10*time.Second)
	if item.State != "done" {
		t.Fatalf("comment item = %+v", item)
	}
	if body := env.lastAgentMessage(t, tv); !strings.Contains(body, "Reply: ok") {
		t.Errorf("agent reply = %q", body)
	}

	// Edit revision.
	ed := env.createComment(t, sess.ID, "EDIT_TARGET please")
	item = env.waitItemTerminal(t, ed.QueueItems[0].ID, 10*time.Second)
	if item.State != "done" {
		t.Fatalf("edit item = %+v", item)
	}
	if content, _ := os.ReadFile(env.docPath); !strings.Contains(string(content), "edited wording") {
		t.Errorf("document not edited: %s", content)
	}

	// can_use_tool allow in-root, deny out-of-root.
	allow := env.createComment(t, sess.ID, "TOOL_ALLOW")
	item = env.waitItemTerminal(t, allow.QueueItems[0].ID, 10*time.Second)
	if item.State != "done" {
		t.Fatalf("allow item = %+v", item)
	}
	if body := env.lastAgentMessage(t, allow); !strings.Contains(body, "TOOL_RESULT:allow") {
		t.Errorf("allow reply = %q", body)
	}
	deny := env.createComment(t, sess.ID, "TOOL_DENY")
	item = env.waitItemTerminal(t, deny.QueueItems[0].ID, 10*time.Second)
	if item.State != "done" {
		t.Fatalf("deny item = %+v", item)
	}
	if body := env.lastAgentMessage(t, deny); !strings.Contains(body, "TOOL_RESULT:deny") {
		t.Errorf("deny reply = %q", body)
	}
	if perms, _ := env.backend.Permissions(env.ctx, sess.ID, agentID); len(perms) != 0 {
		t.Errorf("unexpected parked perms for definite allow/deny: %+v", perms)
	}

	// Ambiguous input parks; ReplyPermission answers.
	park := env.createComment(t, sess.ID, "TOOL_PARK")
	item = env.waitItemTerminal(t, park.QueueItems[0].ID, 10*time.Second)
	if item.State != "needs_attention" {
		t.Fatalf("park item = %+v", item)
	}
	att := parseAttention(item.AttentionJSON)
	if att == nil || att.Kind != "permission" || len(att.Permissions) != 1 || att.Permissions[0].ID != "perm-1" {
		t.Fatalf("attention = %+v", att)
	}
	if err := env.mgr.RespondPermission(env.ctx, item.ID, true); err != nil {
		t.Fatal(err)
	}
	item = env.waitItemTerminal(t, park.QueueItems[0].ID, 10*time.Second)
	if item.State != "done" {
		t.Fatalf("park after reply = %+v", item)
	}
	if body := env.lastAgentMessage(t, park); !strings.Contains(body, "TOOL_RESULT:allow") {
		t.Errorf("park reply = %q", body)
	}

	// Model list / default / switch + effort.
	models, err := env.backend.Models(env.ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ProviderID != "claude" || models[0].ModelID != "default" {
		t.Fatalf("models = %+v", models)
	}
	if dm, err := env.backend.DefaultModel(env.ctx, sess.ID); err != nil || dm == nil || dm.ModelID != "default" {
		t.Errorf("default model = %+v %v", dm, err)
	}
	if _, err := env.mgr.SelectModel(env.ctx, sess.ID, ModelSelection{ProviderID: "claude", ModelID: "claude-opus", Variant: "high"}); err != nil {
		t.Fatal(err)
	}
	if err := env.backend.SwitchModel(env.ctx, sess.ID, agentID, ModelSelection{ProviderID: "claude", ModelID: "claude-opus", Variant: "bogus"}); err == nil {
		t.Errorf("expected effort error")
	}

	// Context usage + /compact boundary.
	if err := env.backend.Compact(env.ctx, sess.ID, agentID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "claude compaction", func() bool {
		u, err := env.backend.ContextUsage(env.ctx, sess.ID, agentID)
		return err == nil && u != nil && u.CompactionCount >= 1 && u.Compacted
	})
	usage, err := env.backend.ContextUsage(env.ctx, sess.ID, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if !usage.Available || usage.Used != 2048 || usage.Max != 200000 {
		t.Errorf("usage = %+v", usage)
	}

	// Interrupt.
	itv := env.createComment(t, sess.ID, "WAIT_FOR_ABORT")
	waitFor(t, 5*time.Second, "claude running", func() bool {
		it, _ := env.st.GetQueueItem(itv.QueueItems[0].ID)
		return it != nil && it.State == "running"
	})
	if err := env.backend.Interrupt(env.ctx, sess.ID, agentID); err != nil {
		t.Fatal(err)
	}
	item = env.waitItemTerminal(t, itv.QueueItems[0].ID, 10*time.Second)
	if item.State != "failed" {
		t.Fatalf("interrupted item = %+v", item)
	}

	// Transcript reconciliation after a fresh backend instance.
	fresh := NewClaudeBackend(env.st, env.dataDir)
	doneItem, _ := env.st.GetQueueItem(tv.QueueItems[0].ID)
	st, err := fresh.Status(env.ctx, sess.ID, agentID, doneItem.AgentMessageID)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != RunCompleted || !strings.Contains(st.FinalText, "Reply: ok") {
		t.Errorf("claude reconciled status = %+v", st)
	}
	st, _ = fresh.Status(env.ctx, sess.ID, agentID, "msg_unknown")
	if st.State != RunMissing {
		t.Errorf("claude missing status = %+v", st)
	}
	if _, err := fresh.ActiveContextIDs(env.ctx, sess.ID, agentID); err != nil {
		t.Errorf("claude ActiveContextIDs: %v", err)
	}
	_ = fresh.Close(env.ctx)

	// Resume fallback: --resume fails with No conversation found -> --session-id.
	if err := os.WriteFile(filepath.Join(env.stateDir, "fail_resume"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.claude.StopServer(sess.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.claude.EnsureSession(env.ctx, sess.ID, agentID, "doc"); err != nil {
		t.Fatalf("resume fallback: %v", err)
	}
	argv = argvEntries(t, env.stateDir)
	if !containsArg(argv, "--resume") || !containsArg(argv, "--session-id") {
		t.Errorf("resume fallback argv = %v", argv)
	}
	os.Remove(filepath.Join(env.stateDir, "fail_resume"))

	// --session-id conflict -> --resume.
	if err := os.WriteFile(filepath.Join(env.stateDir, "fail_sessionid"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.claude.StopServer(sess.ID); err != nil {
		t.Fatal(err)
	}
	// Force a fresh session id so --session-id is used first.
	if err := env.st.SetAgentSessionID(sess.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := env.claude.EnsureSession(env.ctx, sess.ID, "", "doc"); err != nil {
		t.Fatalf("session-id conflict fallback: %v", err)
	}
	os.Remove(filepath.Join(env.stateDir, "fail_sessionid"))
}

func TestAgentGatePolicy(t *testing.T) {
	root := t.TempDir()
	ref := t.TempDir()
	doc := filepath.Join(root, "docs", "doc.md")
	os.MkdirAll(filepath.Dir(doc), 0o755)
	os.WriteFile(doc, []byte("x"), 0o644)
	refFile := filepath.Join(ref, "info.txt")
	os.WriteFile(refFile, []byte("y"), 0o644)
	roots := []string{root, ref}

	cases := []struct {
		name      string
		tool      string
		input     map[string]any
		allowed   bool
		pathKnown bool
	}{
		{"read doc", "Read", map[string]any{"file_path": doc}, true, true},
		{"read ref", "Read", map[string]any{"file_path": refFile}, true, true},
		{"read outside", "Read", map[string]any{"file_path": "/etc/hostname"}, false, true},
		{"read missing path", "Read", map[string]any{}, false, false},
		{"grep default path", "Grep", map[string]any{"pattern": "x"}, true, true},
		{"glob out", "Glob", map[string]any{"path": "/etc"}, false, true},
		{"edit doc", "Edit", map[string]any{"file_path": doc}, true, true},
		{"edit ref rejected", "Edit", map[string]any{"file_path": refFile}, false, true},
		{"write doc", "Write", map[string]any{"file_path": doc}, true, true},
		{"write ref rejected", "Write", map[string]any{"file_path": refFile}, false, true},
		{"write missing path", "Write", map[string]any{}, false, false},
		{"unknown tool", "Bash", map[string]any{"command": "ls"}, false, true},
	}
	for _, tc := range cases {
		allowed, known := toolCallAllowed(doc, roots, tc.tool, tc.input)
		if allowed != tc.allowed || known != tc.pathKnown {
			t.Errorf("%s: got (%v,%v), want (%v,%v)", tc.name, allowed, known, tc.allowed, tc.pathKnown)
		}
	}

	// Gate files.
	gatePath, err := writeGateExtension(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src, _ := os.ReadFile(gatePath)
	for _, want := range []string{"TREES_AGENT_GATE_CONFIG", "outside allowed repositories", "edits are limited to the review document", "tool is not allowed", "tool_call"} {
		if !strings.Contains(string(src), want) {
			t.Errorf("gate source missing %q", want)
		}
	}
	cfgPath, err := writeGateConfig(t.TempDir(), "ses_test", doc, roots)
	if err != nil {
		t.Fatal(err)
	}
	cfgRaw, _ := os.ReadFile(cfgPath)
	var cfg gateConfig
	if err := json.Unmarshal(cfgRaw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.DocumentPath != doc || len(cfg.AllowedRoots) != 2 || cfg.AllowedRoots[0] != root || cfg.AllowedRoots[1] != ref {
		t.Errorf("gate config = %+v", cfg)
	}

	// Execute the gate with node when available.
	if node, err := exec.LookPath("node"); err == nil {
		script := filepath.Join(t.TempDir(), "check.mjs")
		marker := "@@" + ":open"
		// Copy gate.js beside a package.json marker so plain node loads it as ESM.
		gateDir := filepath.Dir(gatePath)
		os.WriteFile(filepath.Join(gateDir, "package.json"), []byte("{\"type\":\"module\"}\n"), 0o644)
		js := "import { pathToFileURL } from 'node:url';\n" +
			"const mod = await import(pathToFileURL(process.env.GATE_PATH).href);\n" +
			"const gate = mod.default;\n" +
			"const calls = [];\n" +
			"const pi = { on: (name, fn) => { if (name === 'tool_call') calls.push(fn); } };\n" +
			"gate(pi);\n" +
			"const ctx = { cwd: process.env.DOC_ROOT };\n" +
			"const r1 = calls[0]({ toolName: 'read', input: { path: process.env.DOC_ROOT } }, ctx);\n" +
			"const r2 = calls[0]({ toolName: 'read', input: { path: '/etc/hostname' } }, ctx);\n" +
			"const r3 = calls[0]({ toolName: 'write', input: { path: process.env.DOC_PATH } }, ctx);\n" +
			"const r4 = calls[0]({ toolName: 'write', input: { path: process.env.REF_FILE } }, ctx);\n" +
			"const r5 = calls[0]({ toolName: 'edit', input: { path: process.env.DOC_PATH } }, ctx);\n" +
			"const r6 = calls[0]({ toolName: 'edit', input: { input: process.env.MARKER + ' ' + process.env.REF_FILE + '\\n' + process.env.MARKER + ':find\\nx' } }, ctx);\n" +
			"const r7 = calls[0]({ toolName: 'bash', input: {} }, ctx);\n" +
			"console.log(JSON.stringify([r1, r2, r3, r4, r5, r6, r7]));\n"
		if err := os.WriteFile(script, []byte(js), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(node, script)
		cmd.Env = append(os.Environ(), "TREES_AGENT_GATE_CONFIG="+cfgPath, "DOC_ROOT="+root, "DOC_PATH="+doc, "REF_FILE="+refFile, "GATE_PATH="+gatePath, "MARKER="+marker)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node gate check: %v: %s", err, out)
		}
		var results []map[string]any
		if err := json.Unmarshal(out, &results); err != nil {
			t.Fatalf("node gate output: %s", out)
		}
		blocked := []bool{false, true, false, true, false, true, true}
		for i, wantBlocked := range blocked {
			gotBlocked := results[i] != nil && results[i]["block"] == true
			if gotBlocked != wantBlocked {
				t.Errorf("gate call %d: got %v, want blocked=%v", i, results[i], wantBlocked)
			}
		}
	} else {
		t.Log("node not available; skipped executing gate source")
	}
}

func TestOpenSessionSwitchesAgent(t *testing.T) {
	stateDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "repo")
	os.MkdirAll(repoDir, 0o755)
	docPath := filepath.Join(repoDir, "doc.md")
	if err := os.WriteFile(docPath, []byte("# Doc\n\nHello target wording here.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TREES_FAKE_CLI_STATE", stateDir)
	t.Setenv("TREES_FAKE_DOC", docPath)
	t.Setenv("TREES_FAKE_REF", "")
	claudeCfg := filepath.Join(t.TempDir(), ".claude")
	os.MkdirAll(claudeCfg, 0o755)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeCfg)
	piWrapper := scriptFakeCLI(t, "pi")
	claudeWrapper := scriptFakeCLI(t, "claude")
	t.Setenv("TREES_PI_BIN", piWrapper)
	t.Setenv("TREES_CLAUDE_BIN", claudeWrapper)

	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	// Open as pi.
	piBackend := NewPIBackend(st, "pi", dataDir)
	mgr1 := NewManager(Options{Store: st, Backend: piBackend, Agent: "pi", PollInterval: 10 * time.Millisecond, RunPollInterval: 5 * time.Millisecond})
	if err := mgr1.Start(ctx); err != nil {
		t.Fatal(err)
	}
	sess, err := mgr1.OpenSession(ctx, docPath, repoDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	tv, err := mgr1.CreateComment(ctx, sess.ID, Selection{Start: 16, End: 30}, "EDIT_TARGET please")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "pi item done", func() bool {
		it, _ := st.GetQueueItem(tv.QueueItems[0].ID)
		return it != nil && it.State == "done"
	})
	if err := st.SetAgentSettings(sess.ID, "fake", "model-a", "high"); err != nil {
		t.Fatal(err)
	}
	before, _ := st.GetSession(sess.ID)
	if before.AgentSessionID == "" {
		t.Fatal("no pi agent session id stored")
	}
	oldAgentID := before.AgentSessionID
	if err := mgr1.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// Reopen as claude.
	claudeBackend := NewClaudeBackend(st, dataDir)
	mgr2 := NewManager(Options{Store: st, Backend: claudeBackend, Agent: "claude", PollInterval: 10 * time.Millisecond, RunPollInterval: 5 * time.Millisecond})
	if err := mgr2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mgr2.Close(c)
	}()
	sess2, err := mgr2.OpenSession(ctx, docPath, repoDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sess2.ID != sess.ID {
		t.Fatalf("session id changed: %s -> %s", sess.ID, sess2.ID)
	}
	if sess2.Agent != "claude" {
		t.Errorf("agent = %q, want claude", sess2.Agent)
	}
	if sess2.AgentSessionID != "" {
		t.Errorf("agent session id not cleared: %q", sess2.AgentSessionID)
	}
	if _, err := st.GetAgentSettings(sess.ID); err == nil {
		t.Errorf("model settings should be cleared on agent switch")
	}
	if threads, _ := st.ListThreads(sess.ID); len(threads) != 1 {
		t.Errorf("threads lost: %d", len(threads))
	}
	if revs, _ := st.ListRevisions(sess.ID); len(revs) < 2 {
		t.Errorf("revisions lost: %d", len(revs))
	}
	// New turn starts a fresh agent session id.
	tv2, err := mgr2.CreateChatMessage(ctx, sess.ID, "hello")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "claude chat done", func() bool {
		it, _ := st.GetQueueItem(tv2.QueueItems[0].ID)
		return it != nil && it.State == "done"
	})
	after, _ := st.GetSession(sess.ID)
	if after.AgentSessionID == "" || after.AgentSessionID == oldAgentID {
		t.Errorf("fresh agent session id = %q (old %q)", after.AgentSessionID, oldAgentID)
	}
}
