package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/config"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
)

func printRuns(runs []db.Run) {
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "RUN\tAUTOMATION\tSTATUS\tSTARTED\tTITLE\tSUMMARY")
	for _, r := range runs {
		status := r.Status
		if r.ReadAt == nil && (r.Status == db.RunPendingReview || r.Status == db.RunFailed) {
			status += " •"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", short(r.ID), r.AutomationID, status, when(&r.StartedAt), clip(r.InboxTitle, 40), clip(r.InboxSummary, 60))
	}
	w.Flush()
}

func short(id string) string {
	if len(id) > 13 {
		return id[:13]
	}
	return id
}

func clip(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len([]rune(s)) > n {
		return string([]rune(s)[:n-1]) + "…"
	}
	return s
}

func runsCmd() *cobra.Command {
	var limit int
	var statuses []string
	c := &cobra.Command{
		Use:   "runs [automation-id]",
		Short: "List run history",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			f := db.RunFilter{Limit: limit}
			if len(args) == 1 {
				f.AutomationID = args[0]
			}
			for _, s := range statuses {
				f.Statuses = append(f.Statuses, strings.ToUpper(s))
			}
			runs, err := d.ListRuns(f)
			if err != nil {
				return err
			}
			printRuns(runs)
			return nil
		},
	}
	c.Flags().IntVarP(&limit, "limit", "n", 25, "maximum rows")
	c.Flags().StringSliceVar(&statuses, "status", nil, "filter by status (pending_review, failed, archived, accepted, in_progress)")
	return c
}

func inboxCmd() *cobra.Command {
	var limit int
	c := &cobra.Command{
		Use:   "inbox",
		Short: "Runs waiting for review (pending and failed); • marks unread",
		RunE: func(*cobra.Command, []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			runs, err := d.ListRuns(db.RunFilter{Statuses: []string{db.RunPendingReview, db.RunFailed, db.RunInProgress}, Limit: limit})
			if err != nil {
				return err
			}
			if len(runs) == 0 {
				fmt.Println("Inbox is empty.")
				return nil
			}
			printRuns(runs)
			return nil
		},
	}
	c.Flags().IntVarP(&limit, "limit", "n", 30, "maximum rows")
	return c
}

func reviewCmd(action string) *cobra.Command {
	status := db.RunAccepted
	if action == "archive" {
		status = db.RunArchived
	}
	return &cobra.Command{
		Use:   action + " <run>...",
		Short: strings.ToUpper(action[:1]) + action[1:] + " runs (removes them from the inbox)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			for _, ref := range args {
				r, err := d.FindRun(ref)
				if err != nil {
					return err
				}
				reason := ""
				if status == db.RunArchived {
					reason = "user"
				}
				if err := d.SetRunStatus(r.ID, status, reason); err != nil {
					return err
				}
				fmt.Printf("%s → %s\n", short(r.ID), status)
			}
			return nil
		},
	}
}

// resolveRun accepts a run reference or an automation id (its latest run).
func resolveRun(d *db.DB, ref string) (db.Run, error) {
	if r, err := d.FindRun(ref); err == nil {
		return r, nil
	}
	if r, ok, err := d.LastRun(ref); err == nil && ok {
		return r, nil
	}
	return db.Run{}, fmt.Errorf("no run or automation %q", ref)
}

func logsCmd() *cobra.Command {
	var follow, events bool
	c := &cobra.Command{
		Use:   "logs <run|automation-id>",
		Short: "Show a run's final message (or event stream with -e; follow with -f)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			r, err := resolveRun(d, args[0])
			if err != nil {
				return err
			}
			_ = d.MarkRead(r.ID)
			fmt.Printf("%s  %s  %s\n%s — %s\n", r.AutomationID, r.Status, when(&r.StartedAt), r.InboxTitle, r.InboxSummary)
			if r.ThreadID != "" {
				fmt.Println("thread:", r.ThreadID)
			}
			if r.Error != "" {
				fmt.Println("error:", r.Error)
			}
			if r.RunDir == "" {
				if r.Imported {
					fmt.Println("(imported from the Codex app; open the thread with `cad open " + short(r.ID) + "`)")
				}
				return nil
			}
			fmt.Println("dir:", r.RunDir)
			fmt.Println(strings.Repeat("─", 60))
			if !events && !follow {
				if b, err := os.ReadFile(filepath.Join(r.RunDir, "last-message.md")); err == nil {
					fmt.Println(string(b))
					return nil
				}
			}
			return streamEvents(d, r, follow)
		},
	}
	c.Flags().BoolVarP(&follow, "follow", "f", false, "follow a running run")
	c.Flags().BoolVarP(&events, "events", "e", false, "print the event stream")
	return c
}

func streamEvents(d *db.DB, r db.Run, follow bool) error {
	path := filepath.Join(r.RunDir, "events.jsonl")
	var f *os.File
	var err error
	for i := 0; ; i++ {
		f, err = os.Open(path)
		if err == nil || !follow || i > 60 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	rd := bufio.NewReader(f)
	for {
		line, err := rd.ReadBytes('\n')
		if len(line) > 0 {
			printEvent(line)
		}
		if err == io.EOF {
			if !follow {
				return nil
			}
			cur, _ := d.FindRun(r.ID)
			if cur.Status != db.RunInProgress {
				fmt.Printf("\n[%s] %s — %s\n", cur.Status, cur.InboxTitle, cur.InboxSummary)
				return nil
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
	}
}

func printEvent(line []byte) {
	var ev struct {
		Type     string `json:"type"`
		ThreadID string `json:"thread_id"`
		Item     struct {
			Type             string `json:"type"`
			Text             string `json:"text"`
			Command          string `json:"command"`
			AggregatedOutput string `json:"aggregated_output"`
			Message          string `json:"message"`
			Server           string `json:"server"`
			Tool             string `json:"tool"`
		} `json:"item"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	switch ev.Type {
	case "thread.started":
		fmt.Println("● thread", ev.ThreadID)
	case "item.started":
		if ev.Item.Type == "command_execution" {
			fmt.Println("$", clip(ev.Item.Command, 200))
		}
	case "item.completed":
		switch ev.Item.Type {
		case "agent_message":
			fmt.Println("\n" + ev.Item.Text + "\n")
		case "reasoning":
			fmt.Println("…", clip(ev.Item.Text, 160))
		case "command_execution":
			if out := strings.TrimSpace(ev.Item.AggregatedOutput); out != "" {
				fmt.Println("  ", clip(out, 300))
			}
		case "mcp_tool_call":
			fmt.Printf("⚙ %s.%s\n", ev.Item.Server, ev.Item.Tool)
		case "error":
			fmt.Println("! ", clip(ev.Item.Message, 200))
		}
	case "turn.completed":
		fmt.Println("✓ turn completed")
	case "turn.failed":
		fmt.Println("✗ turn failed:", ev.Error.Message)
	}
}

func openCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "open <run|automation-id>",
		Short: "Open a run's thread interactively with `codex resume`",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			r, err := resolveRun(d, args[0])
			if err != nil {
				d.Close()
				return err
			}
			_ = d.MarkRead(r.ID)
			d.Close()
			if r.ThreadID == "" {
				return fmt.Errorf("run has no thread id")
			}
			if a, err := automation.DefaultStore().Get(r.AutomationID); err == nil && a.IsHeartbeat() {
				fmt.Println("Note: this is a heartbeat thread; avoid typing in it while a heartbeat is due.")
			}
			cfg, _ := config.Load()
			codex, err := cfg.Codex()
			if err != nil {
				return err
			}
			if r.Cwd != "" {
				_ = os.Chdir(r.Cwd)
			}
			return syscall.Exec(codex, []string{"codex", "resume", r.ThreadID}, os.Environ())
		},
	}
}
