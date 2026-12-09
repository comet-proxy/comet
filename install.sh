#!/bin/sh
# comet installer: downloads the release binary for this OS/arch from GitHub,
# verifies its SHA-256 checksum and installs it.
#
#   curl -fsSL https://raw.githubusercontent.com/comet-proxy/comet/main/install.sh | sh
#   curl -fsSL .../install.sh | sh -s -- --version v0.1.0 --dir ~/.local/bin
#
# Options (or environment variables):
#   --version <tag>   COMET_VERSION       release tag, default: latest
#   --dir <path>      COMET_INSTALL_DIR   install directory, default: /usr/local/bin
#   --systemd                             also install and start systemd units (Linux, needs
#                                         root): two instances, comet@a and comet@b, serve
#                                         together, so one that fails never stops the service
#   --single                              with --systemd: one instance (comet.service) instead
#   --no-swap             COMET_NO_SWAP=1 do not restart the running instances after installing
#
# When comet@ instances are running, the new binary is put in service with
# `comet swap`: the other pair starts on it, the old pair drains and exits.
# A running comet.service is moved to the two instances without a gap.
set -eu

REPO="comet-proxy/comet"
BASE="${COMET_DOWNLOAD_BASE:-https://github.com/$REPO/releases}"
VERSION="${COMET_VERSION:-latest}"
DIR="${COMET_INSTALL_DIR:-/usr/local/bin}"
SYSTEMD=0
SINGLE=0
NOSWAP="${COMET_NO_SWAP:-0}"

say() { printf 'comet-install: %s\n' "$*" >&2; }
die() { say "error: $*"; exit 1; }

while [ $# -gt 0 ]; do
	case "$1" in
	--version) VERSION="${2:?--version needs a tag}"; shift 2 ;;
	--version=*) VERSION="${1#*=}"; shift ;;
	--dir) DIR="${2:?--dir needs a path}"; shift 2 ;;
	--dir=*) DIR="${1#*=}"; shift ;;
	--systemd) SYSTEMD=1; shift ;;
	--swap) shift ;; # the default now
	--single) SINGLE=1; shift ;;
	--no-swap) NOSWAP=1; shift ;;
	-h|--help) sed -n '2,19p' "$0" 2>/dev/null || true; exit 0 ;;
	*) die "unknown option: $1" ;;
	esac
done

# --- platform ---
case "$(uname -s)" in
Linux) OS=linux ;;
Darwin) OS=darwin ;;
*) die "unsupported OS: $(uname -s) (build from source: go install github.com/$REPO/cmd/comet@latest; v0.8.0 and earlier: github.com/$REPO@<version>)" ;;
esac
case "$(uname -m)" in
x86_64|amd64) ARCH=amd64 ;;
aarch64|arm64) ARCH=arm64 ;;
*) die "unsupported architecture: $(uname -m) (build from source: go install github.com/$REPO/cmd/comet@latest; v0.8.0 and earlier: github.com/$REPO@<version>)" ;;
esac

# --- tools ---
if command -v curl >/dev/null 2>&1; then
	fetch() { curl -fsSL --retry 3 -o "$2" "$1"; }
	final_url() { curl -fsSLI -o /dev/null -w '%{url_effective}' "$1"; }
elif command -v wget >/dev/null 2>&1; then
	fetch() { wget -q -O "$2" "$1"; }
	final_url() { wget -q --max-redirect=5 -S --spider "$1" 2>&1 | sed -n 's/^ *[Ll]ocation: *//p' | tail -n 1 | tr -d '\r'; }
else
	die "need curl or wget"
fi
if command -v sha256sum >/dev/null 2>&1; then
	sha256() { sha256sum "$1" | cut -d' ' -f1; }
elif command -v shasum >/dev/null 2>&1; then
	sha256() { shasum -a 256 "$1" | cut -d' ' -f1; }
else
	die "need sha256sum or shasum to verify the download"
fi
command -v tar >/dev/null 2>&1 || die "need tar"

# --- version ---
if [ "$VERSION" = latest ]; then
	url=$(final_url "$BASE/latest") || die "cannot reach $BASE/latest"
	VERSION="${url##*/}"
	case "$VERSION" in
	v[0-9]*) ;;
	*) die "no release found at $BASE (got '$VERSION')" ;;
	esac
fi
case "$VERSION" in v*) ;; *) VERSION="v$VERSION" ;; esac

NAME="comet_${VERSION}_${OS}_${ARCH}"
TMP=$(mktemp -d 2>/dev/null || mktemp -d -t comet)
trap 'rm -rf "$TMP"' EXIT INT TERM

say "downloading comet $VERSION for $OS/$ARCH"
fetch "$BASE/download/$VERSION/$NAME.tar.gz" "$TMP/$NAME.tar.gz" || die "download failed: $BASE/download/$VERSION/$NAME.tar.gz"
fetch "$BASE/download/$VERSION/SHA256SUMS" "$TMP/SHA256SUMS" || die "download failed: SHA256SUMS"

want=$(awk -v f="$NAME.tar.gz" '$2 == f || $2 == "*"f {print $1}' "$TMP/SHA256SUMS")
[ -n "$want" ] || die "$NAME.tar.gz is not listed in SHA256SUMS"
got=$(sha256 "$TMP/$NAME.tar.gz")
[ "$want" = "$got" ] || die "checksum mismatch for $NAME.tar.gz (want $want, got $got)"

tar -xzf "$TMP/$NAME.tar.gz" -C "$TMP"
BIN="$TMP/$NAME/comet"
[ -f "$BIN" ] || die "archive does not contain $NAME/comet"
chmod 755 "$BIN"

# --- install ---
SUDO=""
if [ ! -d "$DIR" ]; then
	mkdir -p "$DIR" 2>/dev/null || SUDO=sudo
fi
if [ -z "$SUDO" ] && [ ! -w "$DIR" ]; then SUDO=sudo; fi
if [ -n "$SUDO" ]; then
	[ "$(id -u)" -eq 0 ] && SUDO=""
fi
if [ -n "$SUDO" ]; then
	command -v sudo >/dev/null 2>&1 || die "$DIR is not writable; rerun as root or pass --dir ~/.local/bin"
	say "installing to $DIR (using sudo)"
	sudo mkdir -p "$DIR"
fi
# write next to the target, then rename: replacing a running binary is safe
$SUDO cp "$BIN" "$DIR/.comet.new"
$SUDO mv -f "$DIR/.comet.new" "$DIR/comet"
say "installed $("$DIR/comet" version 2>/dev/null || echo "$DIR/comet")"

[ "$SINGLE" = 0 ] || [ "$SYSTEMD" = 1 ] || die "--single needs --systemd"
SUDO_S=""; [ "$(id -u)" -eq 0 ] || SUDO_S=sudo

# comet@ instances running?
instances_running() {
	command -v systemctl >/dev/null 2>&1 || return 1
	for i in a b c d; do
		systemctl is-active --quiet "comet@$i.service" && return 0
	done
	return 1
}

if [ "$SYSTEMD" = 1 ]; then
	[ "$OS" = linux ] || die "--systemd is Linux only"
	command -v systemctl >/dev/null 2>&1 || die "systemctl not found"
	if [ "$SINGLE" = 1 ] && instances_running; then
		die "comet@ instances are running; stop them before --single: sudo systemctl disable --now comet@a comet@b comet@c comet@d"
	fi
	RAW="${COMET_RAW_BASE:-https://raw.githubusercontent.com/$REPO/$VERSION}"
	for f in comet.service comet@.service comet.socket comet.env.example; do
		fetch "$RAW/deploy/$f" "$TMP/$f" || die "download failed: deploy/$f"
	done
	for f in comet.service comet@.service; do
		sed "s#/usr/local/bin/comet#$DIR/comet#" "$TMP/$f" > "$TMP/$f.out"
		$SUDO_S install -m 644 "$TMP/$f.out" "/etc/systemd/system/$f"
	done
	$SUDO_S install -m 644 "$TMP/comet.socket" /etc/systemd/system/comet.socket
	$SUDO_S install -d -m 755 /etc/comet
	[ -e /etc/comet/comet.env ] || $SUDO_S install -m 600 "$TMP/comet.env.example" /etc/comet/comet.env
	if [ "$SINGLE" = 1 ]; then
		$SUDO_S rm -f /etc/systemd/system/comet.socket.d/instances.conf
		$SUDO_S systemctl daemon-reload
		say "systemd units installed. Next: sudo systemctl enable --now comet.socket"
		exit 0
	fi
	$SUDO_S install -d -m 755 /etc/systemd/system/comet.socket.d
	printf '[Socket]\nService=comet@a.service\n' > "$TMP/instances.conf"
	$SUDO_S install -m 644 "$TMP/instances.conf" /etc/systemd/system/comet.socket.d/instances.conf
	$SUDO_S systemctl daemon-reload
	if ! instances_running; then
		$SUDO_S systemctl start comet.socket
		say "starting comet@a and comet@b"
		$SUDO_S systemctl start comet@a.service comet@b.service || {
			$SUDO_S systemctl stop --no-block comet@a.service comet@b.service
			die "the instances did not start (journalctl -u comet@a); nothing else was changed"
		}
		INSTANCES_STARTED=1
	fi
fi

# the instances serve: an old single comet.service drains and exits, for good
retire_single() {
	if systemctl is-enabled --quiet comet.service 2>/dev/null || systemctl is-active --quiet comet.service; then
		say "moving from comet.service to the two instances"
		$SUDO_S systemctl disable --quiet comet.service
		$SUDO_S systemctl stop --no-block comet.service
	fi
	# boot starts comet@a and comet@b
	$SUDO_S systemctl enable --quiet comet.socket comet@a.service comet@b.service
}

if [ "${INSTANCES_STARTED:-0}" = 1 ]; then
	retire_single
	say "comet@a and comet@b are serving on $(systemctl show -p Listen --value comet.socket)"
	say "upgrades: sudo comet update, or rerun this installer"
	exit 0
fi

if [ "$NOSWAP" != 1 ] && instances_running; then
	say "swapping the running instances onto the new binary"
	$SUDO_S "$DIR/comet" swap || die "swap failed; the old instances keep serving"
	[ "$SYSTEMD" = 0 ] || retire_single
	exit 0
fi
[ "$SYSTEMD" = 0 ] || ! instances_running || retire_single

case ":$PATH:" in *":$DIR:"*) ;; *) say "note: $DIR is not on your PATH" ;; esac
say "next: run comet, and give clients a GitHub token as their API key"
