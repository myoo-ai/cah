package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

type anthropic struct {
	c    Config
	http *http.Client
}

type aBlock struct {
	Type         string          `json:"type"`
	Text         string          `json:"text,omitempty"`
	ID           string          `json:"id,omitempty"`
	Name         string          `json:"name,omitempty"`
	Input        json.RawMessage `json:"input,omitempty"`
	ToolUseID    string          `json:"tool_use_id,omitempty"`
	Content      string          `json:"content,omitempty"`
	IsError      bool            `json:"is_error,omitempty"`
	CacheControl *aCache         `json:"cache_control,omitempty"`
}

type aCache struct {
	Type string `json:"type"`
}

type aMessage struct {
	Role    string   `json:"role"`
	Content []aBlock `json:"content"`
}

type aTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
	CacheControl *aCache         `json:"cache_control,omitempty"`
}

type aRequest struct {
	Model     string     `json:"model"`
	MaxTokens int        `json:"max_tokens"`
	System    []aBlock   `json:"system,omitempty"`
	Messages  []aMessage `json:"messages"`
	Tools     []aTool    `json:"tools,omitempty"`
}

type aResponse struct {
	Content    []aBlock `json:"content"`
	StopReason string   `json:"stop_reason"`
	Usage      struct {
		Input       int `json:"input_tokens"`
		Output      int `json:"output_tokens"`
		CacheRead   int `json:"cache_read_input_tokens"`
		CacheCreate int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

// Complete calls the Messages API. The system prompt, the tools and the conversation so far are marked for the
// prompt cache, so each turn pays full price only for what is new.
func (a *anthropic) Complete(ctx context.Context, req Request) (*Response, error) {
	ephemeral := &aCache{Type: "ephemeral"}
	body := aRequest{Model: a.c.Model, MaxTokens: a.c.MaxTokens}
	if req.System != "" {
		body.System = []aBlock{{Type: "text", Text: req.System, CacheControl: ephemeral}}
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, aTool{Name: t.Name, Description: t.Description, InputSchema: t.Schema})
	}
	if n := len(body.Tools); n > 0 {
		body.Tools[n-1].CacheControl = ephemeral
	}
	for _, m := range req.Messages {
		am := aMessage{Role: m.Role}
		for _, r := range m.ToolResults {
			content := r.Content
			if content == "" {
				content = "(no output)"
			}
			am.Content = append(am.Content, aBlock{Type: "tool_result", ToolUseID: r.CallID, Content: content, IsError: r.IsError})
		}
		if m.Text != "" {
			am.Content = append(am.Content, aBlock{Type: "text", Text: m.Text})
		}
		for _, c := range m.ToolCalls {
			args := c.Arguments
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			am.Content = append(am.Content, aBlock{Type: "tool_use", ID: c.ID, Name: c.Name, Input: args})
		}
		body.Messages = append(body.Messages, am)
	}
	if n := len(body.Messages); n > 0 && len(body.Messages[n-1].Content) > 0 {
		last := &body.Messages[n-1].Content[len(body.Messages[n-1].Content)-1]
		last.CacheControl = ephemeral
	}
	header := http.Header{"X-Api-Key": {a.c.Key}, "Anthropic-Version": {"2023-06-01"}}
	var out aResponse
	if err := post(ctx, a.http, strings.TrimSuffix(a.c.BaseURL, "/")+"/v1/messages", header, body, &out); err != nil {
		return nil, err
	}
	res := &Response{StopReason: out.StopReason, Usage: Usage{
		Input:     out.Usage.Input + out.Usage.CacheRead + out.Usage.CacheCreate,
		Output:    out.Usage.Output,
		CacheRead: out.Usage.CacheRead,
	}}
	var text []string
	for _, b := range out.Content {
		switch b.Type {
		case "text":
			text = append(text, b.Text)
		case "tool_use":
			res.ToolCalls = append(res.ToolCalls, ToolCall{ID: b.ID, Name: b.Name, Arguments: b.Input})
		}
	}
	res.Text = strings.Join(text, "\n")
	return res, nil
}
