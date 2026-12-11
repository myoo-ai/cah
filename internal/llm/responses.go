package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// responses speaks the Responses API through the chat route of a Codex sign-in, which streams every answer and keeps
// nothing between requests, so the encrypted reasoning travels back with the conversation.
type responses struct {
	c    Config
	http *http.Client
}

type rItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id,omitempty"`
	Role             string          `json:"role,omitempty"`
	Content          json.RawMessage `json:"content,omitempty"`
	CallID           string          `json:"call_id,omitempty"`
	Name             string          `json:"name,omitempty"`
	Arguments        string          `json:"arguments,omitempty"`
	Output           *string         `json:"output,omitempty"`
	Summary          json.RawMessage `json:"summary,omitempty"`
	EncryptedContent string          `json:"encrypted_content,omitempty"`
}

type rUsage struct {
	Input   int `json:"input_tokens"`
	Output  int `json:"output_tokens"`
	Details struct {
		Cached int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func (o *responses) Complete(ctx context.Context, req Request) (*Response, error) {
	var input []any
	for _, m := range req.Messages {
		for _, r := range m.ToolResults {
			content := r.Content
			if r.IsError {
				content = "Error: " + content
			}
			input = append(input, rItem{Type: "function_call_output", CallID: r.CallID, Output: &content})
		}
		switch {
		case m.Role == "user" && m.Text != "":
			input = append(input, map[string]string{"role": "user", "content": m.Text})
		case m.Role == "assistant":
			var replay []json.RawMessage
			_ = json.Unmarshal(m.Replay, &replay)
			for _, item := range replay {
				input = append(input, item)
			}
			if strings.TrimSpace(m.Text) != "" {
				text, _ := json.Marshal([]map[string]string{{"type": "output_text", "text": m.Text}})
				input = append(input, rItem{Type: "message", Role: "assistant", Content: text})
			}
			for _, c := range m.ToolCalls {
				input = append(input, rItem{Type: "function_call", CallID: c.ID, Name: c.Name, Arguments: string(c.Arguments)})
			}
		}
	}
	body := map[string]any{
		"model":        o.c.Model,
		"instructions": req.System,
		"input":        input,
		"store":        false,
		"stream":       true,
		"reasoning":    map[string]string{"effort": "medium", "summary": "auto"},
		"include":      []string{"reasoning.encrypted_content"},
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			tools[i] = map[string]any{"type": "function", "name": t.Name, "description": t.Description, "parameters": t.Schema}
		}
		body["tools"] = tools
	}
	raw, err := send(ctx, o.http, o.c.BaseURL, nil, body)
	if err != nil {
		return nil, err
	}
	return responsesStream(raw)
}

// responsesStream reads the finished output items and the usage of a streamed Responses answer.
func responsesStream(stream []byte) (*Response, error) {
	res := &Response{}
	var text []string
	var replay []rItem
	done := false
	for _, data := range events(stream) {
		var ev struct {
			Type     string `json:"type"`
			Item     rItem  `json:"item"`
			Response struct {
				Usage *rUsage `json:"usage"`
				Error *struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
				Incomplete *struct {
					Reason string `json:"reason"`
				} `json:"incomplete_details"`
			} `json:"response"`
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "response.output_item.done":
			switch it := ev.Item; it.Type {
			case "message":
				text = append(text, outputText(it.Content)...)
			case "function_call":
				args := json.RawMessage(it.Arguments)
				if !json.Valid(args) {
					// kept as a JSON string, so the tool reports the broken arguments to the model
					args, _ = json.Marshal(it.Arguments)
				}
				res.ToolCalls = append(res.ToolCalls, ToolCall{ID: it.CallID, Name: it.Name, Arguments: args})
			case "reasoning":
				replay = append(replay, rItem{Type: "reasoning", ID: it.ID, Summary: it.Summary, EncryptedContent: it.EncryptedContent})
			}
		case "response.completed", "response.incomplete":
			done = true
			if u := ev.Response.Usage; u != nil {
				res.Usage = Usage{Input: u.Input, Output: u.Output, CacheRead: u.Details.Cached}
			}
			if in := ev.Response.Incomplete; in != nil && in.Reason == "max_output_tokens" {
				res.StopReason = "max_tokens"
			} else if in != nil {
				return nil, fmt.Errorf("the model stopped early: %s", in.Reason)
			}
		case "response.failed":
			msg := "the model failed to answer"
			if e := ev.Response.Error; e != nil {
				msg = e.Code + ": " + e.Message
			}
			return nil, fmt.Errorf("the model API failed while answering: %s", msg)
		case "error":
			return nil, fmt.Errorf("the model API failed while answering: %s: %s", ev.Code, ev.Message)
		}
	}
	if !done {
		return nil, ErrCutOff
	}
	res.Text = strings.Join(text, "\n")
	if len(replay) > 0 {
		res.Replay, _ = json.Marshal(replay)
	}
	return res, nil
}

// outputText is the text of an output message's content parts.
func outputText(content json.RawMessage) []string {
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(content, &parts)
	var out []string
	for _, p := range parts {
		if p.Type == "output_text" {
			out = append(out, p.Text)
		}
	}
	return out
}
