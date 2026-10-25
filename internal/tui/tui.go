// Package tui is the Bubble Tea terminal UI: automations, inbox and runs.
package tui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/table"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/lipgloss"

	"github.com/jasonxu/codex-automation-daemon/internal/api"
	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/config"
	"github.com/jasonxu/codex-automation-daemon/internal/daemon"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/ops"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
	"github.com/jasonxu/codex-automation-daemon/internal/runner"
	"github.com/jasonxu/codex-automation-daemon/internal/schedule"
)

const (
	tabAutomations = iota
	tabInbox
	tabRuns
)

var tabNames = []string{"Automations", "Inbox", "Runs"}

var (
	accent    = lipgloss.AdaptiveColor{Light: "#0b6bcb", Dark: "#5fb3ff"}
	muted     = lipgloss.AdaptiveColor{Light: "#6b7280", Dark: "#8b949e"}
	danger    = lipgloss.AdaptiveColor{Light: "#b42318", Dark: "#ff7b72"}
	ok        = lipgloss.AdaptiveColor{Light: "#067647", Dark: "#56d364"}
	tabActive = lipgloss.NewStyle().Bold(true).Foreground(accent).Underline(true).Padding(0, 1)
	tabIdle   = lipgloss.NewStyle().Foreground(muted).Padding(0, 1)
	helpStyle = lipgloss.NewStyle().Foreground(muted)
	errStyle  = lipgloss.NewStyle().Foreground(danger)
	okStyle   = lipgloss.NewStyle().Foreground(ok)
	titleBar  = lipgloss.NewStyle().Bold(true)
)

type data struct {
	autos   []*automation.Automation
	states  map[string]db.State
	lastRun map[string]db.Run
	inbox   []db.Run
	runs    []db.Run
	status  *daemon.Status
	loadErr []automation.LoadError
}

type model struct {
	db       *db.DB
	store    automation.Store
	salt     string
	width    int
	height   int
	tab      int
	tables   [3]table.Model
	data     data
	detail   bool
	vp       viewport.Model
	flash    string
	flashErr bool
	confirm  string // automation id pending delete confirmation
}

type tickMsg time.Time
type dataMsg data
type flashMsg struct {
	text string
	err  bool
}
type editDoneMsg struct {
	path   string
	id     string // empty for new
	err    error
	before []byte
}

// Run starts the TUI.
func Run(d *db.DB) error {
	m := &model{db: d, store: automation.DefaultStore(), salt: schedule.LoadSalt(paths.JitterSalt())}
	for i := range m.tables {
		t := table.New(table.WithFocused(true))
		s := table.DefaultStyles()
		s.Header = s.Header.BorderStyle(lipgloss.NormalBorder()).BorderBottom(true).Bold(true)
		s.Selected = s.Selected.Foreground(lipgloss.Color("#ffffff")).Background(lipgloss.Color("#1f6feb")).Bold(false)
		t.SetStyles(s)
		m.tables[i] = t
	}
	_, err := tea.NewProgram(m, tea.WithAltScreen()).Run()
	return err
}

func (m *model) Init() tea.Cmd { return tea.Batch(m.load(), tick()) }

func tick() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m *model) load() tea.Cmd {
	return func() tea.Msg {
		var d data
		d.autos, d.loadErr = m.store.List()
		d.states, _ = m.db.AllStates()
		d.lastRun = map[string]db.Run{}
		for _, a := range d.autos {
			if r, ok, _ := m.db.LastRun(a.ID); ok {
				d.lastRun[a.ID] = r
			}
		}
		d.inbox, _ = m.db.ListRuns(db.RunFilter{Statuses: []string{db.RunPendingReview, db.RunFailed, db.RunInProgress}, Limit: 300})
		d.runs, _ = m.db.ListRuns(db.RunFilter{Limit: 300})
		if s, err := api.New().Status(); err == nil {
			d.status = &s
		}
		return dataMsg(d)
	}
}

func flash(text string, err bool) tea.Cmd {
	return func() tea.Msg { return flashMsg{text, err} }
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
		return m, nil
	case tickMsg:
		return m, tea.Batch(m.load(), tick())
	case dataMsg:
		m.data = data(msg)
		m.refreshRows()
		return m, nil
	case flashMsg:
		m.flash, m.flashErr = msg.text, msg.err
		return m, m.load()
	case editDoneMsg:
		return m, m.finishEdit(msg)
	case tea.KeyMsg:
		return m.key(msg)
	}
	return m, nil
}

func (m *model) key(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	s := k.String()
	if m.confirm != "" {
		id := m.confirm
		m.confirm = ""
		if s == "y" || s == "Y" {
			if err := m.store.Delete(id); err != nil {
				return m, flash(err.Error(), true)
			}
			api.ReloadQuietly()
			return m, flash("Deleted "+id, false)
		}
		return m, flash("Delete cancelled", false)
	}
	if m.detail {
		switch s {
		case "esc", "q", "enter":
			m.detail = false
			return m, nil
		case "o":
			return m, m.openSelected()
		}
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(k)
		return m, cmd
	}
	switch s {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "tab", "right", "l":
		m.tab = (m.tab + 1) % 3
		return m, nil
	case "shift+tab", "left", "h":
		m.tab = (m.tab + 2) % 3
		return m, nil
	case "1", "2", "3":
		m.tab = int(s[0] - '1')
		return m, nil
	case "R":
		return m, m.load()
	case "enter":
		return m, m.openDetail()
	}
	switch m.tab {
	case tabAutomations:
		if cmd := m.automationKey(s); cmd != nil {
			return m, cmd
		}
	case tabInbox, tabRuns:
		if cmd := m.runKey(s); cmd != nil {
			return m, cmd
		}
	}
	var cmd tea.Cmd
	m.tables[m.tab], cmd = m.tables[m.tab].Update(k)
	return m, cmd
}

func (m *model) selectedAutomation() *automation.Automation {
	i := m.tables[tabAutomations].Cursor()
	if i < 0 || i >= len(m.data.autos) {
		return nil
	}
	return m.data.autos[i]
}

func (m *model) selectedRun() *db.Run {
	list := m.data.inbox
	if m.tab == tabRuns {
		list = m.data.runs
	}
	i := m.tables[m.tab].Cursor()
	if i < 0 || i >= len(list) {
		return nil
	}
	r := list[i]
	return &r
}

func (m *model) automationKey(s string) tea.Cmd {
	a := m.selectedAutomation()
	switch s {
	case "n":
		return m.editNew()
	}
	if a == nil {
		return nil
	}
	switch s {
	case "e":
		return m.editExisting(a)
	case "p", " ":
		st := automation.StatusPaused
		if !a.Active() {
			st = automation.StatusActive
		}
		if _, err := ops.SetStatus(m.store, a.ID, st); err != nil {
			return flash(err.Error(), true)
		}
		api.ReloadQuietly()
		return flash(a.ID+" → "+st, false)
	case "r":
		c := api.New()
		if !c.Running() {
			return flash("Daemon is not running — start it with `cad install`, or use `cad run -f "+a.ID+"`", true)
		}
		if err := c.RunNow(a.ID); err != nil {
			return flash(err.Error(), true)
		}
		return flash("Started "+a.ID, false)
	case "x":
		if ok, err := api.New().Cancel(a.ID); err != nil || !ok {
			return flash(a.ID+" is not running", true)
		}
		return flash("Cancelled "+a.ID, false)
	case "d":
		m.confirm = a.ID
		return flash("Delete "+a.ID+"? Press y to confirm", true)
	case "L":
		if r, ok := m.data.lastRun[a.ID]; ok {
			return m.showRun(r)
		}
		return flash("No runs yet", false)
	}
	return nil
}

func (m *model) runKey(s string) tea.Cmd {
	r := m.selectedRun()
	if r == nil {
		return nil
	}
	switch s {
	case "a":
		if err := m.db.SetRunStatus(r.ID, db.RunAccepted, ""); err != nil {
			return flash(err.Error(), true)
		}
		return flash("Accepted", false)
	case "x":
		if err := m.db.SetRunStatus(r.ID, db.RunArchived, "user"); err != nil {
			return flash(err.Error(), true)
		}
		return flash("Archived", false)
	case "o":
		return m.openSelected()
	}
	return nil
}

func (m *model) openSelected() tea.Cmd {
	var r *db.Run
	if m.tab == tabAutomations {
		if a := m.selectedAutomation(); a != nil {
			if lr, ok := m.data.lastRun[a.ID]; ok {
				r = &lr
			}
		}
	} else {
		r = m.selectedRun()
	}
	if r == nil || r.ThreadID == "" {
		return flash("No thread to open", true)
	}
	_ = m.db.MarkRead(r.ID)
	cfg, _ := config.Load()
	codex, err := cfg.Codex()
	if err != nil {
		return flash(err.Error(), true)
	}
	cmd := exec.Command(codex, "resume", r.ThreadID)
	if r.Cwd != "" {
		cmd.Dir = r.Cwd
	}
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		if err != nil {
			return flashMsg{"codex: " + err.Error(), true}
		}
		return flashMsg{"Back from codex", false}
	})
}

func (m *model) openDetail() tea.Cmd {
	if m.tab == tabAutomations {
		a := m.selectedAutomation()
		if a == nil {
			return nil
		}
		m.showDetail(m.automationMarkdown(a))
		return nil
	}
	r := m.selectedRun()
	if r == nil {
		return nil
	}
	return m.showRun(*r)
}

func (m *model) showRun(r db.Run) tea.Cmd {
	_ = m.db.MarkRead(r.ID)
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n**%s** · %s · %s\n\n", orDash(r.InboxTitle), r.Status, r.AutomationName, time.UnixMilli(r.StartedAt).Format("Mon Jan 2 15:04"))
	if r.InboxSummary != "" {
		fmt.Fprintf(&b, "> %s\n\n", r.InboxSummary)
	}
	if r.Error != "" {
		fmt.Fprintf(&b, "**Error:** %s\n\n", r.Error)
	}
	if r.RunDir != "" {
		if msg, err := os.ReadFile(filepath.Join(r.RunDir, "last-message.md")); err == nil {
			b.WriteString(runner.StripDirectives(string(msg)))
			b.WriteString("\n\n")
		}
	} else if r.Imported {
		b.WriteString("_Imported from the Codex app. Press `o` to open the thread._\n\n")
	}
	fmt.Fprintf(&b, "---\n\nthread `%s`  \nrun `%s`  \ndir `%s`\n", orDash(r.ThreadID), r.ID, orDash(r.RunDir))
	m.showDetail(b.String())
	return m.load()
}

func (m *model) automationMarkdown(a *automation.Automation) string {
	var b strings.Builder
	st := m.data.states[a.ID]
	fmt.Fprintf(&b, "# %s\n\n`%s` · %s · %s\n\n", a.Name, a.ID, a.Kind, a.Status)
	fmt.Fprintf(&b, "**Schedule:** %s  \n`%s`\n\n", schedule.Describe(a.RRule), a.RRule)
	fmt.Fprintf(&b, "**Next run:** %s  \n**Last run:** %s\n\n", fmtMs(st.NextRunAt), fmtMs(st.LastRunAt))
	if a.Active() {
		b.WriteString("**Upcoming:** ")
		for i, t := range schedule.Upcoming(a.ID, a.RRule, a.IsHeartbeat(), time.Now(), m.salt, 3) {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(t.Format("Mon Jan 2 15:04:05"))
		}
		b.WriteString("\n\n")
	}
	if a.IsHeartbeat() {
		fmt.Fprintf(&b, "**Thread:** `%s`\n\n", a.TargetThreadID)
	} else {
		target := "projectless"
		if !a.Projectless() {
			target = strings.Join(a.Cwds, ", ")
		}
		fmt.Fprintf(&b, "**Model:** %s · **Effort:** %s · **Where:** %s · **Env:** %s\n\n", orDash(a.Model), orDash(a.ReasoningEffort), target, orDash(a.ExecutionEnvironment))
	}
	if a.NotificationPolicy != "" {
		fmt.Fprintf(&b, "**Notifications:** %s\n\n", a.NotificationPolicy)
	}
	fmt.Fprintf(&b, "## Prompt\n\n%s\n\n", a.Prompt)
	if mem, err := os.ReadFile(automation.MemoryPath(a.ID)); err == nil {
		fmt.Fprintf(&b, "## Memory\n\n%s\n", mem)
	}
	return b.String()
}

func (m *model) showDetail(md string) {
	r, err := glamour.NewTermRenderer(glamour.WithAutoStyle(), glamour.WithWordWrap(max(40, m.width-4)))
	out := md
	if err == nil {
		if s, err := r.Render(md); err == nil {
			out = s
		}
	}
	m.vp = viewport.New(m.width, max(5, m.height-3))
	m.vp.SetContent(out)
	m.detail = true
}

const newTemplate = `# New automation — save and close to create; empty the file to cancel.
# kind: "cron" starts a new thread each run; "heartbeat" resumes target_thread_id.
# rrule examples (no DTSTART; local time):
#   RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO,TU,WE,TH,FR   weekdays at 09:00
#   RRULE:FREQ=WEEKLY;BYHOUR=20;BYMINUTE=0;BYDAY=SU,MO,TU,WE,TH,FR,SA   daily at 20:00
#   RRULE:FREQ=HOURLY;INTERVAL=4                                  every 4 hours
#   FREQ=MINUTELY;INTERVAL=10                                     every 10 minutes (heartbeats)
# target: { type = "projectless" } with cwds = ["~"], or set cwds to project folders.
version = 1
kind = "cron"
name = "New automation"
prompt = """
Describe what this automation should do.
"""
status = "ACTIVE"
rrule = "RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO,TU,WE,TH,FR"
model = ""
reasoning_effort = "medium"
notification_policy = ""
execution_environment = "local"
target = { type = "projectless" }
cwds = ["~"]
target_thread_id = ""
`

func editorCmd(path string) *exec.Cmd {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "vi"
	}
	return exec.Command("/bin/sh", "-c", editor+` "$1"`, "sh", path)
}

func (m *model) editNew() tea.Cmd {
	return m.editFile("", []byte(newTemplate))
}

func (m *model) editExisting(a *automation.Automation) tea.Cmd {
	b, err := a.Encode()
	if err != nil {
		return flash(err.Error(), true)
	}
	return m.editFile(a.ID, b)
}

func (m *model) editFile(id string, content []byte) tea.Cmd {
	f, err := os.CreateTemp("", "cad-*.toml")
	if err != nil {
		return flash(err.Error(), true)
	}
	_, _ = f.Write(content)
	f.Close()
	path := f.Name()
	return tea.ExecProcess(editorCmd(path), func(err error) tea.Msg {
		return editDoneMsg{path: path, id: id, err: err, before: content}
	})
}

func (m *model) finishEdit(msg editDoneMsg) tea.Cmd {
	defer os.Remove(msg.path)
	if msg.err != nil {
		return flash("editor: "+msg.err.Error(), true)
	}
	b, err := os.ReadFile(msg.path)
	if err != nil {
		return flash(err.Error(), true)
	}
	if strings.TrimSpace(string(b)) == "" || string(b) == string(msg.before) {
		return flash("No changes", false)
	}
	a, err := automation.Parse(b)
	if err != nil {
		return flash("Not saved: "+err.Error(), true)
	}
	if err := ops.ValidateRRule(a.RRule); err != nil {
		return flash("Not saved: "+err.Error(), true)
	}
	if msg.id == "" {
		spec := ops.Spec{Kind: &a.Kind, Name: &a.Name, RRule: &a.RRule, Status: &a.Status,
			NotificationPolicy: &a.NotificationPolicy, Model: &a.Model, ReasoningEffort: &a.ReasoningEffort,
			ExecutionEnvironment: &a.ExecutionEnvironment}
		p := strings.TrimSpace(a.Prompt)
		spec.Prompt = &p
		if a.Kind == automation.KindHeartbeat {
			spec.TargetThreadID = &a.TargetThreadID
		} else if !a.Projectless() {
			spec.Cwds = &a.Cwds
			if a.Target != nil && a.Target.ProjectID != "" {
				spec.ProjectID = &a.Target.ProjectID
			}
		}
		n, err := ops.Create(m.store, spec)
		if err != nil {
			return flash("Not created: "+err.Error(), true)
		}
		api.ReloadQuietly()
		return flash("Created "+n.ID, false)
	}
	if a.ID != msg.id {
		return flash("Not saved: id cannot change", true)
	}
	if err := m.store.Save(a); err != nil {
		return flash("Not saved: "+err.Error(), true)
	}
	api.ReloadQuietly()
	return flash("Saved "+a.ID, false)
}

func (m *model) layout() {
	h := max(5, m.height-6)
	w := m.width
	m.tables[tabAutomations].SetColumns(cols(w, []col{{"Name", 3}, {"Kind", 1}, {"Status", 1}, {"Schedule", 2}, {"Next run", 2}, {"Last result", 2}}))
	runCols := cols(w, []col{{"", 0}, {"Automation", 2}, {"Status", 1}, {"Started", 1}, {"Title", 3}, {"Summary", 4}})
	m.tables[tabInbox].SetColumns(runCols)
	m.tables[tabRuns].SetColumns(runCols)
	for i := range m.tables {
		m.tables[i].SetHeight(h)
		m.tables[i].SetWidth(w)
	}
	if m.detail {
		m.vp.Width, m.vp.Height = w, max(5, m.height-3)
	}
}

type col struct {
	title  string
	weight int
}

func cols(width int, cs []col) []table.Column {
	total := 0
	for _, c := range cs {
		total += c.weight
	}
	avail := max(20, width-2*len(cs)-2-2)
	out := make([]table.Column, len(cs))
	for i, c := range cs {
		w := 2
		if c.weight > 0 {
			w = max(6, (avail-2)*c.weight/total)
		}
		out[i] = table.Column{Title: c.title, Width: w}
	}
	return out
}

func (m *model) refreshRows() {
	var rows []table.Row
	for _, a := range m.data.autos {
		st := m.data.states[a.ID]
		last := "-"
		if r, ok := m.data.lastRun[a.ID]; ok {
			last = r.Status + " " + rel(r.StartedAt)
		}
		next := "-"
		if st.NextRunAt != nil {
			next = rel(*st.NextRunAt)
		}
		status := a.Status
		if m.data.status != nil && contains(m.data.status.InFlight, a.ID) {
			status = "RUNNING"
		}
		rows = append(rows, table.Row{a.Name, a.Kind, status, schedule.Describe(a.RRule), next, last})
	}
	m.tables[tabAutomations].SetRows(rows)
	m.tables[tabInbox].SetRows(runRows(m.data.inbox))
	m.tables[tabRuns].SetRows(runRows(m.data.runs))
	for i := range m.tables {
		if c := m.tables[i].Cursor(); c >= len(m.tables[i].Rows()) && c > 0 {
			m.tables[i].SetCursor(len(m.tables[i].Rows()) - 1)
		}
	}
}

func runRows(runs []db.Run) []table.Row {
	var rows []table.Row
	for _, r := range runs {
		unread := " "
		if r.ReadAt == nil && (r.Status == db.RunPendingReview || r.Status == db.RunFailed) {
			unread = "•"
		}
		rows = append(rows, table.Row{unread, r.AutomationName, r.Status, rel(r.StartedAt), r.InboxTitle, r.InboxSummary})
	}
	return rows
}

func (m *model) View() string {
	if m.width == 0 {
		return "loading…"
	}
	if m.detail {
		return m.vp.View() + "\n" + helpStyle.Render(" ↑/↓ scroll · o open in codex · esc back")
	}
	var b strings.Builder
	var tabs []string
	for i, n := range tabNames {
		label := n
		if i == tabInbox {
			unread := 0
			for _, r := range m.data.inbox {
				if r.ReadAt == nil {
					unread++
				}
			}
			if unread > 0 {
				label = fmt.Sprintf("%s (%d)", n, unread)
			}
		}
		if i == m.tab {
			tabs = append(tabs, tabActive.Render(fmt.Sprintf("%d %s", i+1, label)))
		} else {
			tabs = append(tabs, tabIdle.Render(fmt.Sprintf("%d %s", i+1, label)))
		}
	}
	b.WriteString(titleBar.Render(" cad ") + strings.Join(tabs, " ") + "  " + m.daemonBadge() + "\n\n")
	b.WriteString(m.tables[m.tab].View())
	b.WriteString("\n")
	if m.flash != "" {
		if m.flashErr {
			b.WriteString(errStyle.Render(" " + m.flash))
		} else {
			b.WriteString(okStyle.Render(" " + m.flash))
		}
	}
	b.WriteString("\n")
	help := " enter details · tab switch · q quit"
	switch m.tab {
	case tabAutomations:
		help = " enter details · n new · e edit · p pause/resume · r run now · x cancel · L last run · o open thread · d delete · q quit"
	case tabInbox, tabRuns:
		help = " enter view · a accept · x archive · o open in codex · tab switch · q quit"
	}
	b.WriteString(helpStyle.Render(help))
	return b.String()
}

func (m *model) daemonBadge() string {
	s := m.data.status
	if s == nil {
		return errStyle.Render("● daemon stopped")
	}
	txt := fmt.Sprintf("● daemon pid %d · %d active", s.PID, s.Active)
	if len(s.InFlight) > 0 {
		txt += " · running: " + strings.Join(s.InFlight, ",")
	}
	return okStyle.Render(txt)
}

func rel(ms int64) string {
	d := time.Until(time.UnixMilli(ms))
	if d > 0 {
		return "in " + dur(d)
	}
	return dur(-d) + " ago"
}

func dur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func fmtMs(ms *int64) string {
	if ms == nil {
		return "-"
	}
	return time.UnixMilli(*ms).Format("Mon Jan 2 15:04:05") + " (" + rel(*ms) + ")"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
