// Package schedule computes automation run times with the same rules as the
// Codex desktop app: RRULEs evaluated in local wall-clock time with an implicit
// DTSTART of "now" (seconds zeroed), a deterministic 0–119 s jitter for
// hourly/daily/weekly rules, and fixed intervals for heartbeat rules.
package schedule

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teambition/rrule-go"
)

// DefaultRRule is used when an automation has an empty rrule (Codex's kte).
const DefaultRRule = "RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO,TU,WE,TH,FR"

// JitterWindow is the jitter modulus in seconds (Codex EF=120).
const JitterWindow = 120

var dtstartRe = regexp.MustCompile(`(?i)(^|[;\n])DTSTART(?:;TZID=[^:=]+)?[:=]`)

// Rule is a parsed RRULE string.
type Rule struct {
	Raw  string
	keys map[string]bool // keys present in the RRULE line (upper-case)
	opt  *rrule.ROption  // parsed single RRULE line (nil for complex sets)
	// simple mirrors Codex's II(): a single RRULE with no DTSTART/RDATE/EXRULE/EXDATE.
	simple bool
}

// Normalize trims the rule and substitutes the default for empty rules (Codex m_).
func Normalize(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return DefaultRRule
	}
	return s
}

// Parse parses an RRULE with or without the "RRULE:" prefix.
func Parse(s string) (*Rule, error) {
	s = Normalize(s)
	r := &Rule{Raw: s, keys: map[string]bool{}}
	lines := splitLines(s)
	rruleLines := 0
	var body string
	for _, l := range lines {
		up := strings.ToUpper(l)
		switch {
		case strings.HasPrefix(up, "RRULE:"):
			rruleLines++
			body = l[len("RRULE:"):]
		case strings.HasPrefix(up, "FREQ="):
			rruleLines++
			body = l
		}
	}
	r.simple = len(lines) == 1 && rruleLines == 1 && !dtstartRe.MatchString(s)
	if rruleLines == 0 {
		return nil, fmt.Errorf("rrule %q has no RRULE line", s)
	}
	for _, part := range strings.Split(body, ";") {
		if k, _, ok := strings.Cut(part, "="); ok {
			r.keys[strings.ToUpper(strings.TrimSpace(k))] = true
		}
	}
	opt, err := rrule.StrToROptionInLocation(body, time.Local)
	if err != nil {
		return nil, fmt.Errorf("invalid rrule %q: %w", s, err)
	}
	if err := validateBounds(opt); err != nil {
		return nil, fmt.Errorf("invalid rrule %q: %w", s, err)
	}
	r.opt = opt
	if !r.simple {
		if _, err := r.set(time.Now()); err != nil {
			return nil, fmt.Errorf("invalid rrule %q: %w", s, err)
		}
	}
	return r, nil
}

func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func validateBounds(o *rrule.ROption) error {
	in := func(name string, v []int, lo, hi int) error {
		for _, x := range v {
			if x < lo || x > hi {
				return fmt.Errorf("%s value %d out of range", name, x)
			}
		}
		return nil
	}
	if o.Interval < 0 || o.Count < 0 {
		return fmt.Errorf("interval and count must be positive")
	}
	for _, c := range []struct {
		n      string
		v      []int
		lo, hi int
	}{{"BYHOUR", o.Byhour, 0, 23}, {"BYMINUTE", o.Byminute, 0, 59}, {"BYSECOND", o.Bysecond, 0, 60}, {"BYMONTH", o.Bymonth, 1, 12}} {
		if err := in(c.n, c.v, c.lo, c.hi); err != nil {
			return err
		}
	}
	return nil
}

func (r *Rule) has(k string) bool { return r.keys[k] }

// onlyKeys reports whether every present key is in allowed (Codex LI()).
func (r *Rule) onlyKeys(allowed ...string) bool {
	for k := range r.keys {
		if !slices.Contains(allowed, k) {
			return false
		}
	}
	return true
}

var (
	keysOF = []string{"FREQ", "INTERVAL", "DTSTART", "TZID"}
	keysKF = append(slices.Clone(keysOF), "BYDAY", "BYMINUTE")
	keysAF = append(slices.Clone(keysKF), "BYHOUR", "BYSECOND")
	keysJF = append(slices.Clone(keysAF), "COUNT")
)

func (r *Rule) interval() int {
	if r.opt.Interval > 0 {
		return r.opt.Interval
	}
	return 1
}

// Once reports a COUNT=1 rule (Codex mI/Nr).
func (r *Rule) Once() bool { return r.opt != nil && r.opt.Count == 1 }

// Freq returns the rule frequency.
func (r *Rule) Freq() rrule.Frequency { return r.opt.Freq }

// HeartbeatInterval returns the fixed interval for pure MINUTELY rules and
// HOURLY rules with no minute offset (Codex hI). ok is false otherwise.
func (r *Rule) HeartbeatInterval() (time.Duration, bool) {
	if !r.simple {
		return 0, false
	}
	n := time.Duration(r.interval())
	switch r.opt.Freq {
	case rrule.MINUTELY:
		if r.onlyKeys(keysOF...) {
			return n * time.Minute, true
		}
	case rrule.HOURLY:
		if !r.onlyKeys(keysKF...) {
			return 0, false
		}
		if r.has("BYMINUTE") && !(len(r.opt.Byminute) == 1 && r.opt.Byminute[0] == 0) {
			return 0, false
		}
		if r.has("BYDAY") && len(uniqueDays(r.opt.Byweekday)) != 7 {
			return 0, false
		}
		return n * time.Hour, true
	}
	return 0, false
}

func uniqueDays(w []rrule.Weekday) map[int]bool {
	m := map[int]bool{}
	for _, d := range w {
		m[d.Day()] = true
	}
	return m
}

// JitterEligible mirrors Codex gI().
func (r *Rule) JitterEligible(heartbeat bool) bool {
	if heartbeat {
		if _, ok := r.HeartbeatInterval(); ok {
			return false
		}
	}
	if r.Once() {
		return false
	}
	switch r.opt.Freq {
	case rrule.HOURLY, rrule.DAILY, rrule.WEEKLY:
		return true
	}
	return false
}

// Next returns the next scheduled time strictly after now (Codex fI), or ok=false.
func (r *Rule) Next(now time.Time) (time.Time, bool) {
	now = now.In(time.Local)
	o := r.opt
	if r.simple && o.Count == 1 && !(r.has("BYHOUR") && r.has("BYMINUTE")) {
		return time.Time{}, false
	}

	// Fast path: daily/weekly at explicit wall-clock times.
	allowed := keysAF
	if o.Count == 1 {
		allowed = keysJF
	}
	if r.simple && r.interval() == 1 && r.onlyKeys(allowed...) &&
		(!r.has("BYSECOND") || (len(o.Bysecond) == 1 && o.Bysecond[0] == 0)) &&
		(o.Freq == rrule.DAILY || o.Freq == rrule.WEEKLY) &&
		r.has("BYHOUR") && r.has("BYMINUTE") && len(o.Byhour) > 0 && len(o.Byminute) > 0 {
		days := jsWeekdays(o.Byweekday)
		var best time.Time
		for _, h := range o.Byhour {
			for _, m := range o.Byminute {
				var t time.Time
				if o.Freq == rrule.DAILY && len(days) == 0 {
					t = nextDaily(now, h, m)
				} else {
					t = nextWeekly(now, h, m, days)
				}
				if best.IsZero() || t.Before(best) {
					best = t
				}
			}
		}
		return best, true
	}

	start := now.Truncate(time.Minute)
	if o.Freq == rrule.HOURLY && r.simple && r.onlyKeys(keysAF...) && r.has("BYHOUR") && !r.has("TZID") {
		iv := r.interval()
		reach := map[int]bool{}
		for t := 0; t < 24; t++ {
			reach[(start.Hour()+t*iv)%24] = true
		}
		hit := slices.ContainsFunc(o.Byhour, func(h int) bool { return reach[h] })
		if !hit {
			minute := start.Minute()
			if r.has("BYMINUTE") && len(o.Byminute) > 0 {
				minute = slices.Min(o.Byminute)
			}
			start = time.Date(start.Year(), start.Month(), start.Day(), slices.Min(o.Byhour), minute, 0, 0, time.Local)
		}
	}
	set, err := r.set(start)
	if err != nil {
		return time.Time{}, false
	}
	t := set.After(now, false)
	if t.IsZero() {
		return time.Time{}, false
	}
	return t, true
}

func (r *Rule) set(start time.Time) (*rrule.Set, error) {
	if r.simple {
		o := *r.opt
		o.Dtstart = start
		rr, err := rrule.NewRRule(o)
		if err != nil {
			return nil, err
		}
		s := &rrule.Set{}
		s.RRule(rr)
		return s, nil
	}
	lines := splitLines(r.Raw)
	for i, l := range lines {
		if strings.HasPrefix(strings.ToUpper(l), "FREQ=") {
			lines[i] = "RRULE:" + l
		}
	}
	s, err := rrule.StrSliceToRRuleSetInLoc(lines, time.Local)
	if err != nil {
		return nil, err
	}
	if !dtstartRe.MatchString(r.Raw) {
		s.DTStart(start)
	}
	return s, nil
}

// jsWeekdays converts rrule weekdays (0=MO) into Go/JS weekdays (0=SU).
func jsWeekdays(w []rrule.Weekday) []time.Weekday {
	var out []time.Weekday
	for _, d := range w {
		out = append(out, time.Weekday((d.Day()+1)%7))
	}
	return out
}

func nextDaily(now time.Time, h, m int) time.Time {
	t := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, time.Local)
	if !t.After(now) {
		t = time.Date(now.Year(), now.Month(), now.Day()+1, h, m, 0, 0, time.Local)
	}
	return t
}

func nextWeekly(now time.Time, h, m int, days []time.Weekday) time.Time {
	if len(days) == 0 {
		days = []time.Weekday{0, 1, 2, 3, 4, 5, 6}
	}
	for n := 0; n <= 7; n++ {
		d := time.Weekday((int(now.Weekday()) + n) % 7)
		if !slices.Contains(days, d) {
			continue
		}
		t := time.Date(now.Year(), now.Month(), now.Day()+n, h, m, 0, 0, time.Local)
		if t.After(now) {
			return t
		}
	}
	return now
}

// Jitter returns Codex's deterministic offset: sha256("salt:id:ms")[0:4] % 120 s.
func Jitter(id string, scheduledMs int64, salt string) time.Duration {
	sum := sha256.Sum256([]byte(salt + ":" + id + ":" + strconv.FormatInt(scheduledMs, 10)))
	return time.Duration(binary.BigEndian.Uint32(sum[:4])%JitterWindow) * time.Second
}

// NextRun is Codex pI(): Next plus jitter when the rule is eligible.
func NextRun(id, rule string, heartbeat bool, now time.Time, salt string) (time.Time, bool) {
	r, err := Parse(rule)
	if err != nil {
		return time.Time{}, false
	}
	t, ok := r.Next(now)
	if !ok {
		return t, false
	}
	if r.JitterEligible(heartbeat) {
		t = t.Add(Jitter(id, t.UnixMilli(), salt))
	}
	return t, true
}

// LoadSalt reads (or creates) the jitter salt file.
func LoadSalt(path string) string {
	if b, err := os.ReadFile(path); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s
		}
	}
	s := newUUID()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	_ = os.WriteFile(path, []byte(s+"\n"), 0o644)
	return s
}

func newUUID() string {
	b := make([]byte, 16)
	f, err := os.Open("/dev/urandom")
	if err == nil {
		_, _ = f.Read(b)
		f.Close()
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

var dayNames = []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

// Describe renders a short human-readable summary of the rule.
func Describe(rule string) string {
	r, err := Parse(rule)
	if err != nil {
		return "invalid: " + rule
	}
	o := r.opt
	iv := r.interval()
	plural := func(n int, unit string) string {
		if n == 1 {
			return "every " + unit
		}
		return fmt.Sprintf("every %d %ss", n, unit)
	}
	times := func() string {
		var ts []string
		for _, h := range o.Byhour {
			for _, m := range o.Byminute {
				ts = append(ts, fmt.Sprintf("%02d:%02d", h, m))
			}
		}
		return strings.Join(ts, ", ")
	}
	days := func() string {
		if len(o.Byweekday) == 0 || len(uniqueDays(o.Byweekday)) == 7 {
			return "daily"
		}
		if d := uniqueDays(o.Byweekday); len(d) == 5 && !d[5] && !d[6] {
			return "weekdays"
		}
		var ds []string
		for _, d := range o.Byweekday {
			ds = append(ds, dayNames[d.Day()])
		}
		return strings.Join(ds, ",")
	}
	if !r.simple {
		return rule
	}
	prefix := ""
	if o.Count == 1 {
		prefix = "once, "
	}
	switch o.Freq {
	case rrule.MINUTELY:
		return prefix + plural(iv, "minute")
	case rrule.HOURLY:
		s := plural(iv, "hour")
		if len(o.Byminute) > 0 && !(len(o.Byminute) == 1 && o.Byminute[0] == 0) {
			s += fmt.Sprintf(" at :%02d", o.Byminute[0])
		}
		if r.has("BYHOUR") {
			s += fmt.Sprintf(" (hours %v)", o.Byhour)
		}
		if r.has("BYDAY") && days() != "daily" {
			s += " on " + days()
		}
		return prefix + s
	case rrule.DAILY, rrule.WEEKLY:
		if r.has("BYHOUR") && r.has("BYMINUTE") {
			if o.Freq == rrule.DAILY && iv > 1 {
				return fmt.Sprintf("%severy %d days at %s", prefix, iv, times())
			}
			return fmt.Sprintf("%s%s at %s", prefix, days(), times())
		}
	}
	return rule
}

// Upcoming returns up to n future run times (with jitter) for previews.
func Upcoming(id, rule string, heartbeat bool, from time.Time, salt string, n int) []time.Time {
	var out []time.Time
	r, err := Parse(rule)
	if err != nil {
		return nil
	}
	if iv, ok := r.HeartbeatInterval(); ok && heartbeat {
		for i := 1; i <= n; i++ {
			out = append(out, from.Add(time.Duration(i)*iv))
		}
		return out
	}
	t := from
	for len(out) < n {
		next, ok := r.Next(t)
		if !ok {
			break
		}
		at := next
		if r.JitterEligible(heartbeat) {
			at = next.Add(Jitter(id, next.UnixMilli(), salt))
		}
		out = append(out, at)
		if r.Once() {
			break
		}
		t = next.Add(time.Second)
	}
	return out
}
