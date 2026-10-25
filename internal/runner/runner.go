// Package runner executes automations with `codex exec` the way the Codex
// desktop app executes them through its app-server.
package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/config"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/notify"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
	"github.com/jasonxu/codex-automation-daemon/internal/shellenv"
)

// Triggers, mirroring the Codex app's turn triggers.
const (
	TriggerScheduled = "scheduled"
	TriggerRunNow    = "run_now"
)

type Runner struct {
	Cfg     config.Config
	DB      *db.DB
	CadPath string // absolute path of the cad binary, used for the MCP server
	Log     *slog.Logger
	// ShellEnv re-reads the user's login shell (~/.zprofile, ~/.zshrc) before
	// every run so newly exported variables apply without restarting.
	ShellEnv bool

	envMu   sync.Mutex
	lastEnv []string // last successful capture, used if a capture fails
}

// runEnv returns the environment for a codex process.
func (r *Runner) runEnv() []string {
	env := os.Environ()
	if !r.ShellEnv {
		return env
	}
	r.envMu.Lock()
	defer r.envMu.Unlock()
	shell, err := shellenv.Capture(20 * time.Second)
	if err != nil {
		r.Log.Warn("could not load login-shell environment; using last known", "err", err)
		shell = r.lastEnv
	} else {
		r.lastEnv = shell
	}
	// Login-shell variables win over launchd's minimal environment.
	return shellenv.Merge(env, shell...)
}

// Run executes one firing of a (cron runs once per target, heartbeats once).
func (r *Runner) Run(ctx context.Context, a *automation.Automation, trigger string, lastRunAt *int64) ([]db.Run, error) {
	if a.IsHeartbeat() {
		run, err := r.runHeartbeat(ctx, a, trigger)
		return []db.Run{run}, err
	}
	return r.runCron(ctx, a, trigger, lastRunAt)
}

type target struct {
	cwd         string
	extraDirs   []string
	projectless *ProjectlessDir
}

func (r *Runner) cronTargets(a *automation.Automation) ([]target, error) {
	switch {
	case a.Target != nil && a.Target.Type == automation.TargetProjectless:
		p, err := NewProjectlessDir(r.Cfg.ProjectlessDir(), a.Prompt, time.Now())
		if err != nil {
			return nil, err
		}
		return []target{{cwd: p.Cwd, projectless: p}}, nil
	case a.Target != nil && a.Target.Type == automation.TargetProject:
		if len(a.Cwds) == 0 {
			return nil, fmt.Errorf("no folders configured")
		}
		var extra []string
		for _, c := range a.Cwds[1:] {
			extra = append(extra, paths.ExpandHome(c))
		}
		return []target{{cwd: paths.ExpandHome(a.Cwds[0]), extraDirs: extra}}, nil
	default: // legacy: one run per cwd
		var ts []target
		for _, c := range a.Cwds {
			ts = append(ts, target{cwd: paths.ExpandHome(c)})
		}
		if len(ts) == 0 {
			return nil, fmt.Errorf("no folders configured")
		}
		return ts, nil
	}
}

func (r *Runner) runCron(ctx context.Context, a *automation.Automation, trigger string, lastRunAt *int64) ([]db.Run, error) {
	targets, err := r.cronTargets(a)
	if err != nil {
		return nil, err
	}
	if a.ExecutionEnvironment == automation.EnvWorktree && targets[0].projectless != nil {
		return nil, fmt.Errorf("worktree automations require a project with a folder")
	}
	var runs []db.Run
	var errs []error
	for _, t := range targets {
		run, err := r.runCronTarget(ctx, a, trigger, lastRunAt, t)
		runs = append(runs, run)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return runs, errors.Join(errs...)
}

func (r *Runner) runCronTarget(ctx context.Context, a *automation.Automation, trigger string, lastRunAt *int64, t target) (db.Run, error) {
	memory := automation.MemoryPath(a.ID)
	dev := CronDeveloperInstructions(paths.Automations(), t.projectless)
	msg := CronMessage(a, memory, lastRunAt)

	run := r.newRun(a, trigger, t.cwd)
	args := []string{"exec", "--json", "--thread-source", "automation",
		"--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check",
		"-C", t.cwd, "--add-dir", paths.AutomationDir(a.ID)}
	for _, d := range t.extraDirs {
		args = append(args, "--add-dir", d)
	}
	if t.projectless != nil {
		args = append(args, "--add-dir", r.Cfg.ProjectlessDir())
	}
	if a.ExecutionEnvironment == automation.EnvWorktree {
		args = append(args, "--worktree")
	}
	args = append(args, r.modelArgs(a)...)
	args = append(args, "-c", "developer_instructions="+automation.Quote(dev))
	args = append(args, r.mcpArgs(run.ID, a.ID)...)
	args = append(args, r.Cfg.ExtraArgs...)
	args = append(args, "-o", filepath.Join(run.RunDir, "last-message.md"), "-")

	ev, runErr := r.exec(ctx, &run, args, msg, t.cwd)
	r.finishCron(a, &run, ev, runErr)
	r.prune(a.ID)
	return run, runErr
}

func (r *Runner) finishCron(a *automation.Automation, run *db.Run, ev Events, runErr error) {
	text := r.lastMessage(run, ev)
	now := time.Now().UnixMilli()
	run.EndedAt = &now
	cur, err := r.DB.FindRun(run.ID)
	archivedByTool := err == nil && cur.Status == db.RunArchived

	switch {
	case runErr != nil || ev.TurnFailed || !ev.TurnComplete:
		run.Status = db.RunFailed
		run.Error = failureText(runErr, ev, run.RunDir)
		run.InboxTitle = a.Name + " failed"
		run.InboxSummary = firstLine(run.Error, 140)
	case archivedByTool:
		run.Status = db.RunArchived
		run.ArchivedReason = cur.ArchivedReason
	case HasArchiveDirective(text):
		run.Status = db.RunArchived
		run.ArchivedReason = "auto"
	default:
		run.Status = db.RunPendingReview
	}
	if it, ok := ParseInboxItem(text); ok {
		run.InboxTitle, run.InboxSummary = it.Title, it.Summary
	} else if run.Status != db.RunFailed {
		run.InboxTitle, run.InboxSummary = a.Name, firstLine(StripDirectives(text), 140)
	}
	if err := r.DB.UpdateRun(*run); err != nil {
		r.Log.Error("update run", "run", run.ID, "err", err)
	}

	failed := run.Status == db.RunFailed
	should := failed
	if a.NotificationPolicy != automation.PolicyFailedRunsOnly && run.Status == db.RunPendingReview {
		should = true
	}
	if should && r.Cfg.Notify {
		_ = notify.Send(a.Name, run.InboxTitle, run.InboxSummary)
	}
	r.Log.Info("run finished", "automation", a.ID, "run", run.ID, "status", run.Status, "thread", run.ThreadID)
}

func (r *Runner) newRun(a *automation.Automation, trigger, cwd string) db.Run {
	id := automation.NewUUID()
	dir := filepath.Join(paths.Runs(), a.ID, time.Now().Format("20060102-150405")+"-"+id[:8])
	_ = os.MkdirAll(dir, 0o755)
	return db.Run{
		ID: id, AutomationID: a.ID, AutomationName: a.Name, Kind: a.Kind, Trigger: trigger,
		Status: db.RunInProgress, Cwd: cwd, RunDir: dir, StartedAt: time.Now().UnixMilli(),
	}
}

// modelArgs passes the automation's model/effort. Like the app, an unknown
// model falls back to the default model.
func (r *Runner) modelArgs(a *automation.Automation) []string {
	var args []string
	if m := strings.TrimSpace(a.Model); m != "" {
		if KnownModel(m) {
			args = append(args, "-m", m)
		} else {
			r.Log.Warn("automation model unavailable; falling back to default", "automation", a.ID, "model", m)
		}
	}
	if e := strings.TrimSpace(a.ReasoningEffort); e != "" {
		args = append(args, "-c", "model_reasoning_effort="+automation.Quote(e))
	}
	return args
}

func (r *Runner) mcpArgs(runID, automationID string) []string {
	if r.CadPath == "" {
		return nil
	}
	env := fmt.Sprintf("{CAD_RUN_ID=%s, CAD_AUTOMATION_ID=%s, CAD_HOME=%s, CODEX_HOME=%s}",
		automation.Quote(runID), automation.Quote(automationID), automation.Quote(paths.Home()), automation.Quote(paths.CodexHome()))
	return []string{
		"-c", "mcp_servers.cad.command=" + automation.Quote(r.CadPath),
		"-c", `mcp_servers.cad.args=["mcp"]`,
		"-c", "mcp_servers.cad.env=" + env,
	}
}

// exec runs codex with the message on stdin, streaming events to the run dir.
func (r *Runner) exec(ctx context.Context, run *db.Run, args []string, stdin, dir string) (Events, error) {
	var ev Events
	codex, err := r.Cfg.Codex()
	if err != nil {
		run.Error = "codex not found: " + err.Error()
		_ = r.DB.InsertRun(*run)
		return ev, err
	}
	_ = os.WriteFile(filepath.Join(run.RunDir, "prompt.md"), []byte(stdin), 0o644)
	meta, _ := json.MarshalIndent(map[string]any{"codex": codex, "args": redactArgs(args), "cwd": dir}, "", "  ")
	_ = os.WriteFile(filepath.Join(run.RunDir, "command.json"), meta, 0o644)

	if err := r.DB.InsertRun(*run); err != nil {
		return ev, fmt.Errorf("insert run: %w", err)
	}

	events, err := os.Create(filepath.Join(run.RunDir, "events.jsonl"))
	if err != nil {
		return ev, err
	}
	defer events.Close()
	stderr, err := os.Create(filepath.Join(run.RunDir, "stderr.log"))
	if err != nil {
		return ev, err
	}
	defer stderr.Close()

	cmd := exec.Command(codex, args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stderr = stderr
	cmd.Env = shellenv.Merge(r.runEnv(), "CAD_RUN_ID="+run.ID, "CAD_AUTOMATION_ID="+run.AutomationID)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ev, err
	}
	if err := cmd.Start(); err != nil {
		return ev, fmt.Errorf("start codex: %w", err)
	}
	run.PID = cmd.Process.Pid
	_ = r.DB.UpdateRun(*run)
	if r.Cfg.Caffeinate {
		if c := exec.Command("/usr/bin/caffeinate", "-i", "-w", fmt.Sprint(run.PID)); c.Start() == nil {
			go func() { _ = c.Wait() }()
		}
	}

	timeout := r.Cfg.Timeout()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			pgid := run.PID
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		case <-done:
		}
	}()

	sc := bufio.NewScanner(io.TeeReader(stdout, events))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		if ev.ApplyEvent(sc.Bytes()) == "thread.started" && run.ThreadID == "" {
			run.ThreadID = ev.ThreadID
			_ = r.DB.SetThreadID(run.ID, ev.ThreadID)
		}
	}
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	close(done)
	code := int64(cmd.ProcessState.ExitCode())
	run.ExitCode = &code
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return ev, fmt.Errorf("timed out after %s", timeout)
	}
	if ctx.Err() != nil {
		return ev, fmt.Errorf("cancelled: %w", ctx.Err())
	}
	if waitErr != nil {
		return ev, fmt.Errorf("codex exited with code %d", code)
	}
	return ev, nil
}

func (r *Runner) lastMessage(run *db.Run, ev Events) string {
	if b, err := os.ReadFile(filepath.Join(run.RunDir, "last-message.md")); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		return string(b)
	}
	return ev.LastMessage
}

func (r *Runner) prune(automationID string) {
	dirs, err := r.DB.OldRunDirs(automationID, r.Cfg.KeepRuns)
	if err != nil {
		return
	}
	root := paths.Runs()
	for _, d := range dirs {
		if strings.HasPrefix(d, root+string(os.PathSeparator)) {
			_ = os.RemoveAll(d)
		}
		_ = r.DB.ClearRunDir(d)
	}
}

func failureText(runErr error, ev Events, runDir string) string {
	var parts []string
	if runErr != nil {
		parts = append(parts, runErr.Error())
	}
	if ev.Error != "" {
		parts = append(parts, ev.Error)
	}
	if len(parts) == 0 && !ev.TurnComplete {
		parts = append(parts, "turn did not complete")
	}
	if tail := tailFile(filepath.Join(runDir, "stderr.log"), 600); tail != "" && ev.Error == "" {
		parts = append(parts, tail)
	}
	return strings.Join(parts, ": ")
}

func tailFile(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, _ := f.Stat()
	off := max(st.Size()-n, 0)
	b := make([]byte, st.Size()-off)
	_, _ = f.ReadAt(b, off)
	return strings.TrimSpace(string(b))
}

func firstLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(strings.TrimLeft(s, "#*- "))
	if len(s) > n {
		s = s[:n-1] + "…"
	}
	return s
}

func redactArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if strings.HasPrefix(a, "developer_instructions=") {
			a = "developer_instructions=<" + fmt.Sprint(len(a)) + " bytes>"
		}
		out[i] = a
	}
	return out
}

// KnownModel reports whether slug is in Codex's models cache. When the cache
// is unreadable every model is assumed to be available.
func KnownModel(slug string) bool {
	b, err := os.ReadFile(filepath.Join(paths.CodexHome(), "models_cache.json"))
	if err != nil {
		return true
	}
	var c struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if json.Unmarshal(b, &c) != nil || len(c.Models) == 0 {
		return true
	}
	for _, m := range c.Models {
		if m.Slug == slug {
			return true
		}
	}
	return false
}

// ProjectlessDir is a fresh working folder for a projectless run.
type ProjectlessDir struct {
	Cwd     string
	Outputs string
}

var wordRe = regexp.MustCompile(`[a-z0-9]+`)

// NewProjectlessDir creates <root>/<YYYY-MM-DD>/<first six prompt words>[-N]
// with outputs/ and work/ subfolders, like the Codex app.
func NewProjectlessDir(root, prompt string, now time.Time) (*ProjectlessDir, error) {
	words := wordRe.FindAllString(strings.ToLower(prompt), -1)
	name := "new-chat"
	if len(words) > 0 {
		name = strings.Join(words[:min(6, len(words))], "-")
		if len(name) > 80 {
			name = name[:80]
		}
	}
	dateDir := filepath.Join(root, now.Format("2006-01-02"))
	if err := os.MkdirAll(dateDir, 0o755); err != nil {
		return nil, err
	}
	for i := 0; i < 100; i++ {
		n := name
		if i > 0 {
			n = fmt.Sprintf("%s-%d", name, i+1)
		}
		dir := filepath.Join(dateDir, n)
		if err := os.Mkdir(dir, 0o755); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, err
		}
		out := filepath.Join(dir, "outputs")
		if os.Mkdir(out, 0o755) != nil || os.Mkdir(filepath.Join(dir, "work"), 0o755) != nil {
			return &ProjectlessDir{Cwd: dir, Outputs: dir}, nil
		}
		return &ProjectlessDir{Cwd: dir, Outputs: out}, nil
	}
	return nil, fmt.Errorf("unable to create a unique projectless thread directory")
}
