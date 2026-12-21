# AGENTS.md

Guidance for AI coding agents working on this repository. To install or use agent-jobs (rather than change it), follow [SETUP_FOR_AGENTS.md](SETUP_FOR_AGENTS.md) and [skills/agent-jobs/SKILL.md](skills/agent-jobs/SKILL.md).

## Layout

| Path | Contents |
| --- | --- |
| `cmd/agent-jobs` | `main`, calls `cli.Main` |
| `internal/cli` | Argument parsing, usage text, exit codes, runner commands (`runner_cmds.go`) and client forwarding (`client_cmds.go`) |
| `internal/client` | SSH/scp transport, prompt upload, webhook key piping, retries, client doctor |
| `internal/config` | Runner and client config, defaults, `AGENT_JOBS_*` environment overrides |
| `internal/job` | Job record, statuses, on-disk store under `<state dir>/jobs/<id>/` |
| `internal/runner` | Lifecycle: start, resume, cancel, sweep (`runner.go`), worker and outcome classification (`worker.go`), list/result/tail (`query.go`) |
| `internal/engine` | Adapter contract (`engine.go`), built-in adapters (`claude.go`, `agy.go`, `codex.go`, `gemini.go`), custom adapter protocol (`external.go`), registry |
| `internal/codecheck` | Read-only code handoff verification and forge lookups (`gh` or forge hook) |
| `internal/webhook` | Payload, validation, delivery with retries |
| `internal/launch` | systemd transient units and direct launching, OOM counter |
| `internal/sched` | Slot and per-workdir file locks |
| `internal/reaper` | Optional stale dev-server reaper |
| `internal/doctor` | Runner preflight checks |
| `internal/proc`, `internal/fileutil` | `/proc` helpers, atomic writes, file locks |
| `contrib/` | Example configs (the systemd user units are written by `install.sh`) |
| `examples/` | Template custom engine adapter and example forge hook |
| `install.sh` | Installer for runner and client |
| `install_test.go` | Runs `install.sh` against a throwaway `HOME` |

## Build, test, lint

```sh
make build    # CGO_ENABLED=0 static binary in bin/agent-jobs
make test     # go test -race ./...
make lint     # gofmt check, go vet, shellcheck
make fmt      # gofmt -w .
```

Run `make lint test` before handing work back. Shell scripts (`install.sh`, `examples/**`, `internal/*/testdata/*.sh`) must pass `shellcheck` and stay POSIX `sh`.

## Conventions

- Tests must not need network access, real AI CLI subscriptions, `gh` credentials, systemd or a real runner host. Use stubs: fake engine scripts in `testdata/`, the `Service` fields (`Launcher`, `LauncherFor`, `WorkerArgs`, `StopWorker`, `OOMKills`, `Now`, `Sender`), `cli.NewTransport`, and temporary state and config directories via `AGENT_JOBS_STATE_DIR` and `AGENT_JOBS_CONFIG_DIR`.
- Keep the build static: `CGO_ENABLED=0`, no cgo dependencies. Add dependencies only when clearly necessary.
- Comments are minimal and describe current behaviour, not history or plans.
- No hardcoded users, hostnames, home paths or bot platforms. Use `os.UserHomeDir`, configuration and placeholders such as `runner-host`.
- Secrets (webhook keys, tokens) never go into argv, `job.json`, logs or error messages. Environment variables are forwarded into job units by name only. Prompts reach engines on stdin.
- The runner never changes git state in a workdir; code checks are read-only.
- User-facing behaviour (flags, defaults, config keys, payload fields, exit codes) is documented in `README.md`; keep it, the usage text in `internal/cli/cli.go`, `contrib/*.example.toml` and `skills/agent-jobs/SKILL.md` in sync with the code.
- Do not use em dashes in docs or messages.
