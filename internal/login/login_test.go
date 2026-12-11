package login

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SKevo18/vue-ai-component/go/aiserver/aiservertest"

	"github.com/myoo-ai/cah/internal/llm"
)

func newLogins(t *testing.T) (*Logins, *aiservertest.Vendors, string) {
	f := aiservertest.NewVendors(t)
	dir := filepath.Join(t.TempDir(), "logins")
	return New(dir, Options{Antigravity: aiservertest.AntigravityClient, BaseURLs: f.BaseURLs()}), f, dir
}

// pasteFlow starts a sign-in whose last page shows a code and lets the fake vendor expect its PKCE challenge.
func pasteFlow(t *testing.T, l *Logins, f *aiservertest.Vendors, provider string) *Start {
	t.Helper()
	s, err := l.Start(t.Context(), provider)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(s.URL)
	if err != nil || s.Code != "" {
		t.Fatalf("start = %+v, %v; want an address to open", s, err)
	}
	f.Lock()
	f.Challenge = u.Query().Get("code_challenge")
	f.Unlock()
	return s
}

func TestClaudeCodeSignInAndChat(t *testing.T) {
	l, f, dir := newLogins(t)
	s := pasteFlow(t, l, f, ClaudeCode)
	a, err := l.Complete(t.Context(), ClaudeCode, s.ID, "claude-code#"+mustQuery(t, s.URL, "state"))
	if err != nil || a.Email != "c@example.com" {
		t.Fatalf("Complete = %+v, %v", a, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "anthropic-claude-code.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("stored sign-in: %v, %v; want a file only the hub's user reads", info, err)
	}
	p, err := llm.New(llm.Config{Provider: ClaudeCode, Model: "claude-x", BaseURL: l.ChatURL(ClaudeCode), Client: l.Client()})
	if err != nil {
		t.Fatal(err)
	}
	// the fake vendor answers with the first event of a stream only
	if _, err := p.Complete(t.Context(), llm.Request{System: "Be brief.", Messages: []llm.Message{{Role: "user", Text: "hi"}}}); !errors.Is(err, llm.ErrCutOff) {
		t.Fatalf("Complete = %v; want the fake's short stream refused", err)
	}
	f.Lock()
	defer f.Unlock()
	if ua := f.LastReq.Header.Get("User-Agent"); !strings.HasPrefix(ua, "claude-cli/") || f.LastReq.Header.Get("Authorization") != "Bearer "+f.Access {
		t.Errorf("chat went out as %q with %q; want Claude Code's runtime with the sign-in's token", ua, f.LastReq.Header.Get("Authorization"))
	}
}

func TestCodexDeviceSignIn(t *testing.T) {
	l, f, _ := newLogins(t)
	s, err := l.Start(t.Context(), Codex)
	if err != nil || s.Code != "ABCD-1234" || !strings.HasSuffix(s.URL, "/codex/device") {
		t.Fatalf("Start = %+v, %v; want a device code", s, err)
	}
	if _, err := l.Complete(t.Context(), Codex, s.ID, ""); !errors.Is(err, ErrPending) {
		t.Fatalf("Complete before confirming = %v; want ErrPending", err)
	}
	f.Lock()
	f.Approved = true
	f.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		a, err := l.Complete(t.Context(), Codex, s.ID, "")
		if errors.Is(err, ErrPending) && time.Now().Before(deadline) {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if err != nil || a.Email != "al@example.com" || a.AccountID != "acct-1" {
			t.Fatalf("Complete = %+v, %v", a, err)
		}
		break
	}
	models, err := l.Models(t.Context(), Codex)
	if err != nil || len(models) != 1 || models[0].ID != "gpt-codex" {
		t.Errorf("Models = %+v, %v", models, err)
	}
}

func TestAntigravityKeepsProjectAndSignsOut(t *testing.T) {
	l, f, dir := newLogins(t)
	s := pasteFlow(t, l, f, Antigravity)
	callback := "https://antigravity.google/oauth-callback?code=4/google-code&state=" + url.QueryEscape(mustQuery(t, s.URL, "state"))
	if a, err := l.Complete(t.Context(), Antigravity, s.ID, callback); err != nil || a.Email != "g@example.com" {
		t.Fatalf("Complete = %+v, %v", a, err)
	}
	p, err := llm.New(llm.Config{Provider: Antigravity, Model: "gemini-3-pro", BaseURL: l.ChatURL(Antigravity), Client: l.Client()})
	if err != nil {
		t.Fatal(err)
	}
	// the fake vendor's only chunk has no finish reason
	if _, err := p.Complete(t.Context(), llm.Request{Messages: []llm.Message{{Role: "user", Text: "ahoj"}}}); !errors.Is(err, llm.ErrCutOff) {
		t.Fatalf("Complete = %v; want the fake's short stream refused", err)
	}
	f.Lock()
	var envelope struct {
		Project string `json:"project"`
	}
	_ = json.Unmarshal(f.LastBody, &envelope)
	f.Unlock()
	if envelope.Project != "proj-1" {
		t.Errorf("project = %q; want the one found at sign-in", envelope.Project)
	}
	if err := l.Logout(t.Context(), Antigravity); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "google-antigravity.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("sign-in file after logout: %v", err)
	}
	if a, err := l.Account(Antigravity); a != nil || err != nil {
		t.Errorf("Account after logout = %+v, %v", a, err)
	}
}

func TestAntigravityNeedsClient(t *testing.T) {
	l := New(t.TempDir(), Options{})
	if _, err := l.Start(t.Context(), Antigravity); !errors.Is(err, ErrNoAntigravityClient) {
		t.Errorf("Start without Google's OAuth client = %v; want ErrNoAntigravityClient", err)
	}
}

func mustQuery(t *testing.T, raw, key string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get(key)
}
