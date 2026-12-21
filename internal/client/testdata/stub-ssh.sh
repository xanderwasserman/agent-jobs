#!/bin/sh
# Stub ssh: logs argv, stdin and whether HOOK_KEY is inherited, fails
# STUB_SSH_FAILS times with exit 255, then runs the remote command locally.
# The first STUB_SSH_DROPS successful runs exit 255 after the remote command
# ran, like a connection dropped mid-command.
set -u
log="$STUB_DIR/ssh.log"
printf 'ARGV %s\n' "$*" >>"$log"
printf 'ENV HOOK_KEY=%s\n' "${HOOK_KEY:-}" >>"$log"
count_file="$STUB_DIR/ssh.count"
count=$(cat "$count_file" 2>/dev/null || echo 0)
count=$((count + 1))
echo "$count" >"$count_file"
if [ "$count" -le "${STUB_SSH_FAILS:-0}" ]; then
	echo "ssh: connect to host runner port 22: Connection refused" >&2
	exit 255
fi
while [ $# -gt 0 ] && [ "$1" != "--" ]; do shift; done
shift
input="$(cat)"
printf 'STDIN %s\n' "$input" >>"$log"
status=0
printf '%s\n' "$input" | sh -c "$1" || status=$?
drops=$(cat "$STUB_DIR/ssh.drops" 2>/dev/null || echo 0)
if [ "$drops" -lt "${STUB_SSH_DROPS:-0}" ]; then
	echo $((drops + 1)) >"$STUB_DIR/ssh.drops"
	echo "client_loop: send disconnect: Broken pipe" >&2
	exit 255
fi
exit "$status"
