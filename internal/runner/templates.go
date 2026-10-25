package runner

import (
	_ "embed"
	"fmt"
	"strings"
	"time"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
)

// These templates are copied verbatim from the Codex desktop app bundle.
var (
	//go:embed templates/cron_developer_instructions.md
	cronDeveloperInstructions string
	//go:embed templates/heartbeat_developer_instructions.md
	heartbeatDeveloperInstructions string
	//go:embed templates/heartbeat_message.md
	heartbeatMessage string
)

const codexMemoryLine = "use the memory file at `$CODEX_HOME/automations/<automation_id>/memory.md`"

const managementSection = `## Managing this automation

This automation is run by cad (Codex Automation Daemon), not the Codex desktop app.
- The ` + "`automation_update`" + ` tool (MCP server ` + "`cad`" + `) supports modes view, create, update, delete, suggested_create and suggested_update, with the same fields as the desktop app.
- ` + "`set_thread_archived`" + ` (MCP server ` + "`cad`" + `) archives this run when there is nothing worth reviewing.
- Shell fallback: ` + "`cad show <id>`, `cad pause <id>`, `cad delete <id>`, `cad update <id> --rrule ... --prompt ...`" + `.`

// CronDeveloperInstructions builds the developer instructions for a cron run.
func CronDeveloperInstructions(memoryRoot string, projectless *ProjectlessDir) string {
	base := strings.Replace(strings.TrimSpace(cronDeveloperInstructions), codexMemoryLine,
		"use the memory file given by `Automation memory:` in the message (`"+memoryRoot+"/<automation_id>/memory.md`)", 1)
	parts := []string{base}
	if projectless != nil {
		parts = append(parts, projectlessSection(projectless))
	}
	parts = append(parts, managementSection)
	return strings.Join(parts, "\n\n")
}

// HeartbeatDeveloperInstructions builds the developer instructions for a heartbeat turn.
func HeartbeatDeveloperInstructions() string {
	return strings.TrimSpace(heartbeatDeveloperInstructions) + "\n\n" + managementSection
}

// CronMessage builds the user message, identical to the Codex app's.
func CronMessage(a *automation.Automation, memoryPath string, lastRunAt *int64) string {
	last := "never"
	if lastRunAt != nil {
		last = fmt.Sprintf("%s (%d)", time.UnixMilli(*lastRunAt).UTC().Format("2006-01-02T15:04:05.000Z"), *lastRunAt)
	}
	return fmt.Sprintf("Automation: %s\nAutomation ID: %s\nAutomation memory: %s\nLast run: %s\n\n%s",
		a.Name, a.ID, memoryPath, last, a.Prompt)
}

// HeartbeatMessage builds the <heartbeat> envelope.
func HeartbeatMessage(a *automation.Automation, now time.Time) string {
	r := strings.NewReplacer(
		"{{AUTOMATION_ID}}", a.ID,
		"{{NOW_ISO}}", now.UTC().Format("2006-01-02T15:04:05.000Z"),
		"{{AUTOMATION_PROMPT}}", a.Prompt,
	)
	return r.Replace(heartbeatMessage)
}

func projectlessSection(p *ProjectlessDir) string {
	lines := []string{
		"### Projectless Chat",
		"This projectless thread starts in a generated directory under the user's Documents/Codex folder.",
		"The generated directory name is only a filesystem identifier. Do not infer the user's language, locale, or preferences from its name or path, even if it resembles a language code such as 'ru'.",
		"Prefer answering inline in chat unless using local files would make the result more useful.",
	}
	if p.Outputs != p.Cwd {
		lines = append(lines,
			"Use work/ for intermediate files, scratch analysis, scripts, drafts, and temporary assets. Use "+p.Outputs+" only for user-facing deliverables that should appear as outputs.",
			"When referring to saved deliverables in the final response, link only files from "+p.Outputs+".")
	} else {
		lines = append(lines, "When using local files for this projectless thread, write scratch files, drafts, generated assets, and other outputs under "+p.Outputs+".")
	}
	lines = append(lines, "Do not write directly in the home directory unless the user explicitly asks.")
	return strings.Join(lines, "\n")
}
