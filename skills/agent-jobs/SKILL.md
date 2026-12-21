---
name: agent-jobs
description: Hand long-running AI work (writing or code changes) to a runner machine with agent-jobs, then track it and act on the finish webhook. Use when a task should run in the background on another machine's Claude Code, Antigravity, Codex or Gemini CLI, or when you need to check, interpret or resume such a job.
---

# agent-jobs

agent-jobs queues a prompt for an AI CLI on a runner machine, runs it in the background, and POSTs a webhook when it finishes. You submit and inspect jobs with `agent-jobs`.

## Two command forms

- **From a client machine** (most common): `agent-jobs client <command> ...`. Commands run on the runner over SSH. A local `--prompt-file` is uploaded for you. The runner host comes from `--host`, `AGENT_JOBS_HOST` or `client.toml`.
- **On the runner itself**: `agent-jobs <command> ...` with the same flags.

The examples below use the client form; drop `client` when running on the runner.

## Start a job

1. Write the prompt to a file. Make it self-contained: the engine sees nothing else.
2. Start it:

```sh
agent-jobs client start \
  --engine claude --model sonnet \
  --workdir '~/src/project' \
  --prompt-file /tmp/task.md \
  --caller my-agent --caller-id <thread-or-task-id>
```

- Prints the job id (for example `20260102-150405-a1b2c3`). Add `--json` for the full record.
- `--workdir` must already exist on the runner. Quote `~` so it expands on the runner.
- Jobs in the same workdir run one at a time; extra jobs wait in `queued`.

### Choosing engine and model

| Engine | Model | Effort | Budget |
| --- | --- | --- | --- |
| `claude` | **required**: `opus`, `sonnet`, `haiku` or a full id | `low` `medium` `high` `xhigh` `max` | `--budget-usd N` |
| `agy` | optional, default: the CLI's own default model | same values, default `medium`; a model id ending in `-low`/`-high`/etc. sets it | not supported |
| `codex` | optional (Codex default) | `minimal` `low` `medium` `high` `xhigh` | not supported |
| `gemini` | optional (`auto`, `pro`, `flash`, ...) | not supported | not supported |

Omitting `--engine` uses the runner's `default_engine` (`claude` unless configured). List options with `agent-jobs client engines` and `agent-jobs client models --engine NAME`.

### Code jobs

If the job must deliver code, mark it so the runner verifies the handoff:

```sh
agent-jobs client start --kind code --branch fix-login --engine claude --model opus \
  --workdir '~/src/project' --prompt-file /tmp/task.md
```

- `--kind code` (alias `--expect-pr`): succeeds only if the work is committed on a named branch, the tree is clean, the branch is pushed, and a PR exists (open or merged) whose head equals the pushed tip.
- `--branch NAME`: require this exact branch. `--repo OWNER/NAME`: PR lookup repository (default from the remote). `--allow-dirty`: accept uncommitted changes. `--no-pr-check`: skip the PR requirement.
- Tell the engine in the prompt to commit, push and open the PR; the runner never does it.

### Webhook

```sh
agent-jobs client start ... \
  --webhook-url https://hooks.example.com/agent-jobs \
  --webhook-key-env AGENT_JOBS_WEBHOOK_KEY
```

- `--webhook-key-env` takes the **name** of an environment variable holding the key; the key is piped to the runner on stdin. On the runner itself use `printf '%s\n' "$AGENT_JOBS_WEBHOOK_KEY" | agent-jobs start ... --webhook-key-stdin`.
- Never put a key on the command line, print it, or log it.
- Defaults send `Authorization: Bearer <key>`; change with `--webhook-auth-header` and `--webhook-auth-scheme` (empty scheme sends the raw key).
- Without `--webhook-url` nothing is sent; poll with `status` or `result` instead.

## Interpret the outcome

The webhook body (and `agent-jobs client result ID`, which has `"event": "job.result"`) is JSON with these key fields:

- `event`: `job.finished`, or `job.stalled` when the engine has been silent for `stall_timeout` (the job is still running; keep waiting by default, and only inspect `tail` if you are debugging the stall or the user asks).
- `status`:
  - `succeeded`: done. Read `result_summary`.
  - `failed`: engine reported failure, exited without a result, could not start, or a code job failed verification. Read `note`.
  - `interrupted`: worker stopped (reboot, shutdown) or found orphaned. Resume it.
  - `oom`: killed by the out-of-memory killer. Resume it, perhaps with a narrower prompt.
  - `cancelled`: someone ran `cancel`.
- `exit_code`: `3` means a code job's work was not handed off (verification failed); `note` holds the reason, for example `branch 'fix-login' not pushed to origin` or `no PR for branch 'fix-login'`.
- `result_summary`: the engine's final answer. For code jobs the first line is a header:
  - `CODE JOB COMPLETE: PR <url> (<state>) head <sha> on branch <branch>`
  - `CODE JOB COMPLETE: pushed head <sha> on branch <branch> (PR check skipped)`
  - `CODE JOB NOT COMPLETE (marked failed, exit 3): <reason>`
- `pr_url`, `head_sha`, `pr_state`, `code_check`: code verification details.
- `resume_client`: the command that continues the job from this client, `agent-jobs client resume ID [--prompt-file FILE]`. `resume` holds the runner-side form (`agent-jobs resume ...`), which only works on the runner itself.
- `note`, `session_id`, `attempt`, `caller`, `caller_id`, `cost_usd`, `duration_ms`, `host`. Unknown values are `null`.

Use `caller_id` to route the result back to the conversation or task that started it.

### Use `result_summary`, not the raw tail

The runner separates the compact final answer (`result_summary`) from the engine's raw reasoning stream so your context window and token usage stay small. Act on `result_summary`, `status` and `note` from the webhook payload or from `agent-jobs client result ID`.

Do not run `agent-jobs client tail` (especially with `--raw` or a large `-n`) or read the raw `attempt-*.events.jsonl` logs during normal runs. Use them only to debug a failed or stalled job, or when the user explicitly asks to inspect the raw tail, and start with the default `-n`.

## Check progress

```sh
agent-jobs client status ID          # full job record as JSON
agent-jobs client list --active      # queued and running jobs
agent-jobs client list --caller my-agent --limit 10
agent-jobs client cancel ID          # stop an active job
agent-jobs client check-code --job ID   # re-run code verification; exit 0 complete, 3 not
```

`status` also shows `notifications`, which records whether each webhook was delivered.

For debugging only (a failed or stalled job, or when the user asks to see the raw output):

```sh
agent-jobs client tail ID            # readable recent engine events; -n N for more, --raw for raw log lines
```

## Resume

Resume a job that is `failed`, `interrupted`, `oom`, `cancelled` or even `succeeded` (to ask a follow-up). It continues the same engine session as a new attempt and notifies the same webhook. Use the `client` form below (also given in the payload's `resume_client` field); `agent-jobs resume` without `client` works only on the runner.

```sh
agent-jobs client resume ID                              # default continuation prompt
agent-jobs client resume ID --prompt-file /tmp/next.md   # custom follow-up
agent-jobs client resume ID --model opus --effort high   # switch model/effort for this attempt
```

- The default prompt asks the engine to continue and finish, includes the previous status and note, and for code jobs restates the commit, push and PR requirements.
- The job must not be active.
- `claude` jobs can always be resumed (the runner assigns the session id). `agy`, `codex` and `gemini` jobs that failed before the CLI reported a conversation or session id cannot be resumed; start a new job instead.

## Exit codes

`0` success, `1` error, `2` usage error, `3` code job not complete (`check-code`). Over `client`, the runner's exit code is returned unchanged.
