// Package db stores scheduler state and run history in ~/.cad/cad.db.
package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Run statuses. The first four match the Codex app's automation_runs.status.
const (
	RunInProgress    = "IN_PROGRESS"
	RunPendingReview = "PENDING_REVIEW"
	RunAccepted      = "ACCEPTED"
	RunArchived      = "ARCHIVED"
	RunFailed        = "FAILED"
)

const schema = `
CREATE TABLE IF NOT EXISTS automation_state (
  id TEXT PRIMARY KEY,
  next_run_at INTEGER,
  last_run_at INTEGER,
  rrule TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS runs (
  id TEXT PRIMARY KEY,
  automation_id TEXT NOT NULL,
  automation_name TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT 'cron',
  trigger TEXT NOT NULL DEFAULT 'scheduled',
  status TEXT NOT NULL,
  thread_id TEXT NOT NULL DEFAULT '',
  cwd TEXT NOT NULL DEFAULT '',
  run_dir TEXT NOT NULL DEFAULT '',
  pid INTEGER NOT NULL DEFAULT 0,
  started_at INTEGER NOT NULL,
  ended_at INTEGER,
  exit_code INTEGER,
  inbox_title TEXT NOT NULL DEFAULT '',
  inbox_summary TEXT NOT NULL DEFAULT '',
  decision TEXT NOT NULL DEFAULT '',
  read_at INTEGER,
  archived_reason TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  imported INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS runs_automation ON runs(automation_id, started_at DESC);
CREATE INDEX IF NOT EXISTS runs_status ON runs(status, started_at DESC);
`

type DB struct{ sql *sql.DB }

// Open opens (and migrates) the database at path.
func Open(path string) (*DB, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)"
	s, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	s.SetMaxOpenConns(1)
	if _, err := s.Exec(schema); err != nil {
		s.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return &DB{sql: s}, nil
}

func (d *DB) Close() error { return d.sql.Close() }

// State is the scheduler state for one automation.
type State struct {
	ID        string
	NextRunAt *int64
	LastRunAt *int64
	RRule     string
	Status    string
}

func (d *DB) GetState(id string) (State, bool, error) {
	var s State
	var next, last sql.NullInt64
	err := d.sql.QueryRow(`SELECT id, next_run_at, last_run_at, rrule, status FROM automation_state WHERE id=?`, id).
		Scan(&s.ID, &next, &last, &s.RRule, &s.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	s.NextRunAt, s.LastRunAt = ptr(next), ptr(last)
	return s, true, nil
}

func (d *DB) AllStates() (map[string]State, error) {
	rows, err := d.sql.Query(`SELECT id, next_run_at, last_run_at, rrule, status FROM automation_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]State{}
	for rows.Next() {
		var s State
		var next, last sql.NullInt64
		if err := rows.Scan(&s.ID, &next, &last, &s.RRule, &s.Status); err != nil {
			return nil, err
		}
		s.NextRunAt, s.LastRunAt = ptr(next), ptr(last)
		out[s.ID] = s
	}
	return out, rows.Err()
}

func (d *DB) PutState(s State) error {
	_, err := d.sql.Exec(`INSERT INTO automation_state (id, next_run_at, last_run_at, rrule, status) VALUES (?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET next_run_at=excluded.next_run_at, last_run_at=excluded.last_run_at, rrule=excluded.rrule, status=excluded.status`,
		s.ID, null(s.NextRunAt), null(s.LastRunAt), s.RRule, s.Status)
	return err
}

// SetNext updates only next_run_at (Codex zr).
func (d *DB) SetNext(id string, next *int64) error {
	_, err := d.sql.Exec(`UPDATE automation_state SET next_run_at=? WHERE id=?`, null(next), id)
	return err
}

// MarkFired sets last_run_at=now and next_run_at=next (Codex Ir).
func (d *DB) MarkFired(id string, now int64, next *int64) error {
	_, err := d.sql.Exec(`UPDATE automation_state SET last_run_at=?, next_run_at=? WHERE id=?`, now, null(next), id)
	return err
}

func (d *DB) DeleteState(id string) error {
	_, err := d.sql.Exec(`DELETE FROM automation_state WHERE id=?`, id)
	return err
}

// Run is one execution of an automation.
type Run struct {
	ID             string
	AutomationID   string
	AutomationName string
	Kind           string
	Trigger        string
	Status         string
	ThreadID       string
	Cwd            string
	RunDir         string
	PID            int
	StartedAt      int64
	EndedAt        *int64
	ExitCode       *int64
	InboxTitle     string
	InboxSummary   string
	Decision       string
	ReadAt         *int64
	ArchivedReason string
	Error          string
	Imported       bool
}

const runCols = `id, automation_id, automation_name, kind, trigger, status, thread_id, cwd, run_dir, pid, started_at, ended_at, exit_code,
inbox_title, inbox_summary, decision, read_at, archived_reason, error, imported`

func scanRun(sc interface{ Scan(...any) error }) (Run, error) {
	var r Run
	var ended, exit, read sql.NullInt64
	var imported int
	err := sc.Scan(&r.ID, &r.AutomationID, &r.AutomationName, &r.Kind, &r.Trigger, &r.Status, &r.ThreadID, &r.Cwd, &r.RunDir, &r.PID,
		&r.StartedAt, &ended, &exit, &r.InboxTitle, &r.InboxSummary, &r.Decision, &read, &r.ArchivedReason, &r.Error, &imported)
	r.EndedAt, r.ExitCode, r.ReadAt, r.Imported = ptr(ended), ptr(exit), ptr(read), imported != 0
	return r, err
}

func (d *DB) InsertRun(r Run) error {
	_, err := d.sql.Exec(`INSERT INTO runs (`+runCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO NOTHING`,
		r.ID, r.AutomationID, r.AutomationName, r.Kind, r.Trigger, r.Status, r.ThreadID, r.Cwd, r.RunDir, r.PID, r.StartedAt,
		null(r.EndedAt), null(r.ExitCode), r.InboxTitle, r.InboxSummary, r.Decision, null(r.ReadAt), r.ArchivedReason, r.Error, b2i(r.Imported))
	return err
}

// UpdateRun rewrites all mutable fields of r.
func (d *DB) UpdateRun(r Run) error {
	_, err := d.sql.Exec(`UPDATE runs SET status=?, thread_id=?, cwd=?, run_dir=?, pid=?, ended_at=?, exit_code=?, inbox_title=?, inbox_summary=?,
decision=?, read_at=?, archived_reason=?, error=? WHERE id=?`,
		r.Status, r.ThreadID, r.Cwd, r.RunDir, r.PID, null(r.EndedAt), null(r.ExitCode), r.InboxTitle, r.InboxSummary,
		r.Decision, null(r.ReadAt), r.ArchivedReason, r.Error, r.ID)
	return err
}

func (d *DB) SetThreadID(runID, threadID string) error {
	_, err := d.sql.Exec(`UPDATE runs SET thread_id=? WHERE id=?`, threadID, runID)
	return err
}

// SetRunStatus moves a run to ACCEPTED/ARCHIVED/PENDING_REVIEW and marks it read.
func (d *DB) SetRunStatus(id, status, reason string) error {
	res, err := d.sql.Exec(`UPDATE runs SET status=?, archived_reason=?, read_at=COALESCE(read_at, ?) WHERE id=?`,
		status, reason, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("run %q not found", id)
	}
	return nil
}

func (d *DB) MarkRead(id string) error {
	_, err := d.sql.Exec(`UPDATE runs SET read_at=COALESCE(read_at, ?) WHERE id=?`, time.Now().UnixMilli(), id)
	return err
}

// FindRun resolves a run by id, unique id prefix, or thread id.
func (d *DB) FindRun(ref string) (Run, error) {
	rows, err := d.sql.Query(`SELECT `+runCols+` FROM runs WHERE id=? OR thread_id=? OR id LIKE ? ORDER BY started_at DESC LIMIT 2`,
		ref, ref, strings.ReplaceAll(ref, "%", "")+"%")
	if err != nil {
		return Run{}, err
	}
	defer rows.Close()
	var found []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return Run{}, err
		}
		if r.ID == ref || r.ThreadID == ref {
			return r, nil
		}
		found = append(found, r)
	}
	switch len(found) {
	case 0:
		return Run{}, fmt.Errorf("run %q not found", ref)
	case 1:
		return found[0], nil
	}
	return Run{}, fmt.Errorf("run prefix %q is ambiguous", ref)
}

type RunFilter struct {
	AutomationID string
	Statuses     []string
	Limit        int
}

func (d *DB) ListRuns(f RunFilter) ([]Run, error) {
	q := `SELECT ` + runCols + ` FROM runs WHERE 1=1`
	var args []any
	if f.AutomationID != "" {
		q += ` AND automation_id=?`
		args = append(args, f.AutomationID)
	}
	if len(f.Statuses) > 0 {
		q += ` AND status IN (` + strings.TrimSuffix(strings.Repeat("?,", len(f.Statuses)), ",") + `)`
		for _, s := range f.Statuses {
			args = append(args, s)
		}
	}
	q += ` ORDER BY started_at DESC`
	if f.Limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, f.Limit)
	}
	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LastRun returns the newest run for an automation.
func (d *DB) LastRun(automationID string) (Run, bool, error) {
	rs, err := d.ListRuns(RunFilter{AutomationID: automationID, Limit: 1})
	if err != nil || len(rs) == 0 {
		return Run{}, false, err
	}
	return rs[0], true, nil
}

// SettleInterrupted moves runs left IN_PROGRESS by a previous daemon to
// PENDING_REVIEW, as the Codex app does on startup.
func (d *DB) SettleInterrupted() (int64, error) {
	res, err := d.sql.Exec(`UPDATE runs SET status=?, error=CASE WHEN error='' THEN 'interrupted' ELSE error END,
ended_at=COALESCE(ended_at, ?) WHERE status=?`, RunPendingReview, time.Now().UnixMilli(), RunInProgress)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OldRunDirs returns run dirs beyond the newest keep runs of an automation.
func (d *DB) OldRunDirs(automationID string, keep int) ([]string, error) {
	rows, err := d.sql.Query(`SELECT run_dir FROM runs WHERE automation_id=? AND run_dir<>'' AND status<>? ORDER BY started_at DESC LIMIT -1 OFFSET ?`,
		automationID, RunInProgress, keep)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (d *DB) ClearRunDir(dir string) error {
	_, err := d.sql.Exec(`UPDATE runs SET run_dir='' WHERE run_dir=?`, dir)
	return err
}

func ptr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

func null(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// I64 is a helper for building optional int64 values.
func I64(v int64) *int64 { return &v }
