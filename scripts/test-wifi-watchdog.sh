#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Tests deploy/ev-zero-wifi-watchdog.sh against stubbed ping, ip, nmcli, systemctl, iw, wpa_cli,
# sleep, timeout, tee and ev-zero, and a fake sysfs tree (SPEC §12.5). Run with: make test-scripts
#
#   scripts/test-wifi-watchdog.sh [--dropin FILE]...
#
# With --dropin, the Environment= lines of each rendered 10-ev-zero.conf are also checked against
# the hard-outage scenario. Addresses are RFC 5737 documentation addresses and MACs are the
# 02:00:00:00:00:0x placeholders.
set -euo pipefail

REPO=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
WD="$REPO/deploy/ev-zero-wifi-watchdog.sh"
UNIT="$REPO/deploy/ev-zero-wifi-watchdog.service"
TIMER="$REPO/deploy/ev-zero-wifi-watchdog.timer"
GW=198.51.100.1
DROPINS=()
while [[ $# -gt 0 ]]; do
	case $1 in
	--dropin)
		[[ $# -ge 2 ]] || { echo "--dropin needs a file" >&2; exit 2; }
		DROPINS+=("$2")
		shift 2
		;;
	*) echo "usage: $0 [--dropin FILE]..." >&2; exit 2 ;;
	esac
done

T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
STUB=$T/stub
BIN=$T/bin
CTL=$T/ctl
SYS=$T/sys
UNB=$T/unbounded
mkdir -p "$STUB" "$BIN"
: >"$UNB"

# The watchdog runs with PATH=$STUB:$BIN only, so no real nmcli, iw or wpa_cli on the test host
# leaks in, and removing a stub makes the tool absent.
for c in bash env cat head tail sed wc rm mv mkdir ln cp mktemp awk tr date sync readlink sort flock grep; do
	p=$(command -v "$c") || { echo "test-wifi-watchdog: needs $c" >&2; exit 2; }
	ln -s "$p" "$BIN/$c"
done

# --- Stubs -------------------------------------------------------------------
# Each stub logs its arguments to $CTL/calls and takes its behaviour from files in $CTL. nmcli, iw,
# wpa_cli and systemctl also log to $UNB when they were not started by timeout(1).
cat >"$STUB/ping" <<'EOF'
#!/usr/bin/env bash
echo "ping $*" >>"$CTL/calls"
if [[ -e $CTL/ping_cost ]]; then
	read -r u r <"$CTL/uptime"
	echo "$((${u%%.*} + $(cat "$CTL/ping_cost"))).00 $r" >"$CTL/uptime"
fi
exit "$(cat "$CTL/ping_rc" 2>/dev/null || echo 1)"
EOF
cat >"$STUB/ip" <<'EOF'
#!/usr/bin/env bash
echo "ip $*" >>"$CTL/calls"
case "$*" in
*"route show default"*) [[ -e $CTL/noroute ]] || echo "default via $GW dev wlan0 proto dhcp metric 600" ;;
*"route get"*)
	if [[ -e $CTL/route_via ]]; then
		echo "$4 via $(cat "$CTL/route_via") dev wlan0 src 198.51.100.20 uid 0"
	else
		echo "$4 dev wlan0 src 198.51.100.20 uid 0"
	fi
	echo "    cache"
	;;
*"neigh show"*)
	# neigh holds one state per line; each query consumes one, the last one sticks.
	if [[ -e $CTL/neigh ]]; then
		echo "$GW lladdr 02:00:00:00:00:01 router $(head -n1 "$CTL/neigh")"
		if [[ $(wc -l <"$CTL/neigh") -gt 1 ]]; then sed -i 1d "$CTL/neigh"; fi
	fi
	;;
*"addr show"*) [[ -e $CTL/ipv4 ]] && echo "3: wlan0    inet 198.51.100.20/24 brd 198.51.100.255 scope global wlan0" ;;
esac
exit 0
EOF
cat >"$STUB/nmcli" <<'EOF'
#!/usr/bin/env bash
[[ -n ${UNDER_TIMEOUT:-} ]] || echo "UNBOUNDED nmcli $*" >>"$UNB"
echo "nmcli $*" >>"$CTL/calls"
# nm_hang holds an argument substring: matching calls behave as if timeout(1) killed them.
if [[ -e $CTL/nm_hang && "$*" == *"$(cat "$CTL/nm_hang")"* ]]; then exit 124; fi
case "$*" in
"radio wifi") cat "$CTL/radio" 2>/dev/null || echo enabled ;;
"radio wifi off") echo disabled >"$CTL/radio" ;;
"radio wifi on")
	[[ ! -e $CTL/radio_on_fail ]] || exit 1
	echo enabled >"$CTL/radio"
	;;
*"connection show"*) cat "$CTL/nmconns" 2>/dev/null ;;
*"connection up"*) exit "$(cat "$CTL/nm_up_rc" 2>/dev/null || echo 0)" ;;
*"device connect"*) exit "$(cat "$CTL/nm_connect_rc" 2>/dev/null || echo 0)" ;;
*"device status"*)
	# nmstate holds one state per line; each status query consumes one, the last one sticks.
	s=$(head -n1 "$CTL/nmstate" 2>/dev/null || echo disconnected)
	if [[ $(wc -l <"$CTL/nmstate" 2>/dev/null || echo 0) -gt 1 ]]; then sed -i 1d "$CTL/nmstate"; fi
	echo "wlan0:$s"
	;;
esac
exit 0
EOF
cat >"$STUB/systemctl" <<'EOF'
#!/usr/bin/env bash
[[ -n ${UNDER_TIMEOUT:-} ]] || echo "UNBOUNDED systemctl $*" >>"$UNB"
if [[ $1 == is-active ]]; then
	case "$*" in
	*NetworkManager*) [[ -e $CTL/nm_inactive ]] && exit 3; exit 0 ;;
	*ev-zero.service*)
		echo "systemctl $*" >>"$CTL/calls"
		s=$(cat "$CTL/unit" 2>/dev/null || echo inactive)
		echo "$s"
		[[ $s == active ]] && exit 0
		exit 3
		;;
	esac
	exit 0
fi
echo "systemctl $*" >>"$CTL/calls"
exit 0
EOF
cat >"$STUB/iw" <<'EOF'
#!/usr/bin/env bash
[[ -n ${UNDER_TIMEOUT:-} ]] || echo "UNBOUNDED iw $*" >>"$UNB"
echo "iw $*" >>"$CTL/calls"
if [[ $* == *" link" ]]; then
	# iw_link.N is the Nth sample of this run's "iw dev wlan0 link", else iw_link, else none.
	n=$(($(cat "$CTL/iw_n" 2>/dev/null || echo 0) + 1))
	echo "$n" >"$CTL/iw_n"
	if [[ -e $CTL/iw_link.$n ]]; then
		cat "$CTL/iw_link.$n"
	elif [[ -e $CTL/iw_link ]]; then
		cat "$CTL/iw_link"
	else
		echo "Not connected."
	fi
fi
exit 0
EOF
cat >"$STUB/wpa_cli" <<'EOF'
#!/usr/bin/env bash
[[ -n ${UNDER_TIMEOUT:-} ]] || echo "UNBOUNDED wpa_cli $*" >>"$UNB"
echo "wpa_cli $*" >>"$CTL/calls"
EOF
# sleep advances the fake uptime clock when $CTL/advance exists, and sends SIGTERM to the watchdog
# (its parent) when its argument equals the content of $CTL/term_on.
cat >"$STUB/sleep" <<'EOF'
#!/usr/bin/env bash
echo "sleep $*" >>"$CTL/calls"
if [[ -e $CTL/advance ]]; then
	read -r u r <"$CTL/uptime"
	echo "$((${u%%.*} + $1)).00 $r" >"$CTL/uptime"
fi
if [[ -e $CTL/term_on && $1 == "$(cat "$CTL/term_on")" ]]; then
	rm -f "$CTL/term_on"
	kill -TERM "$PPID"
fi
EOF
cat >"$STUB/timeout" <<'EOF'
#!/usr/bin/env bash
echo "timeout $*" >>"$CTL/timeouts"
[[ $1 != -k ]] || shift 2
shift
export UNDER_TIMEOUT=1
exec "$@"
EOF
# tee is used for sysfs writes: brcmfmac bind/unbind and rfkill soft-block clearing on $SYS.
cat >"$STUB/tee" <<'EOF'
#!/usr/bin/env bash
[[ $1 != -- ]] || shift
v=$(cat)
p=$1
echo "write ${p#"$SYS"/} $v" >>"$CTL/calls"
[[ -e $p ]] || exit 1
d=$SYS/bus/sdio/devices/$v
drv=$SYS/bus/sdio/drivers/brcmfmac
case $p in
*/unbind)
	[[ -L $d/driver ]] || exit 1
	rm -f "$d/driver" "$drv/$v"
	if [[ -e $SYS/class/net/wlan0 ]]; then mv "$SYS/class/net/wlan0" "$SYS/wlan0.gone"; fi
	;;
*/bind)
	[[ ! -e $CTL/bind_fail ]] || exit 1
	[[ -d $d && ! -L $d/driver ]] || exit 1
	ln -s "$drv" "$d/driver"
	ln -s "$(readlink -f "$d")" "$drv/$v"
	if [[ ${v##*:} == 2 && -e $SYS/wlan0.gone && ! -e $CTL/iface_stays_gone ]]; then
		mv "$SYS/wlan0.gone" "$SYS/class/net/wlan0"
		if [[ -e $CTL/rebind_rfkill_soft ]]; then
			for rk in "$SYS"/class/rfkill/rfkill*; do
				[[ -r $rk/type ]] && [[ $(cat "$rk/type") == wlan ]] && echo 1 >"$rk/soft"
			done
		fi
	fi
	;;
*/class/rfkill/*/soft)
	[[ -n ${UNDER_TIMEOUT:-} ]] || echo "UNBOUNDED tee-rfkill $p" >>"$UNB"
	echo "$v" >"$p"
	;;
esac
EOF
cat >"$STUB/ev-zero" <<'EOF'
#!/usr/bin/env bash
echo "ev-zero $*" >>"$CTL/calls"
[[ -e $CTL/status ]] || exit 1
cat "$CTL/status"
# status_rc holds one exit code per line; each call consumes one, the last one sticks.
rc=$(head -n1 "$CTL/status_rc" 2>/dev/null || echo 0)
if [[ $(wc -l <"$CTL/status_rc" 2>/dev/null || echo 0) -gt 1 ]]; then sed -i 1d "$CTL/status_rc"; fi
exit "$rc"
EOF
chmod +x "$STUB"/*

# status MODE APPLIED CLOCK STATE SESSIONS [BOOST] writes a fixture in the real 20-column format.
# STATE "-" is a disconnected board. BOOST is on, off (default) or none (no boost line: an older daemon).
status() {
	local st
	if [[ $4 == - ]]; then st="-"; else st="$4 (state)"; fi
	{
		printf '%-20s%s\n' "version:" "0.1.0" "mode:" "$1" "desired_charging:" "$2" "applied_charging:" "$2" \
			"clock_synced:" "$3" "clock_last_sync:" "12 s ago" "charger_state:" "$st" "api_sessions:" "$5"
		[[ ${6:-off} == none ]] || printf '%-20s%s\n' "boost:" "${6:-off}"
	} >"$CTL/status"
}

# --- Fake sysfs --------------------------------------------------------------
# add_card CARD [VENDOR]: SDIO functions CARD:1 and CARD:2, bound to brcmfmac.
add_card() {
	local card=$1 f dev
	for f in 1 2; do
		dev=$SYS/devices/platform/soc/mmc-host/${card%%:*}/$card/$card:$f
		mkdir -p "$dev"
		echo "${2:-0x02d0}" >"$dev/vendor"
		ln -s "$SYS/bus/sdio" "$dev/subsystem"
		ln -s "$SYS/bus/sdio/drivers/brcmfmac" "$dev/driver"
		ln -s "$dev" "$SYS/bus/sdio/devices/$card:$f"
		ln -s "$dev" "$SYS/bus/sdio/drivers/brcmfmac/$card:$f"
	done
}
# mk_sys [CARD]: a Raspberry Pi with its Wi-Fi chip on SDIO card CARD (default mmc1:0001).
mk_sys() {
	local card=${1:-mmc1:0001}
	rm -rf "${SYS:?}"
	mkdir -p "$SYS/bus/sdio/drivers/brcmfmac" "$SYS/bus/sdio/devices" "$SYS/class/net/wlan0" \
		"$SYS/class/rfkill/rfkill0" "$SYS/devices/platform/soc/mmc-host/mmc1"
	: >"$SYS/bus/sdio/drivers/brcmfmac/bind"
	: >"$SYS/bus/sdio/drivers/brcmfmac/unbind"
	echo wlan >"$SYS/class/rfkill/rfkill0/type"
	echo 0 >"$SYS/class/rfkill/rfkill0/soft"
	echo dormant >"$SYS/class/net/wlan0/operstate"
	add_card "$card"
	ln -s "$SYS/devices/platform/soc/mmc-host/${card%%:*}/$card/$card:1" "$SYS/class/net/wlan0/device"
}
# sys_unbound: the functions have lost their driver and wlan0 is gone (an earlier bind failed).
sys_unbound() {
	local f
	for f in 1 2; do rm -f "$SYS/bus/sdio/devices/mmc1:0001:$f/driver" "$SYS/bus/sdio/drivers/brcmfmac/mmc1:0001:$f"; done
	mv "$SYS/class/net/wlan0" "$SYS/wlan0.gone"
}
# sys_usb: a USB Wi-Fi adapter and no SDIO bus.
sys_usb() {
	rm -rf "${SYS:?}/bus/sdio" "$SYS/class/net/wlan0/device"
	mkdir -p "$SYS/bus/usb" "$SYS/devices/platform/usb/1-1/1-1:1.0"
	ln -s "$SYS/bus/usb" "$SYS/devices/platform/usb/1-1/1-1:1.0/subsystem"
	ln -s "$SYS/devices/platform/usb/1-1/1-1:1.0" "$SYS/class/net/wlan0/device"
}
writes() { grep -E '^write ' "$CTL/$1" || true; }

# --- Harness -----------------------------------------------------------------
WIFI=0b7e0a5e-0000-4000-8000-000000000001
LOOP=0b7e0a5e-0000-4000-8000-000000000002
UP="nmcli --wait 30 connection up uuid $WIFI ifname wlan0"
FAILS=0
SCEN=""
EXTRA_ENV=()

# fresh: a new boot of a new system (empty /run and /var/lib), hard outage by default.
fresh() {
	SCEN=$1
	EXTRA_ENV=()
	rm -rf "${CTL:?}" "${T:?}/run" "${T:?}/lib"
	mkdir -p "$CTL" "$T/run" "$T/lib"
	echo 1 >"$CTL/ping_rc"
	echo FAILED >"$CTL/neigh"
	echo disconnected >"$CTL/nmstate"
	printf '%s:802-11-wireless:yes:1700000000\n%s:loopback:no:1700000100\n' "$WIFI" "$LOOP" >"$CTL/nmconns"
	echo "1200.00 1000.00" >"$CTL/uptime"
	: >"$CTL/out"
	status Off no no 6 0
	mk_sys
	[[ -e $STUB/iw ]] || mv "$STUB/iw.off" "$STUB/iw"
}
# reboot_sim: /run is cleared, /var/lib survives.
reboot_sim() { rm -rf "${T:?}/run"; mkdir -p "$T/run"; }

# run1 RC: one timer run that must exit with RC.
run1() {
	local rc=0
	: >"$CTL/calls"
	rm -f "$CTL/iw_n"
	env "${EXTRA_ENV[@]}" PATH="$STUB:$BIN" CTL="$CTL" GW="$GW" SYS="$SYS" UNB="$UNB" STATE_DIR="$T/run" \
		PERSIST_DIR="$T/lib" WATCHDOG_UPTIME_FILE="$CTL/uptime" EV_ZERO_BIN="$STUB/ev-zero" \
		WATCHDOG_SYSFS="$SYS" bash "$WD" >>"$CTL/out" 2>&1 || rc=$?
	((rc == $1)) || fail "watchdog exited $rc, want $1"
	cp "$CTL/calls" "$CTL/last"
	cat "$CTL/calls" >>"$CTL/all"
}
# run N: N timer runs. Calls of the last run are in $CTL/last; of all runs in $CTL/all.
run() {
	local i
	: >"$CTL/all"
	for ((i = 1; i <= $1; i++)); do run1 0; done
}
fail() { echo "FAIL [$SCEN]: $*" >&2; FAILS=$((FAILS + 1)); }
has() { grep -qF -- "$2" "$CTL/$1" || fail "expected '$2' in $1"; }
hasnt() { ! grep -qF -- "$2" "$CTL/$1" || fail "unexpected '$2' in $1"; }
count() { local n; n=$(grep -cF -- "$2" "$CTL/$1" || true); [[ $n -eq $3 ]] || fail "expected $3x '$2' in $1, got $n"; }
exists() { [[ -e $1 ]] || fail "expected file ${1#"$T"/}"; }
absent() { [[ ! -e $1 ]] || fail "unexpected file ${1#"$T"/}"; }
same() { [[ $2 == "$3" ]] || fail "$1: got '$2', want '$3'"; }
bound() { [[ -L $SYS/bus/sdio/devices/$1/driver ]] || fail "$1 is not bound"; }
preset() { echo "$1" >"$T/run/failures"; }

ASSOC=$'Connected to 02:00:00:00:00:01 (on wlan0)\n\tSSID: example\n\tfreq: 2437\n\tsignal: -52 dBm\n\ttx bitrate: 72.2 MBit/s'
RESET=$'write bus/sdio/drivers/brcmfmac/unbind mmc1:0001:2\nwrite bus/sdio/drivers/brcmfmac/unbind mmc1:0001:1\nwrite bus/sdio/drivers/brcmfmac/bind mmc1:0001:1\nwrite bus/sdio/drivers/brcmfmac/bind mmc1:0001:2'
REBIND=$'write bus/sdio/drivers/brcmfmac/bind mmc1:0001:1\nwrite bus/sdio/drivers/brcmfmac/bind mmc1:0001:2'

# --- Scenarios ---------------------------------------------------------------
# 1. Gateway answers: nothing happens.
fresh "1 ping ok"
echo 0 >"$CTL/ping_rc"
run 3
count all "ping -n -c 1 -W 2 -- $GW" 3
hasnt all nmcli
hasnt all "systemctl"
absent "$T/run/failures"

# 2. Gateway drops ICMP but answers ARP: never bounces or reboots.
fresh "2 icmp filtered"
echo REACHABLE >"$CTL/neigh"
run 12
hasnt all "nmcli"
hasnt all "systemctl reboot"
absent "$T/run/failures"

# 2b. An ARP probe still in flight settles to REACHABLE within the wait; one that never
# settles is a failure.
fresh "2b neigh probe settles"
printf 'DELAY\nPROBE\nREACHABLE\n' >"$CTL/neigh"
run 1
absent "$T/run/failures"
fresh "2c neigh probe stuck"
echo PROBE >"$CTL/neigh"
run 1
exists "$T/run/failures"
count last "sleep 1" 3

# 3. Home Assistant connected: pass.
fresh "3 ha session"
status Timer no yes 6 1
run 12
hasnt all "nmcli"
hasnt all "systemctl reboot"
absent "$T/run/failures"

# 4. Hard outage, wlan0 down: L1 at 3, L2 at 6 with NM restart, L2.5 at 9, reboot at 12 with a latch.
fresh "4 hard outage"
run 2
hasnt all "nmcli device"
hasnt all "radio wifi o"
count all "nmcli radio wifi" 2
run 1
has last "nmcli -t -f UUID,TYPE,AUTOCONNECT,TIMESTAMP connection show"
has last "$UP"
hasnt last "device connect"
hasnt last "radio wifi off"
has timeouts "-k 2 40 $UP"
has timeouts "-k 1 3 iw dev wlan0 set power_save off"
run 2
hasnt all "nmcli device"
run 1
has last "nmcli radio wifi off"
# Not reconnected and not associated: level 2 resets the driver at once (reset 1 of 3).
same "4 level 2 escalation writes" "$(writes last)" "$RESET"
has out "level 2: wlan0 did not reconnect within 30s and is not associated with an access point; resetting the Wi-Fi driver now"
count last "systemctl --no-block restart NetworkManager.service" 1
hasnt last "systemctl restart NetworkManager.service"
has timeouts "10 systemctl --no-block restart NetworkManager.service"
has timeouts "5 systemctl is-active --quiet NetworkManager.service"
run 2
hasnt all "systemctl reboot"
hasnt all "write "
run 1
same "4 level 2.5 writes" "$(writes last)" "$RESET"
grep -qx 2 "$T/run/driver-resets" || fail "driver-resets is not 2 after checks 6 and 9"
hasnt last "radio wifi off"
run 2
hasnt all "systemctl reboot"
run 1
has last "systemctl reboot"
has timeouts "-k 1 3 iw dev wlan0 link"
count last "iw dev wlan0 link" 4
exists "$T/lib/rebooted"
grep -q '^failures=12$' "$T/lib/rebooted" || fail "latch lacks failures=12"
grep -q '^time=' "$T/lib/rebooted" || fail "latch lacks time="

# 4b. L2 reconnects within the wait: no NetworkManager restart.
fresh "4b l2 reconnects"
printf 'disconnected\ndisconnected\nconnected\n' >"$CTL/nmstate"
preset 5
run 1
has last "nmcli radio wifi off"
hasnt last "restart NetworkManager"
has out "wlan0 reconnected after 6s"
absent "$T/run/radio-off"

# 4c. L2 wait is bounded by WATCHDOG_RECONNECT_WAIT_SEC.
fresh "4c l2 bounded"
echo "$ASSOC" >"$CTL/iw_link"
preset 5
run 1
sum=$(awk '$1 == "sleep" { s += $2 } END { print s + 0 }' "$CTL/last")
[[ $sum -eq 35 ]] || fail "level 2 slept ${sum}s, want 35 (5 radio + 30 wait)"

# 4d. L2 not reconnected but associated: the radio works, so NetworkManager is restarted and the
# driver is left alone.
fresh "4d l2 associated: no escalation"
echo "$ASSOC" >"$CTL/iw_link"
preset 5
run 1
same "4d writes" "$(writes last)" ""
has out "restarting NetworkManager.service (nmcli rc=0, state=disconnected, waited 30s)"
hasnt out "resetting the Wi-Fi driver now"
absent "$T/run/driver-resets"

# 4e. No escalation when level 2.5 is unavailable: the per-outage maximum is reached, it is turned
# off, there is no brcmfmac SDIO chip, or the run budget is used up. Level 2.5 never falls back to
# level 2 from there.
fresh "4e l2 no escalation past the maximum"
echo 3 >"$T/run/driver-resets"
preset 5
run 1
same "4e writes" "$(writes last)" ""
count last "nmcli radio wifi off" 1
count last "systemctl --no-block restart NetworkManager.service" 1
hasnt out "running level 2 instead"
fresh "4e2 l2 no escalation when opted out"
EXTRA_ENV=(WATCHDOG_DRIVER_RESET=no)
preset 5
run 1
same "4e2 writes" "$(writes last)" ""
has out "restarting NetworkManager.service (nmcli rc=0, state=disconnected"
fresh "4e3 l2 no escalation with a USB adapter"
sys_usb
preset 5
run 1
same "4e3 writes" "$(writes last)" ""
count last "nmcli radio wifi off" 1
hasnt out "no brcmfmac SDIO Wi-Fi found"
fresh "4e4 l2 no escalation without run budget"
: >"$CTL/advance"
EXTRA_ENV=(WATCHDOG_RUN_BUDGET_SEC=60)
preset 5
run 1
same "4e4 writes" "$(writes last)" ""
has out "restarting NetworkManager.service (nmcli rc=0, state=disconnected"

# 4f. Level 1 brings up the most recently used autoconnect Wi-Fi profile by UUID.
fresh "4f l1 picks the profile"
B=0b7e0a5e-0000-4000-8000-00000000000b
printf '%s\n' "0b7e0a5e-0000-4000-8000-00000000000a:802-11-wireless:yes:100" \
	"$B:802-11-wireless:yes:300" "0b7e0a5e-0000-4000-8000-00000000000c:802-11-wireless:no:900" \
	"0b7e0a5e-0000-4000-8000-00000000000d:802-3-ethernet:yes:999" "not-a-uuid:802-11-wireless:yes:950" \
	"0b7e0a5e-0000-4000-8000-00000000000e:802-11-wireless:yes:" >"$CTL/nmconns"
preset 2
run 1
has last "nmcli --wait 30 connection up uuid $B ifname wlan0"
count last "connection up" 1
hasnt out "level 1: nmcli"
fresh "4f2 l1 without a Wi-Fi profile falls back to device connect"
echo "$LOOP:loopback:no:1" >"$CTL/nmconns"
preset 2
run 1
has last "nmcli --wait 30 device connect wlan0"
hasnt last "connection up"
fresh "4f3 l1 logs a failed connection up"
echo 4 >"$CTL/nm_up_rc"
preset 2
run 1
has out "level 1: nmcli connection up $WIFI failed (rc=4)"
fresh "4f4 l1 logs a failed device connect"
: >"$CTL/nmconns"
echo 10 >"$CTL/nm_connect_rc"
preset 2
run 1
has out "level 1: nmcli device connect failed (rc=10)"
fresh "4f5 l1: the profile lookup hangs"
echo "connection show" >"$CTL/nm_hang"
preset 2
run 1
hasnt last "connection up"
hasnt last "device connect"
has last "systemctl --no-block restart NetworkManager.service"

# 5. Next boot with the latch: no second reboot; L1/L2/L2.5 continue.
fresh "5 latch after reboot"
run 12
exists "$T/lib/rebooted"
reboot_sim
: >"$CTL/out"
run 12
hasnt all "systemctl reboot"
count all "$UP" 2
count all "nmcli radio wifi off" 1
# Check 6 escalates from level 2 to a driver reset, check 9 is level 2.5.
count all "write bus/sdio/drivers/brcmfmac/unbind mmc1:0001:2" 2
has out "the watchdog rebooted the system during the current outage"
count out "the watchdog rebooted the system during the current outage" 1
has out "no reboot: the watchdog already rebooted during this outage"

# 6. The latch clears only after 15 consecutive passes.
fresh "6 latch clear"
run 12
reboot_sim
echo 0 >"$CTL/ping_rc"
run 14
exists "$T/lib/rebooted"
echo 1 >"$CTL/ping_rc"
run 1
absent "$T/run/passes"
echo 0 >"$CTL/ping_rc"
run 14
exists "$T/lib/rebooted"
run 1
absent "$T/lib/rebooted"
absent "$T/run/passes"
echo 1 >"$CTL/ping_rc"
run 12
has last "systemctl reboot"

# 7. wlan0 connected with IPv4 but gateway gone: upstream fault, no reboot.
fresh "7 upstream fault"
echo connected >"$CTL/nmstate"
: >"$CTL/ipv4"
run 12
hasnt all "systemctl reboot"
has out "no reboot: wlan0 is connected with an IPv4 address"
count all "nmcli radio wifi off" 1

# 7b. IPv4 address but NetworkManager not connected: reboot allowed.
fresh "7b ip without nm connected"
: >"$CTL/ipv4"
run 12
has last "systemctl reboot"

# 8. Daemon inhibitors.
for c in "Timer yes yes 12 charging" "On no no 10 On" "Timer no yes 10 vehicle" "Timer no yes 18 vehicle"; do
	read -r m a k s why <<<"$c"
	fresh "8 inhibit $m/$a/$k/$s"
	status "$m" "$a" "$k" "$s" 0
	run 12
	hasnt all "systemctl reboot"
	case $why in
	charging) has out "no reboot: a charge is in progress" ;;
	On) has out "no reboot: mode is On" ;;
	vehicle) has out "no reboot: Timer mode with a trusted clock and a vehicle connected" ;;
	esac
done
# ...and states that do not inhibit.
for c in "Timer no yes -" "Timer no no 10" "Timer no yes 6" "Off no yes 10"; do
	read -r m a k s <<<"$c"
	fresh "8 allow $m/$a/$k/$s"
	status "$m" "$a" "$k" "$s" 0
	run 12
	has last "systemctl reboot"
done

# 8c. Smart is treated as Timer, and an active Boost as On (SPEC §12.5).
for c in "Smart yes yes 12 off charging" "Smart no yes 10 off vehicle" "Smart no yes 18 off vehicle" \
	"Timer no no 10 on boost" "Smart no no 6 on boost"; do
	read -r m a k s b why <<<"$c"
	fresh "8c inhibit $m/$a/$k/$s/$b"
	status "$m" "$a" "$k" "$s" 0 "$b"
	run 12
	hasnt all "systemctl reboot"
	case $why in
	charging) has out "no reboot: a charge is in progress" ;;
	vehicle) has out "no reboot: Smart mode with a trusted clock and a vehicle connected" ;;
	boost) has out "no reboot: Boost is on" ;;
	esac
done
for c in "Smart no yes - off" "Smart no no 10 off" "Smart no yes 6 off" "Timer no no 10 none" \
	"Smart no no 10 none"; do
	read -r m a k s b <<<"$c"
	fresh "8c allow $m/$a/$k/$s/$b"
	status "$m" "$a" "$k" "$s" 0 "$b"
	run 12
	has last "systemctl reboot"
done

# 8b. Status succeeds but cannot be parsed: inhibit (conservative).
fresh "8b unparseable status"
echo "garbage" >"$CTL/status"
run 12
hasnt all "systemctl reboot"
has out "no reboot: the ev-zero status output could not be parsed"

# 9. Status fails (daemon down): nothing inhibits the reboot.
fresh "9 daemon down"
status On yes yes 12 0
echo 1 >"$CTL/status_rc"
run 12
has last "systemctl reboot"
has last "systemctl is-active ev-zero.service"
hasnt last "sleep 3"
fresh "9b no daemon"
rm -f "$CTL/status"
run 12
has last "systemctl reboot"
# 9c. Status times out (rc 124): the daemon may be busy charging, so inhibit.
fresh "9c status timeout"
status Off no no 6 0
echo 124 >"$CTL/status_rc"
run 12
hasnt all "systemctl reboot"
has out "no reboot: ev-zero status timed out"
# 9d. Status fails while ev-zero.service is restarting: retried once after 3 s.
fresh "9d status retry ok"
printf '1\n0\n' >"$CTL/status_rc"
echo activating >"$CTL/unit"
preset 11
run 1
has last "sleep 3"
count last "ev-zero status" 2
has last "systemctl reboot"
fresh "9e status retry fails"
status Off no no 6 0
echo 1 >"$CTL/status_rc"
echo activating >"$CTL/unit"
preset 11
run 1
count last "ev-zero status" 2
hasnt last "systemctl reboot"
has out "no reboot: ev-zero status failed while ev-zero.service is activating (it may be restarting)"
for u in active deactivating reloading refreshing; do
	fresh "9f status fails, unit $u"
	echo 1 >"$CTL/status_rc"
	echo "$u" >"$CTL/unit"
	preset 11
	run 1
	hasnt last "systemctl reboot"
	has out "while ev-zero.service is $u"
done
fresh "9g status fails, unit failed"
status On yes yes 12 0
echo 1 >"$CTL/status_rc"
echo failed >"$CTL/unit"
preset 11
run 1
count last "ev-zero status" 1
has last "systemctl reboot"

# 10. Reboots disabled.
fresh "10 allow reboot no"
EXTRA_ENV=(WATCHDOG_ALLOW_REBOOT=no)
run 12
hasnt all "systemctl reboot"
has out "no reboot: reboots are disabled"
count all "nmcli radio wifi off" 1

# 11. Uptime below the floor.
fresh "11 uptime floor"
echo "500.00 400.00" >"$CTL/uptime"
run 12
hasnt all "systemctl reboot"
has out "no reboot: uptime 500s is below 600s"

# 12. Corrupt state files behave as zero; an unreadable latch still counts.
fresh "12 corrupt state"
echo abc >"$T/run/failures"
echo x >"$T/run/passes"
run 1
grep -qx 1 "$T/run/failures" || fail "corrupt failures not reset to 1"
fresh "12b garbage latch"
printf '\x00\x01junk' >"$T/lib/rebooted"
run 12
hasnt all "systemctl reboot"
fresh "12c bad knobs"
EXTRA_ENV=(WATCHDOG_BOUNCE_THRESHOLD=0 WATCHDOG_REBOOT_THRESHOLD=x WATCHDOG_LATCH_CLEAR_PASSES=-1
	WATCHDOG_ASSOC_SAMPLES=0 WATCHDOG_NMCLI_TIMEOUT_SEC=x WATCHDOG_RUN_BUDGET_SEC=-5 WATCHDOG_DRIVER_RESET_MAX=x
	WATCHDOG_REBIND_GAP_SEC=x WATCHDOG_IFACE_WAIT_SEC=999 WATCHDOG_STATUS_RETRY_SEC=x WATCHDOG_DRY_RUN=maybe
	WATCHDOG_IFACE='../x')
run 11
hasnt all "systemctl reboot"
run 1
has last "systemctl reboot"
fresh "12d explicit early threshold"
EXTRA_ENV=(WATCHDOG_REBOOT_THRESHOLD=9)
run 9
has last "systemctl reboot"
count out "warning: WATCHDOG_REBOOT_THRESHOLD=9 does not exceed the first level 2.5 driver reset" 1

# 13. No default route: counts as a failure, no ping.
fresh "13 no route"
: >"$CTL/noroute"
run 3
hasnt all "ping"
has out "connectivity check failed for <no default gateway>"
has last "$UP"

# 14. Explicit target.
fresh "14 explicit target"
EXTRA_ENV=(WATCHDOG_TARGET=192.0.2.1)
echo 0 >"$CTL/ping_rc"
run 1
has last "ping -n -c 1 -W 2 -- 192.0.2.1"

# --- S10a: IPv4-only target and next-hop ARP ------------------------------------
# 15. A target that is not a usable IPv4 address is logged once per boot and the gateway is used.
for tgt in gateway.example 192.0.2.256 198.51.100 203.0.113.1.5 2001:db8::1 "192.0.2.1 -f"; do
	fresh "15 invalid target '$tgt'"
	EXTRA_ENV=("WATCHDOG_TARGET=$tgt")
	run 2
	count all "ping -n -c 1 -W 2 -- $GW" 6
	count out "ignoring WATCHDOG_TARGET=" 1
	has out "not a usable IPv4 address; using the default gateway"
done
# 15b. An off-subnet target is checked through its next hop's ARP entry.
fresh "15b cross-subnet target"
EXTRA_ENV=(WATCHDOG_TARGET=203.0.113.7)
echo "$GW" >"$CTL/route_via"
echo REACHABLE >"$CTL/neigh"
run 1
has last "ping -n -c 1 -W 2 -- 203.0.113.7"
has last "ip -4 route get 203.0.113.7 oif wlan0"
has last "ip -4 neigh show $GW dev wlan0"
absent "$T/run/failures"
fresh "15c on-link target"
EXTRA_ENV=(WATCHDOG_TARGET=198.51.100.9)
echo REACHABLE >"$CTL/neigh"
run 1
has last "ip -4 neigh show 198.51.100.9 dev wlan0"
absent "$T/run/failures"
# 15d. valid_ipv4, the shared contract, taken verbatim from the watchdog.
eval "$(sed -n '/^# BEGIN valid_ipv4$/,/^# END valid_ipv4$/p' "$WD")"
SCEN="15d valid_ipv4"
for ip in 192.0.2.1 192.0.2.0 198.51.100.254 203.0.113.99 203.0.113.255; do
	valid_ipv4 "$ip" || fail "rejected $ip"
done
# The reserved first octets are derived from TEST-NET-1 rather than written out.
base=192.0.2.1
for ip in "" 192.0.2 192.0.2.1.1 192.0.2.256 192.0.2.01 " 192.0.2.1" "192.0.2.1 " $'192.0.2.1\n' 192.0.2.-1 \
	192.0.2.1/24 x192.0.2.1 "${base/#192/0}" "${base/#192/127}" "${base/#192/224}" "${base/#192/255}" "${base/#192/256}"; do
	! valid_ipv4 "$ip" || fail "accepted '$ip'"
done

# --- S1: association guard ------------------------------------------------------
fresh "16 associated: no reboot"
printf '%s\n' "$ASSOC" >"$CTL/iw_link"
preset 11
run 1
hasnt last "systemctl reboot"
has out "no reboot: wlan0 is associated with 02:00:00:00:00:01 (signal -52 dBm), so the radio works and the fault is upstream"
count last "iw dev wlan0 link" 1
fresh "16b associated but no signal: reboot"
printf 'Connected to 02:00:00:00:00:01 (on wlan0)\n\tSSID: example\n' >"$CTL/iw_link"
preset 11
run 1
count last "iw dev wlan0 link" 4
count last "sleep 2" 3
has last "systemctl reboot"
fresh "16c no iw: reboot"
mv "$STUB/iw" "$STUB/iw.off"
preset 11
run 1
has last "systemctl reboot"
mv "$STUB/iw.off" "$STUB/iw"
fresh "16d association found on the third sample"
printf '%s\n' "$ASSOC" >"$CTL/iw_link"
echo "Not connected." >"$CTL/iw_link.1"
echo "Not connected." >"$CTL/iw_link.2"
preset 11
run 1
count last "iw dev wlan0 link" 3
hasnt last "systemctl reboot"
has out "no reboot: wlan0 is associated with 02:00:00:00:00:01"
fresh "16e associated: level 2.5 still runs"
printf '%s\n' "$ASSOC" >"$CTL/iw_link"
preset 8
run 1
same "16e writes" "$(writes last)" "$RESET"
preset 17
run 1
has out "no reboot: wlan0 is associated with"
same "16e writes at 18" "$(writes last)" "$RESET"

# --- S2: the radio never stays off -----------------------------------------------
fresh "17 radio disabled: turned on, nothing else"
echo disabled >"$CTL/radio"
preset 2
run 1
has out "Wi-Fi radio was disabled; turning it on"
has last "nmcli radio wifi on"
hasnt last "nmcli device"
same "17 radio" "$(cat "$CTL/radio")" enabled
fresh "17b radio disabled at the reboot threshold: no reboot this run"
echo disabled >"$CTL/radio"
preset 11
run 1
hasnt last "systemctl reboot"
hasnt out "no reboot:"
run 1
has last "systemctl reboot"
fresh "17c rfkill soft block: warned, not unblocked"
echo 1 >"$SYS/class/rfkill/rfkill0/soft"
run 1
has out "warning: rfkill0 soft-blocks Wi-Fi (rfkill type wlan, soft=1); not unblocking it"
same "17c soft" "$(cat "$SYS/class/rfkill/rfkill0/soft")" 1
fresh "17d stuck disabled radio: acted=1 for 2 attempts, then escalates"
echo disabled >"$CTL/radio"
: >"$CTL/radio_on_fail"
preset 2
run 1
hasnt last "nmcli device"
preset 2
run 1
hasnt last "nmcli device"
preset 2
run 1
has out "Wi-Fi radio remained disabled after 3 consecutive attempt(s); continuing escalation"
has last "nmcli device disconnect wlan0"
echo 0 >"$CTL/ping_rc"
rm -f "$CTL/radio_on_fail"
run 1
absent "$T/run/radio-on-attempts"
fresh "18 marker from a killed run: radio turned on before the check"
echo 0 >"$CTL/ping_rc"
echo disabled >"$CTL/radio"
: >"$T/run/radio-off"
run 1
has out "an interrupted run left the Wi-Fi radio off; turning it on"
same "18 radio" "$(cat "$CTL/radio")" enabled
absent "$T/run/radio-off"
fresh "18b marker, nmcli hangs: NetworkManager restarted, marker kept"
echo disabled >"$CTL/radio"
: >"$T/run/radio-off"
echo "radio wifi on" >"$CTL/nm_hang"
run 1
has last "systemctl --no-block restart NetworkManager.service"
count last "nmcli radio wifi" 1
exists "$T/run/radio-off"
rm -f "$CTL/nm_hang"
run 1
absent "$T/run/radio-off"
same "18b radio" "$(cat "$CTL/radio")" enabled
fresh "19 SIGTERM with the radio off"
echo 5 >"$CTL/term_on"
preset 5
run1 143
has last "nmcli radio wifi off"
has last "nmcli radio wifi on"
has out "interrupted with the Wi-Fi radio off; turning it back on"
same "19 radio" "$(cat "$CTL/radio")" enabled
absent "$T/run/radio-off"
hasnt last "device set wlan0 autoconnect"
fresh "19b SIGTERM, radio on fails in the trap: exit 143, marker kept"
echo 5 >"$CTL/term_on"
: >"$CTL/radio_on_fail"
preset 5
run1 143
exists "$T/run/radio-off"
has out "nmcli radio wifi on failed (rc=1)"
rm -f "$CTL/radio_on_fail"
echo 0 >"$CTL/ping_rc"
run 1
absent "$T/run/radio-off"
same "19b radio" "$(cat "$CTL/radio")" enabled
SCEN="19c on_exit contract"
body=$(awk '/^on_exit\(\) \{$/ { on = 1; next } on && n < 3 { sub(/^\t+/, ""); print; n++ }' "$WD")
same "on_exit head" "$body" $'local rc=$?\nset +e\ntrap - EXIT TERM HUP INT'
grep -qx "trap on_exit EXIT" "$WD" || fail "no EXIT trap"
grep -qx "trap 'exit 143' TERM" "$WD" || fail "no TERM trap"
grep -qx "trap 'exit 129' HUP" "$WD" || fail "no HUP trap"
grep -qx "trap 'exit 130' INT" "$WD" || fail "no INT trap"
fresh "20 another run holds the lock"
exec 8>"$T/run/lock"
flock -n 8
run 1
exec 8>&-
has out "another run is in progress"
absent "$T/run/failures"
hasnt last "ping"

# --- S3: bounded calls and the run budget ----------------------------------------
fresh "21 nmcli hangs: level 1 restarts NetworkManager"
echo "radio wifi" >"$CTL/nm_hang"
preset 2
run 1
has last "systemctl --no-block restart NetworkManager.service"
hasnt last "nmcli device"
count last "nmcli " 1
fresh "21b nmcli hangs: level 2 restarts NetworkManager"
echo "radio wifi" >"$CTL/nm_hang"
preset 5
run 1
has last "systemctl --no-block restart NetworkManager.service"
hasnt last "radio wifi off"
absent "$T/run/radio-off"
fresh "21c nmcli hangs: level 2.5 restarts NetworkManager"
echo "radio wifi" >"$CTL/nm_hang"
preset 8
run 1
has last "systemctl --no-block restart NetworkManager.service"
same "21c writes" "$(writes last)" ""
fresh "21d device status hangs during the level 2 wait"
echo "device status" >"$CTL/nm_hang"
preset 5
run 1
count last "nmcli -t -f DEVICE,STATE device status" 1
count last "systemctl --no-block restart NetworkManager.service" 1
fresh "22 run budget used up: level 2 skipped"
EXTRA_ENV=(WATCHDOG_RUN_BUDGET_SEC=30)
echo 4 >"$CTL/ping_cost"
preset 5
run 1
has out "level 2: skipped, 12s of the 30s run budget are used up"
hasnt last "radio wifi off"
fresh "22b run budget caps the level 2 wait (budget below the 30 s floor is raised to it)"
EXTRA_ENV=(WATCHDOG_RUN_BUDGET_SEC=5)
: >"$CTL/advance"
preset 5
run 1
sum=$(awk '$1 == "sleep" { s += $2 } END { print s + 0 }' "$CTL/last")
same "22b slept" "$sum" 30
has out "waited 25s"
fresh "22c run budget used up: no reboot, radio still turned on"
EXTRA_ENV=(WATCHDOG_RUN_BUDGET_SEC=30)
echo 9 >"$CTL/ping_cost"
preset 11
run 1
has out "no reboot: 27s of the 30s run budget are used up"
echo disabled >"$CTL/radio"
run 1
has out "Wi-Fi radio was disabled; turning it on"
same "22c radio" "$(cat "$CTL/radio")" enabled
fresh "23 fallback without nmcli: wpa_cli, bounded"
mv "$STUB/nmcli" "$STUB/nmcli.off"
: >"$CTL/nm_inactive"
preset 2
run 1
has last "wpa_cli -i wlan0 reconfigure"
has timeouts "10 wpa_cli -i wlan0 reconfigure"
mv "$STUB/nmcli.off" "$STUB/nmcli"
SCEN="24 unit timeouts"
grep -qx 'TimeoutStartSec=180s' "$UNIT" || fail "TimeoutStartSec is not 180s"
grep -qx 'TimeoutStopSec=45s' "$UNIT" || fail "TimeoutStopSec is not 45s"
grep -qx 'SuccessExitStatus=143' "$UNIT" || fail "SuccessExitStatus is not 143"
grep -qx 'After=NetworkManager.service dbus.service' "$UNIT" || fail "After= is not NetworkManager.service dbus.service"
! grep -q '^After=.*network-online' "$UNIT" || fail "the unit still orders after network-online.target"
grep -qx 'OnUnitInactiveSec=2min' "$TIMER" || fail "timer is not OnUnitInactiveSec=2min"
! grep -q '^OnUnitActiveSec' "$TIMER" || fail "timer still uses OnUnitActiveSec"
# shellcheck disable=SC2016 # literal ${...} defaults in the watchdog source
budget=$(sed -n 's/^WATCHDOG_RUN_BUDGET_SEC="\${WATCHDOG_RUN_BUDGET_SEC:-\([0-9]*\)}"$/\1/p' "$WD")
# shellcheck disable=SC2016
nmt=$(sed -n 's/^WATCHDOG_NMCLI_TIMEOUT_SEC="\${WATCHDOG_NMCLI_TIMEOUT_SEC:-\([0-9]*\)}"$/\1/p' "$WD")
wsec=$(sed -n 's/^SYSFS_WRITE_SEC=\([0-9]*\)$/\1/p' "$WD")
same "budget default" "$budget" 100
# A run that starts its last level just inside the budget still ends before TimeoutStartSec.
((budget + 70 <= 180)) || fail "run budget $budget leaves too little of TimeoutStartSec=180s"
# Trap repairs: radio on (+2 s kill grace), one NetworkManager restart, two binds (+1 s each).
((nmt + 2 + 10 + 2 * (wsec + 1) < 45)) || fail "trap repairs can exceed TimeoutStopSec=45s"
fresh "24b oversized WATCHDOG_NMCLI_TIMEOUT_SEC is clamped"
EXTRA_ENV=(WATCHDOG_NMCLI_TIMEOUT_SEC=50)
preset 2
run 1
has timeouts "-k 2 14 nmcli "
hasnt timeouts "-k 2 50 nmcli "

# --- S4: level 2.5 brcmfmac SDIO driver reset ------------------------------------
fresh "25 driver reset order"
preset 8
run 1
calls=$(grep -E '^(write |sleep 2$|iw dev wlan0 set power_save|nmcli device set wlan0 autoconnect)' "$CTL/last")
same "25 sequence" "$calls" "${RESET%%$'\n'write bus/sdio/drivers/brcmfmac/bind*}
sleep 2
${REBIND}
iw dev wlan0 set power_save off
nmcli device set wlan0 autoconnect yes"
has out "level 2.5: resetting the brcmfmac SDIO driver (mmc1:0001:1 mmc1:0001:2; reset 1 of 3 this outage)"
has timeouts "-k 1 8 tee -- $SYS/bus/sdio/drivers/brcmfmac/unbind"
grep -qx 1 "$T/run/driver-resets" || fail "driver-resets is not 1"
absent "$T/run/rebind-pending"
bound mmc1:0001:1
bound mmc1:0001:2
exists "$SYS/class/net/wlan0"
fresh "25b rescue unbound functions"
sys_unbound
preset 8
run 1
same "25b writes" "$(writes last)" "$REBIND"
has out "level 2.5: binding unbound brcmfmac SDIO function(s) mmc1:0001:1 mmc1:0001:2"
bound mmc1:0001:1
bound mmc1:0001:2
fresh "25c at most WATCHDOG_DRIVER_RESET_MAX resets per outage"
EXTRA_ENV=(WATCHDOG_ALLOW_REBOOT=no)
echo 3 >"$T/run/driver-resets"
preset 8
run 1
same "25c writes" "$(writes last)" ""
has last "nmcli radio wifi off"
has out "level 2.5: the driver was reset 3 time(s) during this outage (WATCHDOG_DRIVER_RESET_MAX=3); running level 2 instead until the network recovers"
preset 17
run 1
has last "nmcli radio wifi off"
count out "WATCHDOG_DRIVER_RESET_MAX=3" 1
echo 0 >"$CTL/ping_rc"
run 1
absent "$T/run/driver-resets"
absent "$T/run/driver-resets-reported"
fresh "25c2 unbound rescue still runs past WATCHDOG_DRIVER_RESET_MAX"
EXTRA_ENV=(WATCHDOG_ALLOW_REBOOT=no)
sys_unbound
echo 3 >"$T/run/driver-resets"
preset 8
run 1
same "25c2 writes" "$(writes last)" "$REBIND"
has out "level 2.5: binding unbound brcmfmac SDIO function(s) mmc1:0001:1 mmc1:0001:2"
grep -qx 3 "$T/run/driver-resets" || fail "rescue incremented driver-resets"
bound mmc1:0001:1
bound mmc1:0001:2
fresh "25d USB adapter: level 2 instead"
sys_usb
preset 8
run 1
same "25d writes" "$(writes last)" ""
has out "level 2.5: no brcmfmac SDIO Wi-Fi found; running level 2 instead"
has last "nmcli radio wifi off"
fresh "25e brcmfmac not loaded: level 2 instead"
sys_unbound
rm -f "$SYS/bus/sdio/drivers/brcmfmac/bind" "$SYS/bus/sdio/drivers/brcmfmac/unbind"
preset 8
run 1
same "25e writes" "$(writes last)" ""
has out "level 2.5: no brcmfmac SDIO Wi-Fi found; running level 2 instead"
fresh "25f malformed SDIO names are never written"
mk_sys mmc1:00G1
preset 8
run 1
same "25f writes" "$(writes last)" ""
has out "level 2.5: no brcmfmac SDIO Wi-Fi found; running level 2 instead"
fresh "25g two brcmfmac cards and no wlan0 link: no guess"
add_card mmc2:0001
rm -f "$SYS/class/net/wlan0/device"
preset 8
run 1
same "25g writes" "$(writes last)" ""
has out "level 2.5: brcmfmac drives 2 SDIO cards; not guessing which one is wlan0"
fresh "25h two brcmfmac cards: only wlan0's card is reset"
add_card mmc2:0001
preset 8
run 1
same "25h writes" "$(writes last)" "$RESET"
fresh "25i non-Broadcom unbound SDIO function is not rescued"
sys_unbound
echo 0x0271 >"$SYS/bus/sdio/devices/mmc1:0001:1/vendor"
echo 0x0271 >"$SYS/bus/sdio/devices/mmc1:0001:2/vendor"
preset 8
run 1
same "25i writes" "$(writes last)" ""
fresh "25i2 unbound Broadcom SDIO chip while a USB wlan0 is present: not rescued"
sys_unbound
mv "$SYS/wlan0.gone" "$SYS/class/net/wlan0"
preset 8
run 1
same "25i2 writes" "$(writes last)" ""
fresh "25j opted out"
EXTRA_ENV=(WATCHDOG_DRIVER_RESET=no)
preset 8
run 1
same "25j writes" "$(writes last)" ""
has out "level 2.5: driver reset disabled (WATCHDOG_DRIVER_RESET=no); running level 2 instead"
has last "nmcli radio wifi off"
fresh "26 SIGTERM between unbind and bind"
EXTRA_ENV=(WATCHDOG_REBIND_GAP_SEC=7)
echo 7 >"$CTL/term_on"
preset 8
run1 143
same "26 writes" "$(writes last)" "$RESET"
has out "interrupted during the driver reset; rebinding brcmfmac"
absent "$T/run/rebind-pending"
bound mmc1:0001:1
bound mmc1:0001:2
fresh "26b killed outright between unbind and bind: next run rebinds first"
sys_unbound
printf 'mmc1:0001:2\nmmc1:0001:1\n../../evil\n' >"$T/run/rebind-pending"
echo 0 >"$CTL/ping_rc"
run 1
same "26b writes" "$(writes last)" "$REBIND"
has out "ignoring an invalid SDIO function name"
absent "$T/run/rebind-pending"
fresh "26c bind fails: marker kept, retried next run"
: >"$CTL/bind_fail"
preset 8
run 1
exists "$T/run/rebind-pending"
has out "binding mmc1:0001:1 to brcmfmac failed"
rm -f "$CTL/bind_fail"
run 1
absent "$T/run/rebind-pending"
bound mmc1:0001:1
bound mmc1:0001:2
fresh "26d wlan0 does not come back"
: >"$CTL/iface_stays_gone"
preset 8
run 1
count last "sleep 1" 20
has out "level 2.5: wlan0 did not come back within 20s"
fresh "26e level 2.5 clears new rfkill soft-block created by driver rebind"
: >"$CTL/rebind_rfkill_soft"
preset 8
run 1
has out "rfkill0 came back soft-blocked after driver rebind; writing 0 to rfkill0/soft"
has last "write class/rfkill/rfkill0/soft 0"
same "26e soft" "$(cat "$SYS/class/rfkill/rfkill0/soft")" 0
bound mmc1:0001:2
has last "nmcli radio wifi on"
fresh "26f level 2.5 leaves pre-existing rfkill soft-block alone"
echo 1 >"$SYS/class/rfkill/rfkill0/soft"
: >"$CTL/rebind_rfkill_soft"
preset 8
run 1
hasnt last "write class/rfkill/rfkill0/soft 0"
same "26f soft" "$(cat "$SYS/class/rfkill/rfkill0/soft")" 1
has out "warning: rfkill0 soft-blocks Wi-Fi (rfkill type wlan, soft=1); not unblocking it"
fresh "26g dry run does not clear rfkill soft-block"
: >"$CTL/rebind_rfkill_soft"
EXTRA_ENV=(WATCHDOG_DRY_RUN=yes)
preset 8
run 1
hasnt all "write class/rfkill/rfkill0/soft"
SCEN="27 unit sandbox"
grep -qx 'ProtectSystem=strict' "$UNIT" || fail "ProtectSystem=strict missing"
grep -qx 'ProtectKernelModules=yes' "$UNIT" || fail "ProtectKernelModules=yes missing"
! grep -q '^ProtectKernelTunables=' "$UNIT" || fail "ProtectKernelTunables would make /sys read-only"
! grep -q '^ReadOnlyPaths=.*/sys' "$UNIT" || fail "/sys must stay writable"

# --- Cadence, dry run ------------------------------------------------------------
fresh "28 cadence"
EXTRA_ENV=(WATCHDOG_ALLOW_REBOOT=no)
run 27
seq=$(grep -oE 'level (1|2|2\.5): (reconnecting|cycling|resetting)' "$CTL/out" | awk '{ printf "%s ", $2 }')
# Not associated, so each level 2 escalates to a driver reset until the 3 per outage are used
# (checks 6, 9, 15); from check 18 level 2.5 runs level 2 instead, which no longer escalates.
same "28 levels" "$seq" "1: 2: 2.5: 2.5: 1: 2: 2.5: 2: 1: 2: 2: "
count out "no reboot: reboots are disabled" 16
fresh "29 dry run"
EXTRA_ENV=(WATCHDOG_DRY_RUN=yes)
run 12
has out "dry run: would run level 1"
has out "dry run: would run level 2"
has out "dry run: would run level 2.5"
has out "level 3: dry run: would reboot after 12 consecutive failed checks"
hasnt all "radio wifi o"
hasnt all "nmcli device"
hasnt all "write "
hasnt all "systemctl"
hasnt all "iw dev wlan0 set"
absent "$T/lib/rebooted"
echo disabled >"$CTL/radio"
run 1
has out "dry run: would turn the Wi-Fi radio on"
same "29 radio" "$(cat "$CTL/radio")" disabled

# --- Rendered drop-ins -----------------------------------------------------------
for d in "${DROPINS[@]}"; do
	fresh "dropin $(basename "$d")"
	[[ -r $d ]] || { fail "cannot read $d"; continue; }
	allow=yes tgt=""
	while IFS= read -r line; do
		[[ $line =~ ^Environment=([A-Z_]+)=(.*)$ ]] || continue
		EXTRA_ENV+=("${BASH_REMATCH[1]}=${BASH_REMATCH[2]}")
		[[ ${BASH_REMATCH[1]} == WATCHDOG_ALLOW_REBOOT ]] && allow=${BASH_REMATCH[2]}
		[[ ${BASH_REMATCH[1]} == WATCHDOG_TARGET ]] && tgt=${BASH_REMATCH[2]}
	done <"$d"
	run 12
	has last "ping -n -c 1 -W 2 -- ${tgt:-$GW}"
	if [[ $allow == yes ]]; then has last "systemctl reboot"; else hasnt all "systemctl reboot"; fi
done

# Every nmcli, iw, wpa_cli and systemctl call of every scenario ran under timeout(1).
SCEN="unbounded calls"
if [[ -s $UNB ]]; then
	fail "calls without timeout(1):"
	sort -u "$UNB" >&2
fi

if ((FAILS > 0)); then
	echo "test-wifi-watchdog: $FAILS failure(s)" >&2
	exit 1
fi
echo "test-wifi-watchdog: OK"
