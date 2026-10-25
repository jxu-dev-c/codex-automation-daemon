// Package notify posts macOS user notifications.
package notify

import (
	"context"
	"os/exec"
	"time"
)

// Send shows a notification via osascript. Errors are ignored by callers on purpose:
// a missing notification must never fail a run.
func Send(title, subtitle, body string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if len(body) > 240 {
		body = body[:237] + "..."
	}
	return exec.CommandContext(ctx, "/usr/bin/osascript",
		"-e", "on run argv",
		"-e", "display notification (item 3 of argv) with title (item 1 of argv) subtitle (item 2 of argv)",
		"-e", "end run",
		title, subtitle, body).Run()
}
