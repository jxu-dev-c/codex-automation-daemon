package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/notify"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
)

// Heartbeat block reasons (subset of the Codex app's).
const (
	BlockThreadMissing = "thread_missing"
	BlockActive        = "active_without_terminal_event"
	BlockRecentAppUse  = "recent_activity_in_codex_app"
)

var rolloutCache sync.Map // thread id -> rollout path

// FindRollout locates the rollout file of a Codex thread.
func FindRollout(threadID string) string {
	if v, ok := rolloutCache.Load(threadID); ok {
		if _, err := os.Stat(v.(string)); err == nil {
			return v.(string)
		}
		rolloutCache.Delete(threadID)
	}
	for _, root := range []string{paths.CodexSessions(), filepath.Join(paths.CodexHome(), "archived_sessions")} {
		for _, pat := range []string{"*/*/*/rollout-*-" + threadID + ".jsonl", "rollout-*-" + threadID + ".jsonl"} {
			if m, _ := filepath.Glob(filepath.Join(root, pat)); len(m) > 0 {
				rolloutCache.Store(threadID, m[0])
				return m[0]
			}
		}
	}
	return ""
}

// ThreadState describes a heartbeat target thread.
type ThreadState struct {
	Rollout   string
	Cwd       string
	UpdatedAt time.Time
	Block     string // empty when a heartbeat may run
}

// InspectThread mirrors the Codex app's heartbeat eligibility checks using the
// thread's rollout file: the last turn must have finished.
func InspectThread(threadID string) ThreadState {
	p := FindRollout(threadID)
	if p == "" {
		return ThreadState{Block: BlockThreadMissing}
	}
	st := ThreadState{Rollout: p}
	fi, err := os.Stat(p)
	if err != nil {
		st.Block = BlockThreadMissing
		return st
	}
	st.UpdatedAt = fi.ModTime()
	st.Cwd = rolloutCwd(p)
	if last := lastTaskEvent(p, fi.Size()); last == "task_started" {
		st.Block = BlockActive
	} else if time.Since(st.UpdatedAt) < 2*time.Minute && CodexAppRunning() {
		st.Block = BlockRecentAppUse
	}
	return st
}

type rolloutLine struct {
	Type    string `json:"type"`
	Payload struct {
		Type string `json:"type"`
		Cwd  string `json:"cwd"`
	} `json:"payload"`
}

func rolloutCwd(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for i := 0; i < 5 && sc.Scan(); i++ {
		var l rolloutLine
		if json.Unmarshal(sc.Bytes(), &l) == nil && l.Type == "session_meta" && l.Payload.Cwd != "" {
			return l.Payload.Cwd
		}
	}
	return ""
}

// lastTaskEvent returns the last of task_started / task_complete / turn_aborted
// in the final 256 KiB of the rollout.
func lastTaskEvent(path string, size int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	n := min(size, 256*1024)
	b := make([]byte, n)
	if _, err := f.ReadAt(b, size-n); err != nil {
		return ""
	}
	lines := strings.Split(string(b), "\n")
	if size > n {
		lines = lines[1:]
	}
	last := ""
	for _, line := range lines {
		if !strings.Contains(line, `"event_msg"`) {
			continue
		}
		var l rolloutLine
		if json.Unmarshal([]byte(line), &l) != nil {
			continue
		}
		switch l.Payload.Type {
		case "task_started", "task_complete", "turn_aborted":
			last = l.Payload.Type
		}
	}
	return last
}

// CodexAppRunning reports whether the Codex desktop app (ChatGPT.app or Codex.app) is open.
func CodexAppRunning() bool {
	out, err := exec.Command("/usr/bin/pgrep", "-f", `/(ChatGPT|Codex)\.app/Contents/MacOS/`).Output()
	return err == nil && len(strings.TrimSpace(string(out))) > 0
}

func (r *Runner) runHeartbeat(ctx context.Context, a *automation.Automation, trigger string) (db.Run, error) {
	ts := InspectThread(a.TargetThreadID)
	cwd := ts.Cwd
	if cwd == "" {
		cwd = paths.ExpandHome("~")
	}
	run := r.newRun(a, trigger, cwd)
	run.ThreadID = a.TargetThreadID
	if ts.Block == BlockThreadMissing {
		err := fmt.Errorf("heartbeat thread %s not found", a.TargetThreadID)
		run.Status, run.Error = db.RunFailed, err.Error()
		now := time.Now().UnixMilli()
		run.EndedAt = &now
		_ = r.DB.InsertRun(run)
		return run, err
	}

	args := []string{"exec", "resume", "--json", "--thread-source", "automation",
		"--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check",
		"-c", "developer_instructions=" + automation.Quote(HeartbeatDeveloperInstructions())}
	args = append(args, r.mcpArgs(run.ID, a.ID)...)
	args = append(args, r.Cfg.ExtraArgs...)
	args = append(args, "-o", filepath.Join(run.RunDir, "last-message.md"), a.TargetThreadID, "-")

	ev, runErr := r.exec(ctx, &run, args, HeartbeatMessage(a, time.Now()), cwd)
	if ev.ThreadID != "" && ev.ThreadID != a.TargetThreadID {
		r.Log.Warn("heartbeat resumed a different thread", "automation", a.ID, "want", a.TargetThreadID, "got", ev.ThreadID)
	}
	r.finishHeartbeat(a, &run, ev, runErr)
	r.prune(a.ID)
	return run, runErr
}

func (r *Runner) finishHeartbeat(a *automation.Automation, run *db.Run, ev Events, runErr error) {
	text := r.lastMessage(run, ev)
	now := time.Now().UnixMilli()
	run.EndedAt = &now
	failed := runErr != nil || ev.TurnFailed || !ev.TurnComplete
	decision, message := ParseHeartbeat(text)
	run.Decision = decision
	run.InboxTitle = a.Name
	switch {
	case failed:
		run.Status = db.RunFailed
		run.Error = failureText(runErr, ev, run.RunDir)
		run.InboxSummary = firstLine(run.Error, 140)
	case decision == Notify:
		run.Status = db.RunPendingReview
		run.InboxSummary = firstLine(message, 140)
	default:
		run.Status = db.RunArchived
		run.ArchivedReason = "dont_notify"
		run.InboxSummary = firstLine(message, 140)
	}
	if err := r.DB.UpdateRun(*run); err != nil {
		r.Log.Error("update run", "run", run.ID, "err", err)
	}
	should := failed || decision == Notify
	if a.NotificationPolicy == automation.PolicyFailedRunsOnly {
		should = failed
	}
	if should && r.Cfg.Notify {
		_ = notify.Send(a.Name, "Heartbeat", run.InboxSummary)
	}
	r.Log.Info("heartbeat finished", "automation", a.ID, "run", run.ID, "status", run.Status, "decision", decision)
}
