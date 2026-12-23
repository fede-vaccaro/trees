package piagent

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"testing"
)

func TestAssistantTextExtraction(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"string", `"hello"`, "hello"},
		{"text blocks", `[{"type":"text","text":"a"},{"type":"tool_use"},{"type":"text","text":"b"}]`, "a\nb"},
		{"empty", `[]`, ""},
		{"null", `null`, ""},
	}
	for _, tc := range cases {
		if got := AssistantText(json.RawMessage(tc.raw)); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPromptResultStatuses(t *testing.T) {
	pr, ok := ParsePromptResult(json.RawMessage(`{"type":"prompt_result","id":"msg_1","status":"completed"}`))
	if !ok || pr.Status != "completed" || string(pr.ID) != `"msg_1"` {
		t.Fatalf("parse = %+v %v", pr, ok)
	}
	pr, ok = ParsePromptResult(json.RawMessage(`{"type":"prompt_result","id":"msg_2","status":"error","error":{"message":"boom"}}`))
	if !ok || pr.Status != "error" {
		t.Fatalf("parse error = %+v %v", pr, ok)
	}
	if got := ErrorText(pr.Error); got != "boom" {
		t.Errorf("error text = %q", got)
	}
	if got := ErrorText(json.RawMessage(`"raw"`)); got != "raw" {
		t.Errorf("raw error text = %q", got)
	}
	if _, ok := ParsePromptResult(json.RawMessage(`{"type":"message_end"}`)); ok {
		t.Errorf("message_end parsed as prompt_result")
	}
}

func TestModelVariants(t *testing.T) {
	withMap := ModelEntry{ID: "a", Reasoning: true, ThinkingLevelMap: map[string]any{"high": true, "low": true, "off": true}}
	if got := ModelVariants("pi", withMap); !reflect.DeepEqual(got, []string{"high", "low", "off"}) {
		t.Errorf("pi map variants = %v", got)
	}
	noMap := ModelEntry{ID: "a", Reasoning: true}
	if got := ModelVariants("pi", noMap); len(got) != 7 || got[0] != "off" || got[6] != "max" {
		t.Errorf("pi default variants = %v", got)
	}
	if got := ModelVariants("pi", ModelEntry{ID: "a", Reasoning: false, ThinkingLevelMap: map[string]any{"x": true}}); len(got) != 0 {
		t.Errorf("pi non-reasoning variants = %v", got)
	}
	ompEfforts := ModelEntry{ID: "a", Reasoning: true}
	ompEfforts.Thinking.Efforts = []string{"low", "high"}
	if got := ModelVariants("omp", ompEfforts); !reflect.DeepEqual(got, []string{"off", "low", "high"}) {
		t.Errorf("omp efforts variants = %v", got)
	}
	if got := ModelVariants("omp", ModelEntry{ID: "a", Reasoning: true}); len(got) != 7 || got[0] != "off" {
		t.Errorf("omp default variants = %v", got)
	}
	if got := ModelVariants("omp", ModelEntry{ID: "a", Reasoning: false}); len(got) != 0 {
		t.Errorf("omp non-reasoning variants = %v", got)
	}
}

func TestChunkReassembly(t *testing.T) {
	payload, _ := json.Marshal(map[string]any{"type": "response", "id": "trees-1", "success": true, "data": map[string]any{"text": "abc"}})
	half := len(payload) / 2
	enc := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	chunk := func(idx, count int, data []byte) json.RawMessage {
		raw, _ := json.Marshal(map[string]any{
			"type": "rpc_chunk", "chunkId": "c1", "index": idx, "count": count,
			"byteLength": len(payload), "data": enc(data),
		})
		return raw
	}
	a := NewChunkAssembler()
	// Out-of-order: second chunk first.
	if out, err := a.Add(chunk(1, 2, payload[half:])); err != nil || out != nil {
		t.Fatalf("second chunk: out=%s err=%v", out, err)
	}
	out, err := a.Add(chunk(0, 2, payload[:half]))
	if err != nil {
		t.Fatalf("first chunk err = %v", err)
	}
	if string(out) != string(payload) {
		t.Errorf("reassembled = %s, want %s", out, payload)
	}

	// Truncated payload: byteLength mismatch.
	bad := map[string]any{"type": "rpc_chunk", "chunkId": "c2", "index": 0, "count": 1, "byteLength": 999, "data": enc([]byte(`{"type":"response"}`))}
	raw, _ := json.Marshal(bad)
	if _, err := a.Add(raw); err == nil {
		t.Errorf("expected byteLength mismatch error")
	}

	// Invalid base64.
	badB64, _ := json.Marshal(map[string]any{"type": "rpc_chunk", "chunkId": "c3", "index": 0, "count": 1, "byteLength": 2, "data": "!!!"})
	if _, err := a.Add(badB64); err == nil {
		t.Errorf("expected decode error")
	}

	// Invalid index.
	badIdx, _ := json.Marshal(map[string]any{"type": "rpc_chunk", "chunkId": "c4", "index": 5, "count": 2, "byteLength": 2, "data": "e30="})
	if _, err := a.Add(badIdx); err == nil {
		t.Errorf("expected index error")
	}
}

func TestContextUsageMapping(t *testing.T) {
	stats, ok := ParseContextStats(json.RawMessage(`{"contextUsage":{"tokens":1234,"contextWindow":128000,"percent":1.0}}`))
	if !ok || stats.Tokens == nil || *stats.Tokens != 1234 || stats.ContextWindow != 128000 {
		t.Fatalf("stats = %+v %v", stats, ok)
	}
	_, ok = ParseContextStats(json.RawMessage(`{"contextUsage":{"tokens":null,"contextWindow":128000,"percent":null}}`))
	if !ok {
		t.Fatalf("null tokens should parse")
	}
	stats, _ = ParseContextStats(json.RawMessage(`{"contextUsage":{"tokens":null,"contextWindow":128000}}`))
	if stats.Tokens != nil {
		t.Errorf("null tokens should be nil, got %v", *stats.Tokens)
	}
	if _, ok := ParseContextStats(json.RawMessage(`{"other":1}`)); ok {
		t.Errorf("missing contextUsage should not parse")
	}
}

func TestCompactionEnd(t *testing.T) {
	cases := []struct {
		flavor string
		raw    string
		want   bool
	}{
		{"pi", `{"type":"compaction_end","aborted":false,"result":{"summary":"s"}}`, true},
		{"pi", `{"type":"compaction_end","aborted":true,"result":{"summary":"s"}}`, false},
		{"pi", `{"type":"compaction_end","aborted":false}`, false},
		{"omp", `{"type":"manual_compaction_end","aborted":false}`, true},
		{"omp", `{"type":"auto_compaction_end","aborted":false}`, true},
		{"omp", `{"type":"manual_compaction_end","aborted":false,"skipped":true}`, false},
		{"omp", `{"type":"compaction_end","aborted":false,"result":{}}`, false},
	}
	for _, tc := range cases {
		if got := CompactionEnd(tc.flavor, json.RawMessage(tc.raw)); got != tc.want {
			t.Errorf("%s %s: got %v, want %v", tc.flavor, tc.raw, got, tc.want)
		}
	}
}

func TestExtensionUIRequests(t *testing.T) {
	req, ok := ParseExtensionUIRequest(json.RawMessage(`{"type":"extension_ui_request","id":"1","method":"select","title":"Allow?","options":["Allow","Deny"]}`))
	if !ok || len(req.Options) != 2 || req.Options[0].Value != "Allow" || DenyOptionIndex(req) != 1 {
		t.Fatalf("select = %+v %v", req, ok)
	}
	objReq, ok := ParseExtensionUIRequest(json.RawMessage(`{"type":"extension_ui_request","id":"2","method":"select","title":"t","options":[{"label":"Yes","value":"y"},{"label":"Block"}]}`))
	if !ok || DenyOptionIndex(objReq) != 1 || objReq.Options[1].Value != "Block" {
		t.Fatalf("object select = %+v", objReq)
	}
	if _, ok := ParseExtensionUIRequest(json.RawMessage(`{"type":"extension_ui_request","id":"3","method":"notify","message":"hi"}`)); ok {
		t.Errorf("notify should be ignored")
	}
	if _, ok := ParseExtensionUIRequest(json.RawMessage(`{"type":"extension_ui_request","id":"4","method":"confirm","title":"ok?"}`)); !ok {
		t.Errorf("confirm should parse")
	}
}

func TestEntryTimeParsing(t *testing.T) {
	_ = NewChunkAssembler()
}
