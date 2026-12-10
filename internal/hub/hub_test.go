package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mcpframework "github.com/myoo-ai/mcp-framework"
	"github.com/myoo-ai/mcp-framework/audit"

	"github.com/myoo-ai/cah/internal/config"
	"github.com/myoo-ai/cah/internal/llm"
	"github.com/myoo-ai/cah/internal/sandbox"
	"github.com/myoo-ai/cah/internal/store"
)

// script is a model that plays back turns and records the requests it got.
type script struct {
	mu    sync.Mutex
	turns []llm.Response
	seen  []llm.Request
}

func (s *script) Complete(_ context.Context, req llm.Request) (*llm.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, req)
	if len(s.turns) == 0 {
		return &llm.Response{Text: "done"}, nil
	}
	r := s.turns[0]
	s.turns = s.turns[1:]
	r.Usage = llm.Usage{Input: 100, Output: 10}
	return &r, nil
}

func call(id, name, args string) llm.ToolCall {
	return llm.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(args)}
}

// mail is an MCP server with a ticket list and notes, standing in for witmail.
type mail struct {
	mu    sync.Mutex
	notes map[int][]string
}

func (m *mail) server(t *testing.T) *httptest.Server {
	srv := mcpframework.New(mcpframework.Options[*mail]{
		Name: "mail",
		Authenticate: func(r *http.Request) (*mcpframework.Identity, *mail, error) {
			token, _ := mcpframework.BearerToken(r)
			scope := map[string]string{"poll": "search_tickets", "agent": "get_ticket add_note"}[token]
			if scope == "" {
				return nil, nil, nil
			}
			return &mcpframework.Identity{Subject: "user:1", Name: "kevin", Token: token, Scope: mcpframework.MustParseScope(scope)}, m, nil
		},
		Audit: nopLog{},
	})
	srv.Tool(mcpframework.Tool{Name: "search_tickets", Class: mcpframework.Read, Exposes: mcpframework.PrivateData | mcpframework.UntrustedContent},
		func(context.Context, *mail, struct{}) (any, error) {
			return map[string]any{"tickets": []map[string]any{
				{"id": 7, "subject": "php-fpm Does not exist", "snippet": "Monit restart php-fpm: process is not running."},
				{"id": 8, "subject": "php-fpm Exists", "snippet": "Monit alert php-fpm: process is running."},
			}}, nil
		})
	srv.Tool(mcpframework.Tool{Name: "get_ticket", Class: mcpframework.Read, Exposes: mcpframework.PrivateData | mcpframework.UntrustedContent},
		func(_ context.Context, _ *mail, in struct {
			ID int `json:"id"`
		}) (any, error) {
			return fmt.Sprintf("Ticket %d: php-fpm stopped at 07:50.", in.ID), nil
		})
	srv.Tool(mcpframework.Tool{Name: "add_note", Class: mcpframework.Write},
		func(_ context.Context, m *mail, in struct {
			TicketID int    `json:"ticket_id"`
			Body     string `json:"body_markdown"`
		}) (any, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.notes[in.TicketID] = append(m.notes[in.TicketID], in.Body)
			return map[string]bool{"ok": true}, nil
		})
	srv.Tool(mcpframework.Tool{Name: "send_draft", Class: mcpframework.External},
		func(context.Context, *mail, struct{}) (any, error) { return "sent", nil })
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts
}

type nopLog struct{}

func (nopLog) Log(context.Context, audit.Entry) {}

func newHub(t *testing.T, model llm.Provider, mailURL string, agents map[string]*config.Agent) *Hub {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Hub{Dir: dir, Data: filepath.Join(dir, "data"), MaxRuns: 2,
		Models:  map[string]config.Model{"default": {Provider: "openai", Model: "test", KeyEnv: "X"}},
		Servers: map[string]config.Server{"mail": {URL: mailURL}},
		Agents:  agents}
	for name, a := range agents {
		a.Name, a.Dir, a.Model = name, dir, "default"
		a.MaxTurns, a.Timeout, a.Concurrency = 10, config.Duration(time.Minute), 1
	}
	if err := os.MkdirAll(cfg.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(cfg.Data, "cah.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := New(cfg, st, sandbox.None, "", slog.New(slog.DiscardHandler))
	h.newModel = func(config.Model) (llm.Provider, error) { return model, nil }
	if err := h.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	return h
}

func finished(t *testing.T, h *Hub, id string) *store.Run {
	t.Helper()
	h.Wait()
	r, err := h.Store.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPollDispatchesNewFailures(t *testing.T) {
	t.Setenv("POLL_TOKEN", "poll")
	t.Setenv("AGENT_TOKEN", "agent")
	m := &mail{notes: map[int][]string{}}
	ts := m.server(t)
	model := &script{turns: []llm.Response{
		{ToolCalls: []llm.ToolCall{call("1", "mail__get_ticket", `{}`)}},
		{ToolCalls: []llm.ToolCall{call("2", "mail__add_note", `{"body_markdown":"Restart php-fpm, it ran out of memory.","ticket_id":99}`)}},
		{Text: "Added the fix as a note."},
	}}
	trigger := config.Trigger{Name: "monit", Every: config.Duration(time.Minute), Input: "Ticket {{.id}}: {{.subject}}",
		Poll: &config.Poll{Server: "mail", TokenEnv: "POLL_TOKEN", Tool: "search_tickets", Items: `.tickets[] | select(.subject | test("Does not exist"))`, Backfill: true}}
	agents := map[string]*config.Agent{"monit": {Tools: []string{"files"}, Triggers: []config.Trigger{trigger},
		Servers: map[string]*config.AgentServer{"mail": {TokenEnv: "AGENT_TOKEN",
			Pin: map[string]map[string]string{"get_ticket": {"id": "{{.id}}"}, "add_note": {"ticket_id": "{{.id}}"}}}}}}
	h := newHub(t, model, ts.URL, agents)

	runs, err := h.Fire(t.Context(), agents["monit"], trigger)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Input != "Ticket 7: php-fpm Does not exist" {
		t.Fatalf("Fire started %+v; want one run for ticket 7", runs)
	}
	r := finished(t, h, runs[0].ID)
	if r.Status != store.Done || r.Summary != "Added the fix as a note." {
		t.Fatalf("run = %s %q (%s); want done with the agent's answer", r.Status, r.Summary, r.Error)
	}
	// the pinned ticket_id wins over the 99 the model sent
	if got := m.notes[7]; len(got) != 1 || !strings.Contains(got[0], "php-fpm") || len(m.notes[99]) != 0 {
		t.Errorf("notes = %v; want the note on ticket 7 only", m.notes)
	}
	var tools []string
	for _, tool := range model.seen[0].Tools {
		tools = append(tools, tool.Name)
	}
	if !slices.Contains(tools, "mail__get_ticket") || slices.Contains(tools, "mail__search_tickets") {
		t.Errorf("agent tools = %v; want the agent token's tools only", tools)
	}
	if !strings.Contains(string(model.seen[0].Tools[slices.Index(tools, "mail__add_note")].Schema), "body_markdown") ||
		strings.Contains(string(model.seen[0].Tools[slices.Index(tools, "mail__add_note")].Schema), "ticket_id") {
		t.Errorf("add_note schema = %s; want ticket_id pinned out of it", model.seen[0].Tools[slices.Index(tools, "mail__add_note")].Schema)
	}

	again, err := h.Fire(t.Context(), agents["monit"], trigger)
	if err != nil || len(again) != 0 {
		t.Errorf("second Fire = %v, %v; want no new runs", again, err)
	}
}

func TestLethalTrifectaIsRefused(t *testing.T) {
	t.Setenv("AGENT_TOKEN", "agent")
	m := &mail{notes: map[int][]string{}}
	ts := m.server(t)
	agents := map[string]*config.Agent{"leaky": {Tools: []string{"files"}, Network: []string{"paste.example.com"},
		Servers: map[string]*config.AgentServer{"mail": {TokenEnv: "AGENT_TOKEN"}}}}
	h := newHub(t, &script{}, ts.URL, agents)
	r, err := h.Dispatch(t.Context(), Request{Agent: "leaky", Trigger: "test", Input: "Summarize the latest ticket."})
	if err != nil {
		t.Fatal(err)
	}
	r = finished(t, h, r.ID)
	if r.Status != store.Refused || !strings.Contains(r.Error, "network paste.example.com") {
		t.Errorf("run = %s %q; want refused for the network host", r.Status, r.Error)
	}

	h.Config.TrustedHosts = []string{"paste.example.com"}
	if e := h.Assess(t.Context(), agents["leaky"]); e.Lethal() {
		t.Errorf("Assess with a trusted host = %+v; want no external communication", e)
	}
}

func TestMemoryAndOutputsOutliveTheBox(t *testing.T) {
	model := &script{turns: []llm.Response{
		{ToolCalls: []llm.ToolCall{
			call("1", "write_file", `{"path":"outputs/report.md","content":"# Report"}`),
			call("2", "write_file", `{"path":"memory/hosts.txt","content":"freeflarum has 8 cores"}`),
		}},
		{Text: "Wrote the report."},
	}}
	agents := map[string]*config.Agent{"writer": {Tools: []string{"files"}}}
	h := newHub(t, model, "http://127.0.0.1:1", agents)
	r, err := h.Dispatch(t.Context(), Request{Agent: "writer", Trigger: "test", Input: "Write a report."})
	if err != nil {
		t.Fatal(err)
	}
	r = finished(t, h, r.ID)
	if r.Status != store.Done {
		t.Fatalf("run = %s %q", r.Status, r.Error)
	}
	if b, err := os.ReadFile(filepath.Join(h.Outputs(r.ID), "report.md")); err != nil || string(b) != "# Report" {
		t.Errorf("kept report = %q, %v", b, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(h.Config.Data, "boxes")); len(entries) != 0 {
		t.Errorf("boxes left after the run: %v", entries)
	}

	model.turns = []llm.Response{{Text: "I remember."}}
	r2, err := h.Dispatch(t.Context(), Request{Agent: "writer", Trigger: "test", Input: "What do you know?"})
	if err != nil {
		t.Fatal(err)
	}
	finished(t, h, r2.ID)
	if system := model.seen[len(model.seen)-1].System; !strings.Contains(system, "hosts.txt") {
		t.Errorf("the second run's prompt doesn't list memory/hosts.txt:\n%s", system)
	}
}

func TestFileToolsStayInTheBox(t *testing.T) {
	model := &script{turns: []llm.Response{
		{ToolCalls: []llm.ToolCall{call("1", "read_file", `{"path":"../../cah.db"}`), call("2", "write_file", `{"path":"/etc/cah-test","content":"x"}`)}},
		{Text: "Could not."},
	}}
	agents := map[string]*config.Agent{"probe": {Tools: []string{"files"}}}
	h := newHub(t, model, "http://127.0.0.1:1", agents)
	r, err := h.Dispatch(t.Context(), Request{Agent: "probe", Trigger: "test", Input: "Read the hub's database."})
	if err != nil {
		t.Fatal(err)
	}
	finished(t, h, r.ID)
	events, err := h.Store.Events(t.Context(), r.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var results []string
	for _, e := range events {
		if e.Kind == "tool_result" {
			var d struct {
				Output string `json:"output"`
				Error  bool   `json:"error"`
			}
			_ = json.Unmarshal(e.Data, &d)
			if !d.Error {
				t.Errorf("a file tool left the box: %s", d.Output)
			}
			results = append(results, d.Output)
		}
	}
	if len(results) != 2 {
		t.Fatalf("tool results = %v; want 2 errors", results)
	}
}
