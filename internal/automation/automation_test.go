package automation

import (
	"os"
	"path/filepath"
	"testing"
)

const sample = `version = 1
id = "daily-brief"
kind = "cron"
name = "Daily brief"
prompt = "Line one\nUse \"quotes\" and \\ backslash"
status = "ACTIVE"
rrule = "RRULE:FREQ=WEEKLY;BYHOUR=20;BYMINUTE=0;BYDAY=SU,MO,TU,WE,TH,FR,SA"
model = "gpt-6.1-sol"
reasoning_effort = "high"
notification_policy = "failed_runs_only"
execution_environment = "local"
target = { type = "projectless" }
cwds = ["~"]
future_field = "kept"
created_at = 1787870367368
updated_at = 1790823773802
`

func TestRoundTripExact(t *testing.T) {
	a, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if a.Extra["future_field"] != "kept" {
		t.Fatalf("unknown key not preserved: %#v", a.Extra)
	}
	out, err := a.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != sample {
		t.Fatalf("round trip mismatch:\n%s", out)
	}
}

// TestRoundTripCodexFiles re-encodes every real Codex automation and expects
// byte-identical output, which proves migration preserves the files.
func TestRoundTripCodexFiles(t *testing.T) {
	home, _ := os.UserHomeDir()
	dirs, _ := filepath.Glob(filepath.Join(home, ".codex", "automations", "*", "automation.toml"))
	if len(dirs) == 0 {
		t.Skip("no Codex automations on this machine")
	}
	for _, p := range dirs {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		a, err := Parse(b)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if err := a.Validate(); err != nil {
			t.Errorf("%s: %v", p, err)
		}
		out, _ := a.Encode()
		if string(out) != string(b) {
			t.Errorf("%s: re-encode differs\n--- got\n%s\n--- want\n%s", p, out, b)
		}
	}
}

func TestUniqueID(t *testing.T) {
	taken := map[string]bool{"yyc-nrt-price-alert": true, "yyc-nrt-price-alert-2": true}
	if got := UniqueID("YYC - NRT Price Alert", func(s string) bool { return taken[s] }); got != "yyc-nrt-price-alert-3" {
		t.Errorf("got %s", got)
	}
	if got := Slugify("Check release PR merges every 10 minutes"); got != "check-release-pr-merges-every-10-minutes" {
		t.Errorf("got %s", got)
	}
}
