// Package agent runs the conversation of one agent with its model and tools until the agent answers.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/myoo-ai/cah/internal/llm"
)

// Tool is a tool the agent may call. Run returns the text the model reads and whether it is an error.
type Tool struct {
	llm.Tool
	// ReadOnly tools of one turn run in parallel.
	ReadOnly bool
	Run      func(ctx context.Context, args json.RawMessage) (string, bool)
}

// Event is a step of the conversation, for the run's transcript.
type Event struct {
	Kind string
	Data any
}

// Spec describes a conversation.
type Spec struct {
	Model     llm.Provider
	System    string
	Input     string
	Tools     []Tool
	MaxTurns  int
	MaxTokens int
	// Record gets every step of the conversation.
	Record func(Event)
}

// Result is how the conversation ended.
type Result struct {
	// Answer is the agent's final message.
	Answer    string
	Turns     int
	TokensIn  int
	TokensOut int
}

// ErrLimit means the agent ran out of turns or tokens before it answered.
var ErrLimit = errors.New("limit reached")

// maxResult is how much of one tool result the model reads.
const maxResult = 40000

// Run lets the model call tools until it answers without calling one.
func Run(ctx context.Context, s Spec) (Result, error) {
	tools := map[string]Tool{}
	defs := make([]llm.Tool, len(s.Tools))
	for i, t := range s.Tools {
		tools[t.Name] = t
		defs[i] = t.Tool
	}
	record := s.Record
	msgs := []llm.Message{{Role: "user", Text: s.Input}}
	var res Result
	for res.Turns < s.MaxTurns {
		res.Turns++
		resp, err := s.Model.Complete(ctx, llm.Request{System: s.System, Messages: msgs, Tools: defs})
		if err != nil {
			return res, err
		}
		res.TokensIn += resp.Usage.Input
		res.TokensOut += resp.Usage.Output
		record(Event{"usage", resp.Usage})
		if resp.Text != "" {
			record(Event{"message", map[string]string{"text": resp.Text}})
		}
		msgs = append(msgs, llm.Message{Role: "assistant", Text: resp.Text, ToolCalls: resp.ToolCalls, Replay: resp.Replay})
		if len(resp.ToolCalls) == 0 {
			if resp.StopReason == "max_tokens" || resp.StopReason == "length" {
				msgs = append(msgs, llm.Message{Role: "user", Text: "Your answer was cut off. Continue, and keep it shorter."})
				continue
			}
			res.Answer = strings.TrimSpace(resp.Text)
			return res, nil
		}
		results := runTools(ctx, tools, resp.ToolCalls, record)
		if ctx.Err() != nil {
			return res, context.Cause(ctx)
		}
		msgs = append(msgs, llm.Message{Role: "user", ToolResults: results})
		if s.MaxTokens > 0 && res.TokensIn+res.TokensOut >= s.MaxTokens {
			return res, fmt.Errorf("%w: %d of %d tokens used", ErrLimit, res.TokensIn+res.TokensOut, s.MaxTokens)
		}
	}
	return res, fmt.Errorf("%w: %d turns", ErrLimit, s.MaxTurns)
}

// runTools runs the calls of one turn. Read-only calls run at the same time, the others one after another in order.
func runTools(ctx context.Context, tools map[string]Tool, calls []llm.ToolCall, record func(Event)) []llm.ToolResult {
	results := make([]llm.ToolResult, len(calls))
	run := func(i int) {
		c := calls[i]
		record(Event{"tool_call", map[string]any{"id": c.ID, "name": c.Name, "arguments": c.Arguments}})
		t, ok := tools[c.Name]
		var out string
		var isErr bool
		if !ok {
			out, isErr = fmt.Sprintf("There is no tool %q.", c.Name), true
		} else {
			out, isErr = t.Run(ctx, c.Arguments)
		}
		out = cut(out)
		record(Event{"tool_result", map[string]any{"id": c.ID, "name": c.Name, "output": out, "error": isErr}})
		results[i] = llm.ToolResult{CallID: c.ID, Content: out, IsError: isErr}
	}
	readOnly := func(i int) bool {
		t, ok := tools[calls[i].Name]
		return ok && t.ReadOnly
	}
	var wg sync.WaitGroup
	for i := range calls {
		if readOnly(i) && len(calls) > 1 {
			wg.Go(func() { run(i) })
		}
	}
	wg.Wait()
	for i := range calls {
		if !readOnly(i) || len(calls) == 1 {
			run(i)
		}
	}
	return results
}

func cut(s string) string {
	if len(s) <= maxResult {
		return s
	}
	half := maxResult / 2
	return s[:half] + fmt.Sprintf("\n[... %d characters cut ...]\n", len(s)-maxResult) + s[len(s)-half:]
}

// Decode reads tool arguments into v, with an error message the model understands.
func Decode(args json.RawMessage, v any) error {
	if err := json.Unmarshal(args, v); err != nil {
		return fmt.Errorf("the arguments are not valid JSON for this tool: %v", err)
	}
	return nil
}

// Names lists the names of tools, sorted.
func Names(tools []Tool) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Name
	}
	slices.Sort(out)
	return out
}
