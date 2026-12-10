// Package upstream connects to the MCP servers that agents and triggers use, each with its own token.
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Client is a session with one MCP server.
type Client struct {
	Name  string
	cs    *mcp.ClientSession
	tools []*mcp.Tool
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// Connect opens a session with the server at url and lists its tools.
func Connect(ctx context.Context, name, url, token string) (*Client, error) {
	c := mcp.NewClient(&mcp.Implementation{Name: "cah", Title: "Central agent hub", Version: "1"}, nil)
	cs, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             url,
		HTTPClient:           &http.Client{Transport: bearer{token}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", name, err)
	}
	cl := &Client{Name: name, cs: cs}
	for t, err := range cs.Tools(ctx, nil) {
		if err != nil {
			return nil, errors.Join(fmt.Errorf("list tools of %s: %w", name, err), cs.Close())
		}
		cl.tools = append(cl.tools, t)
	}
	return cl, nil
}

// Close ends the session.
func (c *Client) Close() error { return c.cs.Close() }

// Tools are the tools the token may use.
func (c *Client) Tools() []*mcp.Tool { return c.tools }

// Trifecta returns the parts of the lethal trifecta a tool's results expose an agent to, from the tool's
// _meta.trifecta, or from its annotations when the server doesn't say.
func Trifecta(t *mcp.Tool) []string {
	if raw, ok := t.Meta["trifecta"].([]any); ok {
		out := make([]string, 0, len(raw))
		for _, v := range raw {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	if t.Annotations != nil && t.Annotations.OpenWorldHint != nil && *t.Annotations.OpenWorldHint {
		return []string{"external-communication"}
	}
	return nil
}

// Pending reports the approval a call waits for, from _meta.approval of a result of the myoo MCP framework.
func Pending(res *mcp.CallToolResult) (id string, expires time.Time, ok bool) {
	a, _ := res.Meta["approval"].(map[string]any)
	if a == nil || a["status"] != "pending" {
		return "", time.Time{}, false
	}
	id, _ = a["id"].(string)
	exp, _ := a["expires"].(string)
	expires, _ = time.Parse(time.RFC3339, exp)
	return id, expires, true
}

// Call runs a tool. A call held for a person's approval is repeated with the same arguments until the person
// decides or the request expires, and onWait hears about it each time.
func (c *Client) Call(ctx context.Context, tool string, args json.RawMessage, onWait func(id string, expires time.Time)) (*mcp.CallToolResult, error) {
	for {
		res, err := c.cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			return nil, err
		}
		id, expires, pending := Pending(res)
		if !pending {
			return res, nil
		}
		if onWait != nil {
			onWait(id, expires)
		}
		if !expires.IsZero() && time.Now().After(expires) {
			return res, nil
		}
		t := time.NewTimer(5 * time.Second)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, context.Cause(ctx)
		}
	}
}

// Read reads a resource.
func (c *Client) Read(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	return c.cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
}

// Text renders a tool result for a model as its text, the URIs of linked resources and placeholders for media.
func Text(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		switch v := c.(type) {
		case *mcp.TextContent:
			parts = append(parts, v.Text)
		case *mcp.ResourceLink:
			parts = append(parts, "[resource "+v.URI+"]")
		case *mcp.EmbeddedResource:
			if v.Resource != nil && v.Resource.Text != "" {
				parts = append(parts, v.Resource.Text)
			} else if v.Resource != nil {
				parts = append(parts, "[binary resource "+v.Resource.URI+"]")
			}
		case *mcp.ImageContent:
			parts = append(parts, "[image "+v.MIMEType+" not shown]")
		case *mcp.AudioContent:
			parts = append(parts, "[audio "+v.MIMEType+" not shown]")
		}
	}
	if len(parts) == 0 && res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			parts = append(parts, string(b))
		}
	}
	return strings.Join(parts, "\n")
}

// ResourceText renders a resource for a model.
func ResourceText(res *mcp.ReadResourceResult) string {
	var parts []string
	for _, c := range res.Contents {
		if c.Text != "" {
			parts = append(parts, c.Text)
		} else {
			parts = append(parts, fmt.Sprintf("[%s %s, %d bytes, not shown]", c.URI, c.MIMEType, len(c.Blob)))
		}
	}
	return strings.Join(parts, "\n")
}
