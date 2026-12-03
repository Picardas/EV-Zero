#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# EV-Zero local-gateway Wi-Fi connectivity watchdog (SPEC §12.5). Run by ev-zero-wifi-watchdog.timer
# (first check 3 min after boot, then 2 min after the previous run ends).
#
# Inspired by OpenEO's Wi-Fi health monitoring (https://github.com/minceheid/openeo); independently
# implemented. It never contacts the internet: it probes the IPv4 default gateway on wlan0, or the
# IPv4 LAN host in WATCHDOG_TARGET. install.sh writes WATCHDOG_ALLOW_REBOOT=yes|no and, optionally,
# WATCHDOG_TARGET=<ipv4> to the drop-in ev-zero-wifi-watchdog.service.d/10-ev-zero.conf. A target that
# is not a usable IPv4 address is logged once per boot and ignored.
#
# Every run first takes $STATE_DIR/lock (a second run exits at once) and repairs anything an
# interrupted run left behind: a Wi-Fi radio left off by level 2, or SDIO functions left unbound by
# level 2.5. A trap does the same repair when the run itself is stopped (SIGTERM, SIGHUP, SIGINT).
#
# A check passes if any of these holds:
#   - the target answers a ping;
#   - Home Assistant has an ESPHome API session open (api_sessions >= 1 in "ev-zero status");
#   - the neighbour (ARP) entry of the target's next hop on wlan0 (the target itself, or the
#     gateway for an off-subnet target) is REACHABLE after the probes: the host is there but drops
#     ICMP echo, so there is nothing to repair.
#
# On a failed check the Wi-Fi radio is turned on if NetworkManager reports it disabled (that run
# then does nothing else). Otherwise consecutive failed checks escalate (with the defaults, one check
# every 2 min plus the run time):
#   3, 12, 21, ...  Level 1: Wi-Fi power saving off, nmcli disconnect, then bring wlan0's saved
#                   Wi-Fi profile up by name (nmcli connection up), which also works when the
#                   network is missing from the last scan.
#   6, 15, 24, ...  Level 2: Wi-Fi radio off and on, wait up to WATCHDOG_RECONNECT_WAIT_SEC for
#                   wlan0 to reconnect. If it has not and is not even associated with an access
#                   point, the chip is likely wedged (scans fail, the network is "not found"), so
#                   level 2.5 runs at once when it is available; otherwise NetworkManager is restarted.
#   9, 18, 27, ...  Level 2.5: reset the brcmfmac driver of the SDIO Wi-Fi chip (unbind and rebind
#                   its SDIO functions), at most WATCHDOG_DRIVER_RESET_MAX times per outage. It runs
#                   even while wlan0 is still associated, because a wedged chip can stay associated
#                   while frames stop flowing. Without a brcmfmac SDIO chip (a USB adapter, say),
#                   with WATCHDOG_DRIVER_RESET=no, or past the maximum, level 2 runs instead.
#   >= 12           Level 3: reboot (WATCHDOG_REBOOT_THRESHOLD, default 4 * WATCHDOG_BOUNCE_THRESHOLD,
#                   so the first attempt is at about 28 min of outage), only if ALL of these hold:
#                     - WATCHDOG_ALLOW_REBOOT=yes;
#                     - uptime >= WATCHDOG_MIN_UPTIME_SEC (a floor for tuned or manual runs);
#                     - no reboot latch: at most one watchdog reboot per outage. The latch lives in
#                       $PERSIST_DIR and is cleared only after WATCHDOG_LATCH_CLEAR_PASSES
#                       consecutive passing checks, so a flapping network cannot cause a reboot loop;
#                     - wlan0 is neither connected with an IPv4 address nor associated with an access
#                       point ("iw dev wlan0 link", sampled up to WATCHDOG_ASSOC_SAMPLES times). If it
#                       is, the radio works and the fault is upstream (router or ISP), so a reboot
#                       cannot fix it;
#                     - the daemon reports none of: a charge in progress (applied_charging: yes);
#                       mode On (it comes back as Off after any restart); Boost on (it does not
#                       resume); Timer or Smart mode with a trusted clock and a vehicle connected
#                       (a reboot discards clock trust, SPEC §8.1.1).
#                       If "ev-zero status" fails while ev-zero.service is (re)starting, it is
#                       retried once and, if it still fails, the reboot is inhibited. If it fails with
#                       the unit down, nothing is inhibited.
#                   Otherwise the level 1 / 2 / 2.5 schedule above continues.
#
# Every external call is bounded by timeout(1). If nmcli stops answering, NetworkManager is restarted
# instead of calling it again. Optional steps stop once WATCHDOG_RUN_BUDGET_SEC is used up; restoring
# the radio or the driver never does. WATCHDOG_DRY_RUN=yes logs what would be done without touching
# the network, sysfs or the reboot latch.

set -euo pipefail

WATCHDOG_IFACE="${WATCHDOG_IFACE:-wlan0}"
WATCHDOG_TARGET="${WATCHDOG_TARGET:-}"
WATCHDOG_BOUNCE_THRESHOLD="${WATCHDOG_BOUNCE_THRESHOLD:-3}"
WATCHDOG_REBOOT_THRESHOLD="${WATCHDOG_REBOOT_THRESHOLD:-}"
WATCHDOG_MIN_UPTIME_SEC="${WATCHDOG_MIN_UPTIME_SEC:-600}"
WATCHDOG_ALLOW_REBOOT="${WATCHDOG_ALLOW_REBOOT:-yes}"
WATCHDOG_RECONNECT_WAIT_SEC="${WATCHDOG_RECONNECT_WAIT_SEC:-30}"
WATCHDOG_RECONNECT_POLL_SEC="${WATCHDOG_RECONNECT_POLL_SEC:-3}"
WATCHDOG_NEIGH_WAIT_SEC="${WATCHDOG_NEIGH_WAIT_SEC:-3}"
WATCHDOG_LATCH_CLEAR_PASSES="${WATCHDOG_LATCH_CLEAR_PASSES:-15}"
WATCHDOG_ASSOC_SAMPLES="${WATCHDOG_ASSOC_SAMPLES:-4}"
WATCHDOG_NMCLI_TIMEOUT_SEC="${WATCHDOG_NMCLI_TIMEOUT_SEC:-10}"
WATCHDOG_RUN_BUDGET_SEC="${WATCHDOG_RUN_BUDGET_SEC:-100}"
WATCHDOG_DRIVER_RESET="${WATCHDOG_DRIVER_RESET:-yes}"
WATCHDOG_DRIVER_RESET_MAX="${WATCHDOG_DRIVER_RESET_MAX:-3}"
WATCHDOG_REBIND_GAP_SEC="${WATCHDOG_REBIND_GAP_SEC:-2}"
WATCHDOG_IFACE_WAIT_SEC="${WATCHDOG_IFACE_WAIT_SEC:-20}"
WATCHDOG_STATUS_RETRY_SEC="${WATCHDOG_STATUS_RETRY_SEC:-3}"
WATCHDOG_DRY_RUN="${WATCHDOG_DRY_RUN:-no}"
WATCHDOG_SYSFS="${WATCHDOG_SYSFS:-/sys}"
WATCHDOG_UPTIME_FILE="${WATCHDOG_UPTIME_FILE:-/proc/uptime}"
STATE_DIR="${STATE_DIR:-/run/ev-zero-wifi-watchdog}"
PERSIST_DIR="${PERSIST_DIR:-/var/lib/ev-zero-wifi-watchdog}"
EV_ZERO_BIN="${EV_ZERO_BIN:-/usr/local/bin/ev-zero}"

FAIL_FILE="$STATE_DIR/failures"
PASS_FILE="$STATE_DIR/passes"
LATCH_SEEN="$STATE_DIR/latch-reported"
RADIO_OFF="$STATE_DIR/radio-off"
RADIO_ON_ATTEMPTS="$STATE_DIR/radio-on-attempts"
REBIND_PENDING="$STATE_DIR/rebind-pending"
RESETS_FILE="$STATE_DIR/driver-resets"
RESETS_SEEN="$STATE_DIR/driver-resets-reported"
TARGET_WARNED="$STATE_DIR/target-warned"
THRESHOLD_WARNED="$STATE_DIR/threshold-warned"
REBOOT_LATCH="$PERSIST_DIR/rebooted"

# Bounds of the trap-time repairs. Together they stay well inside the unit's TimeoutStopSec=45s:
# radio on (NMCLI_TIMEOUT + 2 s kill grace), a NetworkManager restart (10 s) and two binds.
SYSFS_WRITE_SEC=8
SDIO_RE='^mmc[0-9]+:[0-9a-f]{4}:[0-9]$'
BRCMFMAC_VENDOR=0x02d0

log() {
	printf 'ev-zero-wifi-watchdog: %s\n' "$*"
}

# BEGIN valid_ipv4
valid_ipv4() {
	local o='(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])'
	[[ $1 =~ ^$o\.$o\.$o\.$o$ ]] || return 1
	local a=${1%%.*}
	((a != 0 && a != 127 && a < 224))
}
# END valid_ipv4

# Sanitise the knobs so that arithmetic and paths cannot fail or escape under set -e.
[[ $WATCHDOG_IFACE =~ ^[A-Za-z0-9_-][A-Za-z0-9_.-]{0,14}$ ]] || WATCHDOG_IFACE=wlan0
[[ $WATCHDOG_BOUNCE_THRESHOLD =~ ^[1-9][0-9]{0,3}$ ]] || WATCHDOG_BOUNCE_THRESHOLD=3
reboot_explicit=0
if [[ -z $WATCHDOG_REBOOT_THRESHOLD ]]; then
	WATCHDOG_REBOOT_THRESHOLD=$((4 * WATCHDOG_BOUNCE_THRESHOLD))
elif [[ $WATCHDOG_REBOOT_THRESHOLD =~ ^[1-9][0-9]{0,3}$ ]]; then
	reboot_explicit=1
else
	WATCHDOG_REBOOT_THRESHOLD=12
fi
[[ $WATCHDOG_MIN_UPTIME_SEC =~ ^[0-9]{1,7}$ ]] || WATCHDOG_MIN_UPTIME_SEC=600
[[ $WATCHDOG_RECONNECT_WAIT_SEC =~ ^[0-9]{1,3}$ ]] || WATCHDOG_RECONNECT_WAIT_SEC=30
[[ $WATCHDOG_RECONNECT_POLL_SEC =~ ^[1-9][0-9]{0,2}$ ]] || WATCHDOG_RECONNECT_POLL_SEC=3
[[ $WATCHDOG_NEIGH_WAIT_SEC =~ ^[0-9]{1,2}$ ]] || WATCHDOG_NEIGH_WAIT_SEC=3
[[ $WATCHDOG_LATCH_CLEAR_PASSES =~ ^[1-9][0-9]{0,3}$ ]] || WATCHDOG_LATCH_CLEAR_PASSES=15
[[ $WATCHDOG_ASSOC_SAMPLES =~ ^[1-9]$ ]] || WATCHDOG_ASSOC_SAMPLES=4
if [[ $WATCHDOG_NMCLI_TIMEOUT_SEC =~ ^[1-9][0-9]*$ ]]; then
	WATCHDOG_NMCLI_TIMEOUT_SEC=$((10#$WATCHDOG_NMCLI_TIMEOUT_SEC))
	((WATCHDOG_NMCLI_TIMEOUT_SEC <= 14)) || WATCHDOG_NMCLI_TIMEOUT_SEC=14
else
	WATCHDOG_NMCLI_TIMEOUT_SEC=10
fi
if [[ $WATCHDOG_RUN_BUDGET_SEC =~ ^[0-9]{1,5}$ ]]; then
	WATCHDOG_RUN_BUDGET_SEC=$((10#$WATCHDOG_RUN_BUDGET_SEC))
	((WATCHDOG_RUN_BUDGET_SEC >= 30)) || WATCHDOG_RUN_BUDGET_SEC=30
	((WATCHDOG_RUN_BUDGET_SEC <= 600)) || WATCHDOG_RUN_BUDGET_SEC=600
else
	WATCHDOG_RUN_BUDGET_SEC=100
fi
[[ $WATCHDOG_DRIVER_RESET == no ]] || WATCHDOG_DRIVER_RESET=yes
[[ $WATCHDOG_DRIVER_RESET_MAX =~ ^[0-9]{1,2}$ ]] || WATCHDOG_DRIVER_RESET_MAX=3
[[ $WATCHDOG_REBIND_GAP_SEC =~ ^[0-9]{1,2}$ ]] || WATCHDOG_REBIND_GAP_SEC=2
if [[ ! $WATCHDOG_IFACE_WAIT_SEC =~ ^[0-9]{1,3}$ ]] || ((10#$WATCHDOG_IFACE_WAIT_SEC > 120)); then
	WATCHDOG_IFACE_WAIT_SEC=20
fi
[[ $WATCHDOG_STATUS_RETRY_SEC =~ ^[0-9]{1,2}$ ]] || WATCHDOG_STATUS_RETRY_SEC=3
[[ $WATCHDOG_DRY_RUN == yes ]] || WATCHDOG_DRY_RUN=no
[[ $WATCHDOG_SYSFS == /* ]] || WATCHDOG_SYSFS=/sys
target_invalid=""
if [[ -n $WATCHDOG_TARGET ]] && ! valid_ipv4 "$WATCHDOG_TARGET"; then
	target_invalid=${WATCHDOG_TARGET//[^[:graph:]]/?}
	WATCHDOG_TARGET=""
fi

SYSFS=$WATCHDOG_SYSFS
BRCMFMAC_DRV="$SYSFS/bus/sdio/drivers/brcmfmac"
dry_run=0
[[ $WATCHDOG_DRY_RUN == no ]] || dry_run=1

# now sets NOW to the integer seconds of monotonic uptime, without forking (0 if unreadable).
NOW=0
now() {
	local up="" _
	{ read -r up _ <"$WATCHDOG_UPTIME_FILE"; } 2>/dev/null || true
	up=${up%%.*}
	[[ $up =~ ^[0-9]{1,9}$ ]] || up=0
	NOW=$((10#$up))
}
now
run_start=$NOW

# budget_left NEED: true if at least NEED seconds of WATCHDOG_RUN_BUDGET_SEC remain in this run.
budget_left() {
	now
	((WATCHDOG_RUN_BUDGET_SEC - (NOW - run_start) >= $1))
}

# skip_budget LEVEL logs that LEVEL did not run for lack of run budget.
skip_budget() {
	now
	log "$1: skipped, $((NOW - run_start))s of the ${WATCHDOG_RUN_BUDGET_SEC}s run budget are used up"
}

# A level needs this much of the run budget to start.
LEVEL_BUDGET_SEC=30

mkdir -p "$STATE_DIR"

# One run at a time: a manual run, or a run that outlived its timer slot, makes the next one exit.
exec 9>"$STATE_DIR/lock"
if command -v flock >/dev/null 2>&1 && ! flock -n 9; then
	log "another run is in progress"
	exit 0
fi

# read_count FILE prints the non-negative integer in FILE, or 0.
read_count() {
	local v=0
	if [[ -r $1 ]]; then
		v=$(<"$1")
		v=${v//[[:space:]]/}
	fi
	[[ $v =~ ^[0-9]{1,9}$ ]] || v=0
	printf '%s\n' "$((10#$v))"
}

# write_file FILE CONTENT writes CONTENT and a newline to FILE atomically.
write_file() {
	local tmp
	tmp=$(mktemp "$1.XXXXXX")
	printf '%s\n' "$2" >"$tmp"
	mv -f "$tmp" "$1"
}

# --- NetworkManager, bounded --------------------------------------------------
# nm_hung is set once nmcli has timed out in this run. After that no optional nmcli call is made:
# NetworkManager is restarted instead.
nm_hung=0 nm_restarted=0

# nm_note RC records a timed-out nmcli (124, or 137 after the kill grace). Callers that ran nm_call
# in a command substitution pass its status here, because the subshell's nm_hung is lost.
nm_note() {
	if (($1 == 124 || $1 == 137)); then nm_hung=1; fi
}

# nm_call SECS ARGS... runs nmcli ARGS under a SECS-second timeout and returns its status.
nm_call() {
	local secs=$1 rc=0
	shift
	timeout -k 2 "$secs" nmcli "$@" || rc=$?
	nm_note "$rc"
	return "$rc"
}

nm_active() {
	command -v nmcli >/dev/null 2>&1 && timeout 5 systemctl is-active --quiet NetworkManager.service 2>/dev/null
}

# nm_restart asks systemd to restart NetworkManager, at most once per run.
nm_restart() {
	((nm_restarted == 0)) || return 0
	nm_restarted=1
	timeout 10 systemctl --no-block restart NetworkManager.service >/dev/null 2>&1 || true
}

# nm_device_state sets nm_dev_state to NetworkManager's state of the interface, or "".
nm_dev_state=""
nm_device_state() {
	local out="" d s _
	nm_dev_state=""
	((nm_hung == 0)) || return 0
	out=$(nm_call "$WATCHDOG_NMCLI_TIMEOUT_SEC" -t -f DEVICE,STATE device status 2>/dev/null) || nm_note $?
	while IFS=: read -r d s _; do
		if [[ $d == "$WATCHDOG_IFACE" ]]; then
			nm_dev_state=$s
			break
		fi
	done <<<"$out"
}

# wait_connected MAX: poll until the interface is NetworkManager-connected, for at most MAX seconds
# and never past the run budget. Sets wc_waited; true if connected.
wc_waited=0
wait_connected() {
	local max=$1 step start rem
	now
	start=$NOW
	rem=$((WATCHDOG_RUN_BUDGET_SEC - (NOW - run_start)))
	((rem >= 0)) || rem=0
	((max <= rem)) || max=$rem
	wc_waited=0
	while :; do
		nm_device_state
		[[ $nm_dev_state != connected ]] || return 0
		((nm_hung == 0)) || return 1
		((wc_waited < max)) || return 1
		now
		((NOW - start < max)) || return 1
		step=$WATCHDOG_RECONNECT_POLL_SEC
		((wc_waited + step <= max)) || step=$((max - wc_waited))
		sleep "$step"
		wc_waited=$((wc_waited + step))
	done
}

# radio_on_essential turns the Wi-Fi radio on. It ignores the run budget and nm_hung: a radio left
# off is the one state the watchdog must never cause. If nmcli hangs, NetworkManager is restarted.
radio_on_essential() {
	local rc=0
	nm_call "$WATCHDOG_NMCLI_TIMEOUT_SEC" radio wifi on >/dev/null 2>&1 || rc=$?
	if ((rc != 0)); then
		log "nmcli radio wifi on failed (rc=$rc)"
		if ((nm_hung)); then
			log "restarting NetworkManager.service (nmcli did not respond)"
			nm_restart
		fi
	fi
	return "$rc"
}

power_save_off() {
	if command -v iw >/dev/null 2>&1 && [[ -d $SYSFS/class/net/$WATCHDOG_IFACE ]]; then
		timeout -k 1 3 iw dev "$WATCHDOG_IFACE" set power_save off 2>/dev/null || true
	fi
}

# --- SDIO driver reset helpers --------------------------------------------------
sys_root=$(readlink -f -- "$SYSFS" 2>/dev/null || printf '%s' "$SYSFS")

# sdio_is_fn DIR: DIR (a resolved device directory) is named like an SDIO function and sits on the
# SDIO bus. The MMC host controller is a platform device and never matches.
sdio_is_fn() {
	local s
	[[ ${1##*/} =~ $SDIO_RE ]] || return 1
	s=$(readlink -f -- "$1/subsystem" 2>/dev/null) || return 1
	[[ $s == "$sys_root/bus/sdio" ]]
}

# sdio_on_brcmfmac DIR: the device DIR is bound to brcmfmac.
sdio_on_brcmfmac() {
	local d
	[[ -L $1/driver ]] || return 1
	d=$(readlink -f -- "$1/driver" 2>/dev/null) || return 1
	[[ $d == "$sys_root/bus/sdio/drivers/brcmfmac" ]]
}

# sdio_write OP FN writes the SDIO function name FN to brcmfmac's OP (bind or unbind) file.
sdio_write() {
	[[ $2 =~ $SDIO_RE ]] || return 1
	[[ -e $BRCMFMAC_DRV/$1 ]] || return 1
	printf '%s' "$2" | timeout -k 1 "$SYSFS_WRITE_SEC" tee -- "$BRCMFMAC_DRV/$1" >/dev/null 2>&1 9>&-
}

# rfkill_unblock_soft FILE writes 0 to an rfkill switch's sysfs soft file, bounded by SYSFS_WRITE_SEC.
rfkill_unblock_soft() {
	local p=$1
	[[ $p == "$SYSFS"/class/rfkill/rfkill[0-9]*/soft && -e $p ]] || return 1
	printf '0\n' | timeout -k 1 "$SYSFS_WRITE_SEC" tee -- "$p" >/dev/null 2>&1 9>&-
}

# sort_fns NAME...: print the function names, ascending by function number.
sort_fns() {
	printf '%s\n' "$@" | sort -u -t: -k3,3n
}

# find_sdio sets sdio_fns to the brcmfmac SDIO functions of the Wi-Fi chip, ascending, and
# sdio_rescue=1 if they are unbound (only a bind is needed). False if no single chip is found.
sdio_fns=() sdio_rescue=0
find_sdio() {
	local dev f d card fns=()
	local -A cards=()
	sdio_fns=() sdio_rescue=0
	[[ -e $BRCMFMAC_DRV/bind && -e $BRCMFMAC_DRV/unbind ]] || return 1
	# (a) The interface's own device, verified: an SDIO function bound to brcmfmac, plus the other
	# functions of the same card that brcmfmac drives.
	dev=$(readlink -f -- "$SYSFS/class/net/$WATCHDOG_IFACE/device" 2>/dev/null || true)
	if [[ -n $dev && -d $dev ]] && sdio_is_fn "$dev" && sdio_on_brcmfmac "$dev"; then
		card=${dev##*/}
		card=${card%:*}
		fns=("${dev##*/}")
		for f in "$BRCMFMAC_DRV/$card":*; do
			[[ -L $f ]] || continue
			d=$(readlink -f -- "$f" 2>/dev/null) || continue
			if [[ ${d##*/} == "${f##*/}" ]] && sdio_is_fn "$d" && sdio_on_brcmfmac "$d"; then
				fns+=("${d##*/}")
			fi
		done
	fi
	# (b) The functions bound to brcmfmac, if they all belong to one card.
	if ((${#fns[@]} == 0)); then
		for f in "$BRCMFMAC_DRV"/mmc*:*:*; do
			[[ -L $f ]] || continue
			d=$(readlink -f -- "$f" 2>/dev/null) || continue
			if [[ ${d##*/} == "${f##*/}" ]] && sdio_is_fn "$d" && sdio_on_brcmfmac "$d"; then
				fns+=("${d##*/}")
				card=${d##*/}
				cards[${card%:*}]=1
			fi
		done
		if ((${#cards[@]} > 1)); then
			log "level 2.5: brcmfmac drives ${#cards[@]} SDIO cards; not guessing which one is $WATCHDOG_IFACE"
			fns=()
		fi
	fi
	# (c) Rescue: Broadcom SDIO functions that have lost their driver (an earlier bind failed), only
	# while the interface is missing, so another adapter's wlan0 never gets the onboard chip bound.
	if ((${#fns[@]} == 0)) && [[ ! -e $SYSFS/class/net/$WATCHDOG_IFACE ]]; then
		cards=()
		for f in "$SYSFS/bus/sdio/devices"/mmc*:*:*; do
			[[ -e $f ]] || continue
			d=$(readlink -f -- "$f" 2>/dev/null) || continue
			[[ ${d##*/} == "${f##*/}" ]] || continue
			sdio_is_fn "$d" || continue
			[[ ! -e $d/driver && ! -L $d/driver && -r $d/vendor ]] || continue
			[[ $(<"$d/vendor") == "$BRCMFMAC_VENDOR" ]] || continue
			fns+=("${d##*/}")
			card=${d##*/}
			cards[${card%:*}]=1
		done
		if ((${#cards[@]} != 1)); then
			fns=()
		else
			sdio_rescue=1
		fi
	fi
	((${#fns[@]} > 0)) || return 1
	mapfile -t sdio_fns < <(sort_fns "${fns[@]}")
}

# rebind_essential binds every validated SDIO function in $REBIND_PENDING that has no driver,
# ascending. It ignores the run budget; each write is bounded. True if nothing failed.
rebind_essential() {
	local fn rc=0 list=() valid=() dev
	if [[ -r $REBIND_PENDING ]]; then mapfile -t list <"$REBIND_PENDING"; fi
	for fn in "${list[@]}"; do
		[[ -n $fn ]] || continue
		if [[ $fn =~ $SDIO_RE ]]; then
			valid+=("$fn")
		else
			log "ignoring an invalid SDIO function name in $REBIND_PENDING"
			rc=1
		fi
	done
	((${#valid[@]} > 0)) || return "$rc"
	mapfile -t valid < <(sort_fns "${valid[@]}")
	for fn in "${valid[@]}"; do
		[[ $fn =~ $SDIO_RE ]] || continue
		dev=$SYSFS/bus/sdio/devices/$fn
		[[ -e $dev ]] || continue
		[[ ! -e $dev/driver && ! -L $dev/driver ]] || continue
		log "binding SDIO function $fn to brcmfmac"
		sdio_write bind "$fn" || {
			log "binding $fn to brcmfmac failed"
			rc=1
		}
	done
	return "$rc"
}

# --- Interruption safety -------------------------------------------------------
# radio_window / rebind_window are set while level 2 has the radio off or level 2.5 has SDIO
# functions unbound; the markers $RADIO_OFF / $REBIND_PENDING cover a run killed outright.
radio_window=0 rebind_window=0
# shellcheck disable=SC2329 # invoked by the EXIT trap
on_exit() {
	local rc=$?
	set +e
	trap - EXIT TERM HUP INT
	# bash runs a signal trap only once its foreground child has exited. A manual Ctrl-C or kill of
	# this shell therefore waits for the active child (up to that child's timeout), whereas systemd's
	# KillMode=control-group signals every process of the unit at once, so the child exits at once
	# and these repairs start straight away. Each repair is bounded: radio on (nm_call), at most one
	# NetworkManager restart and one bind per SDIO function, all well inside TimeoutStopSec=45s.
	if ((radio_window)); then
		log "interrupted with the Wi-Fi radio off; turning it back on"
		radio_on_essential && rm -f "$RADIO_OFF"
	fi
	if ((rebind_window)); then
		log "interrupted during the driver reset; rebinding brcmfmac"
		rebind_essential && rm -f "$REBIND_PENDING"
	fi
	exit "$rc"
}
trap on_exit EXIT
trap 'exit 143' TERM
trap 'exit 129' HUP
trap 'exit 130' INT

# restore_pending repairs what an interrupted earlier run left behind.
restore_pending() {
	if [[ -e $RADIO_OFF ]]; then
		log "an interrupted run left the Wi-Fi radio off; turning it on"
		if radio_on_essential; then rm -f "$RADIO_OFF"; fi
	fi
	if [[ -e $REBIND_PENDING ]]; then
		log "an interrupted run left a brcmfmac driver reset unfinished; rebinding"
		rebind_essential || true
		rm -f "$REBIND_PENDING"
	fi
}

# Once-per-boot warnings ($STATE_DIR is in /run).
if [[ -n $target_invalid && ! -e $TARGET_WARNED ]]; then
	log "ignoring WATCHDOG_TARGET=$target_invalid: not a usable IPv4 address; using the default gateway"
	: >"$TARGET_WARNED"
fi
if ((reboot_explicit)) && ((WATCHDOG_REBOOT_THRESHOLD <= 3 * WATCHDOG_BOUNCE_THRESHOLD)) && [[ ! -e $THRESHOLD_WARNED ]]; then
	log "warning: WATCHDOG_REBOOT_THRESHOLD=$WATCHDOG_REBOOT_THRESHOLD does not exceed the first level 2.5 driver reset (check $((3 * WATCHDOG_BOUNCE_THRESHOLD))); a reboot may come before it"
	: >"$THRESHOLD_WARNED"
fi

# Dry runs never leave markers, but markers from an earlier real run are still honoured.
restore_pending

failures=$(read_count "$FAIL_FILE")
passes=$(read_count "$PASS_FILE")

if [[ -e $REBOOT_LATCH && ! -e $LATCH_SEEN ]]; then
	log "the watchdog rebooted the system during the current outage ($(tr -s '\n' ' ' <"$REBOOT_LATCH" 2>/dev/null || true)); no further watchdog reboot until the network has passed $WATCHDOG_LATCH_CLEAR_PASSES checks in a row"
	: >"$LATCH_SEEN"
fi

resolve_target() {
	if [[ -n $WATCHDOG_TARGET ]]; then
		printf '%s\n' "$WATCHDOG_TARGET"
		return 0
	fi
	local gw=""
	gw=$(ip -4 route show default dev "$WATCHDOG_IFACE" 2>/dev/null | awk '$1 == "default" && $2 == "via" { print $3; exit }' || true)
	if [[ -z $gw ]]; then
		gw=$(ip -4 route show default 2>/dev/null | awk '$1 == "default" && $2 == "via" { print $3; exit }' || true)
	fi
	valid_ipv4 "$gw" || gw=""
	printf '%s\n' "$gw"
}

# neigh_state ADDR prints the kernel's neighbour state for ADDR on the interface, or nothing.
neigh_state() {
	ip -4 neigh show "$1" dev "$WATCHDOG_IFACE" 2>/dev/null | awk 'NF { print $NF; exit }' || true
}

# next_hop TARGET sets hop to the gateway the kernel routes TARGET through on the interface, or
# to TARGET itself when it is on-link.
hop=""
next_hop() {
	local out="" gw=""
	hop=$1
	out=$(ip -4 route get "$1" oif "$WATCHDOG_IFACE" 2>/dev/null || true)
	# Copy the match out first: valid_ipv4 runs its own =~ and overwrites BASH_REMATCH.
	[[ $out =~ (^|[[:space:]])via[[:space:]]+([0-9.]+) ]] && gw=${BASH_REMATCH[2]}
	if [[ -n $gw ]] && valid_ipv4 "$gw"; then
		hop=$gw
	fi
}

# neigh_reachable ADDR: true if ADDR resolved over ARP just now (REACHABLE). A probe still in
# flight (DELAY, PROBE, INCOMPLETE) gets up to WATCHDOG_NEIGH_WAIT_SEC to settle.
neigh_reachable() {
	local st waited=0
	while :; do
		st=$(neigh_state "$1")
		case $st in
		REACHABLE) return 0 ;;
		DELAY | PROBE | INCOMPLETE) ;;
		*) return 1 ;;
		esac
		((waited < WATCHDOG_NEIGH_WAIT_SEC)) || return 1
		sleep 1
		waited=$((waited + 1))
	done
}

# Daemon status, read at most once per run (SPEC §10 labels, padded to 20 columns).
st_read=0 st_ok=0 st_timeout=0 st_unconfirmed="" st_mode="" st_boost="" st_applied="" st_clock="" st_state="" st_api=0
read_status() {
	((st_read == 0)) || return 0
	st_read=1
	[[ -x $EV_ZERO_BIN ]] || return 0
	local out="" line rc=0 u=""
	out=$(timeout 5 "$EV_ZERO_BIN" status 2>/dev/null) || rc=$?
	if ((rc != 0 && rc != 124)); then
		# A daemon being restarted (Restart=always, WatchdogSec) briefly fails status: retry once.
		u=$(timeout 5 systemctl is-active ev-zero.service 2>/dev/null || true)
		u=${u%%[[:space:]]*}
		case $u in
		active | activating | deactivating | reloading | refreshing)
			sleep "$WATCHDOG_STATUS_RETRY_SEC"
			rc=0
			out=$(timeout 5 "$EV_ZERO_BIN" status 2>/dev/null) || rc=$?
			if ((rc != 0 && rc != 124)); then
				st_ok=1 st_unconfirmed=$u
				return 0
			fi
			;;
		esac
	fi
	if ((rc == 124)); then
		# A slow but running daemon may be charging: inhibit rather than assume it is down.
		st_ok=1 st_timeout=1
		return 0
	fi
	((rc == 0)) || return 0
	st_ok=1
	while IFS= read -r line; do
		if [[ $line =~ ^mode:[[:space:]]+(Off|On|Timer|Smart)$ ]]; then
			st_mode=${BASH_REMATCH[1]}
		elif [[ $line =~ ^boost:[[:space:]]+(on|off)$ ]]; then
			st_boost=${BASH_REMATCH[1]}
		elif [[ $line =~ ^applied_charging:[[:space:]]+(yes|no)$ ]]; then
			st_applied=${BASH_REMATCH[1]}
		elif [[ $line =~ ^clock_synced:[[:space:]]+(yes|no)$ ]]; then
			st_clock=${BASH_REMATCH[1]}
		elif [[ $line =~ ^charger_state:[[:space:]]+([0-9]{1,3})[[:space:]] ]]; then
			st_state=${BASH_REMATCH[1]} # "-" (board not connected) leaves it empty: vehicle unknown
		elif [[ $line =~ ^api_sessions:[[:space:]]+([0-9]{1,6})$ ]]; then
			st_api=$((10#${BASH_REMATCH[1]}))
		fi
	done <<<"$out"
}

# reboot_inhibitor prints why the daemon's state forbids a reboot, or nothing.
reboot_inhibitor() {
	read_status
	((st_ok == 1)) || return 0
	if [[ -n $st_unconfirmed ]]; then
		echo "ev-zero status failed while ev-zero.service is $st_unconfirmed (it may be restarting)"
	elif ((st_timeout == 1)); then
		echo "ev-zero status timed out (the daemon may be busy charging)"
	elif [[ -z $st_mode ]]; then
		echo "the ev-zero status output could not be parsed"
	elif [[ $st_applied == yes ]]; then
		echo "a charge is in progress"
	elif [[ $st_mode == On ]]; then
		echo "mode is On (it would come back as Off after the reboot)"
	elif [[ $st_boost == on ]]; then
		echo "Boost is on (it would not resume after the reboot)"
	elif [[ ($st_mode == Timer || $st_mode == Smart) && $st_clock == yes && -n $st_state ]] &&
		((10#$st_state >= 9 && 10#$st_state <= 16 || 10#$st_state == 18)); then
		echo "$st_mode mode with a trusted clock and a vehicle connected (a reboot would discard clock trust)"
	fi
}

# link_up: true if the interface is connected and has an IPv4 address.
link_up() {
	[[ -n $(ip -4 -o addr show dev "$WATCHDOG_IFACE" 2>/dev/null || true) ]] || return 1
	if ((nm_hung == 0)) && command -v nmcli >/dev/null 2>&1; then
		nm_device_state
		[[ $nm_dev_state == connected ]]
	else
		[[ $(cat "$SYSFS/class/net/$WATCHDOG_IFACE/operstate" 2>/dev/null || true) == up ]]
	fi
}

# wifi_associated: true if "iw dev IFACE link" reports an access point and a signal level, in any
# of up to WATCHDOG_ASSOC_SAMPLES samples 2 s apart (NetworkManager briefly drops the association
# when it reactivates the connection after a DHCP timeout). Sets assoc_bssid and assoc_signal; the
# result is cached for the run. Without iw it is false.
assoc_checked=0 assoc_rc=1 assoc_bssid="" assoc_signal=""
wifi_associated() {
	if ((assoc_checked == 0)); then
		assoc_checked=1
		if command -v iw >/dev/null 2>&1; then
			local i out line re_bssid re_signal
			re_bssid='^Connected to ([0-9a-f]{2}(:[0-9a-f]{2}){5})'
			re_signal='^[[:space:]]+signal:[[:space:]]+(-?[0-9]+) dBm'
			for ((i = 1; i <= WATCHDOG_ASSOC_SAMPLES; i++)); do
				if ((i > 1)); then
					budget_left 5 || break
					sleep 2
				fi
				out=$(timeout -k 1 3 iw dev "$WATCHDOG_IFACE" link 2>/dev/null) || out=""
				assoc_bssid="" assoc_signal=""
				while IFS= read -r line; do
					if [[ $line =~ $re_bssid ]]; then
						assoc_bssid=${BASH_REMATCH[1]}
					elif [[ $line =~ $re_signal ]]; then
						assoc_signal=${BASH_REMATCH[1]}
					fi
				done <<<"$out"
				if [[ -n $assoc_bssid && -n $assoc_signal ]]; then
					assoc_rc=0
					break
				fi
			done
		fi
	fi
	return "$assoc_rc"
}

write_reboot_latch() {
	local tmp
	mkdir -p "$PERSIST_DIR"
	tmp=$(mktemp "$PERSIST_DIR/rebooted.XXXXXX")
	printf 'time=%s\nfailures=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || echo unknown)" "$1" >"$tmp"
	mv -f "$tmp" "$REBOOT_LATCH"
	sync "$REBOOT_LATCH" "$PERSIST_DIR" 2>/dev/null || sync 2>/dev/null || true
}

# ensure_radio_on: on a failed check, turn the Wi-Fi radio on if NetworkManager has it disabled, and
# warn about an rfkill soft block (which it leaves alone: something else set it on purpose). After a
# power cut during level 2, NetworkManager.state still has WirelessEnabled=false on the next boot
# while the $RADIO_OFF marker in /run is gone, so this is what recovers Wi-Fi, at the first check
# (about 3 min after boot). Sets acted=1 for the first 2 consecutive attempts so Wi-Fi gets a full
# interval to reconnect; after that, leaves acted=0 so escalation can continue.
acted=0
ensure_radio_on() {
	local r="" rc=0 attempts k t s
	if ((nm_hung == 0)) && command -v nmcli >/dev/null 2>&1; then
		r=$(nm_call "$WATCHDOG_NMCLI_TIMEOUT_SEC" radio wifi 2>/dev/null) || {
			rc=$?
			nm_note "$rc"
		}
		r=${r//[[:space:]]/}
		if ((rc == 0)) && [[ $r == enabled ]]; then
			rm -f "$RADIO_ON_ATTEMPTS"
		elif ((rc == 0)) && [[ $r != enabled ]]; then
			attempts=$(($(read_count "$RADIO_ON_ATTEMPTS") + 1))
			if ((dry_run == 0)); then
				write_file "$RADIO_ON_ATTEMPTS" "$attempts"
			fi
			log "Wi-Fi radio was disabled; turning it on"
			if ((attempts <= 2)); then
				acted=1
			else
				log "Wi-Fi radio remained disabled after $attempts consecutive attempt(s); continuing escalation"
			fi
			if ((dry_run)); then
				log "dry run: would turn the Wi-Fi radio on"
			else
				radio_on_essential || true
			fi
		fi
	fi
	for k in "$SYSFS"/class/rfkill/rfkill*; do
		[[ -r $k/type && -r $k/soft ]] || continue
		t=$(<"$k/type") s=$(<"$k/soft")
		if [[ $t == wlan && $s == 1 ]]; then
			log "warning: ${k##*/} soft-blocks Wi-Fi (rfkill type wlan, soft=1); not unblocking it"
		fi
	done
}

# wifi_profile sets wifi_uuid to the UUID of the saved Wi-Fi profile to bring up on the interface:
# the most recently used autoconnect 802-11-wireless profile. Empty if there is none or nmcli fails.
wifi_uuid=""
wifi_profile() {
	local out="" u t a ts best=-1 re_uuid='^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$'
	wifi_uuid=""
	out=$(nm_call "$WATCHDOG_NMCLI_TIMEOUT_SEC" -t -f UUID,TYPE,AUTOCONNECT,TIMESTAMP connection show 2>/dev/null) || nm_note $?
	while IFS=: read -r u t a ts; do
		[[ $u =~ $re_uuid && $t == 802-11-wireless && $a == yes ]] || continue
		[[ $ts =~ ^[0-9]{1,12}$ ]] || ts=0
		if ((10#$ts > best)); then
			best=$((10#$ts))
			wifi_uuid=$u
		fi
	done <<<"$out"
}

level1() {
	power_save_off
	if ((nm_hung)); then
		log "level 1: restarting NetworkManager.service (nmcli did not respond)"
		nm_restart
		return 0
	fi
	if ! nm_active; then
		fallback_recover
		return 0
	fi
	budget_left "$LEVEL_BUDGET_SEC" || {
		skip_budget "level 1"
		return 0
	}
	log "level 1: reconnecting $WATCHDOG_IFACE via nmcli"
	nm_call "$WATCHDOG_NMCLI_TIMEOUT_SEC" device disconnect "$WATCHDOG_IFACE" >/dev/null 2>&1 || true
	sleep 3
	if ((nm_hung == 0)); then
		nm_call "$WATCHDOG_NMCLI_TIMEOUT_SEC" device set "$WATCHDOG_IFACE" autoconnect yes >/dev/null 2>&1 || true
	fi
	local rc=0 how
	((nm_hung)) || wifi_profile
	if ((nm_hung == 0)); then
		# "device connect" only picks a profile whose network is in the current scan results; with
		# none it tries to create a new profile and fails at once ("A 'wireless' setting is
		# required"). "connection up" names the saved profile, so NetworkManager tries it even
		# when the last scan missed the network.
		if [[ -n $wifi_uuid ]]; then
			how="connection up $wifi_uuid"
			nm_call 40 --wait 30 connection up uuid "$wifi_uuid" ifname "$WATCHDOG_IFACE" >/dev/null 2>&1 || rc=$?
		else
			how="device connect"
			nm_call 40 --wait 30 device connect "$WATCHDOG_IFACE" >/dev/null 2>&1 || rc=$?
		fi
		if ((rc != 0 && nm_hung == 0)); then
			log "level 1: nmcli $how failed (rc=$rc)"
		fi
	fi
	if ((nm_hung)); then
		log "restarting NetworkManager.service (nmcli did not respond)"
		nm_restart
	fi
}

level2() {
	power_save_off
	if ((nm_hung)); then
		log "level 2: restarting NetworkManager.service (nmcli did not respond)"
		nm_restart
		return 0
	fi
	if ! nm_active; then
		fallback_recover
		return 0
	fi
	budget_left "$LEVEL_BUDGET_SEC" || {
		skip_budget "level 2"
		return 0
	}
	local nm_rc=0
	log "level 2: cycling the Wi-Fi radio via nmcli"
	write_file "$RADIO_OFF" "level 2"
	radio_window=1
	nm_call "$WATCHDOG_NMCLI_TIMEOUT_SEC" radio wifi off >/dev/null 2>&1 || nm_rc=1
	((nm_hung)) || sleep 5
	if radio_on_essential; then
		rm -f "$RADIO_OFF"
	else
		nm_rc=1
	fi
	radio_window=0
	wc_waited=0 nm_dev_state=""
	if ((nm_rc == 0)); then
		nm_call "$WATCHDOG_NMCLI_TIMEOUT_SEC" device set "$WATCHDOG_IFACE" autoconnect yes >/dev/null 2>&1 || nm_rc=1
	fi
	if ((nm_rc == 0)); then
		wait_connected "$WATCHDOG_RECONNECT_WAIT_SEC" || true
	fi
	if ((nm_rc == 0)) && [[ $nm_dev_state == connected ]]; then
		log "$WATCHDOG_IFACE reconnected after ${wc_waited}s"
		return 0
	fi
	if ((nm_rc == 0 && nm_hung == 0 && from_level25 == 0)); then
		assoc_checked=0
		if ! wifi_associated && driver_reset_available; then
			log "level 2: $WATCHDOG_IFACE did not reconnect within ${wc_waited}s and is not associated with an access point; resetting the Wi-Fi driver now"
			level25
			return 0
		fi
	fi
	log "restarting NetworkManager.service (nmcli rc=$nm_rc, state=${nm_dev_state:-unknown}, waited ${wc_waited}s)"
	nm_restart
}

# driver_reset_available: true if level 2.5 would reset the driver now (enabled, a brcmfmac SDIO
# chip found, fewer than WATCHDOG_DRIVER_RESET_MAX resets this outage, enough run budget). Level 2
# escalates only then, so level 2.5 never falls back to level 2 from there.
driver_reset_available() {
	[[ $WATCHDOG_DRIVER_RESET == yes ]] || return 1
	(($(read_count "$RESETS_FILE") < WATCHDOG_DRIVER_RESET_MAX)) || return 1
	budget_left "$LEVEL_BUDGET_SEC" || return 1
	find_sdio && ((sdio_rescue == 0))
}

# level25 resets the brcmfmac driver of the SDIO Wi-Fi chip: unbind its SDIO functions (highest
# first), wait, bind them again (lowest first), then let NetworkManager reconnect.
from_level25=0
level25() {
	from_level25=1
	if ((nm_hung)); then
		log "level 2.5: restarting NetworkManager.service (nmcli did not respond)"
		nm_restart
		return 0
	fi
	if [[ $WATCHDOG_DRIVER_RESET == no ]]; then
		log "level 2.5: driver reset disabled (WATCHDOG_DRIVER_RESET=no); running level 2 instead"
		level2
		return 0
	fi
	local resets fn i wait_rc=0 had_soft_block=0 rk rkt rks unblocked=0
	for rk in "$SYSFS"/class/rfkill/rfkill*; do
		[[ -r $rk/type && -r $rk/soft ]] || continue
		rkt=$(<"$rk/type") rks=$(<"$rk/soft")
		[[ $rkt == wlan && $rks == 1 ]] && had_soft_block=1
	done
	resets=$(read_count "$RESETS_FILE")
	budget_left "$LEVEL_BUDGET_SEC" || {
		skip_budget "level 2.5"
		return 0
	}
	if ! find_sdio; then
		log "level 2.5: no brcmfmac SDIO Wi-Fi found; running level 2 instead"
		level2
		return 0
	fi
	if ((sdio_rescue == 0 && resets >= WATCHDOG_DRIVER_RESET_MAX)); then
		if [[ ! -e $RESETS_SEEN ]]; then
			log "level 2.5: the driver was reset $resets time(s) during this outage (WATCHDOG_DRIVER_RESET_MAX=$WATCHDOG_DRIVER_RESET_MAX); running level 2 instead until the network recovers"
			: >"$RESETS_SEEN"
		fi
		level2
		return 0
	fi
	if ((sdio_rescue == 0)); then
		write_file "$RESETS_FILE" "$((resets + 1))"
	fi
	write_file "$REBIND_PENDING" "$(printf '%s\n' "${sdio_fns[@]}")"
	rebind_window=1
	if ((sdio_rescue)); then
		log "level 2.5: binding unbound brcmfmac SDIO function(s) ${sdio_fns[*]}"
	else
		log "level 2.5: resetting the brcmfmac SDIO driver (${sdio_fns[*]}; reset $((resets + 1)) of $WATCHDOG_DRIVER_RESET_MAX this outage)"
		for ((i = ${#sdio_fns[@]} - 1; i >= 0; i--)); do
			fn=${sdio_fns[i]}
			[[ $fn =~ $SDIO_RE ]] || continue
			sdio_write unbind "$fn" || log "level 2.5: unbinding $fn from brcmfmac failed"
		done
		sleep "$WATCHDOG_REBIND_GAP_SEC"
	fi
	if rebind_essential; then
		rebind_window=0
		rm -f "$REBIND_PENDING"
	else
		# Leave the marker: the next run makes one more bind attempt before its check and then removes it.
		rebind_window=0
	fi
	i=0
	while [[ ! -e $SYSFS/class/net/$WATCHDOG_IFACE ]]; do
		if ((i >= WATCHDOG_IFACE_WAIT_SEC)); then
			wait_rc=1
			break
		fi
		sleep 1
		i=$((i + 1))
	done
	if ((wait_rc)); then
		log "level 2.5: $WATCHDOG_IFACE did not come back within ${WATCHDOG_IFACE_WAIT_SEC}s"
		return 0
	fi
	if ((had_soft_block == 0)); then
		for rk in "$SYSFS"/class/rfkill/rfkill*; do
			[[ -r $rk/type && -r $rk/soft ]] || continue
			rkt=$(<"$rk/type") rks=$(<"$rk/soft")
			if [[ $rkt == wlan && $rks == 1 ]]; then
				if ((dry_run)); then
					log "level 2.5: dry run: would unblock ${rk##*/} soft-block created by driver rebind"
				else
					log "level 2.5: ${rk##*/} came back soft-blocked after driver rebind; writing 0 to ${rk##*/}/soft"
					if rfkill_unblock_soft "$rk/soft"; then
						unblocked=1
					else
						log "level 2.5: failed to clear soft-block on ${rk##*/}"
					fi
				fi
			fi
		done
		if ((unblocked)) && nm_active; then
			radio_on_essential || true
		fi
	fi
	power_save_off
	nm_active || return 0
	nm_call "$WATCHDOG_NMCLI_TIMEOUT_SEC" device set "$WATCHDOG_IFACE" autoconnect yes >/dev/null 2>&1 || true
	wc_waited=0 nm_dev_state=""
	if ((nm_hung == 0)) && wait_connected "$WATCHDOG_RECONNECT_WAIT_SEC"; then
		log "$WATCHDOG_IFACE reconnected after ${wc_waited}s"
	else
		log "restarting NetworkManager.service (state=${nm_dev_state:-unknown}, waited ${wc_waited}s)"
		nm_restart
	fi
}

# fallback_recover covers systems without nmcli (not the Raspberry Pi OS Lite default).
fallback_recover() {
	if timeout 5 systemctl is-active --quiet NetworkManager.service 2>/dev/null; then
		log "restarting NetworkManager.service"
		nm_restart
	elif command -v wpa_cli >/dev/null 2>&1; then
		log "reconfiguring $WATCHDOG_IFACE via wpa_cli"
		timeout 10 wpa_cli -i "$WATCHDOG_IFACE" reconfigure >/dev/null 2>&1 || true
	elif [[ -d $SYSFS/class/net/$WATCHDOG_IFACE ]]; then
		log "bouncing $WATCHDOG_IFACE via ip link"
		ip link set "$WATCHDOG_IFACE" down 2>/dev/null || true
		sleep 3
		ip link set "$WATCHDOG_IFACE" up 2>/dev/null || true
	fi
}

# --- Check -------------------------------------------------------------------
target=$(resolve_target)
pass=""
if [[ -n $target ]]; then
	for attempt in 1 2 3; do
		if ping -n -c 1 -W 2 -- "$target" >/dev/null 2>&1; then
			pass="ping reply from $target (attempt $attempt)"
			break
		fi
	done
fi
if [[ -z $pass ]]; then
	read_status
	if ((st_api > 0)); then
		pass="Home Assistant connected ($st_api API session(s))"
	elif [[ -n $target ]]; then
		next_hop "$target"
		if neigh_reachable "$hop"; then
			if [[ $hop == "$target" ]]; then
				pass="$target answers ARP but not ping"
			else
				pass="next hop $hop answers ARP but $target does not answer ping"
			fi
		fi
	fi
fi

if [[ -n $pass ]]; then
	((failures == 0)) || log "connectivity restored after $failures failed check(s): $pass"
	rm -f "$FAIL_FILE" "$RESETS_FILE" "$RESETS_SEEN" "$RADIO_ON_ATTEMPTS"
	if [[ -e $REBOOT_LATCH ]]; then
		passes=$((passes + 1))
		if ((passes >= WATCHDOG_LATCH_CLEAR_PASSES)); then
			log "network stable for $passes checks in a row; watchdog reboots allowed again"
			rm -f "$REBOOT_LATCH" "$PASS_FILE" "$LATCH_SEEN"
		else
			write_file "$PASS_FILE" "$passes"
		fi
	else
		rm -f "$PASS_FILE"
	fi
	exit 0
fi

failures=$((failures + 1))
write_file "$FAIL_FILE" "$failures"
rm -f "$PASS_FILE"
log "connectivity check failed for ${target:-"<no default gateway>"} (consecutive failures: $failures)"

ensure_radio_on

# --- Level 3 -----------------------------------------------------------------
if ((acted == 0 && failures >= WATCHDOG_REBOOT_THRESHOLD)); then
	why=""
	if [[ $WATCHDOG_ALLOW_REBOOT != yes ]]; then
		why="reboots are disabled (WATCHDOG_ALLOW_REBOOT=$WATCHDOG_ALLOW_REBOOT)"
	elif [[ -e $REBOOT_LATCH ]]; then
		why="the watchdog already rebooted during this outage"
	else
		now
		if ((NOW < WATCHDOG_MIN_UPTIME_SEC)); then
			why="uptime ${NOW}s is below ${WATCHDOG_MIN_UPTIME_SEC}s"
		elif ! budget_left "$LEVEL_BUDGET_SEC"; then
			why="$((NOW - run_start))s of the ${WATCHDOG_RUN_BUDGET_SEC}s run budget are used up"
		elif link_up; then
			why="$WATCHDOG_IFACE is connected with an IPv4 address, so the fault is upstream"
		elif wifi_associated; then
			why="$WATCHDOG_IFACE is associated with $assoc_bssid (signal $assoc_signal dBm), so the radio works and the fault is upstream"
		else
			read_status
			why=$(reboot_inhibitor)
		fi
	fi
	if [[ -z $why ]]; then
		if ((dry_run)); then
			log "level 3: dry run: would reboot after $failures consecutive failed checks"
			exit 0
		fi
		log "level 3: rebooting after $failures consecutive failed checks"
		write_reboot_latch "$failures"
		timeout 30 systemctl reboot || true
		exit 0
	fi
	log "no reboot: $why"
fi

# --- Levels 1, 2 and 2.5 ---------------------------------------------------------
if ((acted == 0 && failures % WATCHDOG_BOUNCE_THRESHOLD == 0)); then
	k=$((failures / WATCHDOG_BOUNCE_THRESHOLD))
	case $((k % 3)) in
	1) level=1 ;;
	2) level=2 ;;
	*) level=2.5 ;;
	esac
	if ((dry_run)); then
		log "dry run: would run level $level"
	else
		case $level in
		1) level1 ;;
		2) level2 ;;
		*) level25 ;;
		esac
	fi
fi

exit 0
