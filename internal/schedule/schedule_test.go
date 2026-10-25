package schedule

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustLoc(t *testing.T) {
	t.Helper()
	loc, err := time.LoadLocation("America/Halifax")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	time.Local = loc
}

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local)
	if err != nil {
		panic(err)
	}
	return t
}

func TestNextDailyWallClock(t *testing.T) {
	mustLoc(t)
	cases := []struct{ rule, now, want string }{
		{"RRULE:FREQ=WEEKLY;BYHOUR=20;BYMINUTE=0;BYDAY=SU,MO,TU,WE,TH,FR,SA", "2026-10-25 00:13:57", "2026-10-25 20:00:00"},
		{"RRULE:FREQ=WEEKLY;BYHOUR=20;BYMINUTE=0;BYDAY=SU,MO,TU,WE,TH,FR,SA", "2026-10-25 20:00:00", "2026-10-26 20:00:00"},
		{"RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=SU", "2026-10-25 09:30:00", "2026-11-01 09:00:00"},
		{"RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO", "2026-10-25 09:30:00", "2026-10-26 09:00:00"},
		{"FREQ=DAILY;BYHOUR=7,19;BYMINUTE=30", "2026-10-25 08:00:00", "2026-10-25 19:30:00"},
		// DST end in Halifax is 2026-11-01; wall clock must stay at 09:00.
		{"RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=SU", "2026-10-31 12:00:00", "2026-11-01 09:00:00"},
	}
	for _, c := range cases {
		r, err := Parse(c.rule)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := r.Next(at(c.now))
		if !ok || !got.Equal(at(c.want)) {
			t.Errorf("%s @ %s: got %v want %s", c.rule, c.now, got, c.want)
		}
	}
}

func TestIntervals(t *testing.T) {
	mustLoc(t)
	cases := []struct {
		rule string
		want time.Duration
		ok   bool
	}{
		{"FREQ=MINUTELY;INTERVAL=10", 10 * time.Minute, true},
		{"RRULE:FREQ=MINUTELY;INTERVAL=1", time.Minute, true},
		{"RRULE:FREQ=HOURLY;INTERVAL=2", 2 * time.Hour, true},
		{"RRULE:FREQ=HOURLY;BYMINUTE=15", 0, false},
		{"RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO", 0, false},
	}
	for _, c := range cases {
		r, err := Parse(c.rule)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := r.HeartbeatInterval()
		if ok != c.ok || got != c.want {
			t.Errorf("%s: got %v,%v want %v,%v", c.rule, got, ok, c.want, c.ok)
		}
	}
	r, _ := Parse("FREQ=MINUTELY;INTERVAL=10")
	got, _ := r.Next(at("2026-10-25 10:03:27"))
	if !got.Equal(at("2026-10-25 10:13:00")) {
		t.Errorf("minutely next: %v", got)
	}
}

func TestJitterEligibility(t *testing.T) {
	cases := map[string]bool{
		"RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO": true,
		"RRULE:FREQ=HOURLY;INTERVAL=3":                   true,
		"FREQ=MINUTELY;INTERVAL=5":                       false,
		"RRULE:FREQ=DAILY;COUNT=1;BYHOUR=9;BYMINUTE=0":   false,
	}
	for rule, want := range cases {
		r, err := Parse(rule)
		if err != nil {
			t.Fatal(err)
		}
		if got := r.JitterEligible(false); got != want {
			t.Errorf("%s: got %v want %v", rule, got, want)
		}
	}
	r, _ := Parse("RRULE:FREQ=HOURLY;INTERVAL=3")
	if r.JitterEligible(true) {
		t.Error("interval heartbeat must not be jittered")
	}
}

func TestOnceWithoutTimeNeverRuns(t *testing.T) {
	r, _ := Parse("RRULE:FREQ=DAILY;COUNT=1")
	if _, ok := r.Next(time.Now()); ok {
		t.Error("COUNT=1 without BYHOUR/BYMINUTE should have no next run")
	}
}

// TestGoldenAgainstCodex checks values the Codex app itself computed
// (codex-dev.db next_run_at) using the real jitter salt, when available.
func TestGoldenAgainstCodex(t *testing.T) {
	mustLoc(t)
	home, _ := os.UserHomeDir()
	b, err := os.ReadFile(filepath.Join(home, ".codex", "automations", ".run-jitter-salt"))
	if err != nil {
		t.Skip("no Codex jitter salt on this machine")
	}
	salt := strings.TrimSpace(string(b))
	cases := []struct {
		id, rule        string
		lastRun, nextMs int64
	}{
		{"daily-brief", "RRULE:FREQ=WEEKLY;BYHOUR=20;BYMINUTE=0;BYDAY=SU,MO,TU,WE,TH,FR,SA", 1792898037402, 1792969237000},
		{"job-posting-scount", "RRULE:FREQ=WEEKLY;BYHOUR=11;BYMINUTE=0;BYDAY=SU,MO,TU,WE,TH,FR,SA", 1792940509933, 1793023264000},
	}
	for _, c := range cases {
		got, ok := NextRun(c.id, c.rule, false, time.UnixMilli(c.lastRun), salt)
		if !ok || got.UnixMilli() != c.nextMs {
			t.Errorf("%s: got %d (%v) want %d (%v)", c.id, got.UnixMilli(), got, c.nextMs, time.UnixMilli(c.nextMs))
		}
	}
}

func TestDescribe(t *testing.T) {
	cases := map[string]string{
		"RRULE:FREQ=WEEKLY;BYHOUR=20;BYMINUTE=0;BYDAY=SU,MO,TU,WE,TH,FR,SA": "daily at 20:00",
		"FREQ=MINUTELY;INTERVAL=10":                                         "every 10 minutes",
		"RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO":                    "Mon at 09:00",
		"RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO,TU,WE,TH,FR":        "weekdays at 09:00",
	}
	for rule, want := range cases {
		if got := Describe(rule); got != want {
			t.Errorf("%s: got %q want %q", rule, got, want)
		}
	}
}
