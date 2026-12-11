package llm

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// gemini speaks Gemini's generateContent through the chat route of an Antigravity sign-in, which wraps it for Cloud
// Code Assist and streams the answer.
type gemini struct {
	c    Config
	http *http.Client
}

type gPart struct {
	Text             string   `json:"text,omitempty"`
	Thought          bool     `json:"thought,omitempty"`
	ThoughtSignature string   `json:"thoughtSignature,omitempty"`
	FunctionCall     *gCall   `json:"functionCall,omitempty"`
	FunctionResponse *gAnswer `json:"functionResponse,omitempty"`
}

type gCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type gAnswer struct {
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

type gContent struct {
	Role  string  `json:"role"`
	Parts []gPart `json:"parts"`
}

// thinkingModels show their thoughts when asked to, which keeps the thought signatures of their tool calls coming.
var thinkingModels = regexp.MustCompile(`gemini-(2\.5|[3-9])`)

func (g *gemini) Complete(ctx context.Context, req Request) (*Response, error) {
	var contents []gContent
	push := func(role string, parts ...gPart) {
		if n := len(contents); n > 0 && contents[n-1].Role == role {
			contents[n-1].Parts = append(contents[n-1].Parts, parts...)
			return
		}
		contents = append(contents, gContent{Role: role, Parts: parts})
	}
	// Gemini answers a call by the tool's name, cah by the call's id
	names := map[string]string{}
	for _, m := range req.Messages {
		for _, r := range m.ToolResults {
			push("user", gPart{FunctionResponse: &gAnswer{Name: names[r.CallID], Response: toolResponse(r)}})
		}
		switch {
		case m.Role == "user" && m.Text != "":
			push("user", gPart{Text: m.Text})
		case m.Role == "assistant":
			var parts []gPart
			if m.Text != "" {
				parts = append(parts, gPart{Text: m.Text})
			}
			for _, c := range m.ToolCalls {
				names[c.ID] = c.Name
				parts = append(parts, gPart{FunctionCall: &gCall{Name: c.Name, Args: c.Arguments}, ThoughtSignature: c.Signature})
			}
			if len(parts) > 0 {
				push("model", parts...)
			}
		}
	}
	body := map[string]any{"model": g.c.Model, "contents": contents}
	if req.System != "" {
		body["systemInstruction"] = gContent{Parts: []gPart{{Text: req.System}}}
	}
	if thinkingModels.MatchString(g.c.Model) {
		body["generationConfig"] = map[string]any{"thinkingConfig": map[string]bool{"includeThoughts": true}}
	}
	if len(req.Tools) > 0 {
		decls := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			var s schema
			_ = json.Unmarshal(t.Schema, &s)
			if len(s.Type) == 0 {
				s.Type = json.RawMessage(`"object"`)
			}
			decls[i] = map[string]any{"name": t.Name, "description": t.Description, "parameters": s.gemini()}
		}
		body["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}
	raw, err := send(ctx, g.http, g.c.BaseURL, nil, body)
	if err != nil {
		return nil, err
	}
	return geminiStream(raw)
}

// toolResponse is a tool's output as the object Gemini takes. Output that is a JSON object goes as it is, other output
// goes wrapped in result or error.
func toolResponse(r ToolResult) json.RawMessage {
	if !r.IsError && strings.HasPrefix(strings.TrimSpace(r.Content), "{") && json.Valid([]byte(r.Content)) {
		return json.RawMessage(r.Content)
	}
	key := "result"
	if r.IsError {
		key = "error"
	}
	out, _ := json.Marshal(map[string]string{key: r.Content})
	return out
}

// geminiStream collects the chunks of a streamed generateContent answer.
func geminiStream(stream []byte) (*Response, error) {
	res := &Response{}
	var text strings.Builder
	stamp := rand.Text()[:8]
	finished := false
	for _, data := range events(stream) {
		var chunk struct {
			Candidates []struct {
				Content struct {
					Parts []gPart `json:"parts"`
				} `json:"content"`
				FinishReason string `json:"finishReason"`
			} `json:"candidates"`
			Usage *struct {
				Prompt   int `json:"promptTokenCount"`
				Answer   int `json:"candidatesTokenCount"`
				Thoughts int `json:"thoughtsTokenCount"`
				Cached   int `json:"cachedContentTokenCount"`
			} `json:"usageMetadata"`
			Error *struct {
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &chunk) != nil {
			continue
		}
		if e := chunk.Error; e != nil {
			return nil, fmt.Errorf("the model API failed while answering: %s: %s", e.Status, e.Message)
		}
		if u := chunk.Usage; u != nil {
			res.Usage = Usage{Input: u.Prompt, Output: u.Answer + u.Thoughts, CacheRead: u.Cached}
		}
		if len(chunk.Candidates) == 0 {
			continue
		}
		cand := chunk.Candidates[0]
		finished = finished || cand.FinishReason != ""
		if cand.FinishReason == "MAX_TOKENS" {
			res.StopReason = "max_tokens"
		}
		for _, p := range cand.Content.Parts {
			switch {
			case p.FunctionCall != nil:
				args := p.FunctionCall.Args
				if len(args) == 0 {
					args = json.RawMessage(`{}`)
				}
				id := fmt.Sprintf("call_%s_%d", stamp, len(res.ToolCalls)+1)
				res.ToolCalls = append(res.ToolCalls, ToolCall{ID: id, Name: p.FunctionCall.Name, Arguments: args, Signature: p.ThoughtSignature})
			case !p.Thought:
				text.WriteString(p.Text)
			}
		}
	}
	if !finished {
		return nil, ErrCutOff
	}
	res.Text = text.String()
	return res, nil
}

// schema is the part of a JSON schema that Gemini's OpenAPI subset can express.
type schema struct {
	Type        json.RawMessage    `json:"type"`
	Description string             `json:"description"`
	Enum        []any              `json:"enum"`
	Items       *schema            `json:"items"`
	Properties  map[string]*schema `json:"properties"`
	Required    []string           `json:"required"`
	AnyOf       []*schema          `json:"anyOf"`
	OneOf       []*schema          `json:"oneOf"`
	Minimum     *float64           `json:"minimum"`
	Maximum     *float64           `json:"maximum"`
}

// gemini converts the schema to the subset. It keeps one type per schema and enums of strings only, turns null into
// nullable, and sends an object without properties as JSON text the tool parses back.
func (s *schema) gemini() map[string]any {
	if variants := append(s.AnyOf, s.OneOf...); len(variants) > 0 {
		return s.variant(variants)
	}
	kind, nullable := s.kind()
	out := map[string]any{}
	if nullable {
		out["nullable"] = true
	}
	if kind == "object" && len(s.Properties) == 0 {
		out["type"] = "STRING"
		out["description"] = strings.TrimSpace(s.Description + " (JSON object text)")
		return out
	}
	out["type"] = strings.ToUpper(kind)
	if s.Description != "" {
		out["description"] = s.Description
	}
	if len(s.Enum) > 0 && kind == "string" {
		enum := make([]string, len(s.Enum))
		for i, e := range s.Enum {
			enum[i] = fmt.Sprint(e)
		}
		out["enum"] = enum
	}
	switch {
	case s.Items != nil:
		out["items"] = s.Items.gemini()
	case kind == "array":
		out["items"] = map[string]any{"type": "STRING"}
	}
	if len(s.Properties) > 0 {
		props := make(map[string]any, len(s.Properties))
		for k, v := range s.Properties {
			props[k] = v.gemini()
		}
		out["properties"] = props
		if len(s.Required) > 0 {
			out["required"] = s.Required
		}
	}
	if s.Minimum != nil {
		out["minimum"] = *s.Minimum
	}
	if s.Maximum != nil {
		out["maximum"] = *s.Maximum
	}
	return out
}

// variant converts anyOf or oneOf to its first variant that isn't null, nullable when a null variant was left out.
func (s *schema) variant(variants []*schema) map[string]any {
	var real []*schema
	for _, v := range variants {
		if string(v.Type) != `"null"` {
			real = append(real, v)
		}
	}
	if len(real) == 0 {
		return map[string]any{"type": "STRING", "nullable": true}
	}
	picked := *real[0]
	picked.Description = cmp.Or(picked.Description, s.Description)
	out := picked.gemini()
	if len(real) < len(variants) {
		out["nullable"] = true
	}
	return out
}

// kind is the schema's first type other than null, and whether null is one of its types.
func (s *schema) kind() (string, bool) {
	var types []string
	if json.Unmarshal(s.Type, &types) != nil {
		var one string
		_ = json.Unmarshal(s.Type, &one)
		types = []string{cmp.Or(one, "string")}
	}
	kind, nullable := "", false
	for _, t := range types {
		if t == "null" {
			nullable = true
		} else if kind == "" {
			kind = t
		}
	}
	return cmp.Or(kind, "string"), nullable
}
