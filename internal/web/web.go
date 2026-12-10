// Package web serves the hub's pages, its JSON actions, webhooks and its MCP endpoint.
package web

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	mcpframework "github.com/myoo-ai/mcp-framework"

	"github.com/myoo-ai/cah/internal/config"
	"github.com/myoo-ai/cah/internal/hub"
)

//go:embed templates static
var assets embed.FS

const cookieName = "cah_token"

// Server is the hub's HTTP handler.
type Server struct {
	h       *hub.Hub
	version string
	log     *slog.Logger
	pages   map[string]*template.Template
	handler http.Handler
}

// New returns the handler of h.
func New(h *hub.Hub, version string) *Server {
	s := &Server{h: h, version: version, log: h.Log}
	s.pages = parsePages()
	mux := http.NewServeMux()
	static, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheFor(http.FileServerFS(static))))
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /{$}", s.page(s.runsPage))
	mux.HandleFunc("GET /runs/{id}", s.page(s.runPage))
	mux.HandleFunc("GET /runs/{id}/events", s.auth(s.runEvents))
	mux.HandleFunc("GET /runs/{id}/outputs/{path...}", s.auth(s.output))
	mux.HandleFunc("POST /runs/{id}/cancel", s.auth(s.cancel))
	mux.HandleFunc("GET /agents", s.page(s.agentsPage))
	mux.HandleFunc("POST /agents/{name}/runs", s.auth(s.startRun))
	mux.HandleFunc("POST /agents/{name}/triggers/{trigger}", s.auth(s.fire))
	mux.HandleFunc("GET /approvals", s.page(s.approvalsPage))
	mux.HandleFunc("GET /approvals/count", s.auth(s.approvalCount))
	mux.HandleFunc("POST /approvals/{id}", s.auth(s.decide))
	mux.HandleFunc("POST /hooks/{agent}/{trigger}", s.auth(s.webhook))
	mux.Handle("/mcp", s.mcp())
	s.handler = http.NewCrossOriginProtection().Handler(securityHeaders(mux))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

func cacheFor(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		h.ServeHTTP(w, r)
	})
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'")
		h.ServeHTTP(w, r)
	})
}

// token returns the hub.yml token that the request carries in a bearer header or a cookie.
func (s *Server) token(r *http.Request) *config.Token {
	secret, ok := mcpframework.BearerToken(r)
	if !ok {
		c, err := r.Cookie(cookieName)
		if err != nil {
			return nil
		}
		secret = c.Value
	}
	return s.lookup(secret)
}

func (s *Server) lookup(secret string) *config.Token {
	if secret == "" {
		return nil
	}
	hash := mcpframework.HashToken(secret)
	for i := range s.h.Config.Tokens {
		t := &s.h.Config.Tokens[i]
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(t.Hash)), []byte(hash)) == 1 {
			return t
		}
	}
	return nil
}

// fullAccess reports whether a token may use the web pages, which can do everything.
func fullAccess(t *config.Token) bool {
	scope := strings.TrimSpace(t.Scope)
	return scope == "" || scope == "*"
}

// auth refuses requests without a token. The web pages and the JSON actions need a token with a scope of *, which
// can do everything the pages offer.
func (s *Server) auth(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t := s.token(r)
		if t == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		if !fullAccess(t) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "the token " + t.Name + " has a scope and works only on /mcp"})
			return
		}
		fn(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "login", map[string]any{"Title": "Sign in", "Error": r.URL.Query().Get("error") != ""})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	secret := strings.TrimSpace(r.FormValue("token"))
	t := s.lookup(secret)
	if t == nil || !fullAccess(t) {
		time.Sleep(500 * time.Millisecond)
		http.Redirect(w, r, "/login?error=1", http.StatusSeeOther)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: secret, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: r.TLS != nil || strings.HasPrefix(s.h.Config.PublicURL, "https://"), MaxAge: 30 * 24 * 3600})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
