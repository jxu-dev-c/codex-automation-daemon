package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/config"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/ops"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
	"github.com/jasonxu/codex-automation-daemon/internal/runner"
)

const fakeCodex = `#!/bin/sh
printf '%s\n' "$@" > "$FAKE_DIR/args"
cat > "$FAKE_DIR/stdin"
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; fi
  shift
done
echo '{"type":"thread.started","thread_id":"01fake-thread"}'
echo '{"type":"turn.started"}'
echo '{"type":"item.completed","item":{"id":"i","type":"agent_message","text":"done"}}'
printf 'Checked everything.\n\n::inbox-item{title="Fake run ok" summary="It ran end to end"}\n' > "$out"
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`

func setup(t *testing.T) (*Daemon, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("CAD_HOME", filepath.Join(tmp, "cad"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex"))
	t.Setenv("FAKE_DIR", tmp)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	codex := filepath.Join(tmp, "codex-bin")
	if err := os.WriteFile(codex, []byte(fakeCodex), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.CodexPath = codex
	cfg.ProjectlessRoot = filepath.Join(tmp, "projects")
	cfg.Notify, cfg.Caffeinate = false, false
	d, err := db.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := &runner.Runner{Cfg: cfg, DB: d, CadPath: "/opt/cad/bin/cad", Log: log}
	dm := New(cfg, automation.DefaultStore(), d, r, log)
	dm.runCtx, dm.cancelAll = context.WithCancel(context.Background())
	t.Cleanup(dm.cancelAll)
	return dm, tmp
}

func TestCronEndToEnd(t *testing.T) {
	dm, tmp := setup(t)
	a, err := ops.Create(dm.Store, ops.Spec{
		Name: ops.Ptr("Fake brief"), Prompt: ops.Ptr("Summarize my day"),
		RRule: ops.Ptr("RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO"), Model: ops.Ptr("gpt-x"), ReasoningEffort: ops.Ptr("high"),
	})
	if err != nil {
		t.Fatal(err)
	}
	dm.sync(true)
	st, _, _ := dm.DB.GetState(a.ID)
	if st.NextRunAt == nil || *st.NextRunAt <= time.Now().UnixMilli() {
		t.Fatalf("next run should be in the future: %v", st.NextRunAt)
	}
	// Pretend several slots were missed while the Mac slept: one catch-up run.
	past := time.Now().Add(-72 * time.Hour).UnixMilli()
	_ = dm.DB.SetNext(a.ID, &past)
	dm.tick(false)
	dm.tick(false) // second tick must not launch again
	dm.wg.Wait()

	runs, _ := dm.DB.ListRuns(db.RunFilter{AutomationID: a.ID})
	if len(runs) != 1 {
		t.Fatalf("want exactly 1 catch-up run, got %d", len(runs))
	}
	r := runs[0]
	if r.Status != db.RunPendingReview || r.InboxTitle != "Fake run ok" || r.ThreadID != "01fake-thread" {
		t.Fatalf("unexpected run: %+v", r)
	}
	st, _, _ = dm.DB.GetState(a.ID)
	if st.LastRunAt == nil || st.NextRunAt == nil || *st.NextRunAt <= time.Now().UnixMilli() {
		t.Fatalf("state not advanced: %+v", st)
	}

	args, _ := os.ReadFile(filepath.Join(tmp, "args"))
	for _, want := range []string{"exec", "--thread-source\nautomation", "--dangerously-bypass-approvals-and-sandbox", "-m\ngpt-x", `model_reasoning_effort="high"`, "developer_instructions=", `mcp_servers.cad.command="/opt/cad/bin/cad"`} {
		if !strings.Contains(string(args), want) {
			t.Errorf("codex args missing %q:\n%s", want, args)
		}
	}
	stdin, _ := os.ReadFile(filepath.Join(tmp, "stdin"))
	if !strings.HasPrefix(string(stdin), "Automation: Fake brief\nAutomation ID: fake-brief\nAutomation memory: ") ||
		!strings.Contains(string(stdin), "Last run: never") || !strings.HasSuffix(string(stdin), "Summarize my day") {
		t.Errorf("unexpected message:\n%s", stdin)
	}
	if _, err := os.Stat(filepath.Join(r.RunDir, "events.jsonl")); err != nil {
		t.Error("events.jsonl missing")
	}
}

func TestMinGapAndPaused(t *testing.T) {
	dm, _ := setup(t)
	a, err := ops.Create(dm.Store, ops.Spec{Name: ops.Ptr("Gap"), Prompt: ops.Ptr("p"), RRule: ops.Ptr("RRULE:FREQ=HOURLY;INTERVAL=1")})
	if err != nil {
		t.Fatal(err)
	}
	dm.sync(true)
	now := time.Now().UnixMilli()
	_ = dm.DB.PutState(db.State{ID: a.ID, NextRunAt: db.I64(now - 1000), LastRunAt: db.I64(now - 10_000), RRule: a.RRule, Status: a.Status})
	dm.tick(false)
	dm.wg.Wait()
	if runs, _ := dm.DB.ListRuns(db.RunFilter{AutomationID: a.ID}); len(runs) != 0 {
		t.Fatal("ran within the 60 s minimum gap")
	}
	st, _, _ := dm.DB.GetState(a.ID)
	if *st.NextRunAt != now-10_000+MinGap.Milliseconds() {
		t.Fatalf("next should be pushed to last+60s, got %d", *st.NextRunAt)
	}

	if _, err := ops.SetStatus(dm.Store, a.ID, automation.StatusPaused); err != nil {
		t.Fatal(err)
	}
	dm.sync(true)
	st, _, _ = dm.DB.GetState(a.ID)
	if st.NextRunAt != nil {
		t.Fatal("paused automation must have no next run")
	}
}

func TestHeartbeatMissingThreadIsDeferred(t *testing.T) {
	dm, _ := setup(t)
	a, err := ops.Create(dm.Store, ops.Spec{Name: ops.Ptr("HB"), Prompt: ops.Ptr("check"), RRule: ops.Ptr("FREQ=MINUTELY;INTERVAL=5"),
		TargetThreadID: ops.Ptr("01missing")})
	if err != nil {
		t.Fatal(err)
	}
	dm.sync(true)
	now := time.Now().UnixMilli()
	_ = dm.DB.SetNext(a.ID, db.I64(now-1))
	dm.tick(false)
	dm.wg.Wait()
	st, _, _ := dm.DB.GetState(a.ID)
	if st.NextRunAt == nil || *st.NextRunAt < now+50_000 || *st.NextRunAt > now+70_000 {
		t.Fatalf("blocked heartbeat should retry in ~60s: %v", st.NextRunAt)
	}
	if runs, _ := dm.DB.ListRuns(db.RunFilter{AutomationID: a.ID}); len(runs) != 0 {
		t.Fatal("heartbeat ran without a thread")
	}
}
