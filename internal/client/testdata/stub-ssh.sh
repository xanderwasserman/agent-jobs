#!/bin/sh
# Stub ssh: logs argv and stdin, fails STUB_SSH_FAILS times with exit 255,
# then runs the remote command locally.
set -u
log="$STUB_DIR/ssh.log"
printf 'ARGV %s\n' "$*" >>"$log"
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
printf '%s\n' "$input" | sh -c "$1"
