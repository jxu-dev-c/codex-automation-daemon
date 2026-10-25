# cad — Codex Automation Daemon

A small launchd agent that runs **Codex desktop-app automations headlessly** with `codex exec`, so they fire on schedule even when the Codex app is closed. It reproduces the app's scheduler, prompts and inbox one-to-one, and adds a CLI and a terminal UI.

- One static Go binary. When idle it uses about 13 MB of physical memory and about 0% CPU (one 30-second wall-clock tick).
- Automations use the app's file format: `~/.cad/automations/<id>/automation.toml` plus `memory.md`.
- `cad migrate` takes over your existing Codex automations, and `cad restore` hands them back.

## Install

```sh
make install          # builds, copies to ~/.local/bin/cad, installs + starts the LaunchAgent
cad migrate --dry-run # preview the takeover
cad migrate           # import + pause the originals in the Codex app
cad doctor
cad                   # TUI
```

`cad install` writes `~/Library/LaunchAgents/com.jasonxu.cad.plist`, which uses `RunAtLoad`, `KeepAlive` and `ProcessType=Adaptive`. Logs go to `~/.cad/logs/daemon.log`.

### macOS permissions

`make install` also installs `~/Applications/CadDaemon.app`, a tiny launcher app with the stable bundle ID `com.jasonxu.cad`. launchd starts it, and it runs `cad daemon` as its child. macOS attributes privacy permissions to the launcher, and every run inherits them:
- **Full Disk Access:** add CadDaemon in System Settings → Privacy & Security → Full Disk Access. This is needed for `imsg` and the Messages database.
- **Automation:** click **OK** on the "CadDaemon wants to control Messages" pop-up.

You grant these once. `make install` replaces the launcher only when it changes, so rebuilding `cad` doesn't reset them. To reset just this app: `tccutil reset All com.jasonxu.cad`.

### Shell environment

launchd agents don't see variables exported in your shell. Before **every run**, cad loads your login shell (`zsh -lic`, which reads `~/.zprofile` and `~/.zshrc`) and passes that environment to `codex`. A new `export` in `~/.zshrc` (API keys, PATs) applies on the next run, with no restart needed. Secrets stay in memory and are never written to the plist. Set `shell_env = false` in `~/.cad/config.toml` to turn this off.

## How it mirrors the Codex app

The behavior was read from the installed app bundle (`ChatGPT.app/Contents/Resources/app.asar`) and its state database.

| Codex app | cad |
|---|---|
| 30 s scheduler tick, ≤3 runs per tick, ≥60 s between runs of one automation | same constants (`internal/daemon`) |
| RRULE in local wall-clock time, implicit DTSTART = now (seconds zeroed) | `internal/schedule` (golden-tested against the app's own `next_run_at`) |
| Jitter `sha256("salt:id:ms")[0:4] % 120` s for hourly/daily/weekly rules | same, and `migrate` copies `.run-jitter-salt` so times match exactly |
| Missed runs (Mac asleep or app closed) collapse into one catch-up run | same |
| Cron: new thread, `threadSource=automation`, fixed developer instructions, `Automation:/ID:/memory:/Last run:` header | `codex exec --thread-source automation -c developer_instructions=…` with the verbatim template |
| Projectless runs in `~/Documents/Codex/<date>/<slug>` with `outputs/` and `work/` | same |
| `::inbox-item{title summary}` → inbox; `set_thread_archived` → auto-archive | parsed from `-o last-message.md`; `set_thread_archived` comes from cad's MCP server |
| Heartbeat: resume `target_thread_id` with the `<heartbeat>` envelope; skip if busy; cooldown `max(last run, thread activity) + interval` | `codex exec resume <thread>`; busy check reads the rollout's last `task_*` event |
| `<decision>NOTIFY/DONT_NOTIFY</decision>`; `failed_runs_only` | same notification rules; macOS notification via `osascript` |
| `automation_update` dynamic tool (view/create/update/delete/suggested_*) | cad MCP server (`cad mcp`) injected into every run, with the same schema and rules (no DTSTART, one active heartbeat per thread) |
| Approval `never`, your saved sandbox (full access here) | `--dangerously-bypass-approvals-and-sandbox` |

Differences:
- `memory.md` lives in `~/.cad/automations/<id>/`. The run message gives its absolute path, and `restore` copies it back.
- Desktop-only connectors (`app://connector_…`) depend on the CLI having them; `cad doctor` flags them.
- An unknown or retired model falls back to the default model, as the app does.

## Commands

```
cad list | show <id> | create | update <id> | edit <id> | pause | resume | delete
cad run <id> [-f] | cancel <id>
cad inbox | runs [<id>] | logs <run|id> [-f|-e] | accept | archive | open <run|id>
cad status | doctor | install | uninstall | restart
cad migrate [--dry-run] [--force] [--no-pause] | restore [--dry-run]
cad tui
```

Schedule shortcuts: `--daily 20:00`, `--weekdays 09:00`, `--weekly MO,WE@09:00`, `--every 10m` (heartbeat) or `--every 4h`, or a raw `--rrule`.

Examples:

```sh
cad create --name "Daily brief" --daily 20:00 --prompt-file brief.md --model gpt-6.1-sol --effort high
cad create --name "Watch PR CI" --kind heartbeat --thread 01a1... --every 10m --prompt "Notify when CI is green"
cad create --name "Repo triage" --cwd ~/code/app --weekdays 09:00 --env worktree --prompt "Triage new issues"
```

## TUI keys

Tabs: `1` Automations, `2` Inbox, `3` Runs (`tab` to switch).
- **Automations:** `n` new, `e` edit (`$EDITOR`), `p` pause/resume, `r` run now, `x` cancel, `L` last run, `o` open thread, `d` delete.
- **Inbox/Runs:** `enter` view, `a` accept, `x` archive, `o` open the thread in `codex resume`.

## Files

```
~/.cad/automations/<id>/automation.toml, memory.md   definitions (Codex schema v1)
~/.cad/cad.db                                         schedule state + run history (SQLite, WAL)
~/.cad/runs/<id>/<ts>/                                prompt.md, command.json, events.jsonl, last-message.md, stderr.log
~/.cad/config.toml                                    codex_path, max_concurrency, run_timeout, projectless_root, keep_runs, caffeinate, notify, shell_env, extra_args
~/.cad/backups/<ts>/                                  snapshot taken by migrate
```

## Rollback

```sh
cad restore     # re-activate in the Codex app, pause in cad, copy memory back
cad uninstall   # remove the LaunchAgent (automations/history kept in ~/.cad)
```
