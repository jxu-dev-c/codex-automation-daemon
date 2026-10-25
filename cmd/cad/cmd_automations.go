package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jasonxu/codex-automation-daemon/internal/api"
	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/config"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/ops"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
	"github.com/jasonxu/codex-automation-daemon/internal/runner"
	"github.com/jasonxu/codex-automation-daemon/internal/schedule"
)

func listCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List automations",
		RunE: func(*cobra.Command, []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			list, errs := automation.DefaultStore().List()
			states, _ := d.AllStates()
			w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tKIND\tSTATUS\tSCHEDULE\tNEXT RUN\tLAST RESULT")
			for _, a := range list {
				st := states[a.ID]
				last := "-"
				if r, ok, _ := d.LastRun(a.ID); ok {
					last = fmt.Sprintf("%s %s", r.Status, when(&r.StartedAt))
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", a.ID, a.Kind, a.Status, schedule.Describe(a.RRule), when(st.NextRunAt), last)
			}
			w.Flush()
			for _, e := range errs {
				fmt.Fprintln(os.Stderr, "invalid:", e.Error())
			}
			if len(list) == 0 {
				fmt.Println("\nNo automations yet. Import from Codex with `cad migrate` or add one with `cad create`.")
			}
			return nil
		},
	}
}

func showCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <id>",
		Short: "Show an automation, its schedule and recent runs",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			a, err := automation.DefaultStore().Get(args[0])
			if err != nil {
				return err
			}
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			b, _ := a.Encode()
			fmt.Printf("%s\n", b)
			st, _, _ := d.GetState(a.ID)
			fmt.Println("Schedule: ", schedule.Describe(a.RRule))
			fmt.Println("Next run: ", when(st.NextRunAt))
			fmt.Println("Last run: ", when(st.LastRunAt))
			fmt.Println("Memory:   ", automation.MemoryPath(a.ID))
			salt := schedule.LoadSalt(paths.JitterSalt())
			if a.Active() {
				fmt.Print("Upcoming:  ")
				for i, t := range schedule.Upcoming(a.ID, a.RRule, a.IsHeartbeat(), time.Now(), salt, 3) {
					if i > 0 {
						fmt.Print(", ")
					}
					fmt.Print(t.Format("Mon Jan 2 15:04:05"))
				}
				fmt.Println()
			}
			runs, _ := d.ListRuns(db.RunFilter{AutomationID: a.ID, Limit: 5})
			if len(runs) > 0 {
				fmt.Println("\nRecent runs:")
				printRuns(runs)
			}
			return nil
		},
	}
}

// scheduleFlags is shared by create and update.
type scheduleFlags struct {
	rrule, every, daily, weekdays, weekly string
}

func (s *scheduleFlags) add(c *cobra.Command) {
	c.Flags().StringVar(&s.rrule, "rrule", "", "raw RRULE (no DTSTART), e.g. RRULE:FREQ=WEEKLY;BYHOUR=9;BYMINUTE=0;BYDAY=MO")
	c.Flags().StringVar(&s.every, "every", "", "interval, e.g. 10m (heartbeat) or 4h")
	c.Flags().StringVar(&s.daily, "daily", "", "every day at HH:MM")
	c.Flags().StringVar(&s.weekdays, "weekdays", "", "Monday–Friday at HH:MM")
	c.Flags().StringVar(&s.weekly, "weekly", "", "days@HH:MM, e.g. MO,WE@09:00")
}

func (s *scheduleFlags) rule() (*string, error) {
	var r string
	var err error
	n := 0
	for _, v := range []string{s.rrule, s.every, s.daily, s.weekdays, s.weekly} {
		if v != "" {
			n++
		}
	}
	if n > 1 {
		return nil, fmt.Errorf("use only one of --rrule, --every, --daily, --weekdays, --weekly")
	}
	switch {
	case s.rrule != "":
		r = s.rrule
	case s.every != "":
		r, err = schedule.Every(s.every)
	case s.daily != "":
		r, err = schedule.Weekly("daily", s.daily)
	case s.weekdays != "":
		r, err = schedule.Weekly("weekdays", s.weekdays)
	case s.weekly != "":
		r, err = schedule.ParseWeeklySpec(s.weekly)
	default:
		return nil, nil
	}
	return &r, err
}

type specFlags struct {
	sched                                  scheduleFlags
	name, prompt, promptFile, kind, thread string
	model, effort, notify, env, project    string
	cwds                                   []string
	projectless, paused                    bool
}

func (f *specFlags) add(c *cobra.Command) {
	f.sched.add(c)
	c.Flags().StringVar(&f.name, "name", "", "display name")
	c.Flags().StringVar(&f.prompt, "prompt", "", "prompt text")
	c.Flags().StringVar(&f.promptFile, "prompt-file", "", "read the prompt from a file (- for stdin)")
	c.Flags().StringVar(&f.kind, "kind", "", "cron (new thread per run) or heartbeat (resume --thread)")
	c.Flags().StringVar(&f.thread, "thread", "", "heartbeat target thread id")
	c.Flags().StringVar(&f.model, "model", "", "model, e.g. gpt-6.1-sol")
	c.Flags().StringVar(&f.effort, "effort", "", "reasoning effort (low, medium, high, xhigh …)")
	c.Flags().StringVar(&f.notify, "notify", "", "all or failed_runs_only")
	c.Flags().StringVar(&f.env, "env", "", "execution environment: local or worktree")
	c.Flags().StringVar(&f.project, "project", "", "Codex project id (target = project)")
	c.Flags().StringSliceVar(&f.cwds, "cwd", nil, "working folder (repeatable); omit for projectless")
	c.Flags().BoolVar(&f.projectless, "projectless", false, "run in a fresh ~/Documents/Codex/<date>/<slug> folder")
	c.Flags().BoolVar(&f.paused, "paused", false, "create or set PAUSED")
}

func (f *specFlags) spec(c *cobra.Command) (ops.Spec, error) {
	var s ops.Spec
	ch := func(n string) bool { return c.Flags().Changed(n) }
	r, err := f.sched.rule()
	if err != nil {
		return s, err
	}
	s.RRule = r
	if ch("name") {
		s.Name = &f.name
	}
	if ch("prompt") {
		s.Prompt = &f.prompt
	}
	if ch("prompt-file") {
		var b []byte
		if f.promptFile == "-" {
			b, err = readAll(os.Stdin)
		} else {
			b, err = os.ReadFile(f.promptFile)
		}
		if err != nil {
			return s, err
		}
		p := strings.TrimRight(string(b), "\n")
		s.Prompt = &p
	}
	if ch("kind") {
		s.Kind = &f.kind
	}
	if ch("thread") {
		s.TargetThreadID = &f.thread
	}
	if ch("model") {
		s.Model = &f.model
	}
	if ch("effort") {
		s.ReasoningEffort = &f.effort
	}
	if ch("notify") {
		s.NotificationPolicy = &f.notify
	}
	if ch("env") {
		s.ExecutionEnvironment = &f.env
	}
	if ch("project") {
		s.ProjectID = &f.project
	}
	if ch("cwd") {
		s.Cwds = &f.cwds
	}
	if f.projectless {
		empty := []string{}
		s.Cwds = &empty
	}
	if ch("paused") {
		st := automation.StatusActive
		if f.paused {
			st = automation.StatusPaused
		}
		s.Status = &st
	}
	return s, nil
}

func createCmd() *cobra.Command {
	var f specFlags
	c := &cobra.Command{
		Use:   "create",
		Short: "Create an automation",
		Example: `  cad create --name "Daily brief" --daily 20:00 --prompt-file brief.md --model gpt-6.1-sol --effort high
  cad create --name "Watch PR CI" --kind heartbeat --thread 01a1... --every 10m --prompt "Check CI; notify when green"
  cad create --name "Repo triage" --cwd ~/code/app --weekdays 09:00 --prompt "Triage new issues"`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := f.spec(cmd)
			if err != nil {
				return err
			}
			a, err := ops.Create(automation.DefaultStore(), s)
			if err != nil {
				return err
			}
			api.ReloadQuietly()
			fmt.Printf("Created %s (%s, %s) — %s\n", a.ID, a.Kind, a.Status, schedule.Describe(a.RRule))
			return nil
		},
	}
	f.add(c)
	return c
}

func updateCmd() *cobra.Command {
	var f specFlags
	c := &cobra.Command{
		Use:   "update <id>",
		Short: "Change fields of an automation",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := f.spec(cmd)
			if err != nil {
				return err
			}
			a, err := ops.Update(automation.DefaultStore(), args[0], s)
			if err != nil {
				return err
			}
			api.ReloadQuietly()
			fmt.Printf("Updated %s (%s) — %s\n", a.ID, a.Status, schedule.Describe(a.RRule))
			return nil
		},
	}
	f.add(c)
	return c
}

func editCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "edit <id>",
		Short: "Edit an automation.toml in $EDITOR (validated before saving)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			store := automation.DefaultStore()
			a, err := store.Get(args[0])
			if err != nil {
				return err
			}
			b, _ := a.Encode()
			out, err := editInEditor(b, ".toml")
			if err != nil {
				return err
			}
			if bytes.Equal(out, b) {
				fmt.Println("No changes.")
				return nil
			}
			n, err := automation.Parse(out)
			if err != nil {
				return fmt.Errorf("not saved: %w", err)
			}
			if n.ID != a.ID {
				return fmt.Errorf("not saved: id cannot change (%s → %s)", a.ID, n.ID)
			}
			if err := ops.ValidateRRule(n.RRule); err != nil {
				return fmt.Errorf("not saved: %w", err)
			}
			if err := store.Save(n); err != nil {
				return fmt.Errorf("not saved: %w", err)
			}
			api.ReloadQuietly()
			fmt.Println("Saved", n.ID)
			return nil
		},
	}
}

func editInEditor(content []byte, ext string) ([]byte, error) {
	f, err := os.CreateTemp("", "cad-edit-*"+ext)
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(content); err != nil {
		return nil, err
	}
	f.Close()
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "vi"
	}
	cmd := exec.Command("/bin/sh", "-c", editor+` "$1"`, "sh", f.Name())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("editor: %w", err)
	}
	return os.ReadFile(f.Name())
}

func statusChangeCmd(name, status string) *cobra.Command {
	return &cobra.Command{
		Use:   name + " <id>...",
		Short: strings.ToUpper(name[:1]) + name[1:] + " automations",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			for _, id := range args {
				if _, err := ops.SetStatus(automation.DefaultStore(), id, status); err != nil {
					return err
				}
				fmt.Printf("%s → %s\n", id, status)
			}
			api.ReloadQuietly()
			return nil
		},
	}
}

func deleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "delete <id>...",
		Aliases: []string{"rm"},
		Short:   "Delete automations (moved to ~/.cad/trash with their memory)",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			for _, id := range args {
				if err := automation.DefaultStore().Delete(id); err != nil {
					return err
				}
				fmt.Println("Deleted", id)
			}
			api.ReloadQuietly()
			return nil
		},
	}
}

func runCmd() *cobra.Command {
	var fg bool
	c := &cobra.Command{
		Use:   "run <id>",
		Short: "Run an automation now (via the daemon, or in the foreground with -f)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			id := args[0]
			client := api.New()
			if !fg && client.Running() {
				if err := client.RunNow(id); err != nil {
					return err
				}
				fmt.Printf("Started %s. Follow with: cad logs %s -f\n", id, id)
				return nil
			}
			if !fg {
				fmt.Println("Daemon not running; running in the foreground.")
			}
			return runForeground(id)
		},
	}
	c.Flags().BoolVarP(&fg, "foreground", "f", false, "run in this terminal instead of the daemon")
	return c
}

func runForeground(id string) error {
	a, err := automation.DefaultStore().Get(id)
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	d, err := openDB()
	if err != nil {
		return err
	}
	defer d.Close()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, _, _ := d.GetState(id)
	runs, err := newRunner(cfg, d, log).Run(ctx, a, runner.TriggerRunNow, st.LastRunAt)
	for _, r := range runs {
		fmt.Printf("\n%s  %s\n  %s\n  thread: %s\n  run dir: %s\n", r.Status, r.InboxTitle, r.InboxSummary, r.ThreadID, r.RunDir)
		if r.Error != "" {
			fmt.Println("  error:", r.Error)
		}
	}
	return err
}

func cancelCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <id>",
		Short: "Stop an automation's in-flight run",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			ok, err := api.New().Cancel(args[0])
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%s is not running", args[0])
			}
			fmt.Println("Cancelled", args[0])
			return nil
		},
	}
}

func readAll(f *os.File) ([]byte, error) {
	var b bytes.Buffer
	_, err := b.ReadFrom(f)
	return b.Bytes(), err
}

// when formats an epoch-ms time relative to now.
func when(ms *int64) string {
	if ms == nil || *ms == 0 {
		return "-"
	}
	t := time.UnixMilli(*ms)
	d := time.Until(t)
	rel := ""
	switch {
	case d > 0:
		rel = "in " + shortDur(d)
	default:
		rel = shortDur(-d) + " ago"
	}
	layout := "Jan 2 15:04"
	if t.YearDay() == time.Now().YearDay() && t.Year() == time.Now().Year() {
		layout = "15:04"
	}
	return fmt.Sprintf("%s (%s)", t.Format(layout), rel)
}

func shortDur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
