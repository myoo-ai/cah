package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	mcpframework "github.com/myoo-ai/mcp-framework"

	"github.com/myoo-ai/cah/internal/config"
	"github.com/myoo-ai/cah/internal/hub"
	"github.com/myoo-ai/cah/internal/sandbox"
	"github.com/myoo-ai/cah/internal/store"
)

const (
	adminToken  = "cah_admin"
	readerToken = "cah_reader"
)

func newServer(t *testing.T) (*httptest.Server, *hub.Hub) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Hub{Dir: dir, Data: filepath.Join(dir, "data"), MaxRuns: 1,
		Models: map[string]config.Model{"default": {Provider: "openai", Model: "m", KeyEnv: "CAH_TEST_KEY"}},
		Tokens: []config.Token{{Name: "kevin", Hash: mcpframework.HashToken(adminToken)}, {Name: "reader", Hash: mcpframework.HashToken(readerToken), Scope: "@read"}},
		Agents: map[string]*config.Agent{"monit": {Name: "monit", Dir: dir, Model: "default", Description: "Looks into Monit alerts.",
			Tools: []string{"files"}, MaxTurns: 5, Timeout: config.Duration(time.Minute), Concurrency: 1,
			Triggers: []config.Trigger{{Name: "hourly", Every: config.Duration(time.Hour), Input: "check"}}}}}
	if err := os.MkdirAll(cfg.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(cfg.Data, "cah.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := hub.New(cfg, st, sandbox.None, "", slog.New(slog.DiscardHandler))
	if err := h.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(New(h, "test"))
	t.Cleanup(ts.Close)
	return ts, h
}

func TestPagesNeedASignIn(t *testing.T) {
	ts, h := newServer(t)
	// the model key is missing, so the run fails fast and leaves a transcript to render
	r, err := h.Dispatch(context.Background(), hub.Request{Agent: "monit", Trigger: "test", Input: "Why did php-fpm stop?"})
	if err != nil {
		t.Fatal(err)
	}
	h.Wait()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Get(ts.URL + "/agents")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/login" {
		t.Fatalf("GET /agents without a token = %d to %q; want a redirect to /login", res.StatusCode, res.Header.Get("Location"))
	}
	for token, want := range map[string]string{readerToken: "/login?error=1", adminToken: "/"} {
		res, err = client.PostForm(ts.URL+"/login", url.Values{"token": {token}})
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if got := res.Header.Get("Location"); got != want {
			t.Errorf("sign in with %s = %q; want %q", token, got, want)
		}
	}
	for path, want := range map[string]string{
		"/":                 "Why did php-fpm stop?",
		"/agents":           "Looks into Monit alerts.",
		"/runs/" + r.ID:     "CAH_TEST_KEY",
		"/approvals":        "Nothing waits for you.",
		"/runs/nonexistent": "404",
	} {
		res, err := client.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if !strings.Contains(string(body), want) && !strings.Contains(res.Status, want) {
			t.Errorf("GET %s = %s without %q:\n%s", path, res.Status, want, body)
		}
	}
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func TestMCPFollowsTheTokenScope(t *testing.T) {
	ts, _ := newServer(t)
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer(readerToken)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "get_run,list_agents,list_runs,read_output" {
		t.Errorf("tools of a @read token = %v", names)
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_agents", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("list_agents = %v, %v", res, err)
	}
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, `"name":"monit"`) {
		t.Errorf("list_agents = %s", text)
	}
}
