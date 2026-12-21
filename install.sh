#!/bin/sh
# Install agent-jobs on a runner machine, a client machine, or both.
# Safe to re-run: every step is idempotent.

set -eu

REPO_URL="https://github.com/xanderwasserman/agent-jobs"
BIN_DIR="${AGENT_JOBS_BIN_DIR:-$HOME/.local/bin}"
CONFIG_DIR="${AGENT_JOBS_CONFIG_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/agent-jobs}"
UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
ROLE=""
SOURCE="auto"
VERSION="latest"
VERSION_SET=0
SOURCE_FLAG=""
BINARY=""
WITH_REAPER=0
HOST=""
RUN_DOCTOR=1

usage() {
	cat <<USAGE
Usage: install.sh (--runner | --client | --both) [options]

Roles:
  --runner          Install the binary, systemd user units and timers
  --client          Install the binary and client configuration
  --both            Both of the above on one machine

Options:
  --bin-dir DIR     Install directory (default: \$HOME/.local/bin)
  --from-source     Build with Go from this checkout (default when Go and the source are present)
  --download        Download a published release binary instead of building
  --binary FILE     Install this prebuilt binary (for example from make dist)
  --version TAG     Release tag to download (default: latest)
  --with-reaper     Also enable the hourly stale dev-server reaper (runner)
  --host HOST       Runner SSH host to write into the client config (client)
  --no-doctor       Skip the doctor preflight at the end
  -h, --help        Show this help

--from-source, --download and --binary are mutually exclusive.
USAGE
}

log() { printf '==> %s\n' "$*"; }
die() {
	printf 'install.sh: %s\n' "$*" >&2
	exit 1
}

# set_source records the install mode; different mode flags conflict.
set_source() {
	if [ -n "$SOURCE_FLAG" ] && [ "$SOURCE_FLAG" != "$2" ]; then
		die "$SOURCE_FLAG and $2 cannot be combined"
	fi
	SOURCE="$1"
	SOURCE_FLAG="$2"
}

# add_role combines role flags: repeating one keeps it, mixing them means both.
add_role() {
	case "$ROLE:$1" in
	:*) ROLE="$1" ;;
	"$1:$1") ;;
	*) ROLE="both" ;;
	esac
}

while [ $# -gt 0 ]; do
	case "$1" in
	--runner) add_role runner ;;
	--client) add_role client ;;
	--both) add_role both ;;
	--bin-dir)
		[ $# -ge 2 ] || die "--bin-dir needs a value"
		BIN_DIR="$2"
		shift
		;;
	--from-source) set_source source --from-source ;;
	--download) set_source download --download ;;
	--binary)
		[ $# -ge 2 ] || die "--binary needs a value"
		[ -z "$BINARY" ] || [ "$BINARY" = "$2" ] || die "--binary given more than once"
		set_source file --binary
		BINARY="$2"
		shift
		;;
	--version)
		[ $# -ge 2 ] || die "--version needs a value"
		VERSION="$2"
		VERSION_SET=1
		shift
		;;
	--with-reaper) WITH_REAPER=1 ;;
	--host)
		[ $# -ge 2 ] || die "--host needs a value"
		HOST="$2"
		shift
		;;
	--no-doctor) RUN_DOCTOR=0 ;;
	-h | --help)
		usage
		exit 0
		;;
	*) die "unknown option: $1 (see --help)" ;;
	esac
	shift
done

[ -n "$ROLE" ] || {
	usage >&2
	exit 2
}
if [ "$VERSION_SET" -eq 1 ]; then
	case "$SOURCE" in
	file | source) die "--version only applies to downloads and cannot be combined with $SOURCE_FLAG" ;;
	esac
fi

newline='
'
for dir in "$BIN_DIR" "$CONFIG_DIR" "${AGENT_JOBS_STATE_DIR:-}" "${XDG_STATE_HOME:-}"; do
	case "$dir" in
	*"$newline"*) die "directory names must not contain newlines" ;;
	esac
done
if [ -n "$HOST" ]; then
	case "$HOST" in
	-*) die "--host must not start with '-'" ;;
	esac
	if [ "$(printf '%s' "$HOST" | tr -d '[:cntrl:]')" != "$HOST" ]; then
		die "--host must not contain control characters"
	fi
fi

if [ "$ROLE" != "client" ]; then
	case "$BIN_DIR" in
	*\"* | *\\*) die "the systemd units cannot run a binary whose path holds quotes or backslashes; choose another --bin-dir" ;;
	esac
fi

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/agent-jobs-install.XXXXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

build_from_source() {
	command -v go >/dev/null 2>&1 || die "Go is not installed; use --binary or --download"
	[ -f "$SCRIPT_DIR/go.mod" ] || die "no source checkout next to install.sh; use --binary or --download"
	version="$(git -C "$SCRIPT_DIR" describe --tags --always --dirty 2>/dev/null || echo dev)"
	log "Building agent-jobs $version from source"
	(cd "$SCRIPT_DIR" && CGO_ENABLED=0 go build -trimpath \
		-ldflags "-s -w -X github.com/xanderwasserman/agent-jobs/internal/cli.Version=$version" \
		-o "$TMP_DIR/agent-jobs" ./cmd/agent-jobs)
}

download_release() {
	os="$(uname -s | tr '[:upper:]' '[:lower:]')"
	case "$(uname -m)" in
	x86_64 | amd64) arch="amd64" ;;
	aarch64 | arm64) arch="arm64" ;;
	*) die "unsupported architecture: $(uname -m)" ;;
	esac
	asset="agent-jobs-$os-$arch"
	if [ "$VERSION" = "latest" ]; then
		base="$REPO_URL/releases/latest/download"
	else
		base="$REPO_URL/releases/download/$VERSION"
	fi
	command -v curl >/dev/null 2>&1 || die "curl is required to download releases"
	log "Downloading $asset ($VERSION)"
	status="$(curl -sSL --retry 3 -w '%{http_code}' -o "$TMP_DIR/agent-jobs" "$base/$asset")" || die "download failed: $base/$asset"
	case "$status" in
	2??) ;;
	404) die "no release asset at $base/$asset; if no release is published yet, install from a checkout with Go or with --binary (see README)" ;;
	*) die "download failed with HTTP $status: $base/$asset" ;;
	esac
	curl -fsSL --retry 3 -o "$TMP_DIR/checksums.txt" "$base/checksums.txt" || die "download failed: $base/checksums.txt"
	expected="$(awk -v a="$asset" '$2 == a { print $1 }' "$TMP_DIR/checksums.txt")"
	[ -n "$expected" ] || die "no checksum for $asset"
	if command -v sha256sum >/dev/null 2>&1; then
		actual="$(sha256sum "$TMP_DIR/agent-jobs" | awk '{ print $1 }')"
	else
		actual="$(shasum -a 256 "$TMP_DIR/agent-jobs" | awk '{ print $1 }')"
	fi
	[ "$expected" = "$actual" ] || die "checksum mismatch for $asset"
}

copy_binary() {
	[ ! -d "$BINARY" ] || die "$BINARY is a directory, not a binary"
	[ -e "$BINARY" ] || die "no such file: $BINARY"
	[ -f "$BINARY" ] || die "$BINARY is not a regular file"
	cp "$BINARY" "$TMP_DIR/agent-jobs"
	out="$("$TMP_DIR/agent-jobs" version 2>/dev/null)" || die "$BINARY does not run on this machine"
	case "$out" in
	"agent-jobs "*) ;;
	*) die "$BINARY is not an agent-jobs binary" ;;
	esac
}

install_binary() {
	case "$SOURCE" in
	file) copy_binary ;;
	source) build_from_source ;;
	download) download_release ;;
	auto)
		if command -v go >/dev/null 2>&1 && [ -f "$SCRIPT_DIR/go.mod" ]; then
			build_from_source
		else
			download_release
		fi
		;;
	esac
	mkdir -p "$BIN_DIR"
	install -m 0755 "$TMP_DIR/agent-jobs" "$BIN_DIR/agent-jobs"
	log "Installed $BIN_DIR/agent-jobs"
	case ":$PATH:" in
	*":$BIN_DIR:"*) ;;
	*) log "Note: $BIN_DIR is not on PATH; add it to your shell profile" ;;
	esac
}

# sd_escape escapes a value for a double-quoted systemd unit setting.
sd_escape() {
	printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/%/%%/g'
}

# exec_start renders the quoted binary path for ExecStart, using %h for the
# home directory.
exec_start() {
	case "$BIN_DIR" in
	"$HOME"/*) printf '"%%h/%s/agent-jobs"' "$(sd_escape "${BIN_DIR#"$HOME"/}")" ;;
	*) printf '"%s/agent-jobs"' "$(sd_escape "$BIN_DIR")" ;;
	esac
}

# unit_environment prints Environment= lines for the directory variables set
# during installation, so timers use the same configuration and state
# directories as the runner.
unit_environment() {
	for name in AGENT_JOBS_CONFIG_DIR AGENT_JOBS_STATE_DIR XDG_CONFIG_HOME XDG_STATE_HOME; do
		eval "value=\${$name:-}"
		if [ -n "$value" ]; then
			printf 'Environment="%s=%s"\n' "$name" "$(sd_escape "$value")"
		fi
	done
}

# render_unit prints the systemd user unit named $1.
render_unit() {
	case "$1" in
	agent-jobs-sweep.service)
		printf '[Unit]\nDescription=agent-jobs: mark orphaned jobs interrupted\n\n[Service]\nType=oneshot\n'
		unit_environment
		printf 'ExecStart=%s sweep\n' "$(exec_start)"
		;;
	agent-jobs-sweep.timer)
		cat <<'UNIT'
[Unit]
Description=agent-jobs: sweep orphaned jobs every 5 minutes and after boot

[Timer]
OnBootSec=2min
OnStartupSec=1min
OnUnitActiveSec=5min
Persistent=false

[Install]
WantedBy=timers.target
UNIT
		;;
	agent-jobs-reap.service)
		printf '[Unit]\nDescription=agent-jobs: stop stale dev servers and watchers\n\n[Service]\nType=oneshot\n'
		unit_environment
		printf 'ExecStart=%s reap\n' "$(exec_start)"
		;;
	agent-jobs-reap.timer)
		cat <<'UNIT'
[Unit]
Description=agent-jobs: reap stale dev servers hourly

[Timer]
OnBootSec=15min
OnUnitActiveSec=1h

[Install]
WantedBy=timers.target
UNIT
		;;
	*) die "unknown unit $1" ;;
	esac
}

install_unit() {
	render_unit "$1" >"$TMP_DIR/$1"
	install -m 0644 "$TMP_DIR/$1" "$UNIT_DIR/$1"
}

setup_runner() {
	(umask 077 && mkdir -p "$CONFIG_DIR/engines")
	chmod 700 "$CONFIG_DIR" "$CONFIG_DIR/engines"
	if [ ! -f "$CONFIG_DIR/config.toml" ] && [ -f "$SCRIPT_DIR/contrib/config.example.toml" ]; then
		install -m 0600 "$SCRIPT_DIR/contrib/config.example.toml" "$CONFIG_DIR/config.toml"
		log "Wrote $CONFIG_DIR/config.toml (all settings commented out, defaults apply)"
	fi
	if ! command -v systemctl >/dev/null 2>&1 || ! systemctl --user show-environment >/dev/null 2>&1; then
		log "systemd user services are unavailable: jobs will run as detached processes without memory caps."
		log "Schedule 'agent-jobs sweep' every 5 minutes with cron instead of the timer."
		return 0
	fi
	mkdir -p "$UNIT_DIR"
	install_unit agent-jobs-sweep.service
	install_unit agent-jobs-sweep.timer
	if [ "$WITH_REAPER" -eq 1 ]; then
		install_unit agent-jobs-reap.service
		install_unit agent-jobs-reap.timer
	fi
	systemctl --user daemon-reload
	systemctl --user enable --now agent-jobs-sweep.timer >/dev/null
	log "Enabled agent-jobs-sweep.timer"
	if [ "$WITH_REAPER" -eq 1 ]; then
		systemctl --user enable --now agent-jobs-reap.timer >/dev/null
		log "Enabled agent-jobs-reap.timer"
	fi
	if command -v loginctl >/dev/null 2>&1; then
		linger="$(loginctl show-user "$(id -un)" --property=Linger 2>/dev/null || true)"
		if [ "$linger" != "Linger=yes" ]; then
			log "Lingering is off. Run 'loginctl enable-linger' so jobs survive logout and timers run after boot."
		fi
	fi
}

setup_client() {
	mkdir -p "$CONFIG_DIR"
	chmod 700 "$CONFIG_DIR"
	client_cfg="$CONFIG_DIR/client.toml"
	if [ -f "$client_cfg" ]; then
		log "Keeping existing $client_cfg"
	elif [ -n "$HOST" ]; then
		umask 077
		printf 'host = "%s"\n' "$(printf '%s' "$HOST" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g')" >"$client_cfg"
		log "Wrote $client_cfg"
	else
		log "No runner host given. Create $client_cfg with: host = \"<ssh host>\""
		log "or export AGENT_JOBS_HOST, or rerun with --host HOST."
	fi
}

install_binary
case "$ROLE" in
runner) setup_runner ;;
client) setup_client ;;
both)
	setup_runner
	setup_client
	;;
esac

if [ "$RUN_DOCTOR" -eq 1 ]; then
	status=0
	if [ "$ROLE" = "runner" ] || [ "$ROLE" = "both" ]; then
		log "Runner doctor"
		"$BIN_DIR/agent-jobs" doctor || status=$?
	fi
	if [ "$ROLE" = "client" ] || [ "$ROLE" = "both" ]; then
		log "Client doctor"
		"$BIN_DIR/agent-jobs" client doctor || status=$?
	fi
	[ "$status" -eq 0 ] || log "doctor reported failures; fix them and run it again"
	exit "$status"
fi
