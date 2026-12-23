package claudeagent

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTextExtraction(t *testing.T) {
	if got := Text(json.RawMessage(`"hello"`)); got != "hello" {
		t.Errorf("string = %q", got)
	}
	if got := Text(json.RawMessage(`[{"type":"text","text":"a"},{"type":"tool_use"},{"type":"text","text":"b"}]`)); got != "a\nb" {
		t.Errorf("blocks = %q", got)
	}
	if got := Text(nil); got != "" {
		t.Errorf("nil = %q", got)
	}
}

func TestResultFrames(t *testing.T) {
	var rf ResultFrame
	if err := json.Unmarshal([]byte(`{"type":"result","subtype":"success","is_error":false,"result":"done"}`), &rf); err != nil {
		t.Fatal(err)
	}
	if rf.Subtype != "success" || rf.IsError || rf.IsUserCancel() {
		t.Errorf("success result = %+v", rf)
	}
	var cancel ResultFrame
	json.Unmarshal([]byte(`{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"user-cancel"}`), &cancel)
	if !cancel.IsError || !cancel.IsUserCancel() {
		t.Errorf("cancel result = %+v", cancel)
	}
	var failed ResultFrame
	json.Unmarshal([]byte(`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["e1","e2"]}`), &failed)
	if got := failed.ResultErrorText(); got != "e1; e2" {
		t.Errorf("joined errors = %q", got)
	}
	var fallback ResultFrame
	json.Unmarshal([]byte(`{"type":"result","subtype":"error_max_turns","is_error":true}`), &fallback)
	if got := fallback.ResultErrorText(); got != "error_max_turns" {
		t.Errorf("subtype fallback = %q", got)
	}
	var stop ResultFrame
	json.Unmarshal([]byte(`{"type":"result","is_error":true,"stop_reason":"interrupted"}`), &stop)
	if !stop.IsUserCancel() {
		t.Errorf("stop_reason interrupted should be user cancel")
	}
}

func TestModelsParsing(t *testing.T) {
	models, err := ParseModels(json.RawMessage(`{"models":[{"value":"default","displayName":"Default","supportedEffortLevels":["low","high"]},{"value":"hidden","disabled":true}]}`))
	if err != nil || len(models) != 2 || models[0].Value != "default" || !models[1].Disabled {
		t.Fatalf("models = %+v %v", models, err)
	}
}

func TestControlResponseCorrelation(t *testing.T) {
	var cr ControlResponse
	if err := json.Unmarshal([]byte(`{"type":"control_response","response":{"subtype":"success","request_id":"r1","response":{"behavior":"allow"}}}`), &cr); err != nil {
		t.Fatal(err)
	}
	if !cr.Success() || cr.RequestID() != "r1" {
		t.Errorf("control response = %+v", cr)
	}
	var alt ControlResponse
	json.Unmarshal([]byte(`{"type":"control_response","response":{"subtype":"error","requestId":"r2","error":"nope"}}`), &alt)
	if alt.Success() || alt.RequestID() != "r2" || alt.Response.Error != "nope" {
		t.Errorf("alt control response = %+v", alt)
	}
}

func TestCanUseToolRequest(t *testing.T) {
	var cr CanUseToolRequest
	raw := `{"type":"control_request","request_id":"r9","request":{"subtype":"can_use_tool","tool_name":"Read","input":{"file_path":"/etc/hostname"},"tool_use_id":"tu","description":"desc"}}`
	if err := json.Unmarshal([]byte(raw), &cr); err != nil {
		t.Fatal(err)
	}
	if cr.Request.Subtype != "can_use_tool" || cr.Request.ToolName != "Read" || cr.Request.Input["file_path"] != "/etc/hostname" || cr.RequestID != "r9" {
		t.Errorf("can_use_tool = %+v", cr)
	}
}

func TestTranscriptEntries(t *testing.T) {
	e, ok := ParseTranscriptEntry([]byte(`{"type":"user","timestamp":"2024-01-01T00:00:00Z","message":{"role":"user","content":"Hello prompt"}}`))
	if !ok || EntryRole(e) != "user" || EntryText(e) != "Hello prompt" {
		t.Fatalf("user entry = %+v", e)
	}
	e, ok = ParseTranscriptEntry([]byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Reply"}],"stop_reason":"end_turn"}}`))
	if !ok || EntryRole(e) != "assistant" || EntryText(e) != "Reply" || EntryStopReason(e) != "end_turn" {
		t.Fatalf("assistant entry = %+v", e)
	}
	e, ok = ParseTranscriptEntry([]byte(`{"type":"system","subtype":"compact_boundary","timestamp":"2024-01-02T03:04:05Z"}`))
	if !ok || e.Type != "system" || e.Subtype != "compact_boundary" || !strings.HasPrefix(e.Timestamp, "2024-01-02") {
		t.Fatalf("compact boundary = %+v", e)
	}
	if _, ok := ParseTranscriptEntry([]byte("not json")); ok {
		t.Errorf("malformed line should not parse")
	}
}

func TestBuildArgs(t *testing.T) {
	args := BuildArgs(SpawnConfig{SessionID: "abc", StandingInstructions: "stand", Resume: false})
	joined := strings.Join(args, " ")
	for _, want := range []string{"-p", "--input-format stream-json", "--output-format stream-json", "--verbose", "--safe-mode", "--setting-sources user", "--permission-mode default", "--tools Read,Edit,Write,Glob,Grep", "--append-system-prompt stand", "--session-id abc"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "--resume") {
		t.Errorf("new session should not use --resume: %s", joined)
	}
	resume := strings.Join(BuildArgs(SpawnConfig{SessionID: "abc", Resume: true}), " ")
	if !strings.Contains(resume, "--resume abc") || strings.Contains(resume, "--session-id") {
		t.Errorf("resume args = %s", resume)
	}
}
