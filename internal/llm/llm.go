// Package llm talks to language model APIs with tool calling. The hub calls them itself, so API keys and sign-in
// tokens never enter an agent's box.
package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Message is one turn of a conversation.
type Message struct {
	// Role is user or assistant. Tool results are sent in user messages.
	Role        string       `json:"role"`
	Text        string       `json:"text,omitempty"`
	ToolCalls   []ToolCall   `json:"tool_calls,omitempty"`
	ToolResults []ToolResult `json:"tool_results,omitempty"`
	// Replay is what an assistant turn hands back to the API with the rest of the conversation, the encrypted
	// reasoning of the Responses API.
	Replay json.RawMessage `json:"replay,omitempty"`
}

// ToolCall is the model asking to run a tool.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	// Signature is Gemini's thought signature of the call, which later requests send back with the call.
	Signature string `json:"signature,omitempty"`
}

// ToolResult answers a ToolCall.
type ToolResult struct {
	CallID  string `json:"call_id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
}

// Tool is a tool offered to the model. Schema is a JSON schema of its arguments.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
}

// Request asks the model for its next turn.
type Request struct {
	System   string
	Messages []Message
	Tools    []Tool
}

// Usage counts tokens of one response.
type Usage struct {
	Input  int `json:"input"`
	Output int `json:"output"`
	// CacheRead counts input tokens served from the provider's prompt cache. Input includes them.
	CacheRead int `json:"cache_read,omitempty"`
}

// Response is the model's turn.
type Response struct {
	Text       string
	ToolCalls  []ToolCall
	Usage      Usage
	StopReason string
	// Replay goes into the assistant Message of this turn.
	Replay json.RawMessage
}

// Provider completes conversations.
type Provider interface {
	Complete(ctx context.Context, req Request) (*Response, error)
}

// Config selects a provider.
type Config struct {
	// Provider is anthropic (Messages API) or openai (Chat Completions API) with an API key. claude-code (Messages),
	// codex (Responses) and antigravity (Gemini generateContent) use a subscription sign-in.
	Provider string
	Model    string
	// BaseURL is the API's origin for a key. For a sign-in it is the chat route that serves the sign-in's requests.
	BaseURL string
	Key     string
	// MaxTokens is the default limit of one response. Codex and Antigravity choose their own.
	MaxTokens int
	// Client sends the requests. Nil uses a client with a ten minute timeout.
	Client *http.Client
}

// New returns the provider of c.
func New(c Config) (Provider, error) {
	if c.MaxTokens <= 0 {
		c.MaxTokens = 8192
	}
	client := cmp.Or(c.Client, &http.Client{Timeout: 10 * time.Minute})
	switch c.Provider {
	case "anthropic":
		c.BaseURL = cmp.Or(c.BaseURL, "https://api.anthropic.com")
		return &anthropic{c: c, http: client}, nil
	case "openai":
		c.BaseURL = cmp.Or(c.BaseURL, "https://api.openai.com/v1")
		return &openAI{c: c, http: client}, nil
	case "claude-code":
		return &anthropic{c: c, http: client, signIn: true}, nil
	case "codex":
		return &responses{c: c, http: client}, nil
	case "antigravity":
		return &gemini{c: c, http: client}, nil
	}
	return nil, fmt.Errorf("unknown provider %q", c.Provider)
}

// StatusError is an error answer of the API.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("model API answered %d: %s", e.Status, strings.TrimSpace(e.Body))
}

func retryable(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

// send posts body as JSON and returns the answer. It retries rate limits and server errors with backoff, honouring
// Retry-After.
func send(ctx context.Context, client *http.Client, url string, header http.Header, body any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	delay := 2 * time.Second
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		maps.Copy(req.Header, header)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil || attempt == 5 {
				return nil, err
			}
			if err := sleep(ctx, delay); err != nil {
				return nil, err
			}
			delay *= 2
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			return raw, nil
		}
		if !retryable(resp.StatusCode) || attempt == 5 {
			return nil, &StatusError{Status: resp.StatusCode, Body: string(raw)}
		}
		wait := delay
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 && s < 300 {
			wait = time.Duration(s) * time.Second
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
		delay *= 2
	}
}

// post sends body as JSON and decodes the answer into out, retrying like send.
func post(ctx context.Context, client *http.Client, url string, header http.Header, body, out any) error {
	raw, err := send(ctx, client, url, header, body)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// ErrCutOff is a streamed answer that ended before its last event. The sign-in's chat route passes on whatever the
// vendor sent before the connection broke, so a cut answer reaches the hub as a short stream that looks fine.
var ErrCutOff = errors.New("the model's answer was cut off before it ended")

// events splits a server-sent event stream into the data of its events.
func events(stream []byte) [][]byte {
	var out [][]byte
	var data []byte
	for line := range bytes.Lines(stream) {
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			if data != nil {
				out = append(out, data)
				data = nil
			}
			continue
		}
		d, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		d = bytes.TrimPrefix(d, []byte(" "))
		if data != nil {
			data = append(data, '\n')
		}
		data = append(data, d...)
	}
	if data != nil {
		out = append(out, data)
	}
	return out
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}
