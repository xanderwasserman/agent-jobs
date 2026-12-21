#!/bin/sh
# Stub scp: copies the local file to the path after "host:".
set -u
printf 'SCP %s\n' "$*" >>"$STUB_DIR/ssh.log"
printf 'ENV HOOK_KEY=%s\n' "${HOOK_KEY:-}" >>"$STUB_DIR/ssh.log"
while [ $# -gt 0 ] && [ "$1" != "--" ]; do shift; done
shift
cp "$1" "${2#*:}"
