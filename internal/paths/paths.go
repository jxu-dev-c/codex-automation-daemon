// Package paths resolves the on-disk locations used by cad and by Codex.
package paths

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Home returns the cad state directory ($CAD_HOME or ~/.cad).
func Home() string {
	if v := os.Getenv("CAD_HOME"); v != "" {
		return ExpandHome(v)
	}
	return filepath.Join(userHome(), ".cad")
}

// CodexHome returns $CODEX_HOME or ~/.codex.
func CodexHome() string {
	if v := os.Getenv("CODEX_HOME"); v != "" {
		return ExpandHome(v)
	}
	return filepath.Join(userHome(), ".codex")
}

func Automations() string            { return filepath.Join(Home(), "automations") }
func AutomationDir(id string) string { return filepath.Join(Automations(), id) }
func JitterSalt() string             { return filepath.Join(Automations(), ".run-jitter-salt") }
func Runs() string                   { return filepath.Join(Home(), "runs") }
func Logs() string                   { return filepath.Join(Home(), "logs") }
func Backups() string                { return filepath.Join(Home(), "backups") }
func DB() string                     { return filepath.Join(Home(), "cad.db") }

// Socket returns the API socket path. macOS limits Unix socket paths to 104
// bytes, so a long CAD_HOME falls back to a short per-home path in /tmp.
func Socket() string {
	p := filepath.Join(Home(), "cad.sock")
	if len(p) < 100 {
		return p
	}
	sum := sha256.Sum256([]byte(Home()))
	return filepath.Join("/tmp", fmt.Sprintf("cad-%d-%x.sock", os.Getuid(), sum[:6]))
}
func ConfigFile() string    { return filepath.Join(Home(), "config.toml") }
func MigrationFile() string { return filepath.Join(Home(), "migration.json") }

func CodexAutomations() string { return filepath.Join(CodexHome(), "automations") }
func CodexSessions() string    { return filepath.Join(CodexHome(), "sessions") }

// CodexAppDB returns the Codex desktop app's sqlite store (prod name first).
func CodexAppDB() string {
	for _, n := range []string{"codex.db", "codex-dev.db"} {
		p := filepath.Join(CodexHome(), "sqlite", n)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return filepath.Join(CodexHome(), "sqlite", "codex-dev.db")
}

// ExpandHome expands a leading "~" to the user's home directory.
func ExpandHome(p string) string {
	if p == "~" {
		return userHome()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(userHome(), p[2:])
	}
	return p
}

func userHome() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return os.Getenv("HOME")
	}
	return h
}

// EnsureDirs creates the cad state directories.
func EnsureDirs() error {
	for _, d := range []string{Home(), Automations(), Runs(), Logs(), Backups()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}
