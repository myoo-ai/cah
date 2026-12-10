package hub

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/myoo-ai/cah/internal/config"
	"github.com/myoo-ai/cah/internal/upstream"
)

// Exposure lists why an agent sees private data or untrusted content, and how it could communicate externally.
// An agent with all three can be tricked into sending private data out
// (https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/).
type Exposure struct {
	Private   []string `json:"private,omitempty"`
	Untrusted []string `json:"untrusted,omitempty"`
	External  []string `json:"external,omitempty"`
	// Unknown lists servers whose tools couldn't be listed.
	Unknown []string `json:"unknown,omitempty"`
}

// Lethal reports whether the exposure has all three parts.
func (e Exposure) Lethal() bool {
	return len(e.Private) > 0 && len(e.Untrusted) > 0 && len(e.External) > 0
}

// Summary names the first reason of each part.
func (e Exposure) Summary() string {
	var parts []string
	for _, p := range []struct {
		label   string
		reasons []string
	}{{"private data from", e.Private}, {"untrusted content from", e.Untrusted}, {"external communication through", e.External}} {
		if len(p.reasons) > 0 {
			parts = append(parts, p.label+" "+p.reasons[0])
		}
	}
	return strings.Join(parts, ", ")
}

type cachedTools struct {
	tools []*mcp.Tool
	at    time.Time
}

var (
	toolCacheMu sync.Mutex
	toolCache   = map[string]cachedTools{}
)

func (h *Hub) cacheTools(server, tokenEnv string, tools []*mcp.Tool) {
	toolCacheMu.Lock()
	defer toolCacheMu.Unlock()
	toolCache[server+"\x00"+tokenEnv] = cachedTools{tools: tools, at: time.Now()}
}

// serverTools lists the tools a token gets on a server, from a cache of ten minutes.
func (h *Hub) serverTools(ctx context.Context, server, tokenEnv string) ([]*mcp.Tool, error) {
	toolCacheMu.Lock()
	c, ok := toolCache[server+"\x00"+tokenEnv]
	toolCacheMu.Unlock()
	if ok && time.Since(c.at) < 10*time.Minute {
		return c.tools, nil
	}
	token := os.Getenv(tokenEnv)
	if token == "" {
		return nil, fmt.Errorf("the environment variable %s is empty", tokenEnv)
	}
	cl, err := upstream.Connect(ctx, server, h.Config.Servers[server].URL, token)
	if err != nil {
		return nil, err
	}
	defer cl.Close()
	h.cacheTools(server, tokenEnv, cl.Tools())
	return cl.Tools(), nil
}

// Assess lists the exposure of an agent and the agents it can dispatch, listing servers' tools as needed.
func (h *Hub) Assess(ctx context.Context, a *config.Agent) Exposure {
	return h.assessWith(ctx, a, map[string]*upstream.Client{}, map[string]bool{})
}

// assess is Assess for a run that already connected to the agent's servers.
func (h *Hub) assess(a *config.Agent, servers map[string]*upstream.Client) Exposure {
	return h.assessWith(context.Background(), a, servers, map[string]bool{})
}

func (h *Hub) assessWith(ctx context.Context, a *config.Agent, connected map[string]*upstream.Client, seen map[string]bool) Exposure {
	seen[a.Name] = true
	var e Exposure
	for name, s := range a.Servers {
		var tools []*mcp.Tool
		if c := connected[name]; c != nil {
			tools = c.Tools()
		} else {
			var err error
			if tools, err = h.serverTools(ctx, name, s.TokenEnv); err != nil {
				e.Unknown = append(e.Unknown, name+": "+err.Error())
				continue
			}
		}
		for _, t := range tools {
			if !allowed(s, t.Name) {
				continue
			}
			for _, part := range upstream.Trifecta(t) {
				e.add(part, name+"."+t.Name)
			}
		}
		if s.Resources {
			e.Private = append(e.Private, name+" resources")
			e.Untrusted = append(e.Untrusted, name+" resources")
		}
	}
	for _, f := range a.Files {
		e.Private = append(e.Private, "box file "+f.To)
	}
	for _, n := range a.Network {
		if !h.Config.Trusted(n) {
			e.External = append(e.External, "network "+n)
		}
	}
	for _, t := range a.Triggers {
		switch {
		case t.Webhook:
			e.Untrusted = append(e.Untrusted, "webhook "+t.Name)
		case t.Poll != nil:
			tools, err := h.serverTools(ctx, t.Poll.Server, t.Poll.TokenEnv)
			if err != nil {
				e.Unknown = append(e.Unknown, t.Poll.Server+": "+err.Error())
				continue
			}
			i := slices.IndexFunc(tools, func(x *mcp.Tool) bool { return x.Name == t.Poll.Tool })
			if i >= 0 && slices.Contains(upstream.Trifecta(tools[i]), "untrusted-content") {
				e.Untrusted = append(e.Untrusted, "poll "+t.Name+" of "+t.Poll.Server+"."+t.Poll.Tool)
			}
		}
	}
	for _, sub := range a.Subagents {
		if seen[sub] {
			continue
		}
		{
			// the subagent gets what the agent writes into its task and answers with what it read
			se := h.assessWith(ctx, h.Config.Agents[sub], map[string]*upstream.Client{}, seen)
			for _, r := range se.External {
				e.External = append(e.External, "subagent "+sub+" ("+r+")")
			}
			for _, r := range se.Private {
				e.Private = append(e.Private, "subagent "+sub+" ("+r+")")
			}
			for _, r := range se.Untrusted {
				e.Untrusted = append(e.Untrusted, "subagent "+sub+" ("+r+")")
			}
			e.Unknown = append(e.Unknown, se.Unknown...)
		}
	}
	return e
}

func (e *Exposure) add(part, reason string) {
	switch part {
	case "private-data":
		e.Private = append(e.Private, reason)
	case "untrusted-content":
		e.Untrusted = append(e.Untrusted, reason)
	case "external-communication":
		e.External = append(e.External, reason)
	}
}
