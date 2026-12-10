package hub

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/itchyny/gojq"

	"github.com/myoo-ai/cah/internal/config"
	"github.com/myoo-ai/cah/internal/store"
	"github.com/myoo-ai/cah/internal/upstream"
)

// TriggerID names a trigger in the database and on the web pages.
func TriggerID(agentName string, t config.Trigger) string { return agentName + "/" + t.Name }

// Schedule runs the triggers that repeat until ctx ends.
func (h *Hub) Schedule(ctx context.Context) {
	for _, a := range h.Config.Agents {
		for _, t := range a.Triggers {
			if t.Every <= 0 {
				continue
			}
			h.wg.Go(func() { h.loop(ctx, a, t) })
		}
	}
	h.wg.Go(func() {
		tick := time.NewTicker(24 * time.Hour)
		defer tick.Stop()
		for {
			if err := h.Prune(ctx); err != nil {
				h.Log.Error("prune runs", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	})
}

func (h *Hub) loop(ctx context.Context, a *config.Agent, t config.Trigger) {
	every := time.Duration(t.Every)
	id := TriggerID(a.Name, t)
	st, err := h.Store.Trigger(ctx, id)
	if err != nil {
		h.Log.Error("trigger state", "trigger", id, "err", err)
	}
	// a restart doesn't fire a trigger early
	wait := time.Duration(0)
	if !st.Last.IsZero() {
		wait = max(0, every-time.Since(st.Last))
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if _, err := h.Fire(ctx, a, t); err != nil && ctx.Err() == nil {
			h.Log.Warn("trigger", "trigger", id, "err", err)
		}
		timer.Reset(every)
	}
}

// Fire runs a trigger once. It returns the runs it started.
func (h *Hub) Fire(ctx context.Context, a *config.Agent, t config.Trigger) ([]*store.Run, error) {
	id := TriggerID(a.Name, t)
	st, err := h.Store.Trigger(ctx, id)
	if err != nil {
		return nil, err
	}
	var runs []*store.Run
	if t.Poll == nil {
		var r *store.Run
		if r, err = h.dispatchItem(ctx, a, t, map[string]any{"time": time.Now().UTC().Format(time.RFC3339)}); err == nil {
			runs = append(runs, r)
		}
	} else {
		runs, err = h.poll(ctx, a, t, st.Primed)
		if err == nil {
			st.Primed = true
		}
	}
	st.Last = time.Now()
	st.Error = ""
	if err != nil {
		st.Error = err.Error()
	}
	if serr := h.Store.SaveTrigger(context.WithoutCancel(ctx), st); serr != nil {
		err = errors.Join(err, serr)
	}
	return runs, err
}

// poll calls the trigger's tool and starts a run for every item it hasn't seen. Items of the first poll only mark
// what already exists, unless the trigger has backfill.
func (h *Hub) poll(ctx context.Context, a *config.Agent, t config.Trigger, primed bool) ([]*store.Run, error) {
	p := t.Poll
	token := os.Getenv(p.TokenEnv)
	if token == "" {
		return nil, fmt.Errorf("the environment variable %s is empty", p.TokenEnv)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	c, err := upstream.Connect(ctx, p.Server, h.Config.Servers[p.Server].URL, token)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	args := []byte("{}")
	if p.Arguments != nil {
		if args, err = json.Marshal(p.Arguments); err != nil {
			return nil, err
		}
	}
	res, err := c.Call(ctx, p.Tool, args, nil)
	if err != nil {
		return nil, err
	}
	if res.IsError {
		return nil, fmt.Errorf("%s.%s: %s", p.Server, p.Tool, upstream.Text(res))
	}
	data, err := resultJSON(res.StructuredContent, upstream.Text(res))
	if err != nil {
		return nil, fmt.Errorf("%s.%s: %w", p.Server, p.Tool, err)
	}
	items, err := jq(p.Items, data)
	if err != nil {
		return nil, err
	}
	id := TriggerID(a.Name, t)
	var runs []*store.Run
	for _, item := range items {
		keys, err := jq(cmp.Or(p.Key, ".id"), item)
		if err != nil || len(keys) != 1 || keys[0] == nil {
			return runs, fmt.Errorf("key of item %v: %v", item, cmp.Or(err, errors.New("no single key")))
		}
		key := fmt.Sprint(keys[0])
		fresh, err := h.Store.See(ctx, id, key)
		if err != nil {
			return runs, err
		}
		if !fresh || (!primed && !p.Backfill) {
			continue
		}
		r, err := h.dispatchItem(ctx, a, t, item)
		if err != nil {
			// the next poll tries the item again
			return runs, errors.Join(err, h.Store.Forget(context.WithoutCancel(ctx), id, key))
		}
		runs = append(runs, r)
	}
	return runs, nil
}

// resultJSON returns the JSON value of a tool result, the structured content or else the text parsed as JSON.
func resultJSON(structured any, text string) (any, error) {
	if structured != nil {
		b, err := json.Marshal(structured)
		if err != nil {
			return nil, err
		}
		return decodeJSON(b)
	}
	v, err := decodeJSON([]byte(text))
	if err != nil {
		return nil, errors.New("the result is not JSON")
	}
	return v, nil
}

func decodeJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return normalize(v), nil
}

// normalize turns json.Number into int or float64, the numbers gojq accepts.
func normalize(v any) any {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
		f, _ := x.Float64()
		return f
	case map[string]any:
		for k, e := range x {
			x[k] = normalize(e)
		}
	case []any:
		for i, e := range x {
			x[i] = normalize(e)
		}
	}
	return v
}

func jq(query string, input any) ([]any, error) {
	q, err := gojq.Parse(query)
	if err != nil {
		return nil, err
	}
	var out []any
	iter := q.Run(input)
	for {
		v, ok := iter.Next()
		if !ok {
			return out, nil
		}
		if err, ok := v.(error); ok {
			if _, halt := errors.AsType[*gojq.HaltError](err); halt {
				return out, nil
			}
			return nil, fmt.Errorf("jq %s: %w", query, err)
		}
		out = append(out, v)
	}
}

func (h *Hub) dispatchItem(ctx context.Context, a *config.Agent, t config.Trigger, item any) (*store.Run, error) {
	tmpl, err := config.Template(t.Input)
	if err != nil {
		return nil, err
	}
	var input strings.Builder
	if err := tmpl.Execute(&input, item); err != nil {
		return nil, fmt.Errorf("input of trigger %s: %w", t.Name, err)
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return nil, err
	}
	return h.Dispatch(ctx, Request{Agent: a.Name, Trigger: t.Name, Input: input.String(), Item: raw})
}

// Webhook starts a run of a webhook trigger with the request body as the item.
func (h *Hub) Webhook(ctx context.Context, agentName, trigger string, body []byte) (*store.Run, error) {
	a := h.Config.Agents[agentName]
	if a == nil {
		return nil, fmt.Errorf("no agent %q", agentName)
	}
	for _, t := range a.Triggers {
		if t.Name != trigger || !t.Webhook {
			continue
		}
		var item any = map[string]any{}
		if len(bytes.TrimSpace(body)) > 0 {
			v, err := decodeJSON(body)
			if err != nil {
				v = map[string]any{"body": string(body)}
			}
			item = v
		}
		return h.dispatchItem(ctx, a, t, item)
	}
	return nil, fmt.Errorf("agent %s has no webhook trigger %q", agentName, trigger)
}
