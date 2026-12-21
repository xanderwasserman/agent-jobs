# Setting up agent-jobs with an AI assistant

This guide is written so a human can hand it to an AI assistant (for example a coding agent running on the client machine) and work through the setup together. Steps are labelled:

- **HUMAN**: needs a person, because it involves interactive logins, credentials, `sudo` or a decision only the owner can make. The assistant asks the human to do these and waits for confirmation.
- **ASSISTANT**: the assistant can run these itself.

Terminology:

- **runner**: the machine that runs the AI CLIs (referred to as `runner-host` below).
- **client**: the machine where the agent or bot lives and submits jobs from. It can be the same machine as the runner.

See [README.md](README.md) for the full reference.

## Rules for the assistant

The assistant must **never**:

- print, echo, `cat`, log or paste secrets: webhook keys, API keys, OAuth tokens, `gh` tokens, SSH private keys, or the contents of credential files (for example `~/.claude/.credentials.json`, `~/.config/gh/hosts.yml`, `~/.codex/auth.json`, `~/.ssh/id_*`);
- pass a secret as a command-line argument (it would be visible in process lists and shell history). Use `--webhook-key-env VAR` on the client or `--webhook-key-stdin` on the runner;
- write a secret into a file in a repository, or commit or push one;
- run `printenv`, `env`, `set` or `systemctl --user show-environment` in a way that shows secret values;
- run interactive login flows on the human's behalf or ask the human to paste a secret into the chat.

To check that a secret variable is present without revealing it, use:

```sh
[ -n "${AGENT_JOBS_WEBHOOK_KEY:-}" ] && echo "AGENT_JOBS_WEBHOOK_KEY is set" || echo "AGENT_JOBS_WEBHOOK_KEY is missing"
```

When a command fails, report the error message, not the environment.

## Step 1: Decide the layout (HUMAN)

The human decides and tells the assistant:

1. Which machine is the runner and which is the client (or one machine for both).
2. The SSH destination the client uses for the runner, ideally a `Host` alias in the client's `~/.ssh/config` (called `runner-host` here).
3. Which engines to use: `claude`, `agy`, `codex`, `gemini`.
4. Whether jobs should send a webhook, and if so the receiving URL (reachable **from the runner**) and the name of the environment variable that will hold the key (this guide uses `AGENT_JOBS_WEBHOOK_KEY`).
5. A test workdir on the runner: a directory the engine may read and modify, for example a scratch git checkout under `~/src/`.

## Step 2: Prepare the runner

### 2.1 Install the AI CLIs and log in (HUMAN)

On the runner, as the account that will run jobs, install each chosen CLI following its vendor's instructions and log in interactively:

- Claude Code: run `claude` and complete the login.
- Antigravity CLI: run `agy` and complete the login.
- Codex CLI: run `codex login` (or `codex` and follow the prompts).
- Gemini CLI: run `gemini` and complete the login.

Subscriptions and logins are personal; the assistant must not attempt them. If an engine uses an API key instead, the human exports it in the runner account's environment (for example in a shell profile readable only by that user); agent-jobs forwards it into jobs by name.

### 2.2 Authenticate gh for code jobs (HUMAN)

If code jobs will run, on the runner:

```sh
gh auth login
```

Also make sure `git push` works non-interactively from the runner to the repositories you will use (SSH keys or a credential helper). For forges other than GitHub, configure a forge hook instead (see the README).

### 2.3 Enable lingering (HUMAN, if sudo is needed)

So jobs survive logout and timers run after boot:

```sh
loginctl enable-linger
```

If that is refused, the human runs `sudo loginctl enable-linger <runner-user>`.

### 2.4 Install agent-jobs on the runner (ASSISTANT)

```sh
git clone <repository-url> ~/src/agent-jobs
cd ~/src/agent-jobs
./install.sh --runner
```

Add `--with-reaper` if the human wants the hourly stale dev-server reaper. If Go is not installed on the runner, build with `make dist` on a machine that has Go, copy the matching `dist/agent-jobs-<os>-<arch>` over and pass it with `--binary FILE`. `--download` works only once a release is published. If `~/.local/bin` is not on `PATH`, tell the human which profile line to add rather than editing dotfiles silently, or rerun the installer with `--bin-dir DIR` pointing at a directory already on `PATH` (for example `/usr/local/bin` when the user can write to it).

### 2.5 Run the runner doctor (ASSISTANT)

```sh
agent-jobs doctor
```

Expected: no `FAIL` lines. Typical `WARN` lines and fixes:

| Warning | Fix |
| --- | --- |
| `linger ... not enabled` | Step 2.3 (HUMAN) |
| `sweep timer ... not enabled` | Re-run `./install.sh --runner` |
| `systemd --user ... unavailable` | Jobs run without memory caps; add a cron entry running `agent-jobs sweep` every 5 minutes |
| `gh ... not authenticated` | Step 2.2 (HUMAN) |
| `engine X: "X" not found on PATH` | Install the CLI (HUMAN) or set `[engines.X] binary` in `~/.config/agent-jobs/config.toml` |
| `state dir ... accessible by other users` | `chmod 700` the state directory |

Warnings for engines the human does not plan to use can be ignored. Then list models to confirm the CLIs respond:

```sh
agent-jobs models --engine claude
```

## Step 3: Prepare the client

### 3.1 SSH access from client to runner (HUMAN)

On the client, the human creates or chooses a key and authorises it on the runner, for example:

```sh
ssh-keygen -t ed25519 -f ~/.ssh/agent_jobs -C agent-jobs     # if a new key is wanted
ssh-copy-id -i ~/.ssh/agent_jobs.pub runner-user@runner.example.com
```

and adds a host alias to the client's `~/.ssh/config`:

```
Host runner-host
    HostName runner.example.com
    User runner-user
    IdentityFile ~/.ssh/agent_jobs
```

The runner account's login shell must be POSIX compatible (`sh`, `bash`, `dash`, `zsh`; not `fish`), because the client sends commands that the remote shell interprets. The human then connects once interactively (`ssh runner-host true`) to accept the host key. The client always uses `BatchMode=yes`, so passphrase prompts will not work; use an agent or a key the human is comfortable leaving unencrypted for this purpose.

The assistant may verify (this reveals no secrets):

```sh
ssh -o BatchMode=yes runner-host true && echo "ssh ok"
```

### 3.2 Install agent-jobs on the client (ASSISTANT)

```sh
git clone <repository-url> ~/src/agent-jobs
cd ~/src/agent-jobs
./install.sh --client --host runner-host
```

On a single machine used for both roles, use `./install.sh --both --host localhost` (or skip `--host` and run runner commands without the `client` prefix).

### 3.3 Run the client doctor (ASSISTANT)

```sh
agent-jobs client doctor --remote
```

Expected: `ssh`, `scp`, `runner host`, `ssh` and `remote binary` pass, followed by the runner doctor from step 2.5.

## Step 4: Webhook secret (HUMAN)

Skip this step if no webhook is wanted.

1. The human chooses a random secret, for example by running `openssl rand -hex 32` in their own terminal, and configures the receiving endpoint to accept it (by default as `Authorization: Bearer <key>`).
2. The human puts the secret in an environment variable on the **client**, in the environment of the agent process that will submit jobs (for example a service environment file with mode 0600, or a secret manager). This guide calls it `AGENT_JOBS_WEBHOOK_KEY`.
3. The human confirms to the assistant that the variable is set. The assistant checks presence only, with the snippet from [Rules for the assistant](#rules-for-the-assistant).

Payloads carry a `host` field: `host_label` from the runner's `config.toml`, or the runner's hostname when that key is unset or empty (`null` if the hostname cannot be determined). Set `host_label` only if the human wants a different name.

The key travels from the client to the runner over SSH stdin and is stored on the runner in the job directory with mode 0600. It is never on a command line.

## Step 5: Submit a test job (ASSISTANT)

Write a tiny prompt on the client:

```sh
printf 'Reply with the single word: pong\n' > /tmp/agent-jobs-test.md
```

Submit it (replace the workdir with the test workdir from step 1; quote `~` so it expands on the runner):

```sh
agent-jobs client start \
  --engine claude --model sonnet \
  --workdir '~/src/scratch' \
  --prompt-file /tmp/agent-jobs-test.md \
  --caller setup-test \
  --webhook-url https://hooks.example.com/agent-jobs \
  --webhook-key-env AGENT_JOBS_WEBHOOK_KEY
```

Omit the two `--webhook-*` flags if no webhook is configured. Use another engine if the human prefers (`--engine agy` needs no `--model`). The command prints a job id; keep it as `ID`.

Watch it:

```sh
agent-jobs client status ID      # "status": queued -> running -> succeeded
agent-jobs client result ID      # "result_summary" should contain "pong"
```

When using agent-jobs later, read `result_summary` from the webhook payload or `result`, not the raw engine output: the runner keeps the final answer separate from the reasoning stream so the calling agent's context and token usage stay small. Run `agent-jobs client tail ID` or read `attempt-*.events.jsonl` only to debug a failed or stalled job, or when the human asks to see the raw output. To continue a job from the client, use the `resume_client` command from the payload (`agent-jobs client resume ID`).

## Step 6: Verify the webhook (ASSISTANT, with HUMAN for the receiver side)

On the client, inspect the delivery record (this shows no secrets):

```sh
agent-jobs client status ID | grep -A 12 '"notifications"'
```

Expected for a configured webhook: an entry with `"event": "job.finished"`, `"delivered": true` and `"status_code": 200` (only HTTP 200 counts as delivered). Expected without a webhook: `"skipped": true` and `"error": "no webhook configured"`.

If delivery failed, `error` shows the HTTP status or transport error after all retries. Common causes: the URL is not reachable from the runner, the receiver rejects the key, or TLS problems. The human confirms on the receiver side that a `job.finished` payload with the right `job_id` arrived. Do not dump request headers on the receiver to debug, since they contain the key.

## Step 7: Optional code-job test (ASSISTANT)

Only if the human wants code jobs and provides a disposable repository and branch name on the runner:

```sh
printf 'Add a line "hello from agent-jobs" to NOTES.md, commit it on branch agent-jobs-test, push the branch and open a draft pull request.\n' > /tmp/agent-jobs-code.md
agent-jobs client start --engine claude --model sonnet --kind code --branch agent-jobs-test \
  --workdir '~/src/disposable-repo' --prompt-file /tmp/agent-jobs-code.md
```

When it finishes, `result_summary` starts with `CODE JOB COMPLETE: ...` or `CODE JOB NOT COMPLETE (marked failed, exit 3): <reason>`. The check can be re-run with `agent-jobs client check-code --job ID`. Afterwards the human closes the test PR.

## Verification checklist

- [ ] Each chosen AI CLI is installed and logged in on the runner (HUMAN).
- [ ] `gh auth status` succeeds on the runner, or a forge hook is configured (code jobs only).
- [ ] Lingering is enabled for the runner account.
- [ ] `agent-jobs doctor` on the runner shows no `FAIL` lines, and `systemd --user`, `linger`, `sweep timer`, `state dir` and the chosen engines pass.
- [ ] `ssh -o BatchMode=yes runner-host true` succeeds from the client.
- [ ] `agent-jobs client doctor --remote` shows no `FAIL` lines.
- [ ] The webhook key lives only in an environment variable on the client (and in `webhook.key` files on the runner), never in a repository, a command line, a log or the chat.
- [ ] A test job reached `succeeded` and `agent-jobs client result ID` shows the expected answer.
- [ ] The test job's `notifications` show `"delivered": true` for `job.finished` (or `"skipped": true` when no webhook is configured), and the receiver saw the payload.
- [ ] (Code jobs) a test code job produced a `CODE JOB COMPLETE` header.
