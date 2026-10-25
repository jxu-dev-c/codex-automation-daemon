// Command cad is the Codex Automation Daemon: a launchd agent that runs Codex
// desktop-app style automations with `codex exec`, plus its CLI and TUI.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/jasonxu/codex-automation-daemon/internal/automation"
	"github.com/jasonxu/codex-automation-daemon/internal/config"
	"github.com/jasonxu/codex-automation-daemon/internal/daemon"
	"github.com/jasonxu/codex-automation-daemon/internal/db"
	"github.com/jasonxu/codex-automation-daemon/internal/mcp"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
	"github.com/jasonxu/codex-automation-daemon/internal/runner"
	"github.com/jasonxu/codex-automation-daemon/internal/shellenv"
	"github.com/jasonxu/codex-automation-daemon/internal/tui"
)

var version = "dev"

func main() {
	root := &cobra.Command{
		Use:           "cad",
		Short:         "Codex Automation Daemon — run Codex automations headlessly with launchd",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if term.IsTerminal(int(os.Stdout.Fd())) {
				return runTUI()
			}
			return cmd.Help()
		},
	}
	root.AddCommand(
		daemonCmd(), mcpCmd(), tuiCmd(), versionCmd(),
		installCmd(), uninstallCmd(), restartCmd(), statusCmd(), doctorCmd(),
		listCmd(), showCmd(), createCmd(), updateCmd(), editCmd(),
		statusChangeCmd("pause", automation.StatusPaused), statusChangeCmd("resume", automation.StatusActive),
		deleteCmd(), runCmd(), cancelCmd(),
		runsCmd(), inboxCmd(), reviewCmd("accept"), reviewCmd("archive"), logsCmd(), openCmd(),
		migrateCmd(), restoreCmd(),
	)
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "cad:", err)
		os.Exit(1)
	}
}

func openDB() (*db.DB, error) {
	if err := paths.EnsureDirs(); err != nil {
		return nil, err
	}
	return db.Open(paths.DB())
}

func selfPath() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func newRunner(cfg config.Config, d *db.DB, log *slog.Logger) *runner.Runner {
	return &runner.Runner{Cfg: cfg, DB: d, CadPath: selfPath(), Log: log}
}

func versionCmd() *cobra.Command {
	return &cobra.Command{Use: "version", Short: "Print the cad version", Run: func(*cobra.Command, []string) {
		fmt.Println("cad", version)
	}}
}

func tuiCmd() *cobra.Command {
	return &cobra.Command{Use: "tui", Short: "Open the terminal UI", RunE: func(*cobra.Command, []string) error { return runTUI() }}
}

func runTUI() error {
	d, err := openDB()
	if err != nil {
		return err
	}
	defer d.Close()
	return tui.Run(d)
}

func mcpCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "mcp",
		Short:  "Serve the automation_update MCP tool over stdio (used by runs)",
		Hidden: true,
		RunE:   func(*cobra.Command, []string) error { return mcp.Serve(os.Stdin, os.Stdout) },
	}
}

func daemonCmd() *cobra.Command {
	var verbose bool
	c := &cobra.Command{
		Use:   "daemon",
		Short: "Run the scheduler in the foreground (launchd runs this)",
		RunE: func(*cobra.Command, []string) error {
			level := slog.LevelInfo
			if verbose {
				level = slog.LevelDebug
			}
			log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
			// Keep the idle daemon small: it only schedules and supervises.
			debug.SetGCPercent(50)
			debug.SetMemoryLimit(32 << 20)
			if err := paths.EnsureDirs(); err != nil {
				return err
			}
			unlock, err := lockFile(filepath.Join(paths.Home(), "daemon.lock"))
			if err != nil {
				return err
			}
			defer unlock()
			cfg, err := config.Load()
			if err != nil {
				return fmt.Errorf("config: %w", err)
			}
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			if codex, err := cfg.Codex(); err != nil {
				log.Warn("codex CLI not found; runs will fail until it is", "err", err)
			} else {
				log.Info("starting", "version", version, "codex", codex, "home", paths.Home())
			}
			r := newRunner(cfg, d, log)
			r.ShellEnv = cfg.ShellEnv
			if env, err := shellenv.Capture(20 * time.Second); err != nil {
				log.Warn("could not load login-shell environment", "err", err)
			} else {
				log.Info("login-shell environment is loaded before each run", "vars", len(env))
			}
			dm := daemon.New(cfg, automation.DefaultStore(), d, r, log)

			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			hup := make(chan os.Signal, 1)
			signal.Notify(hup, syscall.SIGHUP)
			go func() {
				for range hup {
					dm.Reload()
				}
			}()
			go func() {
				if err := dm.Serve(ctx, paths.Socket(), version); err != nil {
					log.Error("api server", "err", err)
				}
			}()
			return dm.Run(ctx)
		},
	}
	c.Flags().BoolVar(&verbose, "debug", false, "verbose logging")
	return c
}

// lockFile takes an exclusive flock so only one daemon runs.
func lockFile(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another cad daemon is already running")
	}
	_ = f.Truncate(0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}
