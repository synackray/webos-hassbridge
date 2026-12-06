#!/bin/sh
# Removes hassbridge from the TV. Run as root on the TV.
if [ -f /tmp/hassbridge.pid ]; then
  kill "$(cat /tmp/hassbridge.pid)" 2>/dev/null
fi
pkill -f "^sh /home/root/hassbridge/run.sh" 2>/dev/null
pkill -f "^/home/root/hassbridge/hassbridge serve" 2>/dev/null
rm -rf /var/lib/webosbrew/init.d/hassbridge /tmp/hassbridge.pid /tmp/hassbridge.log /tmp/hassbridge
rm -rf /home/root/hassbridge
echo "hassbridge removed."
