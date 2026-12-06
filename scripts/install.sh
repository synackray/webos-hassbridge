#!/bin/sh
# Installs / upgrades hassbridge on a rooted LG webOS TV.
# Run as root ON THE TV from the unpacked folder:   sh install.sh
# Safe to re-run: keeps config.json, the TLS identity and paired clients.
# Expects bin/hassbridge-linux-<arch> next to this script (as in the release tarball).
set -e

SRC="$(cd "$(dirname "$0")" && pwd)"
DEST=/home/root/hassbridge
INITD=/var/lib/webosbrew/init.d

if [ "$(id -u)" != "0" ]; then
  echo "error: must run as root (is the TV rooted with Homebrew Channel?)" >&2
  exit 1
fi

case "$(uname -m)" in
  aarch64|arm64) BIN=hassbridge-linux-arm64 ;;
  arm*)          BIN=hassbridge-linux-arm ;;
  x86_64)        BIN=hassbridge-linux-amd64 ;;
  *) echo "error: unsupported CPU $(uname -m)" >&2; exit 1 ;;
esac
[ -f "$SRC/bin/$BIN" ] || { echo "error: $SRC/bin/$BIN missing" >&2; exit 1; }

# stop a running copy
if [ -f /tmp/hassbridge.pid ]; then
  kill "$(cat /tmp/hassbridge.pid)" 2>/dev/null || true
  rm -f /tmp/hassbridge.pid
fi
# exact patterns only: a loose match could kill the shell running this script
pkill -f "^sh $DEST/run.sh" 2>/dev/null || true
pkill -f "^$DEST/hassbridge serve" 2>/dev/null || true
sleep 1

mkdir -p "$DEST" "$INITD"
chmod 700 "$DEST"
cp "$SRC/bin/$BIN" "$DEST/hassbridge.new" && chmod 755 "$DEST/hassbridge.new" && mv "$DEST/hassbridge.new" "$DEST/hassbridge"
"$DEST/hassbridge" version >/dev/null || { echo "error: binary does not run on this TV" >&2; exit 1; }
cp "$SRC/run.sh" "$DEST/run.sh"; chmod 755 "$DEST/run.sh"
cp "$SRC/uninstall.sh" "$DEST/uninstall.sh"
[ -f "$DEST/config.json" ] && chmod 600 "$DEST/config.json"

# Homebrew Channel runs everything in $INITD at boot via run-parts.
# run-parts skips filenames containing dots, so this file has no extension.
cp "$SRC/init.d-hassbridge" "$INITD/hassbridge"
chmod 755 "$INITD/hassbridge"

FP="$("$DEST/hassbridge" fingerprint 2>/dev/null)"   # creates the TLS identity on first run
"$INITD/hassbridge"
sleep 2

PORT="$(sed -n 's/.*"port": *\([0-9]*\).*/\1/p' "$DEST/config.json" 2>/dev/null)"
PORT="${PORT:-9877}"
IP="$(ip -4 addr show 2>/dev/null | sed -n 's/.*inet \([0-9.]*\).*/\1/p' | grep -v '^127\.' | head -n 1)"

echo
if pidof hassbridge >/dev/null 2>&1 || pgrep -f "$DEST/hassbridge serve" >/dev/null 2>&1; then
  echo "hassbridge $("$DEST/hassbridge" version) is running."
else
  echo "hassbridge did not start; check /tmp/hassbridge.log"
fi
echo
echo "  Host : ${IP:-<tv-ip>}"
echo "  Port : ${PORT}"
echo "  TV certificate: ${FP}"
echo
echo "In Home Assistant: Settings > Devices & services > Add integration > webOS Bridge."
echo "A pairing code will appear on the TV. Compare the first bytes of the certificate"
echo "above with the ones shown in Home Assistant's pairing dialog."
echo "Paired clients: $DEST/hassbridge clients    Revoke: $DEST/hassbridge unpair --all"
