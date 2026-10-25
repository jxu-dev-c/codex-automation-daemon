// Package automation models Codex automation.toml files (schema version 1)
// and stores them under ~/.cad/automations/<id>/.
package automation

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/jasonxu/codex-automation-daemon/internal/paths"
)

const (
	KindCron      = "cron"
	KindHeartbeat = "heartbeat"

	StatusActive = "ACTIVE"
	StatusPaused = "PAUSED"

	PolicyFailedRunsOnly = "failed_runs_only"

	EnvLocal    = "local"
	EnvWorktree = "worktree"

	TargetProjectless = "projectless"
	TargetProject     = "project"
)

type Target struct {
	Type      string `toml:"type"`
	ProjectID string `toml:"project_id,omitempty"`
}

// Automation mirrors the Codex desktop app's automation.toml.
type Automation struct {
	Version                    int      `toml:"version"`
	ID                         string   `toml:"id"`
	Kind                       string   `toml:"kind"`
	Name                       string   `toml:"name"`
	Prompt                     string   `toml:"prompt"`
	Status                     string   `toml:"status"`
	RRule                      string   `toml:"rrule"`
	Model                      string   `toml:"model"`
	ReasoningEffort            string   `toml:"reasoning_effort"`
	NotificationPolicy         string   `toml:"notification_policy"`
	PluginTemplateID           string   `toml:"plugin_template_id"`
	ExecutionEnvironment       string   `toml:"execution_environment"`
	LocalEnvironmentConfigPath string   `toml:"local_environment_config_path"`
	Target                     *Target  `toml:"target"`
	Cwds                       []string `toml:"cwds"`
	TargetThreadID             string   `toml:"target_thread_id"`
	CreatedAt                  int64    `toml:"created_at"`
	UpdatedAt                  int64    `toml:"updated_at"`

	// Extra holds keys this version does not know about, preserved on save.
	Extra map[string]any `toml:"-"`
}

func (a *Automation) Active() bool      { return a.Status == StatusActive }
func (a *Automation) IsHeartbeat() bool { return a.Kind == KindHeartbeat }
func (a *Automation) Projectless() bool {
	return a.Target == nil || a.Target.Type == TargetProjectless
}

// Validate applies the same rules the Codex app uses when loading a file.
func (a *Automation) Validate() error {
	if a.ID == "" {
		return fmt.Errorf("missing id")
	}
	switch a.Kind {
	case KindCron:
		if len(a.Cwds) == 0 {
			return fmt.Errorf("cron automation %q has no cwds", a.ID)
		}
	case KindHeartbeat:
		if a.TargetThreadID == "" {
			return fmt.Errorf("heartbeat automation %q has no target_thread_id", a.ID)
		}
	default:
		return fmt.Errorf("automation %q: unknown kind %q", a.ID, a.Kind)
	}
	if strings.TrimSpace(a.RRule) == "" {
		return fmt.Errorf("automation %q has no rrule", a.ID)
	}
	if a.Status != StatusActive && a.Status != StatusPaused {
		return fmt.Errorf("automation %q: invalid status %q", a.ID, a.Status)
	}
	return nil
}

// Parse decodes automation.toml content.
func Parse(b []byte) (*Automation, error) {
	var a Automation
	md, err := toml.Decode(string(b), &a)
	if err != nil {
		return nil, err
	}
	if und := md.Undecoded(); len(und) > 0 {
		var all map[string]any
		if _, err := toml.Decode(string(b), &all); err != nil {
			return nil, err
		}
		for _, k := range und {
			if len(k) == 1 {
				if a.Extra == nil {
					a.Extra = map[string]any{}
				}
				a.Extra[k[0]] = all[k[0]]
			}
		}
	}
	if a.Version == 0 {
		a.Version = 1
	}
	return &a, nil
}

// Encode writes the automation in the Codex app's key order.
func (a *Automation) Encode() ([]byte, error) {
	var w bytes.Buffer
	str := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&w, "%s = %s\n", k, Quote(v))
		}
	}
	fmt.Fprintf(&w, "version = %d\n", max(a.Version, 1))
	str("id", a.ID)
	str("kind", a.Kind)
	str("name", a.Name)
	fmt.Fprintf(&w, "prompt = %s\n", Quote(a.Prompt))
	str("status", a.Status)
	str("rrule", a.RRule)
	str("model", a.Model)
	str("reasoning_effort", a.ReasoningEffort)
	str("notification_policy", a.NotificationPolicy)
	if a.Kind != KindHeartbeat {
		str("plugin_template_id", a.PluginTemplateID)
		str("execution_environment", a.ExecutionEnvironment)
		str("local_environment_config_path", a.LocalEnvironmentConfigPath)
		if a.Target != nil {
			if a.Target.Type == TargetProject {
				fmt.Fprintf(&w, "target = { type = %s, project_id = %s }\n", Quote(a.Target.Type), Quote(a.Target.ProjectID))
			} else {
				fmt.Fprintf(&w, "target = { type = %s }\n", Quote(a.Target.Type))
			}
		}
		if len(a.Cwds) > 0 {
			q := make([]string, len(a.Cwds))
			for i, c := range a.Cwds {
				q[i] = Quote(c)
			}
			fmt.Fprintf(&w, "cwds = [%s]\n", strings.Join(q, ", "))
		}
	}
	str("target_thread_id", a.TargetThreadID)

	// Scalar extras go before the timestamps; tables must come last.
	var scalars, tables []string
	for k, v := range a.Extra {
		if _, ok := v.(map[string]any); ok {
			tables = append(tables, k)
		} else {
			scalars = append(scalars, k)
		}
	}
	sort.Strings(scalars)
	sort.Strings(tables)
	for _, k := range scalars {
		if err := encodeExtra(&w, k, a.Extra[k]); err != nil {
			return nil, err
		}
	}
	fmt.Fprintf(&w, "created_at = %d\n", a.CreatedAt)
	fmt.Fprintf(&w, "updated_at = %d\n", a.UpdatedAt)
	for _, k := range tables {
		if err := encodeExtra(&w, k, a.Extra[k]); err != nil {
			return nil, err
		}
	}
	return w.Bytes(), nil
}

func encodeExtra(w *bytes.Buffer, k string, v any) error {
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(map[string]any{k: v}); err != nil {
		return err
	}
	w.Write(b.Bytes())
	return nil
}

// Quote renders s as a TOML basic string.
func Quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Slugify turns a name into an id the way the Codex app does.
func Slugify(name string) string {
	s := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if s == "" {
		s = "automation"
	}
	return s
}

// UniqueID picks an unused id for name: slug, slug-2 … slug-20, then slug-<uuid8>.
func UniqueID(name string, exists func(string) bool) string {
	base := Slugify(name)
	if !exists(base) {
		return base
	}
	for i := 2; i <= 20; i++ {
		id := fmt.Sprintf("%s-%d", base, i)
		if !exists(id) {
			return id
		}
	}
	return fmt.Sprintf("%s-%s", base, randHex(8))
}

func NowMs() int64 { return time.Now().UnixMilli() }

// WriteFile atomically writes an automation.toml into dir.
func WriteFile(dir string, a *Automation) error {
	b, err := a.Encode()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, "automation.toml"), b)
}

func atomicWrite(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".automation.toml.tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReadFile loads <dir>/automation.toml.
func ReadFile(dir string) (*Automation, error) {
	b, err := os.ReadFile(filepath.Join(dir, "automation.toml"))
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// MemoryPath is the per-automation memory file used by runs.
func MemoryPath(id string) string { return filepath.Join(paths.AutomationDir(id), "memory.md") }
