package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const allDays = "SU,MO,TU,WE,TH,FR,SA"

// Every converts a duration like "10m" or "4h" into the rule shapes the
// Codex app produces (minutely for heartbeats, hourly interval for cron).
func Every(d string) (string, error) {
	dur, err := time.ParseDuration(d)
	if err != nil || dur < time.Minute {
		return "", fmt.Errorf("invalid interval %q (use e.g. 10m, 4h)", d)
	}
	if dur%time.Hour == 0 {
		return fmt.Sprintf("RRULE:FREQ=HOURLY;INTERVAL=%d", int(dur/time.Hour)), nil
	}
	if dur%time.Minute != 0 {
		return "", fmt.Errorf("interval %q must be whole minutes", d)
	}
	return fmt.Sprintf("FREQ=MINUTELY;INTERVAL=%d", int(dur/time.Minute)), nil
}

func parseHM(s string) (int, int, error) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return 0, 0, fmt.Errorf("time %q must be HH:MM", s)
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, 0, fmt.Errorf("time %q must be HH:MM", s)
	}
	return hh, mm, nil
}

// Weekly builds "RRULE:FREQ=WEEKLY;BYHOUR=H;BYMINUTE=M;BYDAY=…". days is a
// comma list (MO,TU…), "daily" or "weekdays".
func Weekly(days, hm string) (string, error) {
	h, m, err := parseHM(hm)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(strings.TrimSpace(days)) {
	case "", "daily", "everyday", "all":
		days = allDays
	case "weekdays":
		days = "MO,TU,WE,TH,FR"
	case "weekends":
		days = "SU,SA"
	}
	var out []string
	for _, d := range strings.Split(strings.ToUpper(days), ",") {
		d = strings.TrimSpace(d)
		if len(d) > 2 {
			d = d[:2]
		}
		if !strings.Contains(allDays, d) || len(d) != 2 {
			return "", fmt.Errorf("unknown day %q", d)
		}
		out = append(out, d)
	}
	return fmt.Sprintf("RRULE:FREQ=WEEKLY;BYHOUR=%d;BYMINUTE=%d;BYDAY=%s", h, m, strings.Join(out, ",")), nil
}

// ParseWeeklySpec parses "MO,WE@09:00".
func ParseWeeklySpec(spec string) (string, error) {
	days, hm, ok := strings.Cut(spec, "@")
	if !ok {
		return "", fmt.Errorf("weekly schedule %q must look like MO,WE@09:00", spec)
	}
	return Weekly(days, hm)
}
