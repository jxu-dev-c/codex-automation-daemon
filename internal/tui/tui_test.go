package tui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/table"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/ops"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
)

func TestViews(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CAD_HOME", filepath.Join(tmp, "cad"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex"))
	_ = paths.EnsureDirs()
	d, err := db.Open(paths.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	store := automation.DefaultStore()
	a, err := ops.Create(store, ops.Spec{Name: ops.Ptr("Daily brief"), Prompt: ops.Ptr("Brief me"), RRule: ops.Ptr("RRULE:FREQ=WEEKLY;BYHOUR=20;BYMINUTE=0;BYDAY=SU,MO,TU,WE,TH,FR,SA")})
	if err != nil {
		t.Fatal(err)
	}
	_ = d.InsertRun(db.Run{ID: "r1", AutomationID: a.ID, AutomationName: a.Name, Status: db.RunPendingReview, StartedAt: time.Now().Add(-time.Hour).UnixMilli(),
		InboxTitle: "Brief sent to phone", InboxSummary: "Two PRs need review"})

	m := &model{db: d, store: store, salt: "s"}
	for i := range m.tables {
		m.tables[i] = table.New(table.WithFocused(true))
	}
	var tm tea.Model = m
	tm, _ = tm.Update(tea.WindowSizeMsg{Width: 140, Height: 30})
	tm, _ = tm.Update(m.load()())
	v := tm.View()
	for _, want := range []string{"Automations", "Inbox (1)", "Daily brief", "daily at 20:00", "daemon stopped"} {
		if !strings.Contains(v, want) {
			t.Errorf("automations view missing %q:\n%s", want, v)
		}
	}
	tm, _ = tm.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("2")})
	if v := tm.View(); !strings.Contains(v, "Brief sent to phone") {
		t.Errorf("inbox view:\n%s", v)
	}
	tm, _ = tm.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if v := tm.View(); !strings.Contains(v, "Two PRs need review") || !strings.Contains(v, "esc back") {
		t.Errorf("detail view:\n%s", v)
	}
	tm, _ = tm.Update(tea.KeyMsg{Type: tea.KeyEsc})
	tm, _ = tm.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if r, _ := d.FindRun("r1"); r.Status != db.RunArchived {
		t.Errorf("archive key: %s", r.Status)
	}
	tm, _ = tm.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("1")})
	tm, _ = tm.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("p")})
	if x, _ := store.Get(a.ID); x.Status != automation.StatusPaused {
		t.Errorf("pause key: %s", x.Status)
	}
}
