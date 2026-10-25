// Package shellenv captures the user's interactive login-shell environment
// (including variables exported from ~/.zshrc), which launchd agents do not get.
package shellenv

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const marker = "\x00__CAD_ENV__\x00"

// Variables that describe the capturing shell itself rather than the user's setup.
var skip = map[string]bool{"PWD": true, "OLDPWD": true, "SHLVL": true, "_": true, "TERM_SESSION_ID": true}

// Capture runs `$SHELL -lic 'env -0'` and returns its environment as KEY=VALUE pairs.
func Capture(timeout time.Duration) ([]string, error) {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-lic", `printf '\0__CAD_ENV__\0'; env -0`)
	cmd.Stdin = nil
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil && out.Len() == 0 {
		return nil, fmt.Errorf("%s -lic env: %w", shell, err)
	}
	s := out.String()
	i := strings.LastIndex(s, marker)
	if i < 0 {
		return nil, fmt.Errorf("could not read environment from %s", shell)
	}
	var env []string
	for _, kv := range strings.Split(s[i+len(marker):], "\x00") {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || skip[k] {
			continue
		}
		env = append(env, kv)
	}
	return env, nil
}

// Merge overlays extra KEY=VALUE pairs onto base (later entries win).
func Merge(base []string, extra ...string) []string {
	idx := map[string]int{}
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range append(append([]string{}, base...), extra...) {
		k, _, _ := strings.Cut(kv, "=")
		if i, ok := idx[k]; ok {
			out[i] = kv
			continue
		}
		idx[k] = len(out)
		out = append(out, kv)
	}
	return out
}
