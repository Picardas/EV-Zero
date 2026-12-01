#!/bin/bash
# SPDX-License-Identifier: MIT
#
# NetworkManager dispatcher hook installed at /etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd
# (SPEC §12.3 step 4, §8.1.1). When an interface comes up or gets a DHCPv4 lease before the clock
# is NTP-synchronised, nudge systemd-timesyncd so it retries immediately instead of sitting in
# exponential backoff after a boot or router outage.
#
# Runs without set -e and always exits 0 so it can never block NetworkManager.

: "${PATH:=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin}"
export PATH

STAMP=${EV_ZERO_TIMESYNC_STAMP:-/run/ev-zero-timesyncd-kick}
UPTIME_FILE=${EV_ZERO_UPTIME_FILE:-/proc/uptime}
COOLDOWN_SEC=60

iface=${1:-}
action=${2:-}

case $action in
up | dhcp4-change) ;;
*) exit 0 ;;
esac

[[ -n $iface && $iface != lo ]] || exit 0
[[ $(timeout 5 systemctl is-system-running 2>/dev/null) != stopping ]] || exit 0
timeout 5 systemctl is-active --quiet systemd-timesyncd.service 2>/dev/null || exit 0
[[ $(timeout 10 timedatectl show -p NTPSynchronized --value 2>/dev/null) != yes ]] || exit 0

now=$(cut -d. -f1 "$UPTIME_FILE" 2>/dev/null)
[[ $now =~ ^(0|[1-9][0-9]{0,11})$ ]] || exit 0

last=$(head -c 32 "$STAMP" 2>/dev/null)
if [[ $last =~ ^(0|[1-9][0-9]{0,11})$ ]] && ((10#$now >= 10#$last && 10#$now - 10#$last < COOLDOWN_SEC)); then
	exit 0
fi

printf '%s\n' "$now" >"$STAMP" 2>/dev/null || true
logger -t ev-zero-timesyncd "$iface $action: clock not synchronised; restarting systemd-timesyncd" 2>/dev/null || true
timeout 10 systemctl --no-block try-restart systemd-timesyncd.service >/dev/null 2>&1 || true
exit 0
