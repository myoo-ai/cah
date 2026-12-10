// Package store keeps the hub's runs, their transcripts and the state of the triggers in SQLite.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

const (
	Queued   = "queued"
	Running  = "running"
	Done     = "done"
	Failed   = "failed"
	Canceled = "canceled"
	// Refused runs never started, for example because the agent's tools add up to the lethal trifecta.
	Refused = "refused"
)

// Run is one dispatch of an agent.
type Run struct {
	ID        string          `json:"id"`
	Agent     string          `json:"agent"`
	Parent    string          `json:"parent,omitempty"`
	Trigger   string          `json:"trigger"`
	Input     string          `json:"input"`
	Item      json.RawMessage `json:"item,omitempty"`
	Status    string          `json:"status"`
	Summary   string          `json:"summary,omitempty"`
	Error     string          `json:"error,omitempty"`
	Created   time.Time       `json:"created"`
	Started   time.Time       `json:"started,omitzero"`
	Finished  time.Time       `json:"finished,omitzero"`
	Turns     int             `json:"turns"`
	TokensIn  int             `json:"tokens_in"`
	TokensOut int             `json:"tokens_out"`
}

// Event is one step of a run's transcript.
type Event struct {
	Run  string          `json:"run"`
	Seq  int             `json:"seq"`
	Time time.Time       `json:"time"`
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data"`
}

// Store is the hub's database.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS runs (
	id TEXT PRIMARY KEY,
	agent TEXT NOT NULL,
	parent TEXT NOT NULL DEFAULT '',
	trigger TEXT NOT NULL,
	input TEXT NOT NULL,
	item TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	summary TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	created INTEGER NOT NULL,
	started INTEGER NOT NULL DEFAULT 0,
	finished INTEGER NOT NULL DEFAULT 0,
	turns INTEGER NOT NULL DEFAULT 0,
	tokens_in INTEGER NOT NULL DEFAULT 0,
	tokens_out INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS runs_agent ON runs(agent, created);
CREATE INDEX IF NOT EXISTS runs_created ON runs(created);
CREATE TABLE IF NOT EXISTS events (
	run TEXT NOT NULL,
	seq INTEGER NOT NULL,
	at INTEGER NOT NULL,
	kind TEXT NOT NULL,
	data TEXT NOT NULL,
	PRIMARY KEY (run, seq)
);
CREATE TABLE IF NOT EXISTS seen (
	trigger TEXT NOT NULL,
	key TEXT NOT NULL,
	at INTEGER NOT NULL,
	PRIMARY KEY (trigger, key)
);
CREATE TABLE IF NOT EXISTS mcp_audit (
	id INTEGER PRIMARY KEY,
	at INTEGER NOT NULL,
	server TEXT NOT NULL,
	kind TEXT NOT NULL,
	subject TEXT NOT NULL,
	name TEXT NOT NULL,
	token TEXT NOT NULL,
	remote TEXT NOT NULL,
	target TEXT NOT NULL,
	arguments TEXT NOT NULL,
	outcome TEXT NOT NULL,
	error TEXT NOT NULL,
	result TEXT NOT NULL,
	duration_ms INTEGER NOT NULL,
	approval TEXT NOT NULL,
	by_name TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS mcp_audit_at ON mcp_audit(at);
CREATE TABLE IF NOT EXISTS triggers (
	id TEXT PRIMARY KEY,
	primed INTEGER NOT NULL DEFAULT 0,
	last INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT ''
);
`

// Open opens or creates the database at path.
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return nil, errors.Join(fmt.Errorf("create schema: %w", err), db.Close())
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// DB is the database, for the audit log of the hub's MCP endpoint.
func (s *Store) DB() *sql.DB { return s.db }

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v)
}

// CreateRun stores a new run.
func (s *Store) CreateRun(ctx context.Context, r *Run) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO runs (id, agent, parent, trigger, input, item, status, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Agent, r.Parent, r.Trigger, r.Input, string(r.Item), r.Status, ms(r.Created))
	return err
}

// UpdateRun stores how r went.
func (s *Store) UpdateRun(ctx context.Context, r *Run) error {
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE runs SET status = ?, summary = ?, error = ?, started = ?, finished = ?, turns = ?,
		tokens_in = ?, tokens_out = ? WHERE id = ?`, r.Status, r.Summary, r.Error, ms(r.Started), ms(r.Finished), r.Turns, r.TokensIn, r.TokensOut, r.ID)
	return err
}

const runColumns = `id, agent, parent, trigger, input, item, status, summary, error, created, started, finished, turns, tokens_in, tokens_out`

func scanRun(sc interface{ Scan(...any) error }) (*Run, error) {
	var r Run
	var item string
	var created, started, finished int64
	if err := sc.Scan(&r.ID, &r.Agent, &r.Parent, &r.Trigger, &r.Input, &item, &r.Status, &r.Summary, &r.Error,
		&created, &started, &finished, &r.Turns, &r.TokensIn, &r.TokensOut); err != nil {
		return nil, err
	}
	if item != "" {
		r.Item = json.RawMessage(item)
	}
	r.Created, r.Started, r.Finished = fromMS(created), fromMS(started), fromMS(finished)
	return &r, nil
}

// GetRun returns a run, or nil if there is none with the id.
func (s *Store) GetRun(ctx context.Context, id string) (*Run, error) {
	r, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM runs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// RunFilter selects runs. Empty fields match all.
type RunFilter struct {
	Agent  string
	Parent string
	Status string
	Before time.Time
	Limit  int
}

// Runs lists runs, newest first.
func (s *Store) Runs(ctx context.Context, f RunFilter) ([]*Run, error) {
	q := `SELECT ` + runColumns + ` FROM runs WHERE 1 = 1`
	var args []any
	for _, c := range []struct{ col, v string }{{"agent", f.Agent}, {"parent", f.Parent}, {"status", f.Status}} {
		if c.v != "" {
			q += " AND " + c.col + " = ?"
			args = append(args, c.v)
		}
	}
	if !f.Before.IsZero() {
		q += " AND created < ?"
		args = append(args, ms(f.Before))
	}
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q += " ORDER BY created DESC, id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FailUnfinished marks the runs a previous hub process left queued or running as failed.
func (s *Store) FailUnfinished(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET status = ?, error = 'the hub stopped during the run', finished = ? WHERE status IN (?, ?)`,
		Failed, ms(time.Now()), Queued, Running)
	return err
}

// AddEvent appends an event to a run's transcript.
func (s *Store) AddEvent(ctx context.Context, e *Event) error {
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), `INSERT INTO events (run, seq, at, kind, data) VALUES (?, ?, ?, ?, ?)`,
		e.Run, e.Seq, ms(e.Time), e.Kind, string(e.Data))
	return err
}

// Events returns a run's transcript from seq after on.
func (s *Store) Events(ctx context.Context, run string, after int) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT run, seq, at, kind, data FROM events WHERE run = ? AND seq > ? ORDER BY seq`, run, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at int64
		var data string
		if err := rows.Scan(&e.Run, &e.Seq, &at, &e.Kind, &data); err != nil {
			return nil, err
		}
		e.Time, e.Data = fromMS(at), json.RawMessage(data)
		out = append(out, e)
	}
	return out, rows.Err()
}

// TriggerState is what the hub remembers about a trigger.
type TriggerState struct {
	ID     string    `json:"id"`
	Primed bool      `json:"primed"`
	Last   time.Time `json:"last,omitzero"`
	Error  string    `json:"error,omitempty"`
}

// Trigger returns the state of a trigger, the zero state if it never ran.
func (s *Store) Trigger(ctx context.Context, id string) (TriggerState, error) {
	st := TriggerState{ID: id}
	var primed int
	var last int64
	err := s.db.QueryRowContext(ctx, `SELECT primed, last, error FROM triggers WHERE id = ?`, id).Scan(&primed, &last, &st.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	st.Primed, st.Last = primed == 1, fromMS(last)
	return st, err
}

// SaveTrigger stores the state of a trigger.
func (s *Store) SaveTrigger(ctx context.Context, st TriggerState) error {
	primed := 0
	if st.Primed {
		primed = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO triggers (id, primed, last, error) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET primed = excluded.primed, last = excluded.last, error = excluded.error`, st.ID, primed, ms(st.Last), st.Error)
	return err
}

// See records a poll item's key and reports whether it is new.
func (s *Store) See(ctx context.Context, trigger, key string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO seen (trigger, key, at) VALUES (?, ?, ?)`, trigger, key, ms(time.Now()))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Forget removes a poll item's key, so the next poll sees it as new.
func (s *Store) Forget(ctx context.Context, trigger, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM seen WHERE trigger = ? AND key = ?`, trigger, key)
	return err
}

// Prune deletes finished runs created before before, with their transcripts, and the MCP audit log of that time. It
// returns the ids of the deleted runs.
// Seen keys of polls stay, so an old item still in a poll's result doesn't start a run again.
func (s *Store) Prune(ctx context.Context, before time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM runs WHERE created < ? AND status NOT IN (?, ?)`, ms(before), Queued, Running)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM mcp_audit WHERE at < ?`, ms(before)); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM events WHERE run = ?`, id); err != nil {
			return nil, err
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM runs WHERE id = ?`, id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}
