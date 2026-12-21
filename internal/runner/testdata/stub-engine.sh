#!/bin/sh
# Stub engine speaking the claude stream-json protocol, driven by STUB_* variables.
set -u

sid=""
prev=""
resume=0
for a in "$@"; do
	case "$prev" in --session-id | --resume) sid="$a" ;; esac
	[ "$a" = "--resume" ] && resume=1
	prev="$a"
done
if [ -n "${STUB_ARGV_FILE:-}" ]; then printf '%s\n' "$*" >>"$STUB_ARGV_FILE"; fi
prompt="$(cat)"
if [ -n "${STUB_STDIN_FILE:-}" ]; then printf '%s\n' "$prompt" >>"$STUB_STDIN_FILE"; fi
if [ -n "${STUB_EVENTS_FILE:-}" ]; then echo "start ${AGENT_JOBS_JOB_ID:-}" >>"$STUB_EVENTS_FILE"; fi

emit_result() {
	printf '{"type":"result","subtype":"%s","is_error":%s,"result":"%s","session_id":"%s","total_cost_usd":0.5,"num_turns":1,"duration_ms":10,"usage":{"input_tokens":3}}\n' "$1" "$2" "$3" "$sid"
}

mode="${STUB_MODE:-success}"
if [ "$resume" -eq 1 ]; then mode="${STUB_MODE_RESUME:-$mode}"; fi

printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$sid"
case "$mode" in
success)
	sleep "${STUB_SLEEP:-0}"
	emit_result success false "done: $(printf '%s\n' "$prompt" | head -n 1 | sed 's/[\\"]//g')"
	;;
fail)
	emit_result error_during_execution true "it broke"
	exit 1
	;;
noresult)
	echo "boom: engine crashed" >&2
	exit 2
	;;
oom)
	kill -9 $$
	;;
childoom)
	sh -c 'kill -9 $$' || true
	if [ "${STUB_CHILD_OOM_RESULT:-success}" = success ]; then
		emit_result success false "survived"
	else
		emit_result error_during_execution true "test runner was killed"
		exit 1
	fi
	;;
hang)
	emit_result success false "done"
	sleep 60
	;;
silent)
	sleep "${STUB_SLEEP:-1}"
	emit_result success false "late"
	;;
sleep)
	sleep 60
	;;
push)
	branch="${STUB_BRANCH:-feat}"
	git checkout -q -b "$branch" 2>/dev/null || git checkout -q "$branch"
	date +%s%N >work.txt
	git add work.txt
	git -c user.name=Test -c user.email=test@example.com commit -q -m work
	git push -q -u origin "$branch"
	emit_result success false "pushed"
	;;
esac
if [ -n "${STUB_EVENTS_FILE:-}" ]; then echo "end ${AGENT_JOBS_JOB_ID:-}" >>"$STUB_EVENTS_FILE"; fi
exit 0
