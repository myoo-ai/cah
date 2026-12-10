package llm

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

var conversation = Request{
	System: "You check servers.",
	Messages: []Message{
		{Role: "user", Text: "Why did php-fpm stop?"},
		{Role: "assistant", Text: "Checking.", ToolCalls: []ToolCall{{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"command":"uptime"}`)}}},
		{Role: "user", ToolResults: []ToolResult{{CallID: "c1", Content: "up 13:09", IsError: false}}},
	},
	Tools: []Tool{{Name: "bash", Description: "Runs a command.", Schema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}}}`)}},
}

func TestAnthropic(t *testing.T) {
	var body map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != "k" {
			t.Errorf("request %s with key %q", r.URL.Path, r.Header.Get("X-Api-Key"))
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"The OOM killer."},{"type":"tool_use","id":"c2","name":"bash","input":{"command":"dmesg"}}],
			"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":90}}`)
	}))
	defer ts.Close()
	p, err := New(Config{Provider: "anthropic", Model: "m", BaseURL: ts.URL, Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Complete(t.Context(), conversation)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "The OOM killer." || len(res.ToolCalls) != 1 || string(res.ToolCalls[0].Arguments) != `{"command":"dmesg"}` {
		t.Errorf("response = %+v", res)
	}
	if res.Usage.Input != 100 || res.Usage.CacheRead != 90 {
		t.Errorf("usage = %+v; want 100 input tokens with 90 from the cache", res.Usage)
	}
	msgs := body["messages"].([]any)
	last := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if last["type"] != "tool_result" || last["tool_use_id"] != "c1" || last["cache_control"] == nil {
		t.Errorf("last block = %v; want a cached tool_result for c1", last)
	}
}

func TestOpenAI(t *testing.T) {
	var body struct {
		Messages []map[string]any `json:"messages"`
		Tools    []map[string]any `json:"tools"`
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[
			{"id":"c2","type":"function","function":{"name":"bash","arguments":"{\"command\":"}}]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":40,"completion_tokens":4}}`)
	}))
	defer ts.Close()
	p, err := New(Config{Provider: "openai", Model: "m", BaseURL: ts.URL, Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Complete(t.Context(), conversation)
	if err != nil {
		t.Fatal(err)
	}
	roles := make([]string, len(body.Messages))
	for i, m := range body.Messages {
		roles[i] = m["role"].(string)
	}
	if strings.Join(roles, ",") != "system,user,assistant,tool" {
		t.Errorf("roles = %v", roles)
	}
	// broken arguments reach the tool as a JSON string, so it can tell the model
	if len(res.ToolCalls) != 1 || string(res.ToolCalls[0].Arguments) != `"{\"command\":"` {
		t.Errorf("tool calls = %+v", res.ToolCalls)
	}
}

func TestRetriesRateLimits(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer ts.Close()
	p, _ := New(Config{Provider: "openai", Model: "m", BaseURL: ts.URL, Key: "k"})
	res, err := p.Complete(t.Context(), Request{Messages: []Message{{Role: "user", Text: "hi"}}})
	if err != nil || res.Text != "ok" || calls.Load() != 2 {
		t.Errorf("Complete = %v, %v after %d calls; want ok after a retry", res, err, calls.Load())
	}
}
