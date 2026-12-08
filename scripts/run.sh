#!/bin/sh
# Supervisor loop: keeps hassbridge running and restarts it if it exits.
# The Homebrew Channel boot hook can run with a minimal PATH that lacks /usr/bin.
export PATH="/usr/sbin:/usr/bin:/sbin:/bin:$PATH"
DIR=/home/root/hassbridge
LOG=/tmp/hassbridge.log

echo $$ > /tmp/hassbridge.pid
trap 'kill $CHILD 2>/dev/null; rm -f /tmp/hassbridge.pid; exit 0' TERM INT

while true; do
  # keep the log small (it lives in RAM)
  if [ -f "$LOG" ] && [ "$(wc -c < "$LOG")" -gt 524288 ]; then
    tail -c 131072 "$LOG" > "$LOG.tmp" && mv "$LOG.tmp" "$LOG"
  fi
  "$DIR/hassbridge" serve >> "$LOG" 2>&1 &
  CHILD=$!
  wait $CHILD
  echo "[$(date)] hassbridge exited ($?), restarting in 5s" >> "$LOG"
  sleep 5
done
