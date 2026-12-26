package session

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if flavor := os.Getenv("TREES_FAKE_CLI"); flavor != "" {
		runFakeCLI(flavor)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type fakeCLI struct {
	flavor     string
	stateDir   string
	sessionID  string
	sessionDir string
	docPath    string
	refPath    string

	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[string]chan json.RawMessage
	activeMu  sync.Mutex
	active    map[string]*fakeRunState // pi/omp prompt id -> state
	abortFlag chan struct{}
}

type fakeRunState struct {
	aborted chan struct{}
	once    sync.Once
}

func (f *fakeCLI) send(v any) {
	b, _ := json.Marshal(v)
	f.writeMu.Lock()
	os.Stdout.Write(append(b, '\n'))
	f.writeMu.Unlock()
}

func (f *fakeCLI) appendArgv() {
	entry, _ := json.Marshal(map[string]any{"flavor": f.flavor, "argv": os.Args[1:]})
	fp, err := os.OpenFile(filepath.Join(f.stateDir, "argv.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	fp.Write(append(entry, '\n'))
	fp.Close()
}

func runFakeCLI(flavor string) {
	stateDir := os.Getenv("TREES_FAKE_CLI_STATE")
	if stateDir == "" {
		fmt.Fprintln(os.Stderr, "missing TREES_FAKE_CLI_STATE")
		os.Exit(1)
	}
	f := &fakeCLI{
		flavor:    flavor,
		stateDir:  stateDir,
		docPath:   os.Getenv("TREES_FAKE_DOC"),
		refPath:   os.Getenv("TREES_FAKE_REF"),
		pending:   map[string]chan json.RawMessage{},
		active:    map[string]*fakeRunState{},
		abortFlag: make(chan struct{}),
	}
	f.appendArgv()
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--session-id", "--resume":
			if i+1 < len(args) {
				f.sessionID = args[i+1]
				i++
			}
		case "--session-dir":
			if i+1 < len(args) {
				f.sessionDir = args[i+1]
				i++
			}
		}
	}
	if f.sessionID == "" {
		f.sessionID = "fake-session"
	}

	if flavor == "claude" {
		hasResume := false
		hasSessionID := false
		for _, a := range args {
			if a == "--resume" {
				hasResume = true
			}
			if a == "--session-id" {
				hasSessionID = true
			}
		}
		if hasResume {
			if _, err := os.Stat(filepath.Join(stateDir, "fail_resume")); err == nil {
				fmt.Fprintf(os.Stderr, "No conversation found with session ID: %s\n", f.sessionID)
				os.Exit(1)
			}
		}
		if hasSessionID {
			if _, err := os.Stat(filepath.Join(stateDir, "fail_sessionid")); err == nil {
				fmt.Fprintf(os.Stderr, "Error: Session ID %s is already in use.\n", f.sessionID)
				os.Exit(1)
			}
		}
	}
	if flavor == "omp" {
		f.send(map[string]any{"type": "ready"})
	}
	if flavor == "claude" {
		f.send(map[string]any{"type": "system", "subtype": "init", "session_id": f.sessionID})
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			continue
		}
		if flavor == "codex" {
			f.handleCodex(frame)
			continue
		}
		if !f.handleFrame(frame) {
			return
		}
	}
}

func (f *fakeCLI) transcriptPath() string {
	if f.flavor == "claude" {
		cfg := os.Getenv("CLAUDE_CONFIG_DIR")
		if cfg == "" {
			home, _ := os.UserHomeDir()
			cfg = filepath.Join(home, ".claude")
		}
		dir := filepath.Join(cfg, "projects", "fake")
		os.MkdirAll(dir, 0o755)
		return filepath.Join(dir, f.sessionID+".jsonl")
	}
	base := f.sessionDir
	if base == "" {
		base = filepath.Join(f.stateDir, "sessions")
		os.MkdirAll(base, 0o755)
	}
	return filepath.Join(base, f.sessionID+".jsonl")
}

func (f *fakeCLI) appendEntry(entry any) {
	b, _ := json.Marshal(entry)
	fp, err := os.OpenFile(f.transcriptPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	fp.Write(append(b, '\n'))
	fp.Close()
}

func (f *fakeCLI) readEntries() []map[string]any {
	var out []map[string]any
	fp, err := os.Open(f.transcriptPath())
	if err != nil {
		return out
	}
	defer fp.Close()
	sc := bufio.NewScanner(fp)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var e map[string]any
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

func (f *fakeCLI) lastAssistantText() string {
	entries := f.readEntries()
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if msg, ok := e["message"].(map[string]any); ok {
			if msg["role"] == "assistant" {
				return extractText(msg["content"])
			}
		}
	}
	return ""
}

func extractText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			if m, ok := b.(map[string]any); ok && m["type"] == "text" {
				if s, ok := m["text"].(string); ok {
					parts = append(parts, s)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func (f *fakeCLI) respond(id any, extra map[string]any) {
	frame := map[string]any{"type": "response", "success": true}
	if id != nil {
		frame["id"] = id
	}
	for k, v := range extra {
		frame[k] = v
	}
	f.send(frame)
}

func (f *fakeCLI) respondError(id any, command, msg string) {
	frame := map[string]any{"type": "response", "success": false, "command": command, "error": msg}
	if id != nil {
		frame["id"] = id
	}
	f.send(frame)
}

// waitResponse registers a pending control/extension response and blocks
// until the stdin loop delivers it.
func (f *fakeCLI) waitResponse(id string) json.RawMessage {
	ch := make(chan json.RawMessage, 1)
	f.pendingMu.Lock()
	f.pending[id] = ch
	f.pendingMu.Unlock()
	select {
	case raw := <-ch:
		return raw
	case <-time.After(15 * time.Second):
		return nil
	}
}

func (f *fakeCLI) deliverPending(id string, frame map[string]any) bool {
	raw, _ := json.Marshal(frame)
	f.pendingMu.Lock()
	ch, ok := f.pending[id]
	if ok {
		delete(f.pending, id)
	}
	f.pendingMu.Unlock()
	if ok {
		ch <- raw
		return true
	}
	return false
}

// handleFrame returns false to exit.
func (f *fakeCLI) handleFrame(frame map[string]any) bool {
	typ, _ := frame["type"].(string)
	id := frame["id"]
	switch typ {
	case "negotiate_protocol":
		f.respond(id, map[string]any{"command": "negotiate_protocol", "data": map[string]any{"protocolVersion": 2}})
	case "get_state":
		f.respond(id, map[string]any{"command": "get_state", "data": map[string]any{
			"model":         map[string]any{"provider": "fake", "id": "model-a"},
			"thinkingLevel": "medium",
			"sessionId":     f.sessionID,
		}})
	case "get_available_models":
		models := []map[string]any{
			{"id": "model-a", "name": "Model A", "provider": "fake", "contextWindow": 128000, "maxTokens": 16000, "reasoning": true,
				"thinkingLevelMap": map[string]any{"off": true, "low": true, "high": true},
				"thinking":         map[string]any{"efforts": []string{"low", "high"}}},
			{"id": "model-b", "name": "Model B", "provider": "fake", "contextWindow": 64000, "maxTokens": 8000, "reasoning": false},
		}
		f.respond(id, map[string]any{"command": "get_available_models", "data": map[string]any{"models": models}})
	case "set_model":
		modelID, _ := frame["modelId"].(string)
		if modelID == "model-a" || modelID == "model-b" {
			f.respond(id, map[string]any{"command": "set_model", "data": map[string]any{"id": modelID}})
		} else {
			f.respondError(id, "set_model", "Model not found: "+modelID)
		}
	case "set_thinking_level":
		lvl, _ := frame["level"].(string)
		if lvl == "off" || lvl == "low" || lvl == "high" {
			f.respond(id, map[string]any{"command": "set_thinking_level"})
		} else {
			f.respondError(id, "set_thinking_level", "unknown thinking level "+lvl)
		}
	case "get_messages":
		entries := f.readEntries()
		var msgs []map[string]any
		for _, e := range entries {
			if e["type"] == "message" {
				if msg, ok := e["message"]; ok {
					msgs = append(msgs, msg.(map[string]any))
				}
			}
		}
		if msgs == nil {
			msgs = []map[string]any{}
		}
		f.respond(id, map[string]any{"command": "get_messages", "data": map[string]any{"messages": msgs}})
	case "get_entries":
		entries := f.readEntries()
		if entries == nil {
			entries = []map[string]any{}
		}
		f.respond(id, map[string]any{"command": "get_entries", "data": map[string]any{"entries": entries}})
	case "get_session_stats":
		f.respond(id, map[string]any{"command": "get_session_stats", "data": map[string]any{
			"contextUsage": map[string]any{"tokens": 1234, "contextWindow": 128000, "percent": 1.0},
		}})
	case "get_last_assistant_text":
		f.respond(id, map[string]any{"command": "get_last_assistant_text", "data": map[string]any{"text": f.lastAssistantText()}})
	case "compact":
		try := strings.TrimSpace(f.env("TREES_FAKE_COMPACT_ERROR", ""))
		if try != "" {
			f.respondError(id, "compact", try)
			return true
		}
		f.appendCompaction()
		f.respond(id, map[string]any{"command": "compact", "data": map[string]any{"summary": "compacted"}})
		if f.flavor == "pi" {
			f.send(map[string]any{"type": "compaction_end", "aborted": false, "result": map[string]any{"summary": "s"}})
		} else {
			f.send(map[string]any{"type": "manual_compaction_end", "aborted": false, "result": map[string]any{"summary": "s"}})
		}
	case "abort":
		f.abortActive()
		f.respond(id, map[string]any{"command": "abort"})
	case "prompt":
		msg, _ := frame["message"].(string)
		if f.flavor == "pi" {
			f.respond(id, map[string]any{"command": "prompt", "data": map[string]any{"disposition": "started"}})
		} else {
			f.respond(id, map[string]any{"command": "prompt", "data": map[string]any{"agentInvoked": true}})
		}
		idStr := fmt.Sprint(id)
		run := &fakeRunState{aborted: make(chan struct{})}
		f.activeMu.Lock()
		f.active[idStr] = run
		f.activeMu.Unlock()
		go f.runPrompt(idStr, msg, run)
	case "extension_ui_response":
		f.deliverPending(fmt.Sprint(frame["id"]), frame)
	case "extension_ui_request":
		// ignore incoming fire-and-forget requests from host
	case "control_response":
		rid := ""
		if resp, ok := frame["response"].(map[string]any); ok {
			if s, ok := resp["request_id"].(string); ok {
				rid = s
			}
		}
		if rid != "" {
			f.deliverPending(rid, frame)
		}
	case "control_request":
		f.handleControlRequest(frame)
	case "user":
		f.handleClaudeUser(frame)
	case "control_cancel_request":
	default:
	}
	return true
}

func (f *fakeCLI) env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func (f *fakeCLI) appendCompaction() {
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	if f.flavor == "omp" {
		f.appendEntry(map[string]any{"type": "compaction_summary", "timestamp": ts, "summary": "s"})
	} else {
		f.appendEntry(map[string]any{"type": "compaction", "timestamp": ts, "summary": "s"})
	}
}

func (f *fakeCLI) abortActive() {
	f.activeMu.Lock()
	defer f.activeMu.Unlock()
	for _, r := range f.active {
		r.once.Do(func() { close(r.aborted) })
	}
}

func (f *fakeCLI) isAborted(run *fakeRunState) bool {
	select {
	case <-run.aborted:
		return true
	default:
		return false
	}
}

func (f *fakeCLI) waitAbortOrTimeout(run *fakeRunState) {
	select {
	case <-run.aborted:
	case <-time.After(2 * time.Second):
	}
}

func (f *fakeCLI) runPrompt(id, msg string, run *fakeRunState) {
	// Small delay so callers can observe the running state.
	time.Sleep(15 * time.Millisecond)
	if strings.Contains(msg, "WAIT_FOR_ABORT") {
		f.waitAbortOrTimeout(run)
		if f.isAborted(run) {
			f.finishRun(id, "", "", "aborted", true)
			return
		}
	}
	reply := f.computeReply(msg)
	if f.isAborted(run) {
		f.finishRun(id, "", "", "aborted", true)
		return
	}
	f.appendEntry(map[string]any{"type": "message", "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"role": "user", "content": msg}})
	f.appendEntry(map[string]any{"type": "message", "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"role": "assistant", "content": reply}})
	f.finishRun(id, msg, reply, "completed", false)
}

// computeReply handles prompt markers, performing tool-like side effects.
func (f *fakeCLI) computeReply(msg string) string {
	switch {
	case strings.Contains(msg, "WAIT_FOR_ABORT"):
		return "finished without abort"
	case strings.Contains(msg, "EDIT_TARGET"):
		if f.docPath != "" {
			b, err := os.ReadFile(f.docPath)
			if err == nil {
				updated := strings.Replace(string(b), "target wording", "edited wording", 1)
				os.WriteFile(f.docPath, []byte(updated), 0o644)
			}
		}
		return "Edited the document."
	case strings.Contains(msg, "READ_REF"):
		b, _ := os.ReadFile(f.refPath)
		return "Reference: " + strings.TrimSpace(string(b))
	case strings.Contains(msg, "READ_OUTSIDE"):
		return "outside allowed repositories"
	case strings.Contains(msg, "TOOL_ALLOW"), strings.Contains(msg, "TOOL_DENY"), strings.Contains(msg, "TOOL_PARK"):
		return f.runToolApproval(msg)
	case strings.Contains(msg, "PARK_ME"):
		return f.runExtensionPark()
	default:
		return "Reply: ok"
	}
}

func (f *fakeCLI) finishRun(id, msg, reply, status string, aborted bool) {
	if f.flavor == "claude" {
		if status == "aborted" {
			f.send(map[string]any{"type": "result", "subtype": "error", "is_error": true, "terminal_reason": "user-cancel", "errors": []string{"interrupted"}})
			return
		}
		if reply != "" {
			f.send(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": reply}}}})
		}
		f.send(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": reply})
		return
	}
	if reply != "" {
		f.send(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": reply}}}})
	}
	if f.flavor == "pi" {
		f.send(map[string]any{"type": "agent_settled", "aborted": aborted})
	} else {
		if reply != "" {
			// record assistant message in transcript
		}
		f.send(map[string]any{"type": "prompt_result", "id": id, "agentInvoked": true, "status": status})
	}
}

// runExtensionPark emits an extension_ui_request select and waits for the
// host response.
func (f *fakeCLI) runExtensionPark() string {
	f.send(map[string]any{"type": "extension_ui_request", "id": "ui-1", "method": "select", "title": "Allow tool?", "options": []string{"Allow", "Deny"}})
	raw := f.waitResponse("ui-1")
	if raw == nil {
		return "Permission answer: timeout"
	}
	var resp map[string]any
	json.Unmarshal(raw, &resp)
	return fmt.Sprintf("Permission answer: %v", resp["value"])
}

// runToolApproval (claude) emits a can_use_tool control_request and waits for
// the host's control_response.
func (f *fakeCLI) runToolApproval(msg string) string {
	input := map[string]any{}
	tool := "Read"
	if strings.Contains(msg, "TOOL_ALLOW") {
		input = map[string]any{"file_path": f.refPath}
	} else if strings.Contains(msg, "TOOL_DENY") {
		input = map[string]any{"file_path": "/etc/hostname"}
	} else if strings.Contains(msg, "TOOL_PARK") {
		input = map[string]any{"file_path": 42}
	}
	rid := "perm-1"
	f.send(map[string]any{"type": "control_request", "request_id": rid, "request": map[string]any{
		"subtype": "can_use_tool", "tool_name": tool, "input": input, "tool_use_id": "tu-1", "description": "needs approval",
	}})
	raw := f.waitResponse(rid)
	if raw == nil {
		return "TOOL_RESULT:timeout"
	}
	behavior := "none"
	var resp struct {
		Response struct {
			Response map[string]any `json:"response"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &resp) == nil {
		if b, ok := resp.Response.Response["behavior"].(string); ok {
			behavior = b
		}
	}
	// Normalize the tool_use_id field for the fake request.
	return "TOOL_RESULT:" + behavior
}

// handleControlRequest answers claude control_requests (list_models,
// set_model, apply_flag_settings, get_context_usage, interrupt).
func (f *fakeCLI) handleControlRequest(frame map[string]any) {
	rid, _ := frame["request_id"].(string)
	req, _ := frame["request"].(map[string]any)
	subtype, _ := req["subtype"].(string)
	success := func(resp any) {
		f.send(map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "success", "request_id": rid, "response": resp,
		}})
	}
	fail := func(msg string) {
		f.send(map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "error", "request_id": rid, "error": msg,
		}})
	}
	switch subtype {
	case "list_models":
		success(map[string]any{"models": []map[string]any{
			{"value": "default", "displayName": "Default", "supportedEffortLevels": []string{"low", "high", "max"}},
			{"value": "claude-opus", "displayName": "Opus", "supportedEffortLevels": []string{"low", "high"}},
			{"value": "hidden", "displayName": "Hidden", "disabled": true},
		}})
	case "set_model":
		model, _ := req["model"].(string)
		if model == "default" || model == "claude-opus" {
			success(map[string]any{"model": model})
		} else {
			fail("model not found: " + model)
		}
	case "apply_flag_settings":
		settings, _ := req["settings"].(map[string]any)
		lvl, _ := settings["effortLevel"].(string)
		if lvl == "low" || lvl == "high" || lvl == "max" {
			success(map[string]any{"applied": true})
		} else {
			fail("invalid effort level: " + lvl)
		}
	case "get_context_usage":
		success(map[string]any{"totalTokens": 2048, "rawMaxTokens": 200000, "maxTokens": 64000})
	case "interrupt":
		success(map[string]any{})
		f.abortActive()
	default:
		fail("unknown control request " + subtype)
	}
}

// handleClaudeUser handles a user turn (prompt or /compact).
func (f *fakeCLI) handleClaudeUser(frame map[string]any) {
	msg, _ := frame["message"].(map[string]any)
	content := extractText(msg["content"])
	if strings.TrimSpace(content) == "/compact" {
		go func() {
			time.Sleep(10 * time.Millisecond)
			ts := time.Now().UTC().Format(time.RFC3339)
			f.appendEntry(map[string]any{"type": "system", "subtype": "compact_boundary", "timestamp": ts, "compact_metadata": map[string]any{"trigger": "manual"}})
			f.send(map[string]any{"type": "system", "subtype": "compact_boundary", "compact_metadata": map[string]any{"trigger": "manual"}})
			f.send(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": "compacted"})
		}()
		return
	}
	id := fmt.Sprintf("claude-%d", time.Now().UnixNano())
	run := &fakeRunState{aborted: make(chan struct{})}
	f.activeMu.Lock()
	f.active[id] = run
	f.activeMu.Unlock()
	go func() {
		time.Sleep(15 * time.Millisecond)
		if strings.Contains(content, "WAIT_FOR_ABORT") {
			f.waitAbortOrTimeout(run)
			if f.isAborted(run) {
				f.finishRun(id, content, "", "aborted", true)
				return
			}
		}
		reply := f.computeReply(content)
		if f.isAborted(run) {
			f.finishRun(id, content, "", "aborted", true)
			return
		}
		f.appendEntry(map[string]any{"type": "user", "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"message": map[string]any{"role": "user", "content": content}})
		f.appendEntry(map[string]any{"type": "assistant", "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": reply}}, "stop_reason": "end_turn"}})
		f.finishRun(id, content, reply, "completed", false)
	}()
}

// initClaude emits the system/init frame for claude fake modes.
func (f *fakeCLI) initClaude() {
	f.send(map[string]any{"type": "system", "subtype": "init", "session_id": f.sessionID})
}

// scriptFakeCLI writes a shell wrapper that re-execs the test binary as the
// named flavor and sets the flavor binary env var.
func scriptFakeCLI(t *testing.T, flavor string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := filepath.Join(dir, flavor+".sh")
	body := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^$ -- \"$@\"\n", exe)
	// The wrapper only runs when the test binary sees TREES_FAKE_CLI set.
	_ = body
	// Use env to mark the fake CLI flavor and the test binary entry.
	wrapper := fmt.Sprintf("#!/bin/sh\nTREES_FAKE_CLI=%s exec %q \"$@\"\n", flavor, exe)
	if err := os.WriteFile(script, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}
