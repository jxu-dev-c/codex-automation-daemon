package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
)

func TestParseInboxItem(t *testing.T) {
	text := "Did things.\n\n::inbox-item{title=\"Five new job matches delivered\" summary=\"Mercury leads at 91; Indeed needs sign-in\"}\n"
	it, ok := ParseInboxItem(text)
	if !ok || it.Title != "Five new job matches delivered" || it.Summary != "Mercury leads at 91; Indeed needs sign-in" {
		t.Fatalf("got %+v %v", it, ok)
	}
	// Commas between attributes are invalid per the template but should still parse.
	it, ok = ParseInboxItem(`::inbox-item{title="A",summary="B \"quoted\""}`)
	if !ok || it.Title != "A" || it.Summary != `B "quoted"` {
		t.Fatalf("got %+v", it)
	}
	if _, ok := ParseInboxItem("no directive here"); ok {
		t.Fatal("unexpected directive")
	}
	if !HasArchiveDirective("nothing new\n::archive-thread\n") || HasArchiveDirective("mention ::archive-thread inline") {
		t.Fatal("archive directive detection")
	}
}

func TestParseHeartbeat(t *testing.T) {
	d, m := ParseHeartbeat("All green!\n<heartbeat>\n  <automation_id>x</automation_id>\n  <decision>NOTIFY</decision>\n  <message>CI is green on all 5 PRs.</message>\n</heartbeat>")
	if d != Notify || m != "CI is green on all 5 PRs." {
		t.Fatalf("got %s %q", d, m)
	}
	if d, _ := ParseHeartbeat(""); d != DontNotify {
		t.Fatal("empty reply must be DONT_NOTIFY")
	}
	if d, _ := ParseHeartbeat("<heartbeat><decision>maybe</decision></heartbeat>"); d != DontNotify {
		t.Fatal("unknown decision must be DONT_NOTIFY")
	}
}

func TestCronMessageMatchesCodex(t *testing.T) {
	a := &automation.Automation{ID: "daily-brief", Name: "Daily brief", Prompt: "Use these skills: "}
	last := int64(1792796416700)
	got := CronMessage(a, "$CODEX_HOME/automations/daily-brief/memory.md", &last)
	want := "Automation: Daily brief\nAutomation ID: daily-brief\nAutomation memory: $CODEX_HOME/automations/daily-brief/memory.md\nLast run: 2026-10-23T23:00:16.700Z (1792796416700)\n\nUse these skills: "
	if got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
	if !strings.Contains(CronMessage(a, "m", nil), "Last run: never") {
		t.Fatal("never")
	}
}

func TestDeveloperInstructions(t *testing.T) {
	s := CronDeveloperInstructions("/x/automations", &ProjectlessDir{Cwd: "/c", Outputs: "/c/outputs"})
	for _, want := range []string{"Response MUST end with a remark-directive block.", "/x/automations/<automation_id>/memory.md", "### Projectless Chat", "automation_update"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(s, "$CODEX_HOME/automations/<automation_id>") {
		t.Error("memory path not rewritten")
	}
	if !strings.Contains(HeartbeatDeveloperInstructions(), "## Heartbeats") {
		t.Error("heartbeat instructions")
	}
	msg := HeartbeatMessage(&automation.Automation{ID: "w", Prompt: "check"}, time.Date(2026, 10, 25, 16, 0, 0, 0, time.UTC))
	if msg != "<heartbeat>\n  <automation_id>w</automation_id>\n  <current_time_iso>2026-10-25T16:00:00.000Z</current_time_iso>\n  <instructions>\ncheck\n  </instructions>\n</heartbeat>" {
		t.Errorf("heartbeat message %q", msg)
	}
}

func TestProjectlessDir(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, time.Local)
	p1, err := NewProjectlessDir(root, "Use [$match-canada-jobs](/Users/jasonxu/x) to scan", now)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(p1.Cwd) != "use-match-canada-jobs-users-jasonxu" {
		t.Errorf("slug %s", p1.Cwd)
	}
	p2, _ := NewProjectlessDir(root, "Use [$match-canada-jobs](/Users/jasonxu/x) to scan", now)
	if filepath.Base(p2.Cwd) != "use-match-canada-jobs-users-jasonxu-2" {
		t.Errorf("suffix %s", p2.Cwd)
	}
	if _, err := os.Stat(filepath.Join(p1.Cwd, "work")); err != nil {
		t.Error("work dir")
	}
	if p1.Outputs != filepath.Join(p1.Cwd, "outputs") {
		t.Error("outputs dir")
	}
}
