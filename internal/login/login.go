// Package login signs the hub in to AI subscriptions, Claude Code, Codex and Antigravity, and serves the models of
// those sign-ins. It runs the aiserver handler of vue-ai-component in process. The handler runs each vendor's sign-in
// flow, refreshes the tokens and sends the requests in the shape the vendor accepts. The tokens stay in files of the
// hub's data directory, which the agents' boxes can't read.
package login

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/SKevo18/vue-ai-component/go/aiserver"
)

// The sign-ins, as hub.yml names them in a model's provider.
const (
	ClaudeCode  = "claude-code"
	Codex       = "codex"
	Antigravity = "antigravity"
)

// Providers are the sign-ins in the order cah lists them.
var Providers = []string{ClaudeCode, Codex, Antigravity}

var services = map[string]string{ClaudeCode: aiserver.ClaudeCode, Codex: aiserver.OpenAICodex, Antigravity: aiserver.GoogleAntigravity}

// The handler is reached through an in-process transport, so the origin is only a name.
const (
	origin = "http://login.cah"
	prefix = "/ai/"
)

// Options configure Logins.
type Options struct {
	// Antigravity is Google's OAuth client of the Antigravity app, which cah doesn't ship. Without it the antigravity
	// sign-in isn't offered.
	Antigravity aiserver.OAuthClient
	// BaseURLs overrides the vendors' origins, for tests. The names are aiserver.Config's.
	BaseURLs map[string]string
	Log      *slog.Logger
}

// Logins are the hub's sign-ins.
type Logins struct {
	dir    string
	client *http.Client
	// antigravity tells whether Google's OAuth client is configured.
	antigravity bool
}

// AntigravityFromEnv reads the Antigravity OAuth client from ANTIGRAVITY_CLIENT_ID and ANTIGRAVITY_CLIENT_SECRET.
func AntigravityFromEnv() aiserver.OAuthClient {
	return aiserver.OAuthClient{ClientID: os.Getenv("ANTIGRAVITY_CLIENT_ID"), ClientSecret: os.Getenv("ANTIGRAVITY_CLIENT_SECRET")}
}

// New returns the sign-ins kept in dir.
func New(dir string, o Options) *Logins {
	providers := make([]string, len(Providers))
	for i, p := range Providers {
		providers[i] = services[p]
	}
	h := aiserver.New(aiserver.Config{
		Prefix:      prefix,
		Providers:   providers,
		User:        func(*http.Request) (string, error) { return "hub", nil },
		Store:       files{dir: dir},
		Antigravity: o.Antigravity,
		BaseURLs:    o.BaseURLs,
		Originator:  "cah",
		Client:      &http.Client{Timeout: 10 * time.Minute},
		Log:         o.Log,
	})
	return &Logins{dir: dir, client: &http.Client{Transport: inProcess{h}}, antigravity: o.Antigravity.ClientID != "" && o.Antigravity.ClientSecret != ""}
}

// ErrNoAntigravityClient is the antigravity sign-in without Google's OAuth client.
var ErrNoAntigravityClient = errors.New("the antigravity sign-in needs the OAuth client of the Antigravity app in ANTIGRAVITY_CLIENT_ID and ANTIGRAVITY_CLIENT_SECRET")

// Available reports why the provider's sign-in can't be used, nil when it can.
func (l *Logins) Available(provider string) error {
	if provider == Antigravity && !l.antigravity {
		return ErrNoAntigravityClient
	}
	return nil
}

// Client sends requests to ChatURL.
func (l *Logins) Client() *http.Client { return l.client }

// ChatURL is the route that takes a model request in the provider's own dialect, the Messages API for claude-code,
// the Responses API for codex and generateContent for antigravity, and streams the answer.
func (l *Logins) ChatURL(provider string) string {
	return origin + prefix + services[provider] + "/chat"
}

// Account is a stored sign-in.
type Account struct {
	Email     string
	AccountID string
	// Expires is when the access token expires. The hub refreshes it before.
	Expires time.Time
}

// Account returns the provider's sign-in, nil when the hub isn't signed in.
func (l *Logins) Account(provider string) (*Account, error) {
	c, err := files{dir: l.dir}.read(services[provider])
	if err != nil || c == nil {
		return nil, err
	}
	return &Account{Email: c.Email, AccountID: c.AccountID, Expires: c.ExpiresAt}, nil
}

// Start is a sign-in in progress.
type Start struct {
	ID string
	// URL is the page to open, the vendor's sign-in page or the page to type Code on.
	URL string
	// Code is the code of a device sign-in (codex), empty when the person pastes a code back instead.
	Code     string
	Interval time.Duration
	Expires  time.Time
}

// Start begins signing in to the provider.
func (l *Logins) Start(ctx context.Context, provider string) (*Start, error) {
	if err := l.Available(provider); err != nil {
		return nil, err
	}
	var out struct {
		Flow            string `json:"flow"`
		LoginID         string `json:"login_id"`
		AuthorizeURL    string `json:"authorize_url"`
		VerificationURL string `json:"verification_url"`
		UserCode        string `json:"user_code"`
		Interval        int    `json:"interval"`
		ExpiresIn       int    `json:"expires_in"`
	}
	if _, err := l.do(ctx, http.MethodPost, "oauth/"+services[provider]+"/start", nil, &out); err != nil {
		return nil, err
	}
	s := &Start{ID: out.LoginID, URL: out.AuthorizeURL, Interval: time.Duration(out.Interval) * time.Second, Expires: time.Now().Add(time.Duration(out.ExpiresIn) * time.Second)}
	if out.Flow == "device" {
		s.URL, s.Code = out.VerificationURL, out.UserCode
	}
	return s, nil
}

// ErrPending is a device sign-in the person hasn't confirmed yet.
var ErrPending = errors.New("the sign-in isn't confirmed yet")

// Complete finishes a sign-in with what the person pasted from the vendor's last page: the code, or the whole
// address of that page. A device sign-in takes no code and answers ErrPending until the person confirmed it.
func (l *Logins) Complete(ctx context.Context, provider, id, code string) (*Account, error) {
	in := map[string]string{"login_id": id, "code": code}
	status, err := l.do(ctx, http.MethodPost, "oauth/"+services[provider]+"/complete", in, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusAccepted {
		return nil, ErrPending
	}
	a, err := l.Account(provider)
	if err == nil && a == nil {
		err = errors.New("the sign-in finished but wasn't stored")
	}
	return a, err
}

// Logout forgets the provider's sign-in, and ends the vendor's session where the vendor allows it.
func (l *Logins) Logout(ctx context.Context, provider string) error {
	_, err := l.do(ctx, http.MethodDelete, "oauth/"+services[provider], nil, nil)
	return err
}

// Model is a model the sign-in may use.
type Model struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Models lists the models of the provider's sign-in.
func (l *Logins) Models(ctx context.Context, provider string) ([]Model, error) {
	var out struct {
		Models []Model `json:"models"`
	}
	_, err := l.do(ctx, http.MethodGet, services[provider]+"/models", nil, &out)
	return out.Models, err
}

// Error is a refusal of the sign-in handler.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func (l *Logins) do(ctx context.Context, method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, origin+prefix+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return resp.StatusCode, &Error{Status: resp.StatusCode, Code: e.Error.Code, Message: cmp.Or(e.Error.Message, fmt.Sprintf("the sign-in answered %d", resp.StatusCode))}
	}
	if out != nil && resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		return resp.StatusCode, json.Unmarshal(raw, out)
	}
	return resp.StatusCode, nil
}
