package mcp

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
)

func rpc(t *testing.T, lines ...string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := Serve(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var res []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		res = append(res, m)
	}
	return res
}

func text(m map[string]any) string {
	r := m["result"].(map[string]any)
	return r["content"].([]any)[0].(map[string]any)["text"].(string)
}

func TestAutomationUpdateTool(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CAD_HOME", filepath.Join(tmp, "cad"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex"))
	_ = paths.EnsureDirs()

	res := rpc(t,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"automation_update","arguments":{"mode":"create","name":"Watch deploy","prompt":"Check deploy","rrule":"FREQ=MINUTELY;INTERVAL=5","targetThreadId":"01abc"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"automation_update","arguments":{"mode":"create","name":"Bad","prompt":"x","rrule":"DTSTART:20260101T000000\nRRULE:FREQ=DAILY"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"automation_update","arguments":{"mode":"create","name":"Dup","prompt":"x","rrule":"FREQ=MINUTELY;INTERVAL=5","targetThreadId":"01abc"}}}`,
	)
	if len(res) != 5 {
		t.Fatalf("want 5 responses, got %d", len(res))
	}
	if !strings.Contains(string(mustJSON(res[1])), "automation_update") {
		t.Fatal("tools/list missing automation_update")
	}
	if !strings.Contains(text(res[2]), "Created automation watch-deploy (heartbeat, ACTIVE)") {
		t.Fatalf("create: %s", text(res[2]))
	}
	if !strings.Contains(text(res[3]), "DTSTART") {
		t.Fatalf("DTSTART should be rejected: %s", text(res[3]))
	}
	if !strings.Contains(text(res[4]), "already has an active heartbeat") {
		t.Fatalf("duplicate heartbeat should be rejected: %s", text(res[4]))
	}

	// Inside a run, delete with no id targets the current automation.
	t.Setenv("CAD_AUTOMATION_ID", "watch-deploy")
	res = rpc(t, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"automation_update","arguments":{"mode":"delete"}}}`)
	if !strings.Contains(text(res[0]), "Deleted automation watch-deploy") || automation.DefaultStore().Exists("watch-deploy") {
		t.Fatalf("delete: %s", text(res[0]))
	}
}

func TestSetThreadArchived(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CAD_HOME", filepath.Join(tmp, "cad"))
	_ = paths.EnsureDirs()
	d, _ := db.Open(paths.DB())
	_ = d.InsertRun(db.Run{ID: "run-1", AutomationID: "a", Status: db.RunInProgress, StartedAt: 1})
	d.Close()
	t.Setenv("CAD_RUN_ID", "run-1")
	res := rpc(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"set_thread_archived","arguments":{}}}`)
	if text(res[0]) != "This run is archived." {
		t.Fatal(text(res[0]))
	}
	d, _ = db.Open(paths.DB())
	defer d.Close()
	r, _ := d.FindRun("run-1")
	if r.Status != db.RunArchived || r.ArchivedReason != "auto" {
		t.Fatalf("%+v", r)
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
