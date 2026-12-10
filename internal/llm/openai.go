package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

type openAI struct {
	c    Config
	http *http.Client
}

type oFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Arguments   string          `json:"arguments,omitempty"`
}

type oToolCall struct {
	ID       string    `json:"id"`
	Type     string    `json:"type"`
	Function oFunction `json:"function"`
}

type oMessage struct {
	Role       string      `json:"role"`
	Content    *string     `json:"content"`
	ToolCalls  []oToolCall `json:"tool_calls,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
}

type oTool struct {
	Type     string    `json:"type"`
	Function oFunction `json:"function"`
}

type oRequest struct {
	Model     string     `json:"model"`
	MaxTokens int        `json:"max_tokens"`
	Messages  []oMessage `json:"messages"`
	Tools     []oTool    `json:"tools,omitempty"`
}

type oResponse struct {
	Choices []struct {
		Message      oMessage `json:"message"`
		FinishReason string   `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
		Details    struct {
			Cached int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

// Complete calls the Chat Completions API. Tool results become tool messages.
func (o *openAI) Complete(ctx context.Context, req Request) (*Response, error) {
	body := oRequest{Model: o.c.Model, MaxTokens: o.c.MaxTokens}
	if req.System != "" {
		body.Messages = append(body.Messages, oMessage{Role: "system", Content: new(req.System)})
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, oTool{Type: "function", Function: oFunction{Name: t.Name, Description: t.Description, Parameters: t.Schema}})
	}
	for _, m := range req.Messages {
		for _, r := range m.ToolResults {
			content := r.Content
			if r.IsError {
				content = "Error: " + content
			}
			body.Messages = append(body.Messages, oMessage{Role: "tool", ToolCallID: r.CallID, Content: new(content)})
		}
		if m.Role == "user" && m.Text != "" {
			body.Messages = append(body.Messages, oMessage{Role: "user", Content: new(m.Text)})
		}
		if m.Role == "assistant" {
			om := oMessage{Role: "assistant"}
			if m.Text != "" {
				om.Content = new(m.Text)
			}
			for _, c := range m.ToolCalls {
				om.ToolCalls = append(om.ToolCalls, oToolCall{ID: c.ID, Type: "function", Function: oFunction{Name: c.Name, Arguments: string(c.Arguments)}})
			}
			body.Messages = append(body.Messages, om)
		}
	}
	header := http.Header{"Authorization": {"Bearer " + o.c.Key}}
	var out oResponse
	if err := post(ctx, o.http, strings.TrimSuffix(o.c.BaseURL, "/")+"/chat/completions", header, body, &out); err != nil {
		return nil, err
	}
	if len(out.Choices) == 0 {
		return nil, errors.New("the model API answered without a choice")
	}
	ch := out.Choices[0]
	res := &Response{StopReason: ch.FinishReason, Usage: Usage{Input: out.Usage.Prompt, Output: out.Usage.Completion, CacheRead: out.Usage.Details.Cached}}
	if ch.Message.Content != nil {
		res.Text = *ch.Message.Content
	}
	for _, c := range ch.Message.ToolCalls {
		args := json.RawMessage(c.Function.Arguments)
		if !json.Valid(args) {
			// kept as a JSON string, so the tool reports the broken arguments to the model
			args, _ = json.Marshal(c.Function.Arguments)
		}
		res.ToolCalls = append(res.ToolCalls, ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: args})
	}
	return res, nil
}
