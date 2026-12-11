// Package hub dispatches agent runs. It queues them, builds each run's box and tools, runs the conversation and
// keeps what the run produced.
package hub

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/myoo-ai/mcp-framework/approval"

	"github.com/myoo-ai/cah/internal/agent"
	"github.com/myoo-ai/cah/internal/box"
	"github.com/myoo-ai/cah/internal/config"
	"github.com/myoo-ai/cah/internal/llm"
	"github.com/myoo-ai/cah/internal/login"
	"github.com/myoo-ai/cah/internal/sandbox"
	"github.com/myoo-ai/cah/internal/store"
)

// Hub runs agents.
type Hub struct {
	Config    *config.Hub
	Store     *store.Store
	Approvals *approval.Broker
	Log       *slog.Logger

	kind sandbox.Kind
	self string
	// Logins are the subscriptions the hub signed in to with cah login.
	Logins *login.Logins
	// newModel builds a model client. Tests replace it.
	newModel func(config.Model) (llm.Provider, error)
	slots    chan struct{}

	mu      sync.Mutex
	agents  map[string]chan struct{}
	active  map[string]*active
	stopped bool
	wg      sync.WaitGroup
}

type active struct {
	cancel    context.CancelCauseFunc
	canceled  bool
	seq       int
	listeners map[chan store.Event]struct{}
}

// ErrCanceled ends a run that a person canceled.
var ErrCanceled = errors.New("canceled")

// New returns a hub for cfg. kind is the sandbox of the agents' commands, self the path of the cah binary.
func New(cfg *config.Hub, st *store.Store, kind sandbox.Kind, self string, log *slog.Logger) *Hub {
	h := &Hub{Config: cfg, Store: st, Log: log, kind: kind, self: self, slots: make(chan struct{}, cfg.MaxRuns),
		agents: map[string]chan struct{}{}, active: map[string]*active{}}
	h.Approvals = approval.New(approval.Options{TTL: 30 * time.Minute})
	h.Logins = login.New(LoginDir(cfg), login.Options{Antigravity: login.AntigravityFromEnv(), Log: log})
	h.newModel = h.model
	return h
}

// LoginDir is where the hub keeps its sign-ins.
func LoginDir(cfg *config.Hub) string { return filepath.Join(cfg.Data, "logins") }

func (h *Hub) model(m config.Model) (llm.Provider, error) {
	if slices.Contains(login.Providers, m.Provider) {
		if err := h.Logins.Available(m.Provider); err != nil {
			return nil, err
		}
		a, err := h.Logins.Account(m.Provider)
		if err != nil {
			return nil, err
		}
		if a == nil {
			return nil, fmt.Errorf("the hub isn't signed in to %s, run cah login %s", m.Provider, m.Provider)
		}
		return llm.New(llm.Config{Provider: m.Provider, Model: m.Model, BaseURL: h.Logins.ChatURL(m.Provider), MaxTokens: m.MaxTokens, Client: h.Logins.Client()})
	}
	if os.Getenv(m.KeyEnv) == "" {
		return nil, fmt.Errorf("the environment variable %s with the API key is empty", m.KeyEnv)
	}
	return llm.New(llm.Config{Provider: m.Provider, Model: m.Model, BaseURL: m.BaseURL, Key: os.Getenv(m.KeyEnv), MaxTokens: m.MaxTokens})
}

func (h *Hub) dir(parts ...string) string {
	return filepath.Join(append([]string{h.Config.Data}, parts...)...)
}

// Outputs is the directory with the outputs a run kept.
func (h *Hub) Outputs(runID string) string { return h.dir("runs", runID, "outputs") }

// Memory is the directory with an agent's memory.
func (h *Hub) Memory(agentName string) string { return h.dir("agents", agentName, "memory") }

// Prepare locks the data directory for this process, creates its directories and marks the runs an earlier process
// left unfinished as failed. The lock is released when the process exits.
func (h *Hub) Prepare(ctx context.Context) error {
	for _, d := range []string{"boxes", "runs", "agents"} {
		if err := os.MkdirAll(h.dir(d), 0o700); err != nil {
			return err
		}
	}
	if err := lock(h.dir("cah.lock")); err != nil {
		return err
	}
	entries, err := os.ReadDir(h.dir("boxes"))
	if err != nil {
		return err
	}
	for _, e := range entries {
		// a box survives only if the hub stopped during its run
		if err := os.RemoveAll(h.dir("boxes", e.Name())); err != nil {
			return err
		}
	}
	return h.Store.FailUnfinished(ctx)
}

// NewRunID returns a sortable run id such as 20261210-213501-k3f9.
func NewRunID() string {
	return time.Now().UTC().Format("20060102-150405") + "-" + strings.ToLower(rand.Text()[:4])
}

// Request asks for a run.
type Request struct {
	Agent   string
	Trigger string
	Input   string
	// Item is what started the run, such as a poll item. Pinned tool arguments are templates over it.
	Item   json.RawMessage
	Parent string
}

// Dispatch queues a run and starts it when a slot is free. It returns the queued run.
func (h *Hub) Dispatch(ctx context.Context, req Request) (*store.Run, error) {
	r, err := h.create(ctx, req)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return nil, errors.New("the hub is stopping")
	}
	h.wg.Add(1)
	h.mu.Unlock()
	go func() {
		defer h.wg.Done()
		h.execute(context.WithoutCancel(ctx), r, true)
	}()
	return r, nil
}

// runSync runs a subagent in the caller's goroutine. It doesn't take a hub slot, since the parent holds one.
func (h *Hub) runSync(ctx context.Context, req Request) (*store.Run, error) {
	r, err := h.create(ctx, req)
	if err != nil {
		return nil, err
	}
	h.execute(ctx, r, false)
	return h.Store.GetRun(context.WithoutCancel(ctx), r.ID)
}

func (h *Hub) create(ctx context.Context, req Request) (*store.Run, error) {
	if _, ok := h.Config.Agents[req.Agent]; !ok {
		return nil, fmt.Errorf("no agent %q", req.Agent)
	}
	r := &store.Run{ID: NewRunID(), Agent: req.Agent, Parent: req.Parent, Trigger: req.Trigger, Input: req.Input,
		Item: req.Item, Status: store.Queued, Created: time.Now()}
	if err := h.Store.CreateRun(ctx, r); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.active[r.ID] = &active{listeners: map[chan store.Event]struct{}{}}
	h.mu.Unlock()
	return r, nil
}

// Cancel stops a queued or running run.
func (h *Hub) Cancel(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.active[id]
	if a == nil {
		return false
	}
	a.canceled = true
	if a.cancel != nil {
		a.cancel(ErrCanceled)
	}
	return true
}

// Wait waits for the runs in progress after Stop.
func (h *Hub) Wait() { h.wg.Wait() }

// Stop refuses new runs and cancels the ones in progress.
func (h *Hub) Stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopped = true
	for _, a := range h.active {
		if a.cancel != nil {
			a.cancel(errors.New("the hub stopped"))
		}
	}
}

// Subscribe returns the events of a run as they happen, and a function to stop. ok is false if the run is over.
func (h *Hub) Subscribe(id string) (events <-chan store.Event, stop func(), ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.active[id]
	if a == nil {
		return nil, func() {}, false
	}
	ch := make(chan store.Event, 64)
	a.listeners[ch] = struct{}{}
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, ok := a.listeners[ch]; ok {
			delete(a.listeners, ch)
			close(ch)
		}
	}, true
}

// Running reports whether a run is queued or running in this process.
func (h *Hub) Running(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active[id] != nil
}

// record stores an event of a run and passes it to the run's listeners.
func (h *Hub) record(runID, kind string, data any) {
	b, err := json.Marshal(data)
	if err != nil {
		b, _ = json.Marshal(map[string]string{"error": err.Error()})
	}
	h.mu.Lock()
	a := h.active[runID]
	if a == nil {
		h.mu.Unlock()
		return
	}
	a.seq++
	e := store.Event{Run: runID, Seq: a.seq, Time: time.Now(), Kind: kind, Data: b}
	for ch := range a.listeners {
		select {
		case ch <- e:
		default:
		}
	}
	h.mu.Unlock()
	if err := h.Store.AddEvent(context.Background(), &e); err != nil {
		h.Log.Error("store run event", "run", runID, "err", err)
	}
}

func (h *Hub) agentSlots(name string, n int) chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := h.agents[name]
	if ch == nil {
		ch = make(chan struct{}, n)
		h.agents[name] = ch
	}
	return ch
}

// execute runs r to its end and stores how it went.
func (h *Hub) execute(ctx context.Context, r *store.Run, slot bool) {
	a := h.Config.Agents[r.Agent]
	defer func() {
		h.mu.Lock()
		for ch := range h.active[r.ID].listeners {
			close(ch)
			delete(h.active[r.ID].listeners, ch)
		}
		delete(h.active, r.ID)
		h.mu.Unlock()
	}()
	if slot {
		h.slots <- struct{}{}
		defer func() { <-h.slots }()
	}
	agentSlots := h.agentSlots(a.Name, a.Concurrency)
	agentSlots <- struct{}{}
	defer func() { <-agentSlots }()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	ctx, stopTimeout := context.WithTimeoutCause(ctx, time.Duration(a.Timeout), fmt.Errorf("the run took longer than %s", time.Duration(a.Timeout)))
	defer stopTimeout()
	h.mu.Lock()
	act := h.active[r.ID]
	canceled := act.canceled
	act.cancel = cancel
	stopped := h.stopped
	h.mu.Unlock()

	r.Started = time.Now()
	r.Status = store.Running
	if err := h.Store.UpdateRun(ctx, r); err != nil {
		h.Log.Error("store run", "run", r.ID, "err", err)
	}
	h.record(r.ID, "status", map[string]string{"status": store.Running})
	var err error
	switch {
	case canceled:
		err = ErrCanceled
	case stopped:
		err = errors.New("the hub stopped")
	default:
		err = h.work(ctx, a, r)
	}
	r.Finished = time.Now()
	switch {
	case err == nil:
		r.Status = store.Done
	case errors.Is(err, errRefused):
		r.Status, r.Error = store.Refused, err.Error()
	case errors.Is(context.Cause(ctx), ErrCanceled) || errors.Is(err, ErrCanceled):
		r.Status, r.Error = store.Canceled, "canceled"
	default:
		r.Status, r.Error = store.Failed, err.Error()
		if cause := context.Cause(ctx); cause != nil && ctx.Err() != nil {
			r.Error = cause.Error()
		}
	}
	h.record(r.ID, "status", map[string]string{"status": r.Status, "error": r.Error})
	if err := h.Store.UpdateRun(context.WithoutCancel(ctx), r); err != nil {
		h.Log.Error("store run", "run", r.ID, "err", err)
	}
	h.Log.Info("run finished", "run", r.ID, "agent", r.Agent, "status", r.Status, "turns", r.Turns, "tokens_in", r.TokensIn,
		"tokens_out", r.TokensOut, "err", r.Error)
}

var errRefused = errors.New("refused")

// work builds the run's tools and box, runs the conversation and keeps the outputs and the memory.
func (h *Hub) work(ctx context.Context, a *config.Agent, r *store.Run) error {
	model, err := h.newModel(h.Config.Models[a.Model])
	if err != nil {
		return fmt.Errorf("model %s: %w", a.Model, err)
	}
	rt := &runtime{h: h, agent: a, run: r}
	defer rt.closeServers()
	if err := rt.connect(ctx); err != nil {
		return err
	}
	if exp := h.assess(a, rt.servers); exp.Lethal() && !a.AllowTrifecta {
		h.record(r.ID, "trifecta", exp)
		return fmt.Errorf("%w: the agent's tools combine private data, untrusted content and external communication (%s); "+
			"split the work over agents or set allow_trifecta", errRefused, exp.Summary())
	}
	files := make([]box.File, len(a.Files))
	for i, f := range a.Files {
		// config.Load checked that the mode is octal
		mode, _ := strconv.ParseUint(f.Mode, 8, 32)
		files[i] = box.File{From: f.From, To: f.To, Mode: os.FileMode(mode)}
	}
	workspace := ""
	if a.Workspace != "" {
		workspace = filepath.Join(a.Dir, a.Workspace)
	}
	b, err := box.Open(box.Options{Parent: h.dir("boxes"), ID: r.ID, Kind: h.kind, Self: h.self, Workspace: workspace,
		Memory: h.Memory(a.Name), Files: files, Network: a.Network, Hide: h.Hidden()})
	if err != nil {
		return fmt.Errorf("prepare the box: %w", err)
	}
	rt.box = b
	defer func() {
		for _, e := range b.Network() {
			h.record(r.ID, "network", e)
		}
		if err := b.Save(h.Outputs(r.ID), h.Memory(a.Name), 200<<20); err != nil {
			h.record(r.ID, "error", map[string]string{"text": "keep outputs and memory: " + err.Error()})
		}
		if err := errors.Join(b.Close(), b.Remove()); err != nil {
			h.Log.Error("remove box", "run", r.ID, "err", err)
		}
	}()
	tools, err := rt.tools()
	if err != nil {
		return err
	}
	res, err := agent.Run(ctx, agent.Spec{
		Model:     model,
		System:    rt.system(tools),
		Input:     r.Input,
		Tools:     tools,
		MaxTurns:  a.MaxTurns,
		MaxTokens: a.MaxTokens,
		Record: func(e agent.Event) {
			h.record(r.ID, e.Kind, e.Data)
		},
	})
	r.Turns, r.TokensIn, r.TokensOut = res.Turns, res.TokensIn, res.TokensOut
	r.Summary = res.Answer
	return err
}

// Hidden are the host paths agents' commands may not read, which are the hub's configuration and data and the paths
// listed under hide in hub.yml.
func (h *Hub) Hidden() []string {
	return append([]string{h.Config.Dir, h.Config.Data}, h.Config.Hide...)
}

// Prune deletes runs older than 90 days with their outputs.
func (h *Hub) Prune(ctx context.Context) error {
	ids, err := h.Store.Prune(ctx, time.Now().Add(-90*24*time.Hour))
	for _, id := range ids {
		err = errors.Join(err, os.RemoveAll(h.dir("runs", id)))
	}
	return err
}
