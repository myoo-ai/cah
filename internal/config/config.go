// Package config loads hub.yml and the agents/<name>/agent.yml of each agent box next to it.
package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/itchyny/gojq"
	"go.yaml.in/yaml/v3"

	"github.com/myoo-ai/cah/internal/login"
	"github.com/myoo-ai/cah/internal/netproxy"
)

// Hub is hub.yml with the agents found next to it.
type Hub struct {
	// Dir is the directory of hub.yml. Relative paths in the configuration start there.
	Dir string `yaml:"-"`
	// Data holds the database, the runs, the agents' memories and the boxes of running agents.
	Data      string `yaml:"data"`
	Listen    string `yaml:"listen"`
	PublicURL string `yaml:"public_url"`
	// Sandbox is auto, bwrap, seatbelt or none. None runs agents' commands without isolation and is meant for tests.
	Sandbox string `yaml:"sandbox"`
	// MaxRuns is how many runs may work at the same time.
	MaxRuns int `yaml:"max_runs"`
	// TrustedHosts are hosts the operator controls. Sending data there doesn't count as external communication.
	TrustedHosts []string          `yaml:"trusted_hosts"`
	Models       map[string]Model  `yaml:"models"`
	Servers      map[string]Server `yaml:"servers"`
	Tokens       []Token           `yaml:"tokens"`
	// Hide lists host paths that agents' commands may not read, in addition to the hub's own directories.
	Hide []string `yaml:"hide"`

	Agents map[string]*Agent `yaml:"-"`
}

// Model is a language model an agent can use.
type Model struct {
	// Provider is anthropic for the Messages API or openai for the Chat Completions API, which OpenRouter and most
	// gateways speak too, both with an API key. claude-code, codex and antigravity use the subscription the hub
	// signed in to with cah login.
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	BaseURL  string `yaml:"base_url"`
	// KeyEnv names the environment variable with the API key. The key stays in the hub, agents never see it.
	KeyEnv string `yaml:"key_env"`
	// MaxTokens limits one response. Codex and Antigravity choose their own limit.
	MaxTokens int `yaml:"max_tokens"`
}

// Server is an MCP server agents and triggers call.
type Server struct {
	URL string `yaml:"url"`
}

// Token lets a person or a script use the hub's web pages and MCP endpoint.
type Token struct {
	Name string `yaml:"name"`
	// Hash is the hex SHA-256 of the token, as `cah token` prints it.
	Hash string `yaml:"hash"`
	// Scope limits the token on the hub's MCP endpoint, in the syntax of the myoo MCP framework. The default is *.
	Scope string `yaml:"scope"`
}

// Agent is one agent box with the tools of its agent, the triggers that start it and its instructions.
type Agent struct {
	Name        string `yaml:"-"`
	Dir         string `yaml:"-"`
	Description string `yaml:"description"`
	Model       string `yaml:"model"`
	// Instructions is a markdown file next to agent.yml, added to the hub's own instructions.
	Instructions string `yaml:"instructions"`
	Prompt       string `yaml:"-"`
	MaxTurns     int    `yaml:"max_turns"`
	// MaxTokens limits the input and output tokens of a whole run.
	MaxTokens int      `yaml:"max_tokens"`
	Timeout   Duration `yaml:"timeout"`
	// Workspace is a directory next to agent.yml copied into the box's workspace.
	Workspace string `yaml:"workspace"`
	Files     []File `yaml:"files"`
	// Network lists the hosts (host, host:port or *.domain) the agent's commands may reach through the hub's proxy.
	Network []string `yaml:"network"`
	// Tools are the built-in tools. Files gives the agent the files of its box, and bash runs commands in the box.
	Tools     []string                `yaml:"tools"`
	Servers   map[string]*AgentServer `yaml:"servers"`
	Subagents []string                `yaml:"subagents"`
	// Concurrency is how many runs of the agent may work at the same time. Runs share the agent's memory, so the
	// default is 1.
	Concurrency int `yaml:"concurrency"`
	// AllowTrifecta lets the agent run although its tools add up to the lethal trifecta.
	AllowTrifecta bool      `yaml:"allow_trifecta"`
	Triggers      []Trigger `yaml:"triggers"`
}

// File copies a host file into the box, for example an SSH key.
type File struct {
	From string `yaml:"from"`
	// To is a path inside the box, such as home/.ssh/id_ed25519.
	To   string `yaml:"to"`
	Mode string `yaml:"mode"`
}

// AgentServer gives an agent an MCP server.
type AgentServer struct {
	// TokenEnv names the environment variable with the agent's token for the server.
	TokenEnv string `yaml:"token_env"`
	// Tools lists the tools the agent gets. Empty means all that the token allows.
	Tools []string `yaml:"tools"`
	// Resources gives the agent a tool that reads the server's resources.
	Resources bool `yaml:"resources"`
	// Hold lists tools whose calls wait until a person approves them on the hub's pages.
	Hold []string `yaml:"hold"`
	// Pin fixes arguments of a tool, for example the ticket an agent may add a note to. Values are templates over
	// the item that started the run.
	Pin map[string]map[string]string `yaml:"pin"`
}

// Trigger starts runs of an agent.
type Trigger struct {
	Name string `yaml:"name"`
	// Every repeats the trigger. Without Poll it starts a run each time.
	Every   Duration `yaml:"every"`
	Poll    *Poll    `yaml:"poll"`
	Webhook bool     `yaml:"webhook"`
	// Input is the task given to the agent, a Go template over the item that started the run.
	Input string `yaml:"input"`
}

// Poll calls a tool and starts a run for each new item of its result.
type Poll struct {
	Server    string         `yaml:"server"`
	TokenEnv  string         `yaml:"token_env"`
	Tool      string         `yaml:"tool"`
	Arguments map[string]any `yaml:"arguments"`
	// Items is a jq filter that yields the items of the tool's JSON result.
	Items string `yaml:"items"`
	// Key is a jq filter that yields an item's identity. Each key starts one run. The default is .id.
	Key string `yaml:"key"`
	// Backfill starts runs for the items that exist at the first poll. Without it the first poll only remembers them.
	Backfill bool `yaml:"backfill"`
}

// Duration is a time.Duration written like 90s or 15m.
type Duration time.Duration

// UnmarshalYAML reads a duration string.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

// BuiltinTools are the tools an agent's box provides.
var BuiltinTools = []string{"files", "bash"}

var agentName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// Load reads hub.yml at path and the agents in the agents directory next to it.
func Load(path string) (*Hub, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	h := &Hub{}
	if err := decode(raw, h); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if h.Dir, err = filepath.Abs(filepath.Dir(path)); err != nil {
		return nil, err
	}
	h.Data = cmp.Or(h.Data, "data")
	if !filepath.IsAbs(h.Data) {
		h.Data = filepath.Join(h.Dir, h.Data)
	}
	h.Listen = cmp.Or(h.Listen, "127.0.0.1:8740")
	h.Sandbox = cmp.Or(h.Sandbox, "auto")
	h.MaxRuns = cmp.Or(h.MaxRuns, 2)
	if err := h.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	h.Agents = map[string]*Agent{}
	dirs, err := filepath.Glob(filepath.Join(h.Dir, "agents", "*", "agent.yml"))
	if err != nil {
		return nil, err
	}
	for _, p := range dirs {
		a, err := loadAgent(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		h.Agents[a.Name] = a
	}
	var errs []error
	for _, a := range h.Agents {
		if err := h.checkAgent(a); err != nil {
			errs = append(errs, fmt.Errorf("agent %s: %w", a.Name, err))
		}
	}
	return h, errors.Join(errs...)
}

func decode(raw []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func (h *Hub) check() error {
	switch h.Sandbox {
	case "auto", "bwrap", "seatbelt", "none":
	default:
		return fmt.Errorf("sandbox %q is not auto, bwrap, seatbelt or none", h.Sandbox)
	}
	for name, m := range h.Models {
		switch {
		case m.Provider == "anthropic" || m.Provider == "openai":
			if m.Model == "" || m.KeyEnv == "" {
				return fmt.Errorf("model %s needs model and key_env", name)
			}
		case slices.Contains(login.Providers, m.Provider):
			if m.Model == "" {
				return fmt.Errorf("model %s needs model", name)
			}
			if m.KeyEnv != "" || m.BaseURL != "" {
				return fmt.Errorf("model %s: %s uses the sign-in of cah login, not key_env or base_url", name, m.Provider)
			}
		default:
			return fmt.Errorf("model %s: provider %q is not anthropic, openai, claude-code, codex or antigravity", name, m.Provider)
		}
	}
	for name, s := range h.Servers {
		if !strings.HasPrefix(s.URL, "https://") && !strings.HasPrefix(s.URL, "http://") {
			return fmt.Errorf("server %s: url %q is not http(s)", name, s.URL)
		}
	}
	for i, t := range h.Tokens {
		if t.Name == "" || len(t.Hash) != 64 {
			return fmt.Errorf("token %d needs a name and the 64 hex digit hash that `cah token` prints", i+1)
		}
	}
	return nil
}

func loadAgent(path string) (*Agent, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	a := &Agent{}
	if err := decode(raw, a); err != nil {
		return nil, err
	}
	if a.Dir, err = filepath.Abs(filepath.Dir(path)); err != nil {
		return nil, err
	}
	a.Name = filepath.Base(a.Dir)
	if !agentName.MatchString(a.Name) {
		return nil, fmt.Errorf("agent directory %q is not a lower-case name with hyphens", a.Name)
	}
	a.Model = cmp.Or(a.Model, "default")
	a.MaxTurns = cmp.Or(a.MaxTurns, 40)
	a.MaxTokens = cmp.Or(a.MaxTokens, 1_000_000)
	a.Timeout = cmp.Or(a.Timeout, Duration(20*time.Minute))
	a.Concurrency = cmp.Or(a.Concurrency, 1)
	if a.Tools == nil {
		a.Tools = []string{"files"}
	}
	if a.Instructions != "" {
		b, err := os.ReadFile(filepath.Join(a.Dir, a.Instructions))
		if err != nil {
			return nil, err
		}
		a.Prompt = string(b)
	}
	if a.Workspace == "" {
		if st, err := os.Stat(filepath.Join(a.Dir, "workspace")); err == nil && st.IsDir() {
			a.Workspace = "workspace"
		}
	}
	for i := range a.Triggers {
		a.Triggers[i].Name = cmp.Or(a.Triggers[i].Name, "trigger-"+strconv.Itoa(i+1))
	}
	return a, nil
}

func (h *Hub) checkAgent(a *Agent) error {
	if _, ok := h.Models[a.Model]; !ok {
		return fmt.Errorf("model %q is not in hub.yml", a.Model)
	}
	for _, t := range a.Tools {
		if !slices.Contains(BuiltinTools, t) {
			return fmt.Errorf("tool %q is not one of %v", t, BuiltinTools)
		}
	}
	for name, s := range a.Servers {
		if _, ok := h.Servers[name]; !ok {
			return fmt.Errorf("server %q is not in hub.yml", name)
		}
		if s.TokenEnv == "" {
			return fmt.Errorf("server %s needs token_env", name)
		}
		for tool, args := range s.Pin {
			for arg, tmpl := range args {
				if _, err := Template(tmpl); err != nil {
					return fmt.Errorf("server %s: pin %s.%s: %w", name, tool, arg, err)
				}
			}
		}
	}
	for _, sub := range a.Subagents {
		if _, ok := h.Agents[sub]; !ok {
			return fmt.Errorf("subagent %q has no agents/%s/agent.yml", sub, sub)
		}
	}
	if err := netproxy.Validate(a.Network); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	for _, f := range a.Files {
		if !filepath.IsAbs(f.From) || f.To == "" || !filepath.IsLocal(f.To) {
			return fmt.Errorf("file %q -> %q needs an absolute host path and a path inside the box", f.From, f.To)
		}
		if f.Mode != "" {
			if _, err := strconv.ParseUint(f.Mode, 8, 32); err != nil {
				return fmt.Errorf("file %s: mode %q is not octal", f.To, f.Mode)
			}
		}
	}
	for _, t := range a.Triggers {
		if err := h.checkTrigger(t); err != nil {
			return fmt.Errorf("trigger %s: %w", t.Name, err)
		}
	}
	return nil
}

func (h *Hub) checkTrigger(t Trigger) error {
	if _, err := Template(t.Input); err != nil {
		return fmt.Errorf("input: %w", err)
	}
	if t.Poll == nil {
		if t.Every <= 0 && !t.Webhook {
			return errors.New("needs every, poll or webhook")
		}
		return nil
	}
	if t.Every < Duration(10*time.Second) {
		return errors.New("a poll needs every of at least 10s")
	}
	p := t.Poll
	if _, ok := h.Servers[p.Server]; !ok {
		return fmt.Errorf("poll server %q is not in hub.yml", p.Server)
	}
	if p.Tool == "" || p.TokenEnv == "" || p.Items == "" {
		return errors.New("poll needs tool, token_env and items")
	}
	for _, q := range []string{p.Items, cmp.Or(p.Key, ".id")} {
		if _, err := gojq.Parse(q); err != nil {
			return fmt.Errorf("jq %q: %w", q, err)
		}
	}
	return nil
}

// Template parses a text template over a trigger item. It has a json function that writes a value as JSON.
func Template(text string) (*template.Template, error) {
	return template.New("").Option("missingkey=zero").Funcs(template.FuncMap{"json": toJSON}).Parse(text)
}

// Trusted reports whether the host of a network entry (host, host:port or *.domain) is one of the hub's trusted
// hosts.
func (h *Hub) Trusted(entry string) bool {
	host := strings.ToLower(entry)
	if i := strings.LastIndexByte(host, ':'); i > 0 && !strings.HasSuffix(host, "]") {
		host = host[:i]
	}
	return slices.ContainsFunc(h.TrustedHosts, func(t string) bool { return strings.EqualFold(t, host) })
}

func toJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}
