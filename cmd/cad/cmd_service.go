package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jasonxu/codex-automation-daemon/internal/api"
	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/config"
	"github.com/jasonxu/codex-automation-daemon/internal/launchd"
	"github.com/jasonxu/codex-automation-daemon/internal/migrate"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
	"github.com/jasonxu/codex-automation-daemon/internal/runner"
)

func installCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Install and start the launchd agent (" + launchd.Label + ")",
		RunE: func(*cobra.Command, []string) error {
			if err := paths.EnsureDirs(); err != nil {
				return err
			}
			bin := selfPath()
			if strings.Contains(bin, "go-build") {
				return fmt.Errorf("refusing to install a `go run` binary (%s); build it first (make install)", bin)
			}
			pathEnv := launchd.LoginPath()
			env := map[string]string{"PATH": pathEnv, "HOME": os.Getenv("HOME")}
			for _, k := range []string{"CODEX_HOME", "CAD_HOME", "LANG"} {
				if v := os.Getenv(k); v != "" {
					env[k] = v
				}
			}
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			if cfg.CodexPath == "" {
				if p, err := lookPathIn("codex", pathEnv); err == nil {
					cfg.CodexPath = p
				}
			}
			if err := config.Save(cfg); err != nil {
				return err
			}
			if err := launchd.Install(bin, env); err != nil {
				return err
			}
			fmt.Printf("Installed %s\n  binary: %s\n  codex:  %s\n  logs:   %s\n",
				launchd.PlistPath(), bin, cfg.CodexPath, filepath.Join(paths.Logs(), "daemon.log"))
			if l := launchd.LauncherPath(); l != "" {
				fmt.Printf("  launcher: %s (grant Full Disk Access / Automation to \"CadDaemon\")\n", l)
			} else {
				fmt.Println("  launcher: none (run `make install` to add CadDaemon.app for stable macOS permissions)")
			}
			for i := 0; i < 20; i++ {
				if api.New().Running() {
					fmt.Println("Daemon is running.")
					return nil
				}
				time.Sleep(250 * time.Millisecond)
			}
			fmt.Println("Agent loaded, but the daemon has not answered yet; check `cad status` and the log.")
			return nil
		},
	}
}

func lookPathIn(name, pathEnv string) (string, error) {
	for _, dir := range filepath.SplitList(pathEnv) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found in PATH", name)
}

func uninstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Stop and remove the launchd agent (automations and history are kept)",
		RunE: func(*cobra.Command, []string) error {
			if err := launchd.Uninstall(true); err != nil {
				return err
			}
			fmt.Println("Removed", launchd.PlistPath())
			return nil
		},
	}
}

func restartCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "restart",
		Short: "Restart the launchd agent",
		RunE:  func(*cobra.Command, []string) error { return launchd.Restart() },
	}
}

func statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show daemon status",
		RunE: func(*cobra.Command, []string) error {
			s, err := api.New().Status()
			if err != nil {
				fmt.Println("Daemon: not running (" + err.Error() + ")")
				if _, err := os.Stat(launchd.PlistPath()); err != nil {
					fmt.Println("Launch agent: not installed — run `cad install`")
				} else {
					fmt.Println("Launch agent: installed at", launchd.PlistPath())
				}
				return nil
			}
			fmt.Printf("Daemon: running (pid %d, %s, up %s)\n", s.PID, s.Version, time.Since(time.UnixMilli(s.StartedAt)).Round(time.Second))
			fmt.Printf("Automations: %d (%d active)\n", s.Automations, s.Active)
			fmt.Printf("Max RSS: %.1f MB\n", float64(s.RSSBytes)/1e6)
			if len(s.InFlight) > 0 {
				fmt.Println("Running now:", strings.Join(s.InFlight, ", "))
			}
			for _, e := range s.LoadErrors {
				fmt.Println("Load error:", e)
			}
			return nil
		},
	}
}

func doctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check the installation and every automation for problems",
		RunE: func(*cobra.Command, []string) error {
			ok := func(good bool, msg string) {
				mark := "✓"
				if !good {
					mark = "✗"
				}
				fmt.Println(mark, msg)
			}
			cfg, err := config.Load()
			ok(err == nil, "config "+paths.ConfigFile())
			codex, err := cfg.Codex()
			if err == nil {
				out, _ := exec.Command(codex, "--version").Output()
				ok(true, "codex "+codex+" ("+strings.TrimSpace(string(out))+")")
			} else {
				ok(false, "codex CLI not found: "+err.Error())
			}
			_, err = os.Stat(launchd.PlistPath())
			ok(err == nil, "launch agent "+launchd.PlistPath())
			ok(api.New().Running(), "daemon answering on "+paths.Socket())

			store := automation.DefaultStore()
			list, errs := store.List()
			for _, e := range errs {
				ok(false, "automation "+e.Error())
			}
			codexStore := automation.Store{Dir: paths.CodexAutomations()}
			for _, a := range list {
				problems := []string{}
				if a.IsHeartbeat() {
					if runner.FindRollout(a.TargetThreadID) == "" {
						problems = append(problems, "target thread rollout not found")
					}
				}
				if a.Model != "" && !runner.KnownModel(a.Model) {
					problems = append(problems, fmt.Sprintf("model %q unavailable (falls back to default)", a.Model))
				}
				if strings.Contains(a.Prompt, "app://connector_") {
					problems = append(problems, "uses desktop app connector links")
				}
				if c, err := codexStore.Get(a.ID); err == nil && c.Active() && a.Active() {
					problems = append(problems, "ALSO ACTIVE in the Codex app — it may run twice (run `cad migrate`)")
				}
				msg := fmt.Sprintf("%s [%s %s]", a.ID, a.Kind, a.Status)
				if len(problems) > 0 {
					msg += ": " + strings.Join(problems, "; ")
				}
				ok(len(problems) == 0, msg)
			}
			if runner.CodexAppRunning() {
				fmt.Println("i Codex desktop app is running; heartbeats skip threads it touched in the last 2 minutes")
			}
			return nil
		},
	}
}

func migrateCmd() *cobra.Command {
	var opts migrate.Options
	c := &cobra.Command{
		Use:   "migrate",
		Short: "Import the Codex app's automations, history and schedule, and pause them in the app",
		RunE: func(*cobra.Command, []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			rep, err := migrate.Migrate(d, opts)
			printMigration(rep)
			if err != nil {
				return err
			}
			if !opts.DryRun {
				api.ReloadQuietly()
			}
			return nil
		},
	}
	c.Flags().BoolVar(&opts.DryRun, "dry-run", false, "show what would happen without changing anything")
	c.Flags().BoolVar(&opts.Force, "force", false, "overwrite automations already imported into cad")
	c.Flags().BoolVar(&opts.NoPause, "no-pause", false, "copy only; do not pause the automations in the Codex app")
	return c
}

func printMigration(rep migrate.Report) {
	if rep.DryRun {
		fmt.Println("DRY RUN — nothing was changed.")
	}
	if rep.AppRunning {
		fmt.Println("Note: the Codex desktop app is running. It re-reads automation files every 30 s, so the pause takes effect on its next tick;")
		fmt.Println("      avoid editing these automations in the app afterwards (app edits do not sync to cad).")
	}
	fmt.Println()
	for _, it := range rep.Items {
		next := "-"
		if it.NextRunAt != nil {
			next = time.UnixMilli(*it.NextRunAt).Format("Mon Jan 2 15:04:05")
		}
		fmt.Printf("%-44s %-9s %-6s %-26s next=%s runs=%d\n", it.ID, it.Kind, it.Status, it.Action, next, it.Runs)
		for _, n := range it.Notes {
			fmt.Println("    ·", n)
		}
	}
	fmt.Println()
	if len(rep.PausedCodex) > 0 {
		verb := "Paused"
		if rep.DryRun {
			verb = "Would pause"
		}
		fmt.Printf("%s in the Codex app: %s\n", verb, strings.Join(rep.PausedCodex, ", "))
	}
	if rep.BackupDir != "" {
		fmt.Println("Backup:", rep.BackupDir)
		fmt.Println("Run history imported:", rep.RunsImported)
		fmt.Println("Undo with: cad restore")
	}
}

func restoreCmd() *cobra.Command {
	var dry bool
	c := &cobra.Command{
		Use:   "restore",
		Short: "Hand automations back to the Codex app (re-activate there, pause in cad)",
		RunE: func(*cobra.Command, []string) error {
			rep, err := migrate.Restore(dry)
			if err != nil {
				return err
			}
			fmt.Println("Re-activated in Codex:", strings.Join(rep.Reactivated, ", "))
			fmt.Println("Paused in cad:", strings.Join(rep.PausedInCad, ", "))
			if !dry {
				api.ReloadQuietly()
			}
			return nil
		},
	}
	c.Flags().BoolVar(&dry, "dry-run", false, "show what would happen")
	return c
}
