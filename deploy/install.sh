#!/bin/sh
# Installs the capivaraflow binary, and with --server sets it up as a system service.
# Safe to run again (it upgrades).
#
#   curl -fsSL https://raw.githubusercontent.com/iagobragadasilva/capivaraflow/main/deploy/install.sh | sh
#   curl -fsSL .../install.sh | sudo sh                    # for every user of the machine
#   curl -fsSL .../install.sh | sudo sh -s -- --server     # a server: binary + systemd service
#   curl -fsSL .../install.sh | sudo sh -s -- --server --address 0.0.0.0 --port 8000
#   ./install.sh --binary dist/capi                     # a local build
#   curl -fsSL .../install.sh | sh -s -- --uninstall
#
# Where it goes, always in one folder:
#   as root:     /opt/capivaraflow/bin/capi, linked from /usr/local/bin/capi
#   as a user:   ~/.capivaraflow/bin/capi, linked from ~/.local/bin/capi
#
# Only the binary: capi are enough to manage servers.
# --server then runs "capi local install", which keeps everything else in
# /opt/capivaraflow too (config, data, the service user's home) plus the systemd
# units and the master key; "capi local uninstall --purge" removes it all.
# A machine without systemd (a plain container image) gets the binary and a hint
# to run "capi local run" in the foreground.
#
# Everything runs from main, called on the last line, so a download cut short by
# "curl | sh" never runs half a script.
set -eu

REPO="${CAPIVARAFLOW_REPO:-iagobragadasilva/capivaraflow}"
# Releases come from GitHub; a mirror serving the same paths can stand in.
DOWNLOAD_URL="${CAPIVARAFLOW_DOWNLOAD_URL:-https://github.com}"
UNIT=/etc/systemd/system/capivaraflow.service

BINARY="" VERSION=latest SERVER=0 UNINSTALL=0 TMP="" PREFIX="" LINK=""
SERVICE_ARGS=""

say() { printf '\033[1m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[33mwarning:\033[0m %s\n' "$*" >&2; }
die() { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }
cleanup() { if [ -n "$TMP" ]; then rm -rf "$TMP"; fi; }

usage() {
	cat <<'EOF'
Install or upgrade capivaraflow. Without options only the binary is installed
(enough for capi); --server also runs it as a systemd service.

  curl -fsSL https://raw.githubusercontent.com/iagobragadasilva/capivaraflow/main/deploy/install.sh | sh
  curl -fsSL .../install.sh | sudo sh -s -- --server [service options]

  --version VERSION   release to install (default: the latest)
  --binary PATH       install this binary instead of downloading a release
  --server            also install the service (needs root and systemd); the same as
                      running "sudo capi local install" afterwards
  --uninstall         remove the binary; on a server, use "sudo capi local uninstall"

Service options, with --server (see "capi local install --help"):
  --address ADDR      listen address on first install (default 127.0.0.1)
  --port PORT         port on first install (default 7731)
  --docker            run capivaraflow's containers on Docker
  --public-ports      let the service listen on ports 80 and 443 for routes with automatic HTTPS
  --no-start          install without starting the service
EOF
	exit "${1:-0}"
}

fetch() { # fetch URL FILE
	if command -v curl >/dev/null; then
		curl -fsSL --retry 3 -o "$2" "$1"
	elif command -v wget >/dev/null; then
		wget -q -O "$2" "$1"
	else
		die "curl or wget is needed to download capivaraflow."
	fi
}

sha256() {
	if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1
	else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

# download_release fetches the binary for this machine and checks its SHA-256
# against the release's SHA256SUMS. Sets BINARY.
download_release() {
	case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "there is no capivaraflow release for $(uname -m); build it from source and pass --binary." ;;
	esac
	asset="capi_linux_$arch"
	if [ "$VERSION" = latest ]; then
		base="$DOWNLOAD_URL/$REPO/releases/latest/download"
	else
		base="$DOWNLOAD_URL/$REPO/releases/download/$VERSION"
	fi
	TMP="$(mktemp -d)"
	say "Downloading $asset ($VERSION) from $DOWNLOAD_URL/$REPO"
	fetch "$base/$asset" "$TMP/$asset" || die "could not download $base/$asset"
	fetch "$base/SHA256SUMS" "$TMP/SHA256SUMS" || die "could not download $base/SHA256SUMS"
	want="$(awk -v a="$asset" '{ f = $2; sub(/^\*/, "", f); if (f == a) print $1 }' "$TMP/SHA256SUMS")"
	[ -n "$want" ] && [ "$want" = "$(sha256 "$TMP/$asset")" ] ||
		die "the downloaded binary does not match the release checksum; nothing was changed."
	chmod 0755 "$TMP/$asset"
	BINARY="$TMP/$asset"
}

# place: root installs for everyone in /opt/capivaraflow, a user in ~/.capivaraflow.
place() {
	if [ "$(id -u)" -eq 0 ]; then
		PREFIX=/opt/capivaraflow LINK=/usr/local/bin/capi
	else
		PREFIX="$HOME/.capivaraflow" LINK="$HOME/.local/bin/capi"
	fi
}

install_binary() {
	"$BINARY" version >/dev/null 2>&1 || die "$BINARY does not run on this machine (wrong architecture?)."
	new="$("$BINARY" version 2>/dev/null | head -n1)"
	dst="$PREFIX/bin/capi"
	mkdir -p "$PREFIX/bin"
	if [ -f "$dst" ] && cmp -s "$BINARY" "$dst"; then
		say "capivaraflow $new is already installed at $dst"
	else
		old="$("$dst" version 2>/dev/null | head -n1 || true)"
		if [ -n "$old" ]; then say "Installing capivaraflow $new at $dst (replacing $old)"; else say "Installing capivaraflow $new at $dst"; fi
		# Atomic replace, so an upgrade never leaves half a file.
		cp "$BINARY" "$dst.new"
		chmod 0755 "$dst.new"
		mv -f "$dst.new" "$dst"
	fi
	mkdir -p "$(dirname "$LINK")"
	if [ -L "$LINK" ] || [ ! -e "$LINK" ]; then
		ln -sfn "$dst" "$LINK"
	else
		warn "$LINK is another file; left it alone (capivaraflow is at $dst)"
	fi
	# The binary was called capivaraflow before 0.1.50.
	rm -f "$PREFIX/bin/capivaraflow"
	# Earlier installers put /opt/capivaraflow/bin on the PATH this way.
	if [ "$(id -u)" -eq 0 ] && [ -f /etc/profile.d/capivaraflow.sh ]; then rm -f /etc/profile.d/capivaraflow.sh; fi
	case ":$PATH:" in
	*":$(dirname "$LINK"):"*) ;;
	*) warn "$(dirname "$LINK") is not on your PATH; add it, or run $dst" ;;
	esac
}

uninstall() {
	place
	if [ "$(id -u)" -eq 0 ] && [ -f "$UNIT" ]; then
		die "capivaraflow runs as a service here: sudo capi local uninstall [--purge]"
	fi
	if [ -L "$LINK" ]; then rm -f "$LINK"; fi
	rm -rf "${PREFIX:?}/bin"
	rmdir "$PREFIX" 2>/dev/null || true
	say "Removed capivaraflow from $PREFIX"
}

main() {
	while [ $# -gt 0 ]; do
		case "$1" in
		--version) VERSION="${2:?}"; shift ;;
		--binary) BINARY="${2:?}"; shift ;;
		--server) SERVER=1 ;;
		--uninstall) UNINSTALL=1 ;;
		--address | --port) SERVICE_ARGS="$SERVICE_ARGS $1 ${2:?}"; SERVER=1; shift ;;
		--docker | --public-ports | --no-start) SERVICE_ARGS="$SERVICE_ARGS $1"; SERVER=1 ;;
		--purge | --yes) die "$1 is now: sudo capi local uninstall $1" ;;
		-h | --help) usage ;;
		*) warn "unknown option $1"; usage 1 ;;
		esac
		shift
	done

	[ "$(uname -s)" = Linux ] || die "capivaraflow releases are for Linux; elsewhere build it from source."
	trap cleanup EXIT

	if [ "$UNINSTALL" -eq 1 ]; then
		uninstall
		return
	fi
	# A server installed earlier keeps being upgraded as one.
	if [ "$(id -u)" -eq 0 ] && [ -f "$UNIT" ]; then SERVER=1; fi
	if [ "$SERVER" -eq 1 ] && [ "$(id -u)" -ne 0 ]; then
		die "--server needs root: curl ... | sudo sh -s -- --server"
	fi

	# From a checkout or an unpacked release, a build next to the script wins
	# unless a version is asked for. Under "curl | sh" there is no script file.
	if [ -z "$BINARY" ] && [ "$VERSION" = latest ] && [ -f "$0" ]; then
		here="$(cd "$(dirname "$0")" && pwd)"
		for c in "$here/capi" "$here/../dist/capi"; do
			if [ -f "$c" ]; then BINARY="$c"; break; fi
		done
	fi
	[ -n "$BINARY" ] || download_release
	[ -f "$BINARY" ] || die "binary not found: $BINARY"

	place
	install_binary

	if [ "$SERVER" -eq 0 ]; then
		say "Done. Connect to a server with: capi login https://your-server"
		[ "$(id -u)" -ne 0 ] || echo "    To run a server here: sudo capi local install"
		return
	fi
	if [ ! -d /run/systemd/system ]; then
		warn "this machine is not running systemd (a container?), so no service was installed."
		echo "    Run capivaraflow in the foreground and let the container runtime restart it:"
		echo "    CAPIVARAFLOW_MASTER_KEY_FILE=/path/to/key capi local run --address 0.0.0.0"
		return
	fi
	# shellcheck disable=SC2086 # the options are words on purpose
	# Releases before 0.1.52 have "capi server service install" instead.
	if "$PREFIX/bin/capi" local --help >/dev/null 2>&1; then
		"$PREFIX/bin/capi" local install $SERVICE_ARGS
	else
		"$PREFIX/bin/capi" server service install $SERVICE_ARGS
	fi
}

main "$@"
