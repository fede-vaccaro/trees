package session

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// handleCodex implements the app-server methods used by trees. Exercise the
// ordering where stdout notifications arrive immediately after the RPC reply.
func (f *fakeCLI) handleCodex(frame map[string]any) {
	type obj = map[string]any
	params, _ := frame["params"].(map[string]any)
	respond := func(result obj) { f.send(obj{"id": frame["id"], "result": result}) }
	reject := func(msg string) { f.send(obj{"id": frame["id"], "error": obj{"code": -32602, "message": msg}}) }
	notify := func(method string, p obj) {
		p["threadId"] = "thread"
		f.send(obj{"method": method, "params": p})
	}
	switch frame["method"] {
	case "initialize":
		respond(obj{})
	case "initialized":
	case "thread/start":
		if params["ephemeral"] != true || params["isolatedDynamicTools"] != true || !strings.Contains(fmt.Sprint(params["developerInstructions"]), f.docPath) {
			reject("missing review configuration")
			return
		}
		respond(obj{"thread": obj{"id": "thread"}, "model": "first", "isolatedDynamicTools": os.Getenv("TREES_FAKE_NO_ISOLATION") == ""})
	case "model/list":
		if params["cursor"] == nil {
			respond(obj{"data": []obj{{"model": "first"}, {"model": "hidden", "hidden": true}}, "nextCursor": "more"})
		} else {
			respond(obj{"data": []obj{{"model": "second", "displayName": "Second", "supportedReasoningEfforts": []obj{{"reasoningEffort": "high"}}}}})
		}
	case "turn/start":
		if params["threadId"] != "thread" || params["model"] != "second" || params["effort"] != "high" || params["clientUserMessageId"] == nil {
			reject("missing turn settings")
			return
		}
		prompt := fmt.Sprint(params["input"])
		if strings.Contains(prompt, "REJECT") {
			reject("turn rejected")
			return
		}
		respond(obj{"turn": obj{"id": "turn", "status": "inProgress"}})
		if strings.Contains(prompt, "WAIT_FOR_ABORT") {
			return
		}
		notify("thread/tokenUsage/updated", obj{"tokenUsage": obj{"last": obj{"totalTokens": 123}, "total": obj{"totalTokens": 999}, "modelContextWindow": 10000}})
		notify("item/completed", obj{"turnId": "turn", "item": obj{"type": "agentMessage", "text": "Reply: ok", "phase": "final_answer"}})
		notify("item/completed", obj{"turnId": "turn", "item": obj{"type": "agentMessage", "text": "Ignore progress", "phase": "commentary"}})
		notify("turn/completed", obj{"turn": obj{"id": "turn", "status": "completed"}})
	case "turn/interrupt":
		if params["turnId"] != "turn" {
			reject("wrong turn")
			return
		}
		respond(obj{})
		notify("turn/completed", obj{"turn": obj{"id": "turn", "status": "interrupted"}})
	case "thread/compact/start":
		respond(obj{})
		if os.Getenv("TREES_FAKE_COMPACT_FAILURE") != "" {
			notify("turn/completed", obj{"turn": obj{"status": "failed", "error": obj{"message": "cannot compact"}}})
			return
		}
		notify("item/completed", obj{"item": obj{"type": "contextCompaction"}})
		notify("turn/completed", obj{"turn": obj{"id": "compact", "status": "completed"}})
	default:
		reject("unimplemented method")
	}
}

func TestCodexBackendFlow(t *testing.T) {
	env := setupCLITestEnv(t, "codex")
	sess := env.openSession(t)
	b := env.backend
	ctx := env.ctx
	view, err := env.mgr.AgentState(ctx, sess.ID)
	if err != nil || view.Error != "" || len(view.Models) != 2 || view.Current == nil || view.Current.ModelID != "first" {
		t.Fatalf("models: %+v %v", view, err)
	}
	if !containsArg(argvEntries(t, env.stateDir), "app-server") {
		t.Fatal("missing app-server command")
	}
	_, err = env.mgr.SelectModel(ctx, sess.ID, ModelSelection{ProviderID: "codex", ModelID: "second", Variant: "high"})
	if err != nil {
		t.Fatal(err)
	}
	tv := env.createComment(t, sess.ID, "check this")
	item := env.waitItemTerminal(t, tv.QueueItems[0].ID, 5*time.Second)
	if item.State != "done" || env.lastAgentMessage(t, tv) != "Reply: ok" {
		t.Fatalf("item: %+v", item)
	}
	stored, _ := env.st.GetSession(sess.ID)
	agentID := stored.AgentSessionID
	if agentID == "" {
		t.Fatal("missing conversation id")
	}
	usage, err := b.ContextUsage(ctx, sess.ID, agentID)
	if err != nil || !usage.Available || usage.Used != 123 || usage.Max != 10000 {
		t.Fatalf("usage: %+v %v", usage, err)
	}
	active, _ := b.ActiveContextIDs(ctx, sess.ID, agentID)
	if !active[item.AgentMessageID] {
		t.Fatal("missing active message")
	}
	if _, err := env.mgr.CompactSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "compaction", func() bool {
		v, _ := env.mgr.AgentState(ctx, sess.ID)
		return !v.Compacting && v.Context.CompactionCount == 1
	})
	if active, _ := b.ActiveContextIDs(ctx, sess.ID, agentID); len(active) != 0 {
		t.Errorf("active after compact: %v", active)
	}
	if err := b.Submit(ctx, sess.ID, agentID, "bad", "REJECT"); err == nil || !strings.Contains(err.Error(), "turn rejected") {
		t.Fatalf("wrong RPC error: %v", err)
	}
	if err := b.Submit(ctx, sess.ID, agentID, "wait", "WAIT_FOR_ABORT"); err != nil {
		t.Fatal(err)
	}
	if err := b.Interrupt(ctx, sess.ID, agentID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "interrupt", func() bool {
		status, _ := b.Status(ctx, sess.ID, agentID, "wait")
		return status.State == RunInterrupted
	})
	// Simulate exit after a reply but before the worker records it in SQLite.
	if err := b.Submit(ctx, sess.ID, agentID, "unrecorded", "reply"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "reply", func() bool {
		status, _ := b.Status(ctx, sess.ID, agentID, "unrecorded")
		return status.State == RunCompleted
	})
	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}
	fresh := NewCodexBackend(env.st, env.dataDir)
	defer fresh.Close(ctx)
	for _, id := range []string{"unrecorded", item.AgentMessageID} {
		status, err := fresh.Status(ctx, sess.ID, agentID, id)
		if err != nil || status.State != RunCompleted || status.FinalText != "Reply: ok" {
			t.Fatalf("status: %+v %v", status, err)
		}
	}
}

func TestCodexRequiresToolIsolation(t *testing.T) {
	env := setupCLITestEnv(t, "codex")
	t.Setenv("TREES_FAKE_NO_ISOLATION", "1")
	sess := env.openSession(t)
	if _, err := env.backend.EnsureSession(env.ctx, sess.ID, "", ""); err == nil || !strings.Contains(err.Error(), "isolated") {
		t.Fatalf("expected isolation failure, got %v", err)
	}
}

func TestCodexCompactionError(t *testing.T) {
	env := setupCLITestEnv(t, "codex")
	t.Setenv("TREES_FAKE_COMPACT_FAILURE", "1")
	sess := env.openSession(t)
	if _, err := env.mgr.CompactSession(env.ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "compaction error", func() bool {
		v, err := env.mgr.AgentState(env.ctx, sess.ID)
		return err == nil && !v.Compacting && v.CompactionError == "cannot compact"
	})
}
