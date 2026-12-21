# agent-jobs

agent-jobs lets AI agents and bots hand long-running work to a **runner** machine that has AI CLIs installed, and get a webhook when the work finishes.

It is a single static Go binary with two roles:

- **Runner**: the machine with the AI CLIs and their subscriptions (Claude Code `claude`, Antigravity CLI `agy`, Codex CLI `codex`, Gemini CLI `gemini`, or any CLI wrapped by a custom adapter). It queues jobs, runs each one in the background with resource limits, records the outcome, verifies code handoffs and sends a webhook.
- **Client**: the machine where your agent or bot lives. `agent-jobs client ...` forwards commands to the runner over SSH, uploads prompt files and pipes the webhook key without ever putting it on a command line.

One machine can be both.

```
  agent / bot                     runner-host
 +-------------------+   ssh    +------------------------------------------+
 | agent-jobs client | -------> | agent-jobs start ...                     |
 |   start/status/   |          |   -> systemd transient unit (or process) |
 |   tail/result/... |          |      -> claude / agy / codex / gemini    |
 +-------------------+          |   -> code handoff check (git + gh/hook)  |
          ^                     |   -> webhook POST                        |
          |      HTTP POST      +------------------------------------------+
          +-------------------------------------------- (your endpoint)
```

There is no hub and no daemon. Every runner command reads and writes job files under the state directory; workers are started on demand, and a systemd timer sweeps up jobs whose worker vanished (for example after a reboot).

For step-by-step setup instructions you can hand to an AI assistant, see [SETUP_FOR_AGENTS.md](SETUP_FOR_AGENTS.md). For a reusable agent skill that explains how to use agent-jobs, see [skills/agent-jobs/SKILL.md](skills/agent-jobs/SKILL.md).

## Contents

- [Quickstart](#quickstart)
- [Architecture](#architecture)
- [Command reference](#command-reference)
- [Configuration](#configuration)
- [Webhook contract](#webhook-contract)
- [Engine adapters](#engine-adapters)
- [Code-job verification](#code-job-verification)
- [Resource guards](#resource-guards)
- [Security notes](#security-notes)
- [Development](#development)
- [License](#license)

## Quickstart

### Requirements

- Runner: Linux (systemd user services recommended), `git`, at least one AI CLI installed and logged in, and `gh` authenticated (or a [forge hook](#forge-hook)) if you run code jobs. The runner account's login shell must be POSIX compatible (`sh`, `bash`, `dash`, `zsh` and similar; not `fish`), because the client sends commands that the remote shell interprets.
- Client: `ssh` and `scp`, plus key-based SSH access to the runner.
- Building from source: Go 1.24 or newer. Otherwise a prebuilt binary (see [Building from source or downloading a release](#building-from-source-or-downloading-a-release)).

### Install the runner

On the runner machine, from a checkout of this repository:

```sh
./install.sh --runner
```

This installs `agent-jobs` into `~/.local/bin`, writes `~/.config/agent-jobs/config.toml` (all settings commented out, so defaults apply) with mode 0600, creates `~/.config/agent-jobs/engines/` with mode 0700 for custom adapters, installs and enables `agent-jobs-sweep.timer` as a systemd user unit, and runs `agent-jobs doctor`. The installer writes the unit files itself, so `install.sh --runner --download` works without a source checkout once a release is published. If `AGENT_JOBS_CONFIG_DIR`, `AGENT_JOBS_STATE_DIR`, `XDG_CONFIG_HOME` or `XDG_STATE_HOME` is set during installation, the units set the same variables, so timers use the same directories as the runner.

Add `--with-reaper` to also enable the hourly stale dev-server reaper. If lingering is off, the installer tells you; enable it so jobs survive logout and timers run after boot:

```sh
loginctl enable-linger          # may need: sudo loginctl enable-linger "$USER"
```

If systemd user services are unavailable, jobs run as detached processes without memory caps; schedule `agent-jobs sweep` every 5 minutes with cron instead of the timer.

### Install the client

On the machine where your agent runs:

```sh
./install.sh --client --host runner-host
```

`--host` takes any SSH destination, typically a `Host` alias from `~/.ssh/config`. It is written to `~/.config/agent-jobs/client.toml`. The installer finishes with `agent-jobs client doctor`, which checks `ssh`, `scp`, non-interactive SSH to the runner and the remote binary.

Use `./install.sh --both` to set up a single machine as runner and client.

### install.sh options

| Option | Meaning |
| --- | --- |
| `--runner` | Install the binary, systemd user units and timers |
| `--client` | Install the binary and client configuration |
| `--both` | Both of the above on one machine |
| `--bin-dir DIR` | Install directory (default `$HOME/.local/bin`, or `$AGENT_JOBS_BIN_DIR`) |
| `--from-source` | Build with Go from this checkout (default when Go and the source are present) |
| `--download` | Download a published release binary instead of building |
| `--binary FILE` | Install this prebuilt binary (for example from `make dist`); it must run on this machine |
| `--version TAG` | Release tag to download (default `latest`); not valid with `--from-source` or `--binary` |
| `--with-reaper` | Also enable the hourly stale dev-server reaper (runner) |
| `--host HOST` | Runner SSH host to write into the client config (client); must not start with `-` |
| `--no-doctor` | Skip the doctor preflight at the end |
| `-h`, `--help` | Show help |

`--from-source`, `--download` and `--binary` are mutually exclusive. The installer is idempotent and safe to re-run. It never overwrites an existing `config.toml` or `client.toml`.

### Building from source or downloading a release

With Go installed, `install.sh` builds from the checkout (`CGO_ENABLED=0`, so the binary is static). To build by hand:

```sh
make build        # bin/agent-jobs
```

Without Go, build the binaries on any machine that has Go and pass the matching one to the installer from a checkout:

```sh
make dist         # dist/agent-jobs-{linux,darwin}-{amd64,arm64} and dist/checksums.txt
./install.sh --runner --binary dist/agent-jobs-linux-amd64
```

`install.sh --download` fetches the asset named `agent-jobs-<os>-<arch>` (for example `agent-jobs-linux-amd64`) together with `checksums.txt` from a published GitHub release, and refuses to install if the SHA-256 checksum does not match. It requires a published release: until one exists, the download fails with a 404 and you install from a checkout as above.

### First job

On the client (or locally on the runner without the `client` prefix):

```sh
printf 'Summarise the README of this repository in five bullet points.\n' > /tmp/prompt.md
agent-jobs client start --engine claude --model sonnet --workdir '~/src/some-repo' --prompt-file /tmp/prompt.md
# prints a job id such as 20260102-150405-a1b2c3

agent-jobs client status 20260102-150405-a1b2c3
agent-jobs client result 20260102-150405-a1b2c3
```

Quote `~` in `--workdir` so it is expanded on the runner, not on the client.

`agent-jobs client tail 20260102-150405-a1b2c3` shows the engine's recent events while a job runs. It is meant for people and for debugging; calling AI agents should read `result_summary` instead (see [Guidance for calling agents](#guidance-for-calling-agents)).

## Architecture

### One binary, two roles

Runner commands (`start`, `status`, `list`, ...) operate on the local state directory. `agent-jobs client <command>` runs the same runner command on the runner over SSH. There is no long-running service: `start` records the job and launches a worker (`agent-jobs run-job <id>`, an internal command) in the background, and the worker supervises the engine process until it finishes.

### Job lifecycle

```
queued -> running -> succeeded | failed | interrupted | oom | cancelled
```

| Status | Meaning |
| --- | --- |
| `queued` | Recorded; the worker is waiting for the workdir lock and a run slot |
| `running` | The engine process is running |
| `succeeded` | The engine reported success (and, for code jobs, the handoff check passed) |
| `failed` | The engine reported failure, exited without a result, could not start, or a code job failed its handoff check (exit code 3) |
| `interrupted` | The worker was stopped (shutdown, unit stop) or the sweep found the job orphaned |
| `oom` | The engine was killed by the out-of-memory killer |
| `cancelled` | Stopped by `agent-jobs cancel` |

`queued` and `running` are active; the rest are terminal. Any terminal job whose engine session id is known can be resumed as a new attempt (`agent-jobs resume`), which moves it back to `queued` with the attempt number incremented.

### State layout

The state directory defaults to `~/.local/state/agent-jobs` (see [Configuration](#configuration)). Directories are created with mode 0700 and files with 0600.

```
<state dir>/
  jobs/<id>/
    job.json                  the job record (what `status` prints)
    prompt-N.md               prompt of attempt N
    attempt-N.events.jsonl    engine stdout (event stream) of attempt N
    attempt-N.stderr.log      engine stderr of attempt N
    runner.log                worker output (all attempts)
    webhook.key               webhook key, mode 0600, only if one was given
    .lock                     record lock
  locks/
    slot-0.lock ... slot-(slots-1).lock   run slots
    workdir-<hash>.lock                   one lock per workdir
  requests/
    <request id>                          job id created for a --request-id
```

Job ids look like `20260102-150405-a1b2c3` (UTC timestamp plus random suffix), so they sort by creation time.

### Launchers

With `launcher = "auto"` (the default), the runner uses systemd when `systemd-run` exists and `systemctl --user` works, and falls back to direct launching otherwise.

- **systemd**: each attempt runs in a transient user unit named `agent-jobs-job-<id>-a<attempt>.service`, with `MemoryHigh`, `MemoryMax` and `MemorySwapMax` set from the configuration, `KillMode=mixed`, `OOMPolicy=continue` (an OOM kill of one process does not stop the unit, so the worker records the outcome), `TimeoutStopSec` large enough for the worker to stop the engine, finish a code check and deliver its webhook (3 x `cancel_grace` + 15s + `code_check_timeout` + the webhook retry budget; about 4 minutes with defaults), and stdout/stderr appended to `runner.log` (created or tightened to mode 0600 before each launch; the engine and its workdir keep the normal umask). Environment variables are passed with `--setenv=NAME` (name only, the value is inherited, never written on a command line). See `systemctl --user status 'agent-jobs-job-*'`.
- **direct**: the worker is started as a detached process in its own session. It inherits the full environment and has **no memory caps**.

The engine process runs in its own process group with `oom_score_adj` set to 500, so under memory pressure the kernel prefers it over the rest of the system.

## Command reference

```
agent-jobs [--config FILE] [--state-dir DIR] <command> [flags]
agent-jobs client [--host HOST] [--client-config FILE] <command> [flags]
```

Global runner flags:

| Flag | Meaning |
| --- | --- |
| `--config FILE` | Runner config file (default `config.toml` in the config directory). The config directory becomes the file's directory, so custom adapters are looked up in `<dir of FILE>/engines/`. |
| `--state-dir DIR` | Job state directory (overrides `AGENT_JOBS_STATE_DIR` and `state_dir`) |
| `-h`, `--help` | Show help |

Every command accepts `--help`. Flags may appear before or after positional arguments.

Exit codes: `0` success, `1` error, `2` usage error, `3` code job not complete (`check-code`).

### Runner commands

#### `start` (alias `submit`)

Queue a job and print its id.

```
agent-jobs start --prompt-file FILE --workdir DIR [flags]
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--prompt-file FILE` | required | File holding the prompt (at most 8 MiB, not empty). It is copied into the job directory. |
| `--workdir DIR` | required | Existing directory the engine works in; a leading `~` is expanded on the runner |
| `--engine NAME` | `default_engine` (`claude`) | `claude`, `agy`, `codex`, `gemini` or a custom adapter |
| `--model ID` | engine-specific | Model id (required for `claude` unless `default_model` is configured) |
| `--effort LEVEL` | engine-specific | Reasoning effort, if the engine supports it |
| `--budget-usd N` | none | Spending cap in USD (`claude` only) |
| `--kind KIND` | `writing` | `writing` or `code` |
| `--expect-pr` | false | Alias for `--kind code` |
| `--branch NAME` | none | Code jobs: require this exact branch |
| `--repo OWNER/NAME` | from the remote URL | Code jobs: repository for the PR lookup |
| `--allow-dirty` | false | Code jobs: accept uncommitted changes |
| `--no-pr-check` | false | Code jobs: skip the pull request check |
| `--caller NAME` | none | Optional caller name, used for filtering and echoed in the webhook |
| `--caller-id ID` | none | Optional caller-specific id (for example a conversation or thread id), echoed in the webhook |
| `--webhook-url URL` | none | http(s) URL notified when the job finishes or stalls |
| `--webhook-key-stdin` | false | Read the webhook key from stdin (a single line without control characters). Requires `--webhook-url`. |
| `--webhook-auth-header NAME` | `Authorization` | Header carrying the key |
| `--webhook-auth-scheme S` | `Bearer` | Scheme prefix for the key; an empty value sends the raw key |
| `--json` | false | Print the full job record instead of just the id |
| `--request-id ID` | none | Idempotency key (letters, digits, `-`, `_`; at most 64). A repeated `start` with the same key prints the job created by the first one instead of creating another. `agent-jobs client` sets a fresh key on every `start`, so retried SSH calls cannot submit a job twice. |

`--branch`, `--repo`, `--allow-dirty` and `--no-pr-check` require `--kind code`. `--caller`, `--caller-id`, `--branch` and `--repo` are limited to 200 characters without control characters.

Locally on the runner, pipe the key from an environment variable with a shell builtin so it never appears in a process list:

```sh
printf '%s\n' "$AGENT_JOBS_WEBHOOK_KEY" | agent-jobs start ... --webhook-url https://hooks.example.com/agent-jobs --webhook-key-stdin
```

#### `status ID`

Print the full job record (`job.json`) as JSON.

#### `list`

List jobs, newest first, as a table (`ID STATUS KIND ENGINE MODEL ATTEMPT CALLER WORKDIR`).

| Flag | Default | Meaning |
| --- | --- | --- |
| `--caller NAME` | | Only jobs from this caller |
| `--caller-id ID` | | Only jobs with this caller id |
| `--status STATUS` | | Only jobs in this status |
| `--active` | false | Only queued or running jobs |
| `--limit N` | 50 | Maximum number of jobs (0 for all) |
| `--json` | false | Print JSON |

#### `tail ID`

Show a readable view of the current attempt's recent engine events (assistant text, tool calls, results), followed by a `-- job <id>: <status> (attempt N)` line. Prints `no output yet (status ...)` before the engine has written anything.

`tail` is for people and for debugging a failed or stalled job. Calling AI agents should not use it, or read the raw `attempt-*.events.jsonl` logs, during normal runs; see [Guidance for calling agents](#guidance-for-calling-agents).

| Flag | Default | Meaning |
| --- | --- | --- |
| `-n N` | 40 | Number of events to show |
| `--raw` | false | Print the last N raw event log lines |

#### `result ID`

Print the job outcome as JSON in the [webhook payload](#webhook-contract) shape, with `"event": "job.result"`.

#### `resume ID`

Continue a finished job's engine session as a new attempt. The job must not be active and its session id must be known. Prints `<id> attempt <N>`.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--prompt-file FILE` | default continuation prompt | Follow-up prompt |
| `--model ID` | previous model | Switch model for this attempt (the previous effort is dropped unless `--effort` is also given) |
| `--effort LEVEL` | previous effort | Switch effort for this attempt |
| `--request-id ID` | none | Idempotency key. A repeated `resume` with the same key prints the current attempt instead of starting another. `agent-jobs client` sets one automatically. |

Without `--prompt-file`, the attempt receives:

```
Continue the previous task from where you stopped and finish it.

The previous attempt ended with status <status>: <note>
```

The second paragraph appears only when the previous attempt left a note. Code jobs additionally get a paragraph restating what counts as done: all work committed on a named branch, a clean working tree, the branch pushed, and an open pull request whose head equals the pushed tip.

Webhook settings and the stored key carry over to resumed attempts.

#### `cancel ID`

Stop an active job and mark it `cancelled`. The worker receives SIGTERM and stops the engine (SIGINT, then SIGTERM, then SIGKILL, waiting `cancel_grace` between steps). If the worker is gone or does not finish within the unit's stop timeout (see [Launchers](#launchers)) plus 5 seconds, the unit is stopped and the engine process group is killed. A job is finished, recorded in `attempts` and notified with `job.finished` exactly once, whichever side finishes it. If the engine reported success before it was stopped, the job keeps `succeeded`. Cancelling a job that is already `cancelled` succeeds without changing it, so a repeated request is safe; cancelling a job in any other finished state fails. Prints `<id> <status>`.

#### `sweep`

Mark active jobs whose worker and engine are both gone as `interrupted`. A job is skipped for one minute after its current attempt was queued (`queued_at`, set by `start` and `resume`), so a just started or resumed worker has time to launch. Run by `agent-jobs-sweep.timer` every 5 minutes and shortly after boot.

| Flag | Meaning |
| --- | --- |
| `--dry-run` | Report orphans without changing them |

#### `models`

List models as `engine<TAB>model` lines.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--engine NAME` | all built-in and custom engines | Only this engine |

#### `engines`

List built-in engines and custom adapters found in the adapter directory.

#### `check-code`

Verify a code handoff by hand. Prints the verdict as JSON and exits 0 when complete, 3 when not. See [Code-job verification](#code-job-verification).

```
agent-jobs check-code (--job ID | --dir DIR) [flags]
```

| Flag | Meaning |
| --- | --- |
| `--job ID` | Check the workdir and code options of this job (flags below override or add to the job's options) |
| `--dir DIR` | Check this checkout |
| `--branch NAME` | Require this exact branch |
| `--repo OWNER/NAME` | Repository for the PR lookup |
| `--allow-dirty` | Accept uncommitted changes |
| `--no-pr-check` | Skip the pull request check |

Exactly one of `--job` and `--dir` is required.

#### `reap`

Stop stale dev servers and file watchers left behind by jobs. See [Resource guards](#optional-reaper).

| Flag | Default | Meaning |
| --- | --- | --- |
| `--dry-run` | false | List what would be stopped |
| `--max-age DURATION` | `reaper.max_age` (6h) | Minimum process age |

Output lines look like `terminated pid 1234 (age 7h12m0s): npm run dev`.

#### `doctor`

Runner preflight: OS, config validity, binary path, systemd user manager, lingering, sweep timer, state directory (writable, mode 0700), `git`, `gh` authentication or the forge hook, and each engine (built-in and custom). Prints `PASS`/`WARN`/`FAIL` lines and exits 1 if anything failed.

| Flag | Meaning |
| --- | --- |
| `--json` | Print JSON |

#### `version`

Print the version.

### Client commands

```
agent-jobs client [--host HOST] [--client-config FILE] <command> [flags]
```

| Flag | Meaning |
| --- | --- |
| `--host HOST` | Runner SSH host (overrides `AGENT_JOBS_HOST` and the client config) |
| `--client-config FILE` | Client config file (default `client.toml` in the config directory) |

- `agent-jobs client doctor [--remote]`: client preflight (`ssh` and `scp` on PATH, runner host configured, non-interactive SSH works, remote binary runs). `--remote` also runs the runner's `doctor`.
- `agent-jobs client <runner command> [flags]`: runs any runner command except `run-job` on the runner, with the same flags. The runner's global `--config` and `--state-dir` flags are not forwarded; the runner uses its default configuration.

Forwarding details:

- Commands run as `ssh -o BatchMode=yes -o ConnectTimeout=15 [-o <ssh_options>...] HOST -- <remote_bin> <args>`, with every argument shell-quoted. The remote exit code is returned unchanged.
- **Prompt upload**: when `--prompt-file` names a local file (for `start` or `resume`), the client creates a private temporary directory on the runner (`umask 077 && mktemp -d`), copies the file with `scp`, rewrites the flag to the remote path, and removes the directory afterwards. The runner copies the prompt into the job directory, so the upload is not needed after `start` returns.
- **Webhook key**: `--webhook-key-env VAR` reads the key from the client's environment variable `VAR` and pipes it to the runner on SSH stdin, replacing the flag with `--webhook-key-stdin`. It requires `--webhook-url`, and fails if `VAR` is unset or empty. Passing `--webhook-key-stdin` to the client is rejected.
- **Retries**: SSH connection failures (ssh exit status 255) are retried up to `retries` times with `retry_delay` between attempts; remote command failures are not retried. A connection can drop after the remote command already ran, so the client adds a fresh `--request-id` to every `start` and `resume`, which makes a retry return the existing job instead of creating another; `cancel` is idempotent. `scp` uploads are retried the same way.
- **Environment**: `ssh` and `scp` run without the variable named by `--webhook-key-env`, so a `SendEnv` rule cannot forward the key.
- **Host and paths**: a runner host starting with `-` is rejected, and the local prompt path is made absolute before `scp`, so a `:` in a file name is never read as a host.

## Configuration

### Environment variables

| Variable | Meaning |
| --- | --- |
| `AGENT_JOBS_CONFIG_DIR` | Configuration directory (default `$XDG_CONFIG_HOME/agent-jobs`, normally `~/.config/agent-jobs`). Holds `config.toml`, `client.toml` and `engines/`. |
| `AGENT_JOBS_STATE_DIR` | State directory. Overrides `state_dir` in the config file; `--state-dir` overrides both. |
| `AGENT_JOBS_HOST` | Runner SSH host for the client. Overrides `host` in `client.toml`; `--host` overrides both. |
| `AGENT_JOBS_BIN_DIR` | Install directory used by `install.sh` |

A leading `~` is expanded in `state_dir`, `forge_hook`, engine `binary` and `settings_path`, and in the environment variables above. Unknown keys in either config file are an error.

### Runner: `config.toml`

Every key is optional. See [contrib/config.example.toml](contrib/config.example.toml).

| Key | Default | Meaning |
| --- | --- | --- |
| `state_dir` | `$XDG_STATE_HOME/agent-jobs`, else `~/.local/state/agent-jobs` | Job records and logs |
| `slots` | `2` | Jobs running at once (at least 1) |
| `launcher` | `"auto"` | `auto`, `systemd` or `direct` |
| `memory_high` | `"3584M"` | systemd `MemoryHigh` per job (empty to omit) |
| `memory_max` | `"4608M"` | systemd `MemoryMax` per job (empty to omit) |
| `memory_swap_max` | `"1G"` | systemd `MemorySwapMax` per job (empty to omit) |
| `stall_timeout` | `"20m"` | Send `job.stalled` after this long without engine output; `"0"` disables |
| `result_grace` | `"30s"` | How long to wait for the CLI to exit after its result line before stopping it |
| `cancel_grace` | `"10s"` | Wait between stop signals when cancelling; also sizes the systemd stop timeout |
| `poll_interval` | `"2s"` | Lock polling and supervision interval |
| `default_engine` | `"claude"` | Engine used when `--engine` is omitted |
| `host_label` | `""` | Sent as `host` in webhook payloads; when empty, the machine hostname is used (`null` if it cannot be determined) |
| `forge_hook` | `""` | Executable used instead of `gh` for PR lookups |
| `pr_lookup_attempts` | `4` | PR lookup attempts (at least 1) |
| `pr_lookup_delay` | `"3s"` | Delay between PR lookup attempts |
| `code_check_timeout` | `"2m"` | Upper bound for the whole code handoff check, including `git`, `gh` and forge hook calls (must be positive) |
| `webhook_attempts` | `4` | Delivery attempts (at least 1) |
| `webhook_backoff` | `"2s"` | First retry delay, doubled after each attempt |
| `webhook_timeout` | `"15s"` | HTTP timeout per delivery attempt |
| `forward_env` | `[]` | Extra environment variable names forwarded into job units |

Durations use Go syntax (`"90s"`, `"20m"`, `"6h"`).

Per-engine overrides for the built-in engines live in `[engines.<name>]`:

| Key | Applies to | Meaning |
| --- | --- | --- |
| `binary` | all built-ins | CLI executable (default: the engine name) |
| `extra_args` | all built-ins | Extra arguments appended to every invocation |
| `auth_env` | all engines, including custom adapters | Extra environment variable names forwarded to the job |
| `default_model` | all built-ins | Model used when `--model` is omitted |
| `settings_path` | `agy` | Antigravity CLI settings file (default `~/.gemini/antigravity-cli/settings.json`) |

Reaper settings live in `[reaper]`:

| Key | Default | Meaning |
| --- | --- | --- |
| `max_age` | `"6h"` | Minimum process age |
| `grace` | `"5s"` | Wait between SIGTERM and SIGKILL |
| `patterns` | see below | Regular expressions matched against the full command line |

Default reaper patterns: `(^|[/ ])gunicorn( |$)`, `(^|[/ ])tailwindcss( |$)`, `manage\.py runserver`, `(^|[/ ])vite( |$)`, `(^|[/ ])next dev( |$)`, `npm run dev`, `esbuild .*--watch`.

Example:

```toml
slots = 3
host_label = "runner-host"
stall_timeout = "30m"
forward_env = ["NPM_TOKEN"]

[engines.claude]
default_model = "sonnet"

[engines.codex]
binary = "~/.local/bin/codex"
extra_args = ["-c", "model_verbosity=low"]
```

### Client: `client.toml`

See [contrib/client.example.toml](contrib/client.example.toml).

| Key | Default | Meaning |
| --- | --- | --- |
| `host` | none | SSH destination of the runner, for example a `Host` alias from `~/.ssh/config` |
| `ssh_options` | `[]` | Extra `-o` options for `ssh` and `scp`, for example `["ServerAliveInterval=30"]` |
| `remote_bin` | `PATH="$HOME/.local/bin:$HOME/bin:$PATH" agent-jobs` | Remote command prefix, interpreted by the runner's shell |
| `retries` | `3` | Attempts for SSH connection failures and uploads (at least 1) |
| `retry_delay` | `"2s"` | Delay between attempts |

## Webhook contract

When a job reaches a terminal status the runner POSTs a `job.finished` event to the job's `--webhook-url`. If the engine produces no output for `stall_timeout` while running, it sends one `job.stalled` event for that attempt (the job keeps running; `status` is `running` and `note` explains the stall).

### Guidance for calling agents

The runner keeps the compact final answer (`result_summary`) separate from the engine's raw reasoning stream (the event log), so a calling AI agent can act on the outcome without loading the whole run into its context window or spending tokens on it.

- Read `result_summary`, `status` and `note` from the webhook payload, or from `agent-jobs client result ID` when polling.
- Do not run `agent-jobs client tail` (especially with `--raw` or a large `-n`) or read `attempt-*.events.jsonl` during normal runs.
- Use `tail` or the raw logs only to debug a failed or stalled job, or when the user explicitly asks to inspect the raw output. Start with the default `-n`.
- On a `job.stalled` event, keep waiting by default; inspecting `tail` counts as debugging.
- From a client machine, continue a job with the command in `resume_client`; `resume` is the equivalent command on the runner.

**There is no default hub.** If a job has no webhook configured, nothing is sent; the notification is recorded on the job as skipped (`"skipped": true, "error": "no webhook configured"`).

### Request

- Method `POST`, `Content-Type: application/json`, `User-Agent: agent-jobs`.
- Auth: if a key was given, the header `--webhook-auth-header` (default `Authorization`) is set to `<scheme> <key>` (default scheme `Bearer`), or to the raw key when the scheme is empty. Without a key, no auth header is sent. Receivers should compare the header with their secret in constant time.
- Retries: only HTTP 200 counts as delivered. Transport errors and every other status (including other 2xx codes, 401 and 404) are retried, up to `webhook_attempts` (default 4) attempts with exponential backoff starting at `webhook_backoff` (2s, 4s, 8s). Each attempt times out after `webhook_timeout`.
- Each delivery outcome is appended to `notifications` in `job.json`: `event`, `at`, `delivered`, `skipped`, `attempts`, `status_code`, `error`. Errors never contain the key.

### Payload

Every field is always present; fields whose value is unknown or empty are `null`.

```json
{
  "event": "job.finished",
  "job_id": "20260102-150405-a1b2c3",
  "status": "succeeded",
  "exit_code": 0,
  "workdir": "/home/user/src/example-repo",
  "engine": "claude",
  "model": "sonnet",
  "effort": "high",
  "attempt": 1,
  "session_id": "6f1c2a7e-3b4d-4c5e-9f80-1a2b3c4d5e6f",
  "log_path": "/home/user/.local/state/agent-jobs/jobs/20260102-150405-a1b2c3/attempt-1.events.jsonl",
  "result_summary": "CODE JOB COMPLETE: PR https://github.com/example/example-repo/pull/42 (OPEN) head 0123456789abcdef0123456789abcdef01234567 on branch fix-login\n\nFixed the login redirect and added a regression test.",
  "pr_url": "https://github.com/example/example-repo/pull/42",
  "head_sha": "0123456789abcdef0123456789abcdef01234567",
  "pr_state": "OPEN",
  "note": null,
  "duration_ms": 734512,
  "cost_usd": 1.84,
  "usage": { "input_tokens": 1234, "output_tokens": 5678 },
  "kind": "code",
  "code_check": {
    "ok": true,
    "reason": "ok",
    "dir": "/home/user/src/example-repo",
    "branch": "fix-login",
    "head_sha": "0123456789abcdef0123456789abcdef01234567",
    "remote_sha": "0123456789abcdef0123456789abcdef01234567",
    "repo": "example/example-repo",
    "pr_number": 42,
    "pr_url": "https://github.com/example/example-repo/pull/42",
    "pr_state": "OPEN",
    "pr_checked": true,
    "checked_at": "2026-01-02T15:16:20.123456Z"
  },
  "caller": "my-agent",
  "caller_id": "thread-123",
  "num_turns": 37,
  "started_at": "2026-01-02T15:04:06.010203Z",
  "finished_at": "2026-01-02T15:16:20.522203Z",
  "resume": "agent-jobs resume 20260102-150405-a1b2c3 [--prompt-file FILE]",
  "resume_client": "agent-jobs client resume 20260102-150405-a1b2c3 [--prompt-file FILE]",
  "host": "runner-host"
}
```

| Field | Meaning |
| --- | --- |
| `event` | `job.finished` or `job.stalled` (`job.result` in the output of the `result` command) |
| `job_id` | Job id |
| `status` | Job status (see [Job lifecycle](#job-lifecycle)) |
| `exit_code` | Engine exit code (128+signal when signalled; 3 when a code job failed its check; `null` if unknown) |
| `workdir` | Absolute workdir on the runner |
| `engine`, `model`, `effort` | Engine settings used for this attempt |
| `attempt` | Attempt number, starting at 1 |
| `session_id` | Engine session or conversation id (`null` if never reported) |
| `log_path` | Event log of the attempt on the runner (raw engine events; for debugging, not for routine reading by calling agents) |
| `result_summary` | The engine's final answer (truncated to 16 KiB); for code jobs it starts with a `CODE JOB COMPLETE` or `CODE JOB NOT COMPLETE` line |
| `pr_url`, `head_sha`, `pr_state` | From the code check (`null` for writing jobs) |
| `note` | Why the job ended this way (failure reason, OOM evidence, stall notice). `interrupted` and `oom` notes end with `resume with: agent-jobs resume <id> on the runner, or agent-jobs client resume <id> from a client` |
| `duration_ms`, `cost_usd`, `usage`, `num_turns` | As reported by the engine (`cost_usd` only from `claude`) |
| `kind` | `writing` or `code` |
| `code_check` | Full code-check verdict (`null` unless a code job succeeded at engine level) |
| `caller`, `caller_id` | Echoed from `start` |
| `started_at`, `finished_at` | UTC timestamps of the attempt |
| `resume` | Command that continues the job when run on the runner |
| `resume_client` | Command that continues the job from a client machine (`agent-jobs client resume ...`) |
| `host` | `host_label` from the runner config, or the machine hostname when it is unset (`null` if the hostname cannot be determined) |

## Engine adapters

An engine adapter turns a job into a CLI invocation and interprets its output. The contract (see `internal/engine/engine.go`) is:

| Operation | Purpose |
| --- | --- |
| validate | Check model, effort and budget; fill defaults |
| prepare | Per-job setup before each attempt (for example trusting the workdir) |
| command | Build the run or resume invocation: argv, stdin and extra environment |
| observe | Inspect each live output line for a session id and the final result |
| parse | Extract the outcome from the full event log |
| tail | Render the last N events for humans |
| models | List known model ids |
| doctor | Report whether the CLI is installed and usable |

Built-in adapters also declare the authentication environment variables forwarded into the job (by name) and whether the runner assigns the session id.

All built-in engines run unattended with approvals skipped, receive the prompt on stdin, and write their event stream to `attempt-N.events.jsonl`. Override the executable or add arguments per engine in `[engines.<name>]` (`binary`, `extra_args`, `auth_env`, `default_model`).

### claude (Claude Code)

```
claude -p --output-format stream-json --verbose --dangerously-skip-permissions --model MODEL
       (--session-id UUID | --resume UUID) [--effort E] [--max-budget-usd N] [extra_args]
```

- `--model` is required (for example `opus`, `sonnet`, `haiku` or a full model id) unless `default_model` is set.
- `--effort`: `low`, `medium`, `high`, `xhigh` or `max`. Omitted when not given.
- `--budget-usd` is supported only by this engine (must be positive) and is passed as `--max-budget-usd`.
- The runner assigns a UUID session id before the first attempt, so every claude job can be resumed, even if it failed early.
- After the `result` event the CLI is given `result_grace` (30s) to exit before it is stopped; the job still counts as succeeded and the note says so.
- Reports cost, usage, turns and duration.
- Forwarded auth variables: `ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_BASE_URL`, `CLAUDE_CONFIG_DIR`, `CLAUDE_CODE_USE_BEDROCK`, `CLAUDE_CODE_USE_VERTEX`.

### agy (Antigravity CLI)

```
agy --print= --input-format stream-json --output-format stream-json --dangerously-skip-permissions
    [--model MODEL] [--effort E] [--conversation ID] [extra_args]
```

- Default model: `default_model` if configured, otherwise `--model` is omitted and the CLI uses its own default.
- Effort: `low`, `medium`, `high`, `xhigh` or `max`. If the model id ends in an effort suffix (`-low`, `-medium`, `-high`, `-xhigh`, `-max`), the suffix selects the effort and `--effort` is not passed; a conflicting `--effort` is rejected. Otherwise effort defaults to `medium`.
- `--budget-usd` is rejected (the CLI reports tokens, not cost).
- The prompt is sent on stdin as a stream-json user event.
- The conversation id is captured from the CLI's output. A job whose attempt failed before the CLI reported a conversation id **cannot be resumed**; start a new job instead.
- Before every attempt the workdir (and its symlink-resolved path) is added to `trustedWorkspaces` in the CLI settings file (`settings_path`, default `~/.gemini/antigravity-cli/settings.json`). The update is idempotent, locked, and preserves other keys and the file mode.
- `models` runs `agy models`.
- No auth variables are forwarded by default; add them with `auth_env` if your setup needs any.

### codex (Codex CLI)

```
codex exec --json --skip-git-repo-check --sandbox danger-full-access -C WORKDIR [--model M]
           [-c model_reasoning_effort=E] [extra_args] [resume THREAD_ID] -
```

- The model is optional; without one, Codex uses its own configured default.
- Effort: `minimal`, `low`, `medium`, `high` or `xhigh`, passed as `-c model_reasoning_effort=E`.
- `--budget-usd` is rejected.
- Assumptions: the prompt is read from stdin (`-`); `thread.started` carries the session id (`thread_id`); `turn.completed` and `turn.failed` mark the result; the last `agent_message` item is the summary; sessions resume with `codex exec resume <id>`. Jobs that never reported a thread id cannot be resumed.
- Forwarded auth variables: `OPENAI_API_KEY`, `CODEX_API_KEY`, `CODEX_HOME`.

### gemini (Gemini CLI)

```
gemini --output-format stream-json --approval-mode=yolo [--model M] [--resume ID] [extra_args]
       --prompt "Carry out the task described above."
```

- The model is optional (`auto`, `pro`, `flash`, `flash-lite` or any id the CLI accepts).
- `--effort` and `--budget-usd` are rejected.
- Assumptions: the CLI reads the prompt from stdin and appends the `--prompt` text; `session_id` fields carry the session id; the `result` event marks the end (`status: "success"` means success); assistant `message` events form the summary; sessions resume with `--resume <id>`. Jobs that never reported a session id cannot be resumed.
- Forwarded auth variables: `GEMINI_API_KEY`, `GOOGLE_API_KEY`, `GOOGLE_CLOUD_PROJECT`, `GOOGLE_CLOUD_LOCATION`, `GOOGLE_GENAI_USE_VERTEXAI`, `GOOGLE_APPLICATION_CREDENTIALS`.

If a CLI version changes its flags or event format, adjust with `binary` and `extra_args`, or wrap it in a custom adapter.

### Custom adapters

A custom adapter is an executable at `<config dir>/engines/<name>` (normally `~/.config/agent-jobs/engines/<name>`). `<name>` must match `^[a-z0-9][a-z0-9_-]{0,31}$` and must not be a built-in name (a shadowed adapter is ignored and reported by `doctor`). Use it with `--engine <name>`. Of the `[engines.<name>]` config keys, only `auth_env` applies to custom adapters; they configure everything else themselves.

#### Protocol

agent-jobs runs `<adapter> <operation>` with:

- the request as JSON on stdin:

  ```json
  {"workdir": "...", "model": "...", "effort": "...", "budget_usd": null, "session_id": "...",
   "prompt_file": "...", "resume": false, "attempt": 1, "log_file": "..."}
  ```

- the same values as environment variables: `AGENT_JOBS_WORKDIR`, `AGENT_JOBS_MODEL`, `AGENT_JOBS_EFFORT`, `AGENT_JOBS_BUDGET_USD` (empty when unset), `AGENT_JOBS_SESSION_ID`, `AGENT_JOBS_PROMPT_FILE`, `AGENT_JOBS_RESUME` (`true`/`false`), `AGENT_JOBS_ATTEMPT`, `AGENT_JOBS_LOG_FILE`.

It replies on stdout. A non-zero exit means the operation failed and stderr (first 500 bytes) becomes the error message. Each call has a 60-second timeout.

| Operation | Called | Reply on stdout |
| --- | --- | --- |
| `describe` | Whenever the adapter is loaded | `{"auth_env": ["VAR", ...], "assigns_session_id": false, "result_marker": "..."}`. `auth_env` names are forwarded into the job unit. With `assigns_session_id: true` the runner creates a UUID session id for the first attempt. `result_marker` is a substring that identifies the final result line in the engine's output; once seen, `result_grace` applies. |
| `validate` | On `start` and `resume` | Optional `{"model": "...", "effort": "..."}` with normalised values; empty output keeps the request unchanged. Exit non-zero to reject the request. |
| `prepare` | Before each attempt | Ignored. Per-job setup; must be idempotent. |
| `command` | Before each attempt | `{"args": ["/path/cli", "..."], "stdin": "...", "env": ["NAME=value", ...]}`. `args` must not be empty. The process runs in the workdir with the runner environment plus `env` and `AGENT_JOBS_JOB_ID`; `stdin` is written to it; its stdout becomes the event log and its stderr `attempt-N.stderr.log`. When `AGENT_JOBS_RESUME` is `true`, continue the session in `AGENT_JOBS_SESSION_ID` or exit non-zero. |
| `parse` | After the engine exits | `{"found": true, "success": true, "summary": "...", "error": "...", "session_id": "...", "cost_usd": null, "usage": {}, "num_turns": null, "duration_ms": null}`. Only `AGENT_JOBS_LOG_FILE` is set (the event log path). `found: false` means no result was reported. Return `session_id` to make the job resumable when the runner does not assign one. |
| `tail` | On `agent-jobs tail` | Plain text, written as is. `AGENT_JOBS_LOG_FILE` is the event log and `AGENT_JOBS_TAIL_LINES` the requested number of events. |
| `models` | On `agent-jobs models` | `{"models": ["id", ...]}` |
| `doctor` | On `agent-jobs doctor` | `{"status": "pass|warn|fail", "message": "..."}` |

Keep the prompt out of argv: read it from `AGENT_JOBS_PROMPT_FILE` or pass it through the `stdin` field.

#### Installing the template

[examples/engines/template](examples/engines/template) is a working POSIX shell adapter for a CLI that reads a prompt on stdin and prints plain text. Its `command` operation re-invokes the adapter with an internal `exec` operation that runs the CLI and converts its output into JSON lines, so the event log, `tail` and `parse` work without extra tools.

```sh
install -m 0755 examples/engines/template ~/.config/agent-jobs/engines/mycli
$EDITOR ~/.config/agent-jobs/engines/mycli     # adapt CLI, run_cli and describe's auth_env
agent-jobs engines                             # mycli  custom (...)
agent-jobs doctor                              # engine mycli: custom adapter: ...
agent-jobs start --engine mycli --workdir ~/src/repo --prompt-file prompt.md
```

The template reads the CLI name from `TEMPLATE_CLI` (default `mycli`), rejects `--budget-usd` and `--effort`, and cannot resume.

## Code-job verification

A job started with `--kind code` (or `--expect-pr`) is only `succeeded` if, after the engine reports success, its work was actually handed off. The check is read-only: it never fetches, commits, pushes or changes the checkout.

Steps, in order, with the reason reported when a step fails:

| Step | Failure reason |
| --- | --- |
| Workdir exists | `workdir <dir> does not exist` |
| It is a git work tree | `<dir> is not a git repository` |
| HEAD resolves to a commit | `repository has no commits` |
| A branch is checked out | `detached HEAD: no branch checked out, commits would be lost` |
| Branch matches `--branch` (if given) | `on branch '<branch>', expected branch '<expected>'` |
| Working tree is clean, untracked files included (skipped with `--allow-dirty`) | `uncommitted changes left in the working tree (<n> paths)` or `could not read working tree status (<error>)` |
| Branch exists on its remote (`branch.<name>.remote`, else `origin`), via `git ls-remote` | `could not reach remote '<remote>' (<error>)` or `branch '<branch>' not pushed to <remote>` |
| Remote tip equals local HEAD | `unpushed commits: <n> local commit(s) on '<branch>' not on <remote> (local <sha>, remote <sha>)`, `diverged: local '<branch>' is behind <remote>/<branch> (local <sha>, remote <sha>)` or `diverged: local '<branch>' and <remote>/<branch> have different histories (local <sha>, remote <sha>)` |
| A pull request exists for the branch (skipped with `--no-pr-check`) | `no PR for branch '<branch>'`, or `no PR for branch '<branch>' (it is the default branch; push the work to a feature branch and open a PR)`, or `could not verify PR (<error>)` |
| The PR is open or merged (drafts accepted) | `PR #<n> is CLOSED, not open` or `PR #<n> has unexpected state "<state>"` |
| PR head equals the pushed tip | `PR head mismatch: PR #<n> head <sha>, pushed tip <sha>` |

The whole check is bounded by `code_check_timeout` (default 2 minutes). Each `git`, `gh` or forge hook call runs in its own process group, which is killed when the time is up; the job then fails with exit code 3 and the reason `code check timed out after <timeout> (<last reason>)`.

On success the reason is `ok`. PR lookups that fail or do not yet match are retried `pr_lookup_attempts` times, `pr_lookup_delay` apart, to allow for forge propagation delay. When several PRs share the branch, an open one is preferred, then a merged one, then the highest-numbered.

The PR lookup uses `gh pr list --head <branch> --state all` in the checkout, with `--repo` set to `--repo` or the `OWNER/NAME` parsed from a GitHub remote URL.

When a code job fails the check, its status becomes `failed`, `exit_code` becomes `3`, and `note` is the reason. In both cases `result_summary` starts with a header line followed by a blank line and the engine's summary:

```
CODE JOB COMPLETE: PR <url> (<state>[, draft]) head <sha> on branch <branch>
CODE JOB COMPLETE: pushed head <sha> on branch <branch> (PR check skipped)
CODE JOB NOT COMPLETE (marked failed, exit 3): <reason>
```

The full verdict is stored as `code_check` in the job record and webhook payload. Run the same check by hand with `agent-jobs check-code --job ID` or `--dir DIR`; it exits 3 when the handoff is not complete.

### Forge hook

To use a forge other than GitHub (or to avoid `gh`), set `forge_hook` to an executable. It runs in the checkout with:

- `AGENT_JOBS_REPO` (from `--repo` or a GitHub remote URL; may be empty), `AGENT_JOBS_BRANCH`, `AGENT_JOBS_DIR`, `AGENT_JOBS_REMOTE_URL`

and prints either `{"found": false}` or:

```json
{"found": true, "number": 42, "url": "https://...", "state": "OPEN", "draft": false, "head_sha": "<full sha>"}
```

`state` is `OPEN`, `MERGED` or `CLOSED` (case-insensitive). A non-zero exit is a lookup error (first line of stderr is reported). [examples/forge/gitlab-hook](examples/forge/gitlab-hook) implements this with `glab` and `jq`.

## Resource guards

- **Slots**: at most `slots` (default 2) engines run at once. Extra jobs stay `queued` until a slot frees. Slots are OS file locks under `locks/`, released automatically if a worker dies.
- **One job per workdir**: a worker takes a lock on its workdir before taking a slot, so two jobs never edit the same checkout at once; the second waits in `queued`. Symlinks are resolved first, so two paths to the same checkout share one lock.
- **Memory caps**: with the systemd launcher each attempt runs in its own transient unit with `MemoryHigh` (3584M), `MemoryMax` (4608M) and `MemorySwapMax` (1G) by default. The direct launcher applies no caps.
- **OOM detection**: with the systemd launcher the worker compares the `oom_kill` counter of its job unit's cgroup before and after the run. The outcome is classified in a fixed order: an engine that reported success is `succeeded` (it survived the OOM kill of a child, such as a test runner); otherwise an explicit cancel is `cancelled`; otherwise a counter rise is `oom`, even if the worker was stopped at the same time; otherwise a stopped worker is `interrupted`. An engine killed by SIGKILL (exit 137) that the runner did not kill itself is also marked `oom`. The evidence is in `note`. The direct launcher shares its cgroup with unrelated processes, so only the exit 137 evidence is used there.
- **Stall alert**: if the event log does not grow for `stall_timeout` (20m) a `job.stalled` webhook is sent once per attempt. The job is not stopped.
- **Result grace**: an engine that keeps running `result_grace` (30s) after reporting its result is stopped and the job keeps its result.
- **Sweep timer**: `agent-jobs-sweep.timer` runs `agent-jobs sweep` 1 minute after the user manager starts, 2 minutes after boot and every 5 minutes, marking orphaned jobs `interrupted` (with a resume hint in `note`) and sending their `job.finished` webhook.
- <a id="optional-reaper"></a>**Optional reaper**: `install.sh --with-reaper` enables `agent-jobs-reap.timer` (15 minutes after boot, then hourly), which runs `agent-jobs reap`. It only considers leftovers of jobs: processes of the current user that carry `AGENT_JOBS_JOB_ID` in their environment (inherited from a job's engine) for a job that is no longer active, have no controlling terminal, match a `reaper.patterns` entry and are older than `reaper.max_age`. A dev server a person started, in a terminal or not, carries no job marker and is never touched. It skips shells, multiplexers and the AI CLIs themselves, and any process in an active job's unit cgroup. It sends SIGTERM, then SIGKILL after `reaper.grace`, and checks the process start time before each signal so a reused pid is never hit. Use `agent-jobs reap --dry-run` to preview.

## Security notes

- **Webhook keys** are never placed in argv, `job.json` or logs. The client reads the key from an environment variable you name (`--webhook-key-env VAR`) and pipes it over SSH stdin; the runner reads it from stdin and stores it in `jobs/<id>/webhook.key` with mode 0600. `job.json` only records `has_key`. Delivery errors are redacted.
- **Authentication environment** is forwarded into job units by variable name only (`systemd-run --setenv=NAME`), so values never appear on a command line. The forwarded set is `PATH`, `LANG`, `LC_ALL`, `SSH_AUTH_SOCK`, `GH_TOKEN`, `GITHUB_TOKEN`, `GH_HOST`, the engine's auth variables, `auth_env` and `forward_env`. Values come from the environment of the process running `start` on the runner (for client use, the SSH session), not from the client machine.
- **Prompts** are passed to engines on stdin, never in argv. Uploaded prompts go to a private temporary directory that is removed after the command.
- **State directory** is created with mode 0700 and files with 0600; `doctor` warns if the directory is accessible by other users.
- **The runner never modifies git state.** The code-job check only reads (`git status`, `git ls-remote`, `gh pr list`). The agy adapter does edit the Antigravity CLI settings file to trust the workdir.
- **Unattended engines run with approvals skipped** (`--dangerously-skip-permissions`, `--sandbox danger-full-access`, `--approval-mode=yolo`). An engine can run any command as the runner user. Only run trusted prompts, in checkouts you are willing to have modified, on a machine and account whose credentials you are willing to expose to the engine.
- **SSH**: the client always uses `BatchMode=yes`; set up key-based access and restrict the runner account as you see fit.

## Development

```sh
make build     # CGO_ENABLED=0 static build into bin/agent-jobs
make test      # go test -race ./...
make lint      # gofmt check, go vet, shellcheck on the shell scripts
make fmt       # gofmt -w .
make dist      # cross-compiled release assets and checksums.txt in dist/
make clean     # remove bin/ and dist/
```

`make` (or `make all`) runs lint, test and build. See [AGENTS.md](AGENTS.md) for repository layout and conventions.

## License

MIT. See [LICENSE](LICENSE).
