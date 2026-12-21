#!/bin/sh
# Stub runner binary: records its arguments, the prompt file content and stdin.
set -u
printf 'ARGS %s\n' "$*" >>"$STUB_DIR/runner.log"
prev=""
for a in "$@"; do
	if [ "$prev" = "--prompt-file" ]; then printf 'PROMPT %s\n' "$(cat "$a")" >>"$STUB_DIR/runner.log"; fi
	prev="$a"
done
case " $* " in *" --webhook-key-stdin "*) printf 'KEY %s\n' "$(cat)" >>"$STUB_DIR/runner.log" ;; esac
echo "job-123"
exit "${STUB_RUNNER_EXIT:-0}"
