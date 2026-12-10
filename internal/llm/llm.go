// Package llm talks to language model APIs with tool calling. The hub calls them itself, so API keys never enter
// an agent's box.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
}

// ToolCall is the model asking to run a tool.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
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
}

// Provider completes conversations.
type Provider interface {
	Complete(ctx context.Context, req Request) (*Response, error)
}

// Config selects a provider.
type Config struct {
	// Provider is anthropic or openai.
	Provider string
	Model    string
	BaseURL  string
	Key      string
	// MaxTokens is the default limit of one response.
	MaxTokens int
}

// New returns the provider of c.
func New(c Config) (Provider, error) {
	if c.MaxTokens <= 0 {
		c.MaxTokens = 8192
	}
	client := &http.Client{Timeout: 10 * time.Minute}
	switch c.Provider {
	case "anthropic":
		if c.BaseURL == "" {
			c.BaseURL = "https://api.anthropic.com"
		}
		return &anthropic{c: c, http: client}, nil
	case "openai":
		if c.BaseURL == "" {
			c.BaseURL = "https://api.openai.com/v1"
		}
		return &openAI{c: c, http: client}, nil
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

// post sends body as JSON and decodes the answer into out. It retries rate limits and server errors with
// backoff, honouring Retry-After.
func post(ctx context.Context, client *http.Client, url string, header http.Header, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	delay := 2 * time.Second
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
		if err != nil {
			return err
		}
		req.Header = header.Clone()
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil || attempt == 5 {
				return err
			}
			if err := sleep(ctx, delay); err != nil {
				return err
			}
			delay *= 2
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusOK {
			return json.Unmarshal(raw, out)
		}
		if !retryable(resp.StatusCode) || attempt == 5 {
			return &StatusError{Status: resp.StatusCode, Body: string(raw)}
		}
		wait := delay
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 && s < 300 {
			wait = time.Duration(s) * time.Second
		}
		if err := sleep(ctx, wait); err != nil {
			return err
		}
		delay *= 2
	}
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
