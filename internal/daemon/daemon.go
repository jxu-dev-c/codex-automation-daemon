// Package daemon implements the scheduler loop. It follows the Codex desktop
// app's scheduler: a 30 s tick, at most 3 launches per tick, a 60 s minimum
// gap between runs of one automation, and missed runs collapsed into one.
package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/config"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
	"github.com/jasonxu/codex-automation-daemon/internal/runner"
	"github.com/jasonxu/codex-automation-daemon/internal/schedule"
)

const (
	TickInterval = 30 * time.Second // Codex hie
	MinGap       = time.Minute      // Codex jo
	MaxPerTick   = 3                // Codex Mo
	BlockedRetry = time.Minute      // Codex Po
)

type Daemon struct {
	Cfg    config.Config
	Store  automation.Store
	DB     *db.DB
	Runner *runner.Runner
	Log    *slog.Logger

	salt      string
	started   time.Time
	mu        sync.Mutex
	autos     map[string]*automation.Automation
	loadErrs  []automation.LoadError
	inflight  map[string]context.CancelFunc
	fp        string
	sem       chan struct{}
	wg        sync.WaitGroup
	kick      chan struct{}
	runCtx    context.Context
	cancelAll context.CancelFunc
}

func New(cfg config.Config, store automation.Store, d *db.DB, r *runner.Runner, log *slog.Logger) *Daemon {
	return &Daemon{
		Cfg: cfg, Store: store, DB: d, Runner: r, Log: log,
		salt:     schedule.LoadSalt(paths.JitterSalt()),
		autos:    map[string]*automation.Automation{},
		inflight: map[string]context.CancelFunc{},
		sem:      make(chan struct{}, cfg.MaxConcurrency),
		kick:     make(chan struct{}, 1),
	}
}

// Run blocks until ctx is cancelled, then stops in-flight runs.
func (d *Daemon) Run(ctx context.Context) error {
	d.started = time.Now()
	d.runCtx, d.cancelAll = context.WithCancel(context.Background())
	if n, err := d.DB.SettleInterrupted(); err == nil && n > 0 {
		d.Log.Info("settled interrupted runs", "count", n)
	}
	d.tick(true)
	t := time.NewTicker(TickInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			d.Log.Info("stopping; cancelling in-flight runs")
			d.cancelAll()
			d.wg.Wait()
			return nil
		case <-t.C:
			d.tick(false)
		case <-d.kick:
			d.tick(true)
		}
	}
}

// Reload forces a re-read of automation files on the next loop iteration.
func (d *Daemon) Reload() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// sync reloads automations when files changed and reconciles scheduler state
// the way the Codex app's yI() does: next_run_at is kept unless the rule or
// status changed, and cleared while paused.
func (d *Daemon) sync(force bool) {
	fp := d.Store.Fingerprint()
	d.mu.Lock()
	unchanged := !force && fp == d.fp
	d.mu.Unlock()
	if unchanged {
		return
	}
	list, errs := d.Store.List()
	for _, e := range errs {
		d.Log.Warn("skipping automation", "id", e.ID, "err", e.Err)
	}
	states, err := d.DB.AllStates()
	if err != nil {
		d.Log.Error("load state", "err", err)
		return
	}
	now := time.Now()
	autos := map[string]*automation.Automation{}
	for _, a := range list {
		autos[a.ID] = a
		rule := schedule.Normalize(a.RRule)
		st, ok := states[a.ID]
		changed := !ok || st.RRule != rule || st.Status != a.Status
		next, last := st.NextRunAt, st.LastRunAt
		if a.Active() {
			onceDone := ok && next == nil && last != nil && !changed && isOnce(rule)
			if !onceDone && (next == nil || changed) {
				next = d.nextRun(a, now)
			}
		} else {
			next = nil
		}
		ns := db.State{ID: a.ID, NextRunAt: next, LastRunAt: last, RRule: rule, Status: a.Status}
		if !ok || !eqPtr(st.NextRunAt, next) || st.RRule != rule || st.Status != a.Status {
			if err := d.DB.PutState(ns); err != nil {
				d.Log.Error("put state", "id", a.ID, "err", err)
			}
		}
	}
	for id := range states {
		if _, ok := autos[id]; !ok {
			_ = d.DB.DeleteState(id)
		}
	}
	d.mu.Lock()
	d.autos, d.loadErrs, d.fp = autos, errs, fp
	d.mu.Unlock()
	d.Log.Debug("synced automations", "count", len(autos))
}

func (d *Daemon) nextRun(a *automation.Automation, now time.Time) *int64 {
	t, ok := schedule.NextRun(a.ID, a.RRule, a.IsHeartbeat(), now, d.salt)
	if !ok {
		return nil
	}
	return db.I64(t.UnixMilli())
}

func (d *Daemon) tick(force bool) {
	d.sync(force)
	states, err := d.DB.AllStates()
	if err != nil {
		d.Log.Error("load state", "err", err)
		return
	}
	now := time.Now()
	nowMs := now.UnixMilli()

	d.mu.Lock()
	var due []*automation.Automation
	for id, a := range d.autos {
		st := states[id]
		if a.Active() && st.NextRunAt != nil && *st.NextRunAt <= nowMs && d.inflight[id] == nil {
			due = append(due, a)
		}
	}
	d.mu.Unlock()
	sort.Slice(due, func(i, j int) bool { return *states[due[i].ID].NextRunAt < *states[due[j].ID].NextRunAt })
	if len(due) > MaxPerTick {
		due = due[:MaxPerTick]
	}

	for _, a := range due {
		st := states[a.ID]
		if st.LastRunAt != nil && *st.LastRunAt+MinGap.Milliseconds() > nowMs {
			_ = d.DB.SetNext(a.ID, db.I64(*st.LastRunAt+MinGap.Milliseconds()))
			continue
		}
		if a.IsHeartbeat() {
			d.dueHeartbeat(a, st, now)
			continue
		}
		// Codex as(): a COUNT=1 rule that has fired has no next run.
		var next *int64
		if !isOnce(a.RRule) {
			next = d.nextRun(a, now)
		}
		if err := d.DB.MarkFired(a.ID, nowMs, next); err != nil {
			d.Log.Error("mark fired", "id", a.ID, "err", err)
			continue
		}
		d.launch(a, runner.TriggerScheduled, st.LastRunAt)
	}
}

func (d *Daemon) dueHeartbeat(a *automation.Automation, st db.State, now time.Time) {
	nowMs := now.UnixMilli()
	rule, err := schedule.Parse(a.RRule)
	if err != nil {
		return
	}
	interval, isInterval := rule.HeartbeatInterval()
	var scheduled *int64
	if isInterval {
		scheduled = db.I64(now.Add(interval).UnixMilli())
	} else if t, ok := rule.Next(now); ok {
		scheduled = db.I64(t.UnixMilli())
	}
	ts := runner.InspectThread(a.TargetThreadID)
	if ts.Block != "" {
		retry := nowMs + BlockedRetry.Milliseconds()
		if scheduled != nil && *scheduled < retry {
			retry = *scheduled
		}
		_ = d.DB.SetNext(a.ID, &retry)
		d.Log.Debug("heartbeat blocked", "id", a.ID, "reason", ts.Block)
		return
	}
	if isInterval {
		base := ts.UpdatedAt.UnixMilli()
		if st.LastRunAt != nil && *st.LastRunAt > base {
			base = *st.LastRunAt
		}
		if cooldown := base + interval.Milliseconds(); cooldown > nowMs {
			_ = d.DB.SetNext(a.ID, &cooldown)
			return
		}
	}
	next := scheduled
	if !isInterval {
		next = d.nextRun(a, now)
	}
	if err := d.DB.MarkFired(a.ID, nowMs, next); err != nil {
		d.Log.Error("mark fired", "id", a.ID, "err", err)
		return
	}
	d.launch(a, runner.TriggerScheduled, st.LastRunAt)
}

func (d *Daemon) launch(a *automation.Automation, trigger string, lastRunAt *int64) bool {
	d.mu.Lock()
	if d.inflight[a.ID] != nil {
		d.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithCancel(d.runCtx)
	d.inflight[a.ID] = cancel
	d.mu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() {
			d.mu.Lock()
			delete(d.inflight, a.ID)
			d.mu.Unlock()
			cancel()
		}()
		select {
		case d.sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-d.sem }()
		d.Log.Info("run started", "automation", a.ID, "kind", a.Kind, "trigger", trigger)
		if _, err := d.Runner.Run(ctx, a, trigger, lastRunAt); err != nil {
			d.Log.Warn("run failed", "automation", a.ID, "err", err)
		}
	}()
	return true
}

// RunNow starts an automation immediately (Codex "Run now").
func (d *Daemon) RunNow(id string) error {
	a, err := d.Store.Get(id)
	if err != nil {
		return err
	}
	if err := a.Validate(); err != nil {
		return err
	}
	if a.IsHeartbeat() {
		if ts := runner.InspectThread(a.TargetThreadID); ts.Block == runner.BlockThreadMissing || ts.Block == runner.BlockActive {
			return fmt.Errorf("heartbeat thread is busy or missing (%s)", ts.Block)
		}
	}
	st, _, _ := d.DB.GetState(id)
	if !d.launch(a, runner.TriggerRunNow, st.LastRunAt) {
		return fmt.Errorf("automation %q is already running", id)
	}
	return nil
}

// Cancel stops an in-flight run of an automation.
func (d *Daemon) Cancel(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c := d.inflight[id]; c != nil {
		c()
		return true
	}
	return false
}

// Status is returned by the API.
type Status struct {
	PID         int      `json:"pid"`
	StartedAt   int64    `json:"started_at"`
	Automations int      `json:"automations"`
	Active      int      `json:"active"`
	InFlight    []string `json:"in_flight"`
	LoadErrors  []string `json:"load_errors"`
	RSSBytes    int64    `json:"rss_bytes"`
	Version     string   `json:"version"`
}

func (d *Daemon) Status(version string) Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := Status{PID: os.Getpid(), StartedAt: d.started.UnixMilli(), Automations: len(d.autos), Version: version}
	for _, a := range d.autos {
		if a.Active() {
			s.Active++
		}
	}
	for id := range d.inflight {
		s.InFlight = append(s.InFlight, id)
	}
	sort.Strings(s.InFlight)
	for _, e := range d.loadErrs {
		s.LoadErrors = append(s.LoadErrors, e.Error())
	}
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) == nil {
		s.RSSBytes = ru.Maxrss // bytes on darwin
	}
	return s
}

func isOnce(rule string) bool {
	r, err := schedule.Parse(rule)
	return err == nil && r.Once()
}

func eqPtr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
