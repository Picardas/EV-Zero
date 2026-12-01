#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Tests deploy/ev-zero-timesyncd-dispatcher.sh against stubbed systemctl, timedatectl and logger
# with temporary stamp and uptime files (SPEC §12.3 step 4, §8.1.1). Run with: make test-scripts
set -euo pipefail

REPO=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
HOOK=$REPO/deploy/ev-zero-timesyncd-dispatcher.sh

T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
STUB=$T/stub
CTL=$T/ctl
STAMP=$T/stamp
UPTIME=$T/uptime
mkdir -p "$STUB" "$CTL"

cat >"$STUB/systemctl" <<'EOF'
#!/usr/bin/env bash
echo "systemctl $*" >>"$CTL/calls"
case "${1:-}" in
is-system-running)
	cat "$CTL/sys_state" 2>/dev/null || echo running
	exit 0
	;;
is-active)
	if [[ -e $CTL/timesyncd_inactive ]]; then
		exit 3
	fi
	exit 0
	;;
--no-block)
	exit "$(cat "$CTL/restart_rc" 2>/dev/null || echo 0)"
	;;
esac
exit 0
EOF

cat >"$STUB/timedatectl" <<'EOF'
#!/usr/bin/env bash
echo "timedatectl $*" >>"$CTL/calls"
if [[ -e $CTL/timedatectl_fail ]]; then
	exit 1
fi
cat "$CTL/ntp_synced" 2>/dev/null || echo no
exit 0
EOF

cat >"$STUB/logger" <<'EOF'
#!/usr/bin/env bash
echo "logger $*" >>"$CTL/calls"
exit 0
EOF

chmod 0755 "$STUB/systemctl" "$STUB/timedatectl" "$STUB/logger"

failures=0
passes=0
ok() {
	printf 'ok   %s\n' "$1"
	passes=$((passes + 1))
}
fail() {
	printf 'FAIL %s\n' "$1" >&2
	failures=$((failures + 1))
}
check() {
	local name=$1
	shift
	if "$@"; then ok "$name"; else fail "$name"; fi
}
same() {
	[[ $1 == "$2" ]] || {
		printf '  got:  %q\n  want: %q\n' "$1" "$2" >&2
		return 1
	}
}
calls_has() { grep -qxF -- "$1" "$CTL/calls"; }
calls_none() { [[ ! -s $CTL/calls ]]; }
no_restart() { ! grep -q 'try-restart' "$CTL/calls"; }

reset_ctl() {
	rm -rf "$CTL" "$STAMP" "$UPTIME"
	mkdir -p "$CTL"
	: >"$CTL/calls"
	printf 'running\n' >"$CTL/sys_state"
	printf 'no\n' >"$CTL/ntp_synced"
	printf '100.50 200.00\n' >"$UPTIME"
}

run_hook() {
	local rc=0
	: >"$CTL/calls"
	PATH="$STUB:$PATH" \
		CTL="$CTL" \
		EV_ZERO_TIMESYNC_STAMP="$STAMP" \
		EV_ZERO_UPTIME_FILE="$UPTIME" \
		bash "$HOOK" "$@" || rc=$?
	RC=$rc
}

echo "== 1. down and pre-down actions ignored"
reset_ctl
run_hook wlan0 down
check "down exits 0" same "$RC" 0
check "down makes no calls" calls_none
run_hook wlan0 pre-down
check "pre-down exits 0" same "$RC" 0
check "pre-down makes no calls" calls_none

echo "== 2. loopback and empty interface ignored"
reset_ctl
run_hook lo up
check "lo up exits 0" same "$RC" 0
check "lo up makes no calls" calls_none
run_hook "" up
check "empty iface up exits 0" same "$RC" 0
check "empty iface up makes no calls" calls_none

echo "== 3. inactive systemd-timesyncd skips restart"
reset_ctl
: >"$CTL/timesyncd_inactive"
run_hook wlan0 up
check "inactive timesyncd exits 0" same "$RC" 0
check "inactive timesyncd does not restart" no_restart
check "inactive timesyncd writes no stamp" test ! -e "$STAMP"

echo "== 4. already synchronised clock skips restart"
reset_ctl
printf 'yes\n' >"$CTL/ntp_synced"
run_hook wlan0 up
check "synced clock exits 0" same "$RC" 0
check "synced clock does not restart" no_restart
check "synced clock writes no stamp" test ! -e "$STAMP"

echo "== 5. unsynced wlan0 up triggers try-restart, stamp and logger"
reset_ctl
printf '120.75 240.00\n' >"$UPTIME"
run_hook wlan0 up
check "wlan0 up exits 0" same "$RC" 0
check "exact try-restart call" calls_has "systemctl --no-block try-restart systemd-timesyncd.service"
check "logger called" grep -q '^logger -t ev-zero-timesyncd wlan0 up: clock not synchronised; restarting systemd-timesyncd$' "$CTL/calls"
check "stamp holds current uptime" same "$(cat "$STAMP")" "120"

echo "== 6. second up within cooldown (+30 s) skips restart"
printf '150.10 300.00\n' >"$UPTIME"
run_hook wlan0 up
check "+30s up exits 0" same "$RC" 0
check "+30s up does not restart" no_restart
check "+30s stamp unchanged" same "$(cat "$STAMP")" "120"

echo "== 7. third up after cooldown (+61 s) restarts and updates stamp"
printf '181.00 360.00\n' >"$UPTIME"
run_hook wlan0 up
check "+61s up exits 0" same "$RC" 0
check "+61s up restarts timesyncd" calls_has "systemctl --no-block try-restart systemd-timesyncd.service"
check "+61s stamp updated" same "$(cat "$STAMP")" "181"

echo "== 8. dhcp4-change while unsynced after cooldown restarts"
printf '242.00 480.00\n' >"$UPTIME"
run_hook wlan0 dhcp4-change
check "dhcp4-change exits 0" same "$RC" 0
check "dhcp4-change restarts timesyncd" calls_has "systemctl --no-block try-restart systemd-timesyncd.service"
check "dhcp4-change logger message" grep -q '^logger -t ev-zero-timesyncd wlan0 dhcp4-change: ' "$CTL/calls"
check "dhcp4-change stamp updated" same "$(cat "$STAMP")" "242"

echo "== 9. timedatectl failure still restarts"
reset_ctl
: >"$CTL/timedatectl_fail"
run_hook wlan0 up
check "timedatectl failure exits 0" same "$RC" 0
check "timedatectl failure restarts timesyncd" calls_has "systemctl --no-block try-restart systemd-timesyncd.service"

echo "== 10. stopping system skips restart"
reset_ctl
printf 'stopping\n' >"$CTL/sys_state"
run_hook wlan0 up
check "stopping system exits 0" same "$RC" 0
check "stopping system does not restart" no_restart

echo "== 11. corrupt stamps (abc, 0123, 08) are ignored and overwritten"
for bad_stamp in abc 0123 08; do
	reset_ctl
	printf '300.00 600.00\n' >"$UPTIME"
	printf '%s\n' "$bad_stamp" >"$STAMP"
	run_hook wlan0 up
	check "corrupt stamp '$bad_stamp' exits 0" same "$RC" 0
	check "corrupt stamp '$bad_stamp' restarts timesyncd" calls_has "systemctl --no-block try-restart systemd-timesyncd.service"
	check "corrupt stamp '$bad_stamp' overwritten" same "$(cat "$STAMP")" "300"
done

echo "== 12. missing or corrupt uptime file fails closed"
reset_ctl
rm -f "$UPTIME"
run_hook wlan0 up
check "missing uptime exits 0" same "$RC" 0
check "missing uptime does not restart" no_restart
for bad_up in abc 0123 ""; do
	reset_ctl
	printf '%s\n' "$bad_up" >"$UPTIME"
	run_hook wlan0 up
	check "corrupt uptime '$bad_up' exits 0" same "$RC" 0
	check "corrupt uptime '$bad_up' does not restart" no_restart
done

echo "== 13. failing systemctl try-restart still exits 0"
reset_ctl
printf '1\n' >"$CTL/restart_rc"
run_hook wlan0 up
check "failing try-restart exits 0" same "$RC" 0
check "failing try-restart was invoked" calls_has "systemctl --no-block try-restart systemd-timesyncd.service"

echo
echo "test-timesyncd-hook: $passes passed, $failures failed"
((failures == 0))
