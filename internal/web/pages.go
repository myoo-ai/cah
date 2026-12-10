package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/myoo-ai/mcp-framework/approval"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/myoo-ai/cah/internal/config"
	"github.com/myoo-ai/cah/internal/hub"
	"github.com/myoo-ai/cah/internal/netproxy"
	"github.com/myoo-ai/cah/internal/store"
)

// md renders the model's Markdown. goldmark leaves out raw HTML and links with dangerous schemes.
var md = goldmark.New(goldmark.WithExtensions(extension.GFM))

var funcs = template.FuncMap{
	"markdown": func(s string) template.HTML {
		var b strings.Builder
		if err := md.Convert([]byte(s), &b); err != nil {
			return template.HTML(template.HTMLEscapeString(s))
		}
		return template.HTML(b.String())
	},
	"icon": func(name string) template.HTML {
		return template.HTML(`<svg class="icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">` + icons[name] + `</svg>`)
	},
	"hasPrefix": strings.HasPrefix,
	"list":      func(v ...string) []string { return v },
	"join":      func(v []string) string { return strings.Join(v, ", ") },
	"triggerIcon": func(t triggerView) string {
		switch {
		case t.Poll != nil:
			return "inbox"
		case t.Webhook:
			return "webhook"
		}
		return "clock"
	},
	"stamp":    func(t time.Time) string { return t.Format(time.RFC3339) },
	"exact":    func(t time.Time) string { return t.Format("2 Jan 2006 15:04:05 MST") },
	"clock":    func(t time.Time) string { return t.Format("15:04:05") },
	"duration": runDuration,
	"tokens":   tokenCount,
	"status":   statusInfo,
	"firstLine": func(s string) string {
		line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
		return line
	},
	"bytes": func(n int64) string {
		switch {
		case n >= 1<<20:
			return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
		case n >= 1<<10:
			return fmt.Sprintf("%.1f kB", float64(n)/(1<<10))
		}
		return strconv.FormatInt(n, 10) + " B"
	},
}

func runDuration(r *store.Run) string {
	if r.Started.IsZero() {
		return ""
	}
	end := r.Finished
	if end.IsZero() {
		end = time.Now()
	}
	d := end.Sub(r.Started).Round(time.Second)
	if d < time.Second {
		return "under 1 s"
	}
	if d < time.Minute {
		return strconv.Itoa(int(d.Seconds())) + " s"
	}
	return fmt.Sprintf("%d min %d s", int(d.Minutes()), int(d.Seconds())%60)
}

// every writes an interval the way people say it, such as "2 min" or "hour".
func every(d time.Duration) string {
	switch {
	case d == time.Hour:
		return "hour"
	case d == 24*time.Hour:
		return "day"
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%d days", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%d hours", d/time.Hour)
	case d == time.Minute:
		return "minute"
	case d%time.Minute == 0:
		return fmt.Sprintf("%d min", d/time.Minute)
	}
	return d.String()
}

func tokenCount(n int) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return strconv.Itoa(n)
}

type statusView struct {
	Label string
	Icon  string
	Class string
}

func statusInfo(s string) statusView {
	switch s {
	case store.Queued:
		return statusView{"Queued", "hourglass", "queued"}
	case store.Running:
		return statusView{"Running", "loader-circle", "running"}
	case store.Done:
		return statusView{"Done", "circle-check", "done"}
	case store.Failed:
		return statusView{"Failed", "circle-x", "failed"}
	case store.Canceled:
		return statusView{"Canceled", "ban", "canceled"}
	case store.Refused:
		return statusView{"Refused", "shield-alert", "refused"}
	}
	return statusView{s, "circle-dashed", "queued"}
}

func parsePages() map[string]*template.Template {
	pages := map[string]*template.Template{}
	for _, name := range []string{"runs", "run", "agents", "approvals", "login"} {
		pages[name] = template.Must(template.New("layout.html").Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/parts.html", "templates/"+name+".html"))
	}
	pages["events"] = template.Must(template.New("parts.html").Funcs(funcs).ParseFS(assets, "templates/parts.html"))
	return pages
}

// page wraps a page handler. Without a valid token the page redirects to the sign-in.
func (s *Server) page(fn func(w http.ResponseWriter, r *http.Request) (string, map[string]any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if t := s.token(r); t == nil || !fullAccess(t) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		name, data, err := fn(w, r)
		if errors.Is(err, errNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			s.log.Error("page", "path", r.URL.Path, "err", err)
			http.Error(w, "the page failed to load, the log of cah has the details", http.StatusInternalServerError)
			return
		}
		s.render(w, r, name, data)
	}
}

var errNotFound = errors.New("not found")

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data map[string]any) {
	data["Version"] = s.version
	data["Path"] = r.URL.Path
	data["Pending"] = len(s.h.Approvals.Pending(""))
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, "layout.html", data); err != nil {
		s.log.Error("render", "page", name, "err", err)
		http.Error(w, "the page failed to render", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *Server) runsPage(_ http.ResponseWriter, r *http.Request) (string, map[string]any, error) {
	f := store.RunFilter{Agent: r.URL.Query().Get("agent"), Status: r.URL.Query().Get("status"), Limit: 50}
	if before, err := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64); err == nil {
		f.Before = time.UnixMilli(before)
	}
	runs, err := s.h.Store.Runs(r.Context(), f)
	if err != nil {
		return "", nil, err
	}
	var next int64
	if len(runs) == f.Limit {
		next = runs[len(runs)-1].Created.UnixMilli()
	}
	return "runs", map[string]any{"Title": "Runs", "Runs": runs, "Agents": s.agentNames(), "Agent": f.Agent, "Status": f.Status, "Next": next}, nil
}

func (s *Server) agentNames() []string {
	out := make([]string, 0, len(s.h.Config.Agents))
	for n := range s.h.Config.Agents {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// eventView is a transcript step as the page shows it.
type eventView struct {
	Seq   int
	Time  time.Time
	Kind  string
	Icon  string
	Title string
	Text  string
	// Markdown is the model's text, shown rendered.
	Markdown string
	Code     string
	Error    bool
	Link     string
	Detail   string
}

func view(e store.Event) (eventView, bool) {
	v := eventView{Seq: e.Seq, Time: e.Time, Kind: e.Kind}
	var d map[string]any
	_ = json.Unmarshal(e.Data, &d)
	str := func(k string) string { s, _ := d[k].(string); return s }
	switch e.Kind {
	case "message":
		v.Icon, v.Markdown = "bot", str("text")
	case "tool_call":
		v.Icon, v.Title = "terminal", str("name")
		args, _ := json.MarshalIndent(d["arguments"], "", "  ")
		if cmd, ok := d["arguments"].(map[string]any)["command"].(string); ok && str("name") == "bash" {
			v.Code = cmd
		} else {
			v.Code = string(args)
		}
	case "tool_result":
		v.Code = str("output")
		v.Error, _ = d["error"].(bool)
	case "status":
		if str("status") == store.Running {
			return v, false
		}
		st := statusInfo(str("status"))
		v.Icon, v.Title, v.Text = st.Icon, st.Label, str("error")
		v.Error = str("status") == store.Failed || str("status") == store.Refused
	case "approval":
		v.Icon, v.Title = "hand", "Approval for "+str("tool")
		v.Text = fmt.Sprint(d["status"])
		if by := str("by"); by != "" {
			v.Text += " by " + by
		}
	case "waiting":
		v.Icon, v.Title = "hourglass", fmt.Sprintf("%s.%s waits for approval in %s", str("server"), str("tool"), str("server"))
	case "subagent":
		v.Icon, v.Title, v.Link = "bot", "Subagent "+str("agent")+" "+str("status"), "/runs/"+str("run")
	case "trifecta":
		v.Icon, v.Title, v.Error = "shield-alert", "Lethal trifecta", true
		b, _ := json.MarshalIndent(d, "", "  ")
		v.Code = string(b)
	case "error":
		v.Icon, v.Text, v.Error = "triangle-alert", str("text"), true
	default:
		return v, false
	}
	return v, true
}

func (s *Server) runPage(_ http.ResponseWriter, r *http.Request) (string, map[string]any, error) {
	run, err := s.h.Store.GetRun(r.Context(), r.PathValue("id"))
	if err != nil {
		return "", nil, err
	}
	if run == nil {
		return "", nil, errNotFound
	}
	events, err := s.h.Store.Events(r.Context(), run.ID, 0)
	if err != nil {
		return "", nil, err
	}
	var views []eventView
	var network []netproxy.Entry
	last := 0
	for _, e := range events {
		last = e.Seq
		if e.Kind == "network" {
			var n netproxy.Entry
			if json.Unmarshal(e.Data, &n) == nil {
				network = append(network, n)
			}
			continue
		}
		if v, ok := view(e); ok {
			views = append(views, v)
		}
	}
	children, err := s.h.Store.Runs(r.Context(), store.RunFilter{Parent: run.ID})
	if err != nil {
		return "", nil, err
	}
	var parent *store.Run
	if run.Parent != "" {
		if parent, err = s.h.Store.GetRun(r.Context(), run.Parent); err != nil {
			return "", nil, err
		}
	}
	return "run", map[string]any{
		"Title": run.Agent + " " + run.ID, "Run": run, "Events": views, "Network": network, "Last": last,
		"Live": s.h.Running(run.ID), "Outputs": s.outputs(run.ID), "Children": children, "Parent": parent,
	}, nil
}

type outputFile struct {
	Path string
	Size int64
}

func (s *Server) outputs(runID string) []outputFile {
	var out []outputFile
	root := s.h.Outputs(runID)
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		out = append(out, outputFile{Path: filepath.ToSlash(rel), Size: info.Size()})
		return nil
	})
	return out
}

// runEvents streams a run's new transcript steps as server-sent events of rendered HTML, until the run ends.
func (s *Server) runEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	after, _ := strconv.Atoi(r.URL.Query().Get("after"))
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming is not supported", http.StatusInternalServerError)
		return
	}
	live, stop, running := s.h.Subscribe(id)
	defer stop()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	send := func(e store.Event) {
		if e.Seq <= after {
			return
		}
		after = e.Seq
		if e.Kind == "status" {
			var d map[string]string
			_ = json.Unmarshal(e.Data, &d)
			if d["status"] != store.Running {
				fmt.Fprintf(w, "event: end\ndata: %s\n\n", d["status"])
				flusher.Flush()
				return
			}
		}
		v, ok := view(e)
		if !ok {
			return
		}
		var buf bytes.Buffer
		if err := s.pages["events"].ExecuteTemplate(&buf, "event", v); err != nil {
			return
		}
		fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.Seq, strings.ReplaceAll(buf.String(), "\n", "\ndata: "))
		flusher.Flush()
	}
	stored, err := s.h.Store.Events(r.Context(), id, after)
	if err != nil {
		return
	}
	for _, e := range stored {
		send(e)
	}
	if !running {
		fmt.Fprint(w, "event: end\ndata: over\n\n")
		flusher.Flush()
		return
	}
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case e, ok := <-live:
			if !ok {
				fmt.Fprint(w, "event: end\ndata: over\n\n")
				flusher.Flush()
				return
			}
			send(e)
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) output(w http.ResponseWriter, r *http.Request) {
	root, err := os.OpenRoot(s.h.Outputs(r.PathValue("id")))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	f, err := root.Open(r.PathValue("path"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", filepath.Base(r.PathValue("path"))))
	w.Header().Set("Content-Security-Policy", "sandbox")
	if !strings.HasSuffix(info.Name(), ".html") {
		http.ServeContent(w, r, info.Name(), info.ModTime(), f)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.Copy(w, f)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	if !s.h.Cancel(r.PathValue("id")) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the run is not running"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type agentView struct {
	*config.Agent
	Exposure hub.Exposure
	Triggers []triggerView
	Servers  []string
}

type triggerView struct {
	config.Trigger
	ID    string
	State store.TriggerState
	Kind  string
}

func (s *Server) agentsPage(_ http.ResponseWriter, r *http.Request) (string, map[string]any, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	var out []agentView
	for _, name := range s.agentNames() {
		a := s.h.Config.Agents[name]
		v := agentView{Agent: a, Exposure: s.h.Assess(ctx, a)}
		for n := range a.Servers {
			v.Servers = append(v.Servers, n)
		}
		slices.Sort(v.Servers)
		for _, t := range a.Triggers {
			id := hub.TriggerID(a.Name, t)
			st, err := s.h.Store.Trigger(r.Context(), id)
			if err != nil {
				return "", nil, err
			}
			kind := "Every " + every(time.Duration(t.Every))
			switch {
			case t.Poll != nil:
				kind = fmt.Sprintf("Polls %s.%s every %s", t.Poll.Server, t.Poll.Tool, every(time.Duration(t.Every)))
			case t.Webhook:
				kind = "Webhook /hooks/" + a.Name + "/" + t.Name
			}
			v.Triggers = append(v.Triggers, triggerView{Trigger: t, ID: id, State: st, Kind: kind})
		}
		out = append(out, v)
	}
	return "agents", map[string]any{"Title": "Agents", "Agents": out}, nil
}

func (s *Server) startRun(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Input string `json:"input"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil || strings.TrimSpace(in.Input) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the task is empty"})
		return
	}
	run, err := s.h.Dispatch(r.Context(), hub.Request{Agent: r.PathValue("name"), Trigger: "manual " + s.token(r).Name, Input: in.Input})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func (s *Server) fire(w http.ResponseWriter, r *http.Request) {
	a := s.h.Config.Agents[r.PathValue("name")]
	if a == nil {
		http.NotFound(w, r)
		return
	}
	i := slices.IndexFunc(a.Triggers, func(t config.Trigger) bool { return t.Name == r.PathValue("trigger") })
	if i < 0 {
		http.NotFound(w, r)
		return
	}
	runs, err := s.h.Fire(r.Context(), a, a.Triggers[i])
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "runs": runs})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	run, err := s.h.Webhook(r.Context(), r.PathValue("agent"), r.PathValue("trigger"), body)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"run": run.ID})
}

type approvalView struct {
	approval.Request
	Pretty string
}

func (s *Server) approvalsPage(_ http.ResponseWriter, _ *http.Request) (string, map[string]any, error) {
	var out []approvalView
	for _, req := range s.h.Approvals.Pending("") {
		var b bytes.Buffer
		if json.Indent(&b, req.Arguments, "", "  ") != nil {
			b.Reset()
			b.Write(req.Arguments)
		}
		out = append(out, approvalView{Request: req, Pretty: b.String()})
	}
	return "approvals", map[string]any{"Title": "Approvals", "Requests": out}, nil
}

func (s *Server) approvalCount(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]int{"pending": len(s.h.Approvals.Pending(""))})
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Approve bool `json:"approve"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req, err := s.h.Approvals.Decide(r.PathValue("id"), in.Approve, s.token(r).Name)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, req)
}
