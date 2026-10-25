// Package migrate imports the Codex desktop app's automations into cad and
// pauses them in the app ("take over"), and reverses that with Restore.
package migrate

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	_ "modernc.org/sqlite"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
	"github.com/jasonxu/codex-automation-daemon/internal/runner"
	"github.com/jasonxu/codex-automation-daemon/internal/schedule"
)

type Options struct {
	DryRun  bool
	Force   bool // overwrite automations already imported into cad
	NoPause bool // copy only; leave the Codex app's automations untouched
}

type Item struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Status    string   `json:"status"`
	Action    string   `json:"action"`
	NextRunAt *int64   `json:"next_run_at,omitempty"`
	LastRunAt *int64   `json:"last_run_at,omitempty"`
	Runs      int      `json:"runs"`
	Notes     []string `json:"notes,omitempty"`
}

type Report struct {
	Items        []Item   `json:"items"`
	BackupDir    string   `json:"backup_dir,omitempty"`
	PausedCodex  []string `json:"paused_in_codex"`
	RunsImported int      `json:"runs_imported"`
	AppRunning   bool     `json:"app_running"`
	DryRun       bool     `json:"dry_run"`
}

// Manifest is persisted to ~/.cad/migration.json for Restore.
type Manifest struct {
	MigratedAt    int64    `json:"migrated_at"`
	BackupDir     string   `json:"backup_dir"`
	PausedInCodex []string `json:"paused_in_codex"`
	Imported      []string `json:"imported"`
}

type codexState struct {
	next, last *int64
}

type codexRun struct {
	threadID, automationID, status, title, cwd, inboxTitle, inboxSummary, archivedReason string
	readAt, createdAt, updatedAt                                                         *int64
}

var connectorRe = regexp.MustCompile(`app://connector_[A-Za-z0-9]+`)

func Migrate(d *db.DB, opts Options) (Report, error) {
	rep := Report{DryRun: opts.DryRun, AppRunning: runner.CodexAppRunning()}
	src := automation.Store{Dir: paths.CodexAutomations()}
	dst := automation.DefaultStore()

	list, loadErrs := src.List()
	for _, e := range loadErrs {
		rep.Items = append(rep.Items, Item{ID: e.ID, Action: "skip", Notes: []string{e.Err.Error()}})
	}
	states, runs, dbErr := readCodexDB(paths.CodexAppDB())
	if dbErr != nil {
		rep.Items = append(rep.Items, Item{ID: "(codex db)", Action: "warn", Notes: []string{dbErr.Error()}})
	}

	if !opts.DryRun {
		if err := paths.EnsureDirs(); err != nil {
			return rep, err
		}
		bk, err := backup(src.Dir, runs, states)
		if err != nil {
			return rep, fmt.Errorf("backup: %w", err)
		}
		rep.BackupDir = bk
		if _, err := os.Stat(paths.JitterSalt()); errors.Is(err, os.ErrNotExist) {
			if err := copyFile(filepath.Join(src.Dir, ".run-jitter-salt"), paths.JitterSalt()); err != nil && !errors.Is(err, os.ErrNotExist) {
				return rep, err
			}
		}
	}

	var imported []string
	for _, a := range list {
		it := Item{ID: a.ID, Name: a.Name, Kind: a.Kind, Status: a.Status, Action: "import"}
		st := states[a.ID]
		it.NextRunAt, it.LastRunAt = st.next, st.last
		for _, r := range runs {
			if r.automationID == a.ID {
				it.Runs++
			}
		}
		it.Notes = notes(a)
		if dst.Exists(a.ID) && !opts.Force {
			it.Action = "skip (already in cad; use --force)"
			rep.Items = append(rep.Items, it)
			continue
		}
		if !opts.DryRun {
			if err := copyDir(filepath.Join(src.Dir, a.ID), filepath.Join(dst.Dir, a.ID)); err != nil {
				return rep, fmt.Errorf("copy %s: %w", a.ID, err)
			}
			if err := d.PutState(db.State{ID: a.ID, NextRunAt: activeOnly(a, st.next), LastRunAt: st.last,
				RRule: schedule.Normalize(a.RRule), Status: a.Status}); err != nil {
				return rep, err
			}
			n, err := importRuns(d, a, runs)
			if err != nil {
				return rep, err
			}
			rep.RunsImported += n
		}
		imported = append(imported, a.ID)
		rep.Items = append(rep.Items, it)
	}

	if !opts.NoPause {
		for _, a := range list {
			if !a.Active() || !contains(imported, a.ID) {
				continue
			}
			rep.PausedCodex = append(rep.PausedCodex, a.ID)
			if opts.DryRun {
				continue
			}
			orig := *a
			orig.Status = automation.StatusPaused
			orig.UpdatedAt = automation.NowMs()
			if err := automation.WriteFile(filepath.Join(src.Dir, a.ID), &orig); err != nil {
				return rep, fmt.Errorf("pause %s in Codex: %w", a.ID, err)
			}
		}
	}
	if !opts.DryRun {
		m := loadManifest()
		m.MigratedAt = time.Now().UnixMilli()
		m.BackupDir = rep.BackupDir
		m.PausedInCodex = union(m.PausedInCodex, rep.PausedCodex)
		m.Imported = union(m.Imported, imported)
		if err := saveManifest(m); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func activeOnly(a *automation.Automation, next *int64) *int64 {
	if !a.Active() {
		return nil
	}
	return next
}

func notes(a *automation.Automation) []string {
	var n []string
	if m := connectorRe.FindAllString(a.Prompt, -1); len(m) > 0 {
		n = append(n, fmt.Sprintf("prompt references desktop connector(s) %v; confirm they work in the CLI", m))
	}
	if a.Model != "" && !runner.KnownModel(a.Model) {
		n = append(n, fmt.Sprintf("model %q not in models cache; runs fall back to the default model", a.Model))
	}
	if a.IsHeartbeat() && runner.FindRollout(a.TargetThreadID) == "" {
		n = append(n, "target thread rollout not found; heartbeat cannot resume it")
	}
	if a.ExecutionEnvironment == automation.EnvWorktree {
		n = append(n, "worktree execution uses `codex exec --worktree`")
	}
	if _, err := os.Stat(filepath.Join(paths.CodexAutomations(), a.ID, "memory.md")); err == nil {
		n = append(n, "memory.md copied")
	}
	return n
}

func importRuns(d *db.DB, a *automation.Automation, runs []codexRun) (int, error) {
	n := 0
	for _, r := range runs {
		if r.automationID != a.ID {
			continue
		}
		status := r.status
		if status == db.RunInProgress {
			status = db.RunPendingReview
		}
		started := int64(0)
		if r.createdAt != nil {
			started = *r.createdAt
		}
		err := d.InsertRun(db.Run{
			ID: r.threadID, AutomationID: a.ID, AutomationName: a.Name, Kind: a.Kind, Trigger: runner.TriggerScheduled,
			Status: status, ThreadID: r.threadID, Cwd: r.cwd, StartedAt: started, EndedAt: r.updatedAt,
			InboxTitle: r.inboxTitle, InboxSummary: r.inboxSummary, ReadAt: r.readAt, ArchivedReason: r.archivedReason,
			Imported: true,
		})
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func readCodexDB(path string) (map[string]codexState, []codexRun, error) {
	states := map[string]codexState{}
	if _, err := os.Stat(path); err != nil {
		return states, nil, fmt.Errorf("codex app database not found at %s; schedule state and history not imported", path)
	}
	s, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return states, nil, err
	}
	defer s.Close()
	rows, err := s.Query(`SELECT id, next_run_at, last_run_at FROM automations`)
	if err != nil {
		return states, nil, err
	}
	for rows.Next() {
		var id string
		var next, last sql.NullInt64
		if err := rows.Scan(&id, &next, &last); err != nil {
			rows.Close()
			return states, nil, err
		}
		states[id] = codexState{next: nptr(next), last: nptr(last)}
	}
	rows.Close()

	rows, err = s.Query(`SELECT thread_id, automation_id, status, COALESCE(thread_title,''), COALESCE(source_cwd,''),
COALESCE(inbox_title,''), COALESCE(inbox_summary,''), COALESCE(archived_reason,''), read_at, created_at, updated_at
FROM automation_runs WHERE thread_id NOT LIKE 'pending:%' ORDER BY created_at`)
	if err != nil {
		return states, nil, err
	}
	defer rows.Close()
	var runs []codexRun
	for rows.Next() {
		var r codexRun
		var read, created, updated sql.NullInt64
		if err := rows.Scan(&r.threadID, &r.automationID, &r.status, &r.title, &r.cwd, &r.inboxTitle, &r.inboxSummary,
			&r.archivedReason, &read, &created, &updated); err != nil {
			return states, nil, err
		}
		r.readAt, r.createdAt, r.updatedAt = nptr(read), nptr(created), nptr(updated)
		runs = append(runs, r)
	}
	return states, runs, rows.Err()
}

func backup(src string, runs []codexRun, states map[string]codexState) (string, error) {
	dir := filepath.Join(paths.Backups(), time.Now().Format("20060102-150405"))
	if err := copyDir(src, filepath.Join(dir, "codex-automations")); err != nil {
		return "", err
	}
	type runJSON struct {
		ThreadID, AutomationID, Status, InboxTitle, InboxSummary, ArchivedReason, Cwd string
		ReadAt, CreatedAt, UpdatedAt                                                  *int64
	}
	var rs []runJSON
	for _, r := range runs {
		rs = append(rs, runJSON{r.threadID, r.automationID, r.status, r.inboxTitle, r.inboxSummary, r.archivedReason, r.cwd, r.readAt, r.createdAt, r.updatedAt})
	}
	st := map[string]map[string]*int64{}
	for id, s := range states {
		st[id] = map[string]*int64{"next_run_at": s.next, "last_run_at": s.last}
	}
	for name, v := range map[string]any{"codex-automation-runs.json": rs, "codex-automation-state.json": st} {
		b, _ := json.MarshalIndent(v, "", "  ")
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// RestoreReport describes what Restore changed.
type RestoreReport struct {
	Reactivated []string `json:"reactivated_in_codex"`
	PausedInCad []string `json:"paused_in_cad"`
}

// Restore re-activates automations that Migrate paused in the Codex app,
// copies their memory back, and pauses them in cad.
func Restore(dryRun bool) (RestoreReport, error) {
	var rep RestoreReport
	m := loadManifest()
	if len(m.PausedInCodex) == 0 {
		return rep, fmt.Errorf("nothing to restore (no automations were paused in Codex by cad)")
	}
	codex := automation.Store{Dir: paths.CodexAutomations()}
	cad := automation.DefaultStore()
	for _, id := range m.PausedInCodex {
		a, err := codex.Get(id)
		if err != nil {
			return rep, err
		}
		rep.Reactivated = append(rep.Reactivated, id)
		if c, err := cad.Get(id); err == nil && c.Active() {
			rep.PausedInCad = append(rep.PausedInCad, id)
			if !dryRun {
				c.Status = automation.StatusPaused
				if err := cad.Save(c); err != nil {
					return rep, err
				}
			}
		}
		if dryRun {
			continue
		}
		if err := copyFile(automation.MemoryPath(id), filepath.Join(codex.Dir, id, "memory.md")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return rep, err
		}
		a.Status = automation.StatusActive
		a.UpdatedAt = automation.NowMs()
		if err := automation.WriteFile(filepath.Join(codex.Dir, id), a); err != nil {
			return rep, err
		}
	}
	if !dryRun {
		m.PausedInCodex = nil
		if err := saveManifest(m); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func loadManifest() Manifest {
	var m Manifest
	if b, err := os.ReadFile(paths.MigrationFile()); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func saveManifest(m Manifest) error {
	b, _ := json.MarshalIndent(m, "", "  ")
	return os.WriteFile(paths.MigrationFile(), b, 0o644)
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if e.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !e.Type().IsRegular() || e.Name() == ".DS_Store" {
			return nil
		}
		return copyFile(p, target)
	})
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, fi.ModTime(), fi.ModTime())
}

func nptr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func union(a, b []string) []string {
	m := map[string]bool{}
	for _, x := range append(append([]string{}, a...), b...) {
		m[x] = true
	}
	out := make([]string, 0, len(m))
	for x := range m {
		out = append(out, x)
	}
	sort.Strings(out)
	return out
}
