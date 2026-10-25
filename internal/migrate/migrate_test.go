package migrate

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
)

const activeTOML = `version = 1
id = "daily-brief"
kind = "cron"
name = "Daily brief"
prompt = "Brief me"
status = "ACTIVE"
rrule = "RRULE:FREQ=WEEKLY;BYHOUR=20;BYMINUTE=0;BYDAY=SU,MO,TU,WE,TH,FR,SA"
execution_environment = "local"
target = { type = "projectless" }
cwds = ["~"]
created_at = 1787870367368
updated_at = 1790823773802
`

const pausedTOML = `version = 1
id = "watch-ci"
kind = "heartbeat"
name = "Watch CI"
prompt = "Check CI"
status = "PAUSED"
rrule = "FREQ=MINUTELY;INTERVAL=10"
target_thread_id = "01thread"
created_at = 1
updated_at = 2
`

func writeFixture(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("CAD_HOME", filepath.Join(tmp, "cad"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex"))
	for id, body := range map[string]string{"daily-brief": activeTOML, "watch-ci": pausedTOML} {
		dir := filepath.Join(paths.CodexAutomations(), id)
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "automation.toml"), []byte(body), 0o644)
	}
	_ = os.WriteFile(filepath.Join(paths.CodexAutomations(), "daily-brief", "memory.md"), []byte("last run notes"), 0o644)
	_ = os.WriteFile(filepath.Join(paths.CodexAutomations(), ".run-jitter-salt"), []byte("salt-123\n"), 0o644)

	_ = os.MkdirAll(filepath.Join(paths.CodexHome(), "sqlite"), 0o755)
	s, err := sql.Open("sqlite", filepath.Join(paths.CodexHome(), "sqlite", "codex-dev.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, q := range []string{
		`CREATE TABLE automations (id TEXT PRIMARY KEY, next_run_at INTEGER, last_run_at INTEGER)`,
		`CREATE TABLE automation_runs (thread_id TEXT PRIMARY KEY, automation_id TEXT, status TEXT, read_at INTEGER, thread_title TEXT,
		  source_cwd TEXT, inbox_title TEXT, inbox_summary TEXT, created_at INTEGER, updated_at INTEGER, archived_user_message TEXT,
		  archived_assistant_message TEXT, archived_reason TEXT)`,
		`INSERT INTO automations VALUES ('daily-brief', 1792969237000, 1792898037402), ('watch-ci', NULL, 5)`,
		`INSERT INTO automation_runs VALUES ('01run-a','daily-brief','PENDING_REVIEW',NULL,'Daily brief','/x','Brief sent','3 items',100,200,NULL,NULL,NULL),
		  ('pending:abc','daily-brief','IN_PROGRESS',NULL,'',NULL,NULL,NULL,300,300,NULL,NULL,NULL)`,
	} {
		if _, err := s.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return tmp
}

func TestMigrateAndRestore(t *testing.T) {
	writeFixture(t)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// Dry run changes nothing.
	rep, err := Migrate(d, Options{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.PausedCodex) != 1 || automation.DefaultStore().Exists("daily-brief") {
		t.Fatalf("dry run: %+v", rep)
	}

	rep, err = Migrate(d, Options{})
	if err != nil {
		t.Fatal(err)
	}
	cad := automation.DefaultStore()
	got, err := os.ReadFile(filepath.Join(cad.Dir, "daily-brief", "automation.toml"))
	if err != nil || string(got) != activeTOML {
		t.Fatalf("cad copy must be byte-identical:\n%s", got)
	}
	if b, _ := os.ReadFile(automation.MemoryPath("daily-brief")); string(b) != "last run notes" {
		t.Fatal("memory not copied")
	}
	if b, _ := os.ReadFile(paths.JitterSalt()); strings.TrimSpace(string(b)) != "salt-123" {
		t.Fatal("salt not copied")
	}
	st, _, _ := d.GetState("daily-brief")
	if st.NextRunAt == nil || *st.NextRunAt != 1792969237000 || *st.LastRunAt != 1792898037402 {
		t.Fatalf("state not imported: %+v", st)
	}
	if st, _, _ := d.GetState("watch-ci"); st.NextRunAt != nil {
		t.Fatal("paused automation must have no next run")
	}
	runs, _ := d.ListRuns(db.RunFilter{})
	if len(runs) != 1 || runs[0].InboxTitle != "Brief sent" || !runs[0].Imported {
		t.Fatalf("runs: %+v", runs)
	}
	orig, _ := automation.Store{Dir: paths.CodexAutomations()}.Get("daily-brief")
	if orig.Status != automation.StatusPaused {
		t.Fatal("original not paused in Codex")
	}
	if rep.BackupDir == "" {
		t.Fatal("no backup")
	}
	if _, err := os.Stat(filepath.Join(rep.BackupDir, "codex-automations", "daily-brief", "automation.toml")); err != nil {
		t.Fatal("backup missing file")
	}

	// Second migrate skips existing.
	rep, _ = Migrate(d, Options{})
	for _, it := range rep.Items {
		if it.ID == "daily-brief" && !strings.HasPrefix(it.Action, "skip") {
			t.Fatalf("expected skip, got %s", it.Action)
		}
	}

	// Restore hands it back.
	_ = os.WriteFile(automation.MemoryPath("daily-brief"), []byte("newer notes"), 0o644)
	rr, err := Restore(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rr.Reactivated) != 1 || len(rr.PausedInCad) != 1 {
		t.Fatalf("restore: %+v", rr)
	}
	orig, _ = automation.Store{Dir: paths.CodexAutomations()}.Get("daily-brief")
	mine, _ := cad.Get("daily-brief")
	if orig.Status != automation.StatusActive || mine.Status != automation.StatusPaused {
		t.Fatal("restore statuses wrong")
	}
	if b, _ := os.ReadFile(filepath.Join(paths.CodexAutomations(), "daily-brief", "memory.md")); string(b) != "newer notes" {
		t.Fatal("memory not copied back")
	}
}
