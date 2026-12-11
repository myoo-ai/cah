package llm

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// chatRoute plays a sign-in's chat route. It keeps the request body and answers with a fixed event stream.
func chatRoute(t *testing.T, stream string, body *map[string]any) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("a sign-in request carried a key: %v", r.Header)
		}
		_ = json.NewDecoder(r.Body).Decode(body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(ts.Close)
	return ts.URL + "/ai/chat"
}

func TestClaudeCodeStream(t *testing.T) {
	var body map[string]any
	url := chatRoute(t, `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":90,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"The OOM "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"killer."}}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"c2","name":"bash","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"dmesg\"}"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`, &body)
	p, _ := New(Config{Provider: "claude-code", Model: "m", BaseURL: url})
	res, err := p.Complete(t.Context(), conversation)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "The OOM killer." || len(res.ToolCalls) != 1 || string(res.ToolCalls[0].Arguments) != `{"command":"dmesg"}` || res.StopReason != "tool_use" {
		t.Errorf("response = %+v", res)
	}
	if res.Usage != (Usage{Input: 100, Output: 5, CacheRead: 90}) {
		t.Errorf("usage = %+v", res.Usage)
	}
	if body["model"] != "m" || body["system"] == nil {
		t.Errorf("body = %v; want the Messages request", body)
	}
}

func TestClaudeCodeStreamError(t *testing.T) {
	var body map[string]any
	url := chatRoute(t, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n", &body)
	p, _ := New(Config{Provider: "claude-code", Model: "m", BaseURL: url})
	if _, err := p.Complete(t.Context(), conversation); err == nil || !strings.Contains(err.Error(), "Overloaded") {
		t.Errorf("err = %v; want the stream's error", err)
	}
}

func TestCodexReplaysReasoning(t *testing.T) {
	var body map[string]any
	url := chatRoute(t, `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_2","summary":[],"encrypted_content":"enc2"}}

data: {"type":"response.output_text.delta","delta":"Looking"}

data: {"type":"response.output_item.done","output_index":1,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Looking at dmesg."}]}}

data: {"type":"response.output_item.done","output_index":2,"item":{"type":"function_call","call_id":"call_2","name":"bash","arguments":"{\"command\":\"dmesg\"}"}}

data: {"type":"response.completed","response":{"usage":{"input_tokens":100,"output_tokens":7,"input_tokens_details":{"cached_tokens":80}}}}

`, &body)
	req := conversation
	req.Messages = append([]Message(nil), conversation.Messages...)
	req.Messages[1].Replay = json.RawMessage(`[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"enc1"}]`)
	p, _ := New(Config{Provider: "codex", Model: "gpt-codex", BaseURL: url})
	res, err := p.Complete(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "Looking at dmesg." || len(res.ToolCalls) != 1 || res.ToolCalls[0].ID != "call_2" || string(res.ToolCalls[0].Arguments) != `{"command":"dmesg"}` {
		t.Errorf("response = %+v", res)
	}
	if res.Usage != (Usage{Input: 100, Output: 7, CacheRead: 80}) || !strings.Contains(string(res.Replay), `"enc2"`) {
		t.Errorf("usage %+v, replay %s", res.Usage, res.Replay)
	}
	var types []string
	for _, it := range body["input"].([]any) {
		m := it.(map[string]any)
		types = append(types, itemType(m))
	}
	if want := "user reasoning message function_call function_call_output"; strings.Join(types, " ") != want {
		t.Errorf("input items = %v; want %s", types, want)
	}
	if body["instructions"] != conversation.System || body["store"] != false {
		t.Errorf("body = %v", body)
	}
}

// itemType names an input item by its type, or by its role for a plain message.
func itemType(m map[string]any) string {
	if t, ok := m["type"].(string); ok {
		return t
	}
	return m["role"].(string)
}

func TestAntigravitySendsSignaturesAndNames(t *testing.T) {
	var body map[string]any
	url := chatRoute(t, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"weighing it","thought":true}]}}]}

data: {"candidates":[{"content":{"role":"model","parts":[{"text":"The OOM "}]}}]}

data: {"candidates":[{"content":{"role":"model","parts":[{"text":"killer."},{"functionCall":{"name":"bash","args":{"command":"dmesg"}},"thoughtSignature":"sig2"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":5,"thoughtsTokenCount":3,"cachedContentTokenCount":60}}

`, &body)
	req := conversation
	req.Messages = append([]Message(nil), conversation.Messages...)
	req.Messages[1].ToolCalls = []ToolCall{{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"command":"uptime"}`), Signature: "sig1"}}
	p, _ := New(Config{Provider: "antigravity", Model: "gemini-3-pro", BaseURL: url})
	res, err := p.Complete(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "The OOM killer." || len(res.ToolCalls) != 1 || res.ToolCalls[0].Signature != "sig2" || res.ToolCalls[0].Name != "bash" {
		t.Errorf("response = %+v", res)
	}
	if res.Usage != (Usage{Input: 100, Output: 8, CacheRead: 60}) {
		t.Errorf("usage = %+v", res.Usage)
	}
	raw, _ := json.Marshal(body["contents"])
	for _, want := range []string{`"thoughtSignature":"sig1"`, `"functionResponse":{"name":"bash","response":{"result":"up 13:09"}}`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("contents %s lack %s", raw, want)
		}
	}
	decl, _ := json.Marshal(body["tools"])
	if !strings.Contains(string(decl), `"parameters":{"properties":{"command":{"type":"STRING"}},"type":"OBJECT"}`) {
		t.Errorf("tools = %s; want the schema in Gemini's subset", decl)
	}
}

func TestGeminiSchema(t *testing.T) {
	var s schema
	_ = json.Unmarshal([]byte(`{"type":"object","properties":{
		"note":{"anyOf":[{"type":"string"},{"type":"null"}],"description":"why"},
		"tags":{"type":"array"},
		"meta":{"type":"object","description":"extra fields"},
		"limit":{"type":["integer","null"],"minimum":1},
		"mode":{"type":"string","enum":["a","b"]}},"required":["mode"]}`), &s)
	got, _ := json.Marshal(s.gemini())
	want := `{"properties":{"limit":{"minimum":1,"nullable":true,"type":"INTEGER"},"meta":{"description":"extra fields (JSON object text)","type":"STRING"},"mode":{"enum":["a","b"],"type":"STRING"},"note":{"description":"why","nullable":true,"type":"STRING"},"tags":{"items":{"type":"STRING"},"type":"ARRAY"}},"required":["mode"],"type":"OBJECT"}`
	if string(got) != want {
		t.Errorf("gemini schema =\n%s\nwant\n%s", got, want)
	}
}

// TestCutOffStreams sends each dialect the first part of an answer whose connection broke before the last event.
func TestCutOffStreams(t *testing.T) {
	tests := []struct {
		provider string
		stream   string
	}{
		{"claude-code", "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"c2\",\"name\":\"bash\",\"input\":{}}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"rm\"}}\n\n"},
		{"codex", "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"call_2\",\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"uptime\\\"}\"}}\n\n"},
		{"antigravity", "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"bash\",\"args\":{\"command\":\"uptime\"}}}]}}]}\n\n"},
	}
	for _, tt := range tests {
		var body map[string]any
		p, _ := New(Config{Provider: tt.provider, Model: "m", BaseURL: chatRoute(t, tt.stream, &body)})
		if res, err := p.Complete(t.Context(), conversation); !errors.Is(err, ErrCutOff) {
			t.Errorf("%s: Complete = %+v, %v; want ErrCutOff, so no tool of a cut answer runs", tt.provider, res, err)
		}
	}
}
