// Package config loads ~/.cad/config.toml.
package config

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/jasonxu/codex-automation-daemon/internal/paths"
)

type Config struct {
	// CodexPath is the absolute path of the codex CLI. Empty means look it up on PATH.
	CodexPath string `toml:"codex_path"`
	// MaxConcurrency caps simultaneous codex processes.
	MaxConcurrency int `toml:"max_concurrency"`
	// RunTimeout kills a run that exceeds it (Go duration, e.g. "60m").
	RunTimeout string `toml:"run_timeout"`
	// ProjectlessRoot is where projectless runs get a fresh working folder.
	ProjectlessRoot string `toml:"projectless_root"`
	// KeepRuns is how many run directories to keep per automation.
	KeepRuns int `toml:"keep_runs"`
	// Caffeinate prevents idle sleep while a run is in flight.
	Caffeinate bool `toml:"caffeinate"`
	// Notify posts macOS notifications for run results.
	Notify bool `toml:"notify"`
	// ShellEnv loads the login shell environment (~/.zprofile, ~/.zshrc) before
	// each run, since launchd agents don't inherit it.
	ShellEnv bool `toml:"shell_env"`
	// ExtraArgs are appended to every codex exec invocation.
	ExtraArgs []string `toml:"extra_args"`
}

func Default() Config {
	return Config{
		MaxConcurrency:  2,
		RunTimeout:      "60m",
		ProjectlessRoot: "~/Documents/Codex",
		KeepRuns:        50,
		Caffeinate:      true,
		Notify:          true,
		ShellEnv:        true,
	}
}

// Load reads the config file, falling back to defaults for missing keys.
func Load() (Config, error) {
	c := Default()
	b, err := os.ReadFile(paths.ConfigFile())
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if _, err := toml.Decode(string(b), &c); err != nil {
		return c, err
	}
	if c.MaxConcurrency < 1 {
		c.MaxConcurrency = 1
	}
	if c.KeepRuns < 1 {
		c.KeepRuns = 50
	}
	return c, nil
}

func Save(c Config) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return err
	}
	if err := os.MkdirAll(paths.Home(), 0o755); err != nil {
		return err
	}
	return os.WriteFile(paths.ConfigFile(), buf.Bytes(), 0o644)
}

func (c Config) Timeout() time.Duration {
	d, err := time.ParseDuration(c.RunTimeout)
	if err != nil || d <= 0 {
		return time.Hour
	}
	return d
}

// Codex resolves the codex executable.
func (c Config) Codex() (string, error) {
	if c.CodexPath != "" {
		if _, err := os.Stat(c.CodexPath); err == nil {
			return c.CodexPath, nil
		}
	}
	return exec.LookPath("codex")
}

func (c Config) ProjectlessDir() string { return paths.ExpandHome(c.ProjectlessRoot) }
