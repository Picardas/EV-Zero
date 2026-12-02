#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Tests deploy/install.sh offline (--sd-root/--sd-boot) against a synthetic Raspberry Pi OS root
# and boot partition: the config.txt blocks for Bluetooth, the UART and the hardware watchdog, the
# hciuart drop-in, idempotency, --keep-bt, --uninstall, MAC address resolution for mDNS and the
# Wi-Fi watchdog target checks (SPEC §12.3). Run with: bash scripts/test-install.sh
#
# The installer must run as root. This script runs itself under fakeroot if installed, else as
# root (sudo -n), else in a user namespace (unshare -r), and skips if none of them works.
# Addresses are documentation placeholders (02:00:00:00:00:0x MACs, RFC 5737 IPv4).
set -euo pipefail

REPO=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
INSTALL=$REPO/deploy/install.sh

if [[ $EUID -ne 0 ]]; then
	if [[ -n ${EV_ZERO_TEST_REEXEC:-} ]]; then
		echo "test-install: still not root after re-exec" >&2
		exit 1
	fi
	export EV_ZERO_TEST_REEXEC=1
	if command -v fakeroot >/dev/null 2>&1; then
		exec fakeroot -- bash "$0" "$@"
	elif sudo -n true 2>/dev/null; then
		exec sudo -n EV_ZERO_TEST_REEXEC=1 bash "$0" "$@"
	elif unshare -r true 2>/dev/null; then
		exec unshare -r bash "$0" "$@"
	fi
	echo "test-install: SKIP (needs root: install fakeroot, allow sudo -n, or allow unprivileged user namespaces)"
	exit 0
fi

T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
F=$T/fx # the current fixture
ROOTFS=$F/root
BOOTFS=$F/boot
CFG=$BOOTFS/config.txt
FAKE_BIN=$T/ev-zero
failures=0

BT_MARK='# Added by EV-Zero: disable Bluetooth to reduce 2.4 GHz radio contention'
UART_MARK='# Added by EV-Zero: keep the PL011 UART off GPIO14/15 (disable-bt would turn it on)'
BT_BLOCK=$'\n'"$BT_MARK"$'\n[all]\ndtoverlay=disable-bt\n'
UART_BLOCK=$'\n'"$UART_MARK"$'\n[all]\nenable_uart=0\n'
WD_BLOCK=$'\n# Added by EV-Zero: enable the BCM2835 hardware watchdog\n[all]\ndtparam=watchdog=on\n'
BASE_CFG=$'# config.txt fixture\ncamera_auto_detect=1\n\n[pi4]\narm_boost=1\n\n[all]\ndtparam=spi=on\n'
HCIUART=$ROOTFS/etc/systemd/system/hciuart.service.d/10-ev-zero.conf
OPTIONS=$ROOTFS/usr/local/share/ev-zero/options
DROPIN=$ROOTFS/etc/systemd/system/ev-zero-wifi-watchdog.service.d/10-ev-zero.conf
IDENTITY=$ROOTFS/var/lib/ev-zero/identity

ok() { printf 'ok   %s\n' "$1"; }
fail() {
	printf 'FAIL %s\n' "$1" >&2
	failures=$((failures + 1))
}
# check NAME CMD...: run CMD, report NAME.
check() {
	local name=$1
	shift
	if "$@"; then ok "$name"; else fail "$name"; fi
}
same() { [[ $1 == "$2" ]] || { printf '  got:  %q\n  want: %q\n' "$1" "$2" >&2; return 1; }; }
cfg_is() { same "$(cat "$CFG"; echo x)" "$1"x; } # keeps trailing newlines in the comparison
has() { grep -qF -- "$2" "$1"; }
hasnt() { ! grep -qF -- "$2" "$1"; }
mode_is() { same "$(stat -c %a "$1")" "$2"; }

# A minimal 32-bit little-endian ARM ELF header: enough for install.sh's check, never runs.
printf '\177ELF\001\001\001\000\000\000\000\000\000\000\000\000\002\000\050\000' >"$FAKE_BIN"
chmod 0755 "$FAKE_BIN"

# new_fixture [CONFIG]: a fresh root and boot partition; config.txt is CONFIG (default BASE_CFG).
new_fixture() {
	rm -rf "$F"
	mkdir -p "$ROOTFS/etc" "$ROOTFS/usr/lib/systemd" "$ROOTFS/usr/lib/arm-linux-gnueabihf" "$ROOTFS/usr/sbin" "$BOOTFS"
	printf 'ID=raspbian\n' >"$ROOTFS/etc/os-release"
	: >"$ROOTFS/usr/lib/systemd/systemd"
	printf '#!/bin/sh\n' >"$ROOTFS/usr/sbin/avahi-daemon"
	chmod 0755 "$ROOTFS/usr/sbin/avahi-daemon"
	printf '%s' "${1-$BASE_CFG}" >"$CFG"
}

# run_install ARGS...: an offline install; output in $F/out and $F/err, exit code in $RC.
run_install() {
	RC=0
	bash "$INSTALL" --sd-root "$ROOTFS" --sd-boot "$BOOTFS" --from "$REPO/deploy" --bin "$FAKE_BIN" --quiet-key "$@" \
		>"$F/out" 2>"$F/err" || RC=$?
	if [[ $RC -ne 0 ]]; then
		sed 's/^/  | /' "$F/err" >&2
	fi
	return 0
}

# snapshot prints every path in the fixture with its type, mode, link target and content hash.
snapshot() {
	(cd "$F" && find root boot -printf '%p %y %m %l\n' | LC_ALL=C sort &&
		find root boot -type f -exec sha256sum {} + | LC_ALL=C sort -k2)
}

echo "== 1. fresh install"
new_fixture
run_install
check "install succeeds" same "$RC" 0
check "config.txt gets the Bluetooth and UART blocks" cfg_is "$BASE_CFG$BT_BLOCK$UART_BLOCK"
check "hciuart drop-in" same "$(cat "$HCIUART" 2>/dev/null)" $'[Unit]\nConditionPathExists=!/'
check "hciuart drop-in mode 0644" mode_is "$HCIUART" 644
check "first-boot unit" test -f "$ROOTFS/etc/systemd/system/ev-zero-firstboot.service"
check "first-boot flag" test -e "$ROOTFS/usr/local/share/ev-zero/firstboot-pending"
check "ev-zero.service enabled" test -L "$ROOTFS/etc/systemd/system/multi-user.target.wants/ev-zero.service"
check "first-boot unit enabled" test -L "$ROOTFS/etc/systemd/system/multi-user.target.wants/ev-zero-firstboot.service"
check "no identity file" test ! -e "$IDENTITY"
check "no mDNS file before first boot" test ! -e "$ROOTFS/etc/avahi/services/ev-zero.service"
check "unit waits for the devices, not the network" has "$ROOTFS/etc/systemd/system/ev-zero.service" "After=dev-spidev0.0.device dev-gpiochip0.device"
check "udev rules tag the devices for systemd" same "$(grep -c '^SUBSYSTEM==.*, TAG+="systemd"$' "$ROOTFS/etc/udev/rules.d/99-ev-zero-hw.rules")" 2
check "key is 0600" mode_is "$ROOTFS/etc/ev-zero/noise.key" 600
check "timesyncd dispatcher hook exists" test -f "$ROOTFS/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd"
check "timesyncd dispatcher hook mode 0755" mode_is "$ROOTFS/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd" 755
check "timesyncd dispatcher hook matches repo" cmp -s "$REPO/deploy/ev-zero-timesyncd-dispatcher.sh" "$ROOTFS/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd"
check "no warnings" same "$(cat "$F/err")" ""

if command -v systemd-analyze >/dev/null 2>&1; then
	# The binary and scripts are not installed on this machine, and warnings about this machine's own units
	# (under /usr/lib/systemd or /lib/systemd) are not ours; everything else must be clean.
	out=$(systemd-analyze verify "$ROOTFS/etc/systemd/system/ev-zero.service" "$ROOTFS/etc/systemd/system/ev-zero-firstboot.service" \
		"$ROOTFS/etc/systemd/system/ev-zero-reboot.path" "$ROOTFS/etc/systemd/system/ev-zero-reboot.service" 2>&1 |
		grep -v 'is not executable: No such file or directory' |
		grep -v -e '^/usr/lib/systemd/' -e '^/lib/systemd/' || true)
	check "systemd-analyze verify" same "$out" ""
else
	echo "skip systemd-analyze verify (not installed)"
fi

echo "== 2. re-run is idempotent"
before=$(snapshot)
run_install
check "re-run succeeds" same "$RC" 0
check "nothing changed" same "$(snapshot)" "$before"

echo "== 3. upgrade from the Bluetooth block alone"
new_fixture "$BASE_CFG$BT_BLOCK"
run_install
check "UART block appended" cfg_is "$BASE_CFG$BT_BLOCK$UART_BLOCK"
check "hciuart drop-in added" test -f "$HCIUART"

echo "== 4. --keep-bt undoes the Bluetooth changes"
new_fixture
run_install
run_install --keep-bt
check "--keep-bt succeeds" same "$RC" 0
check "config.txt back to the fixture" cfg_is "$BASE_CFG"
check "hciuart drop-in removed" test ! -e "$HCIUART"
check "hciuart drop-in directory removed" test ! -e "$(dirname "$HCIUART")"
check "KEEP_BT saved" has "$OPTIONS" "KEEP_BT=1"
run_install
check "--keep-bt is sticky" cfg_is "$BASE_CFG"

echo "== 5. user's enable_uart=1 before EV-Zero's block"
new_fixture "${BASE_CFG}enable_uart=1"$'\n'
run_install
check "no UART block" cfg_is "${BASE_CFG}enable_uart=1"$'\n'"$BT_BLOCK"
check "warns about enable_uart=1" has "$F/err" "sets enable_uart=1"
check "hciuart drop-in still added" test -f "$HCIUART"

echo "== 6. user's own disable-bt"
new_fixture "${BASE_CFG}dtoverlay=disable-bt"$'\n'
run_install
check "UART block added, no second disable-bt" cfg_is "${BASE_CFG}dtoverlay=disable-bt"$'\n'"$UART_BLOCK"
check "hciuart drop-in added" test -f "$HCIUART"
run_install --keep-bt
check "--keep-bt keeps the UART block" cfg_is "${BASE_CFG}dtoverlay=disable-bt"$'\n'"$UART_BLOCK"
check "--keep-bt keeps the hciuart drop-in" test -f "$HCIUART"
check "--keep-bt warns" has "$F/err" "disables Bluetooth with a line EV-Zero did not add"

echo "== 7. user adds enable_uart=1 after EV-Zero's block"
new_fixture
run_install
printf 'enable_uart=1\n' >>"$CFG"
run_install
check "UART block removed" cfg_is "$BASE_CFG$BT_BLOCK"$'enable_uart=1\n'
check "warns about enable_uart=1" has "$F/err" "sets enable_uart=1"
# A commented-out enable_uart does not count.
new_fixture "${BASE_CFG}#enable_uart=1"$'\n'
run_install
check "commented enable_uart ignored" cfg_is "${BASE_CFG}#enable_uart=1"$'\n'"$BT_BLOCK$UART_BLOCK"

echo "== 8. CRLF and unterminated config.txt"
crlf=${BASE_CFG//$'\n'/$'\r\n'}
new_fixture "$crlf"
run_install
check "CRLF: blocks appended once" cfg_is "$crlf$BT_BLOCK$UART_BLOCK"
sed -i 's/\r*$/\r/' "$CFG" # the user saves it with CRLF line endings
converted=$(cat "$CFG"; echo x)
run_install
check "CRLF blocks recognised" same "$(cat "$CFG"; echo x)" "$converted"
run_install --keep-bt
check "CRLF blocks removed" cfg_is "$crlf"
new_fixture "${BASE_CFG%$'\n'}"
run_install
check "unterminated last line kept apart" cfg_is "$BASE_CFG$BT_BLOCK$UART_BLOCK"
run_install --keep-bt
check "unterminated: blocks removed" cfg_is "$BASE_CFG"

echo "== 9. --hw-watchdog, --no-hw-watchdog, upgrades, modprobe.d and config sections"
new_fixture
run_install --hw-watchdog
check "Bookworm: watchdog dtparam block" cfg_is "$BASE_CFG$BT_BLOCK$UART_BLOCK$WD_BLOCK"
check "Bookworm: RuntimeWatchdogSec=1m" has "$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" "RuntimeWatchdogSec=1m"
check "Bookworm: RebootWatchdogSec=2m" has "$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" "RebootWatchdogSec=2m"
check "Bookworm: summary explains Trixie default" has "$F/out" "1m on Raspberry Pi OS Trixie"
check "Bookworm: summary explains Bookworm default" has "$F/out" "disarmed on Bookworm"
check "Bookworm: summary mentions dtparam=watchdog=on" has "$F/out" "remove dtparam=watchdog=on from config.txt"
before=$(snapshot)
run_install
check "Bookworm: --hw-watchdog is sticky and idempotent" same "$(snapshot)" "$before"

# Bookworm plain upgrade rewrites legacy 14s/15s drop-in to 1m/2m and keeps dtparam=watchdog=on.
printf '[Manager]\nRuntimeWatchdogSec=14s\nRebootWatchdogSec=15s\n' >"$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf"
run_install
check "Bookworm upgrade: 14s -> 1m" has "$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" "RuntimeWatchdogSec=1m"
check "Bookworm upgrade: 15s -> 2m" has "$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" "RebootWatchdogSec=2m"
check "Bookworm upgrade: keeps dtparam=watchdog=on" cfg_is "$BASE_CFG$BT_BLOCK$UART_BLOCK$WD_BLOCK"

# Trixie fixture: early-watchdog DTB, OS rfkill_default.conf, OS rpi-brcmfmac.conf, legacy 99- brcmfmac.
new_fixture
mkdir -p "$ROOTFS/etc/modprobe.d" "$ROOTFS/usr/lib/modprobe.d" "$ROOTFS/usr/lib/systemd/system.conf.d"
printf 'early-watchdog\n' >"$BOOTFS/bcm2708-rpi-zero-w.dtb"
printf '[Manager]\nRuntimeWatchdogSec=1m\nRebootWatchdogSec=2m\n' >"$ROOTFS/usr/lib/systemd/system.conf.d/40-rpi-enable-watchdog.conf"
printf 'options rfkill default_state=0\n' >"$ROOTFS/etc/modprobe.d/rfkill_default.conf"
printf 'options brcmfmac roamoff=1 feature_disable=0x282000\n' >"$ROOTFS/usr/lib/modprobe.d/rpi-brcmfmac.conf"
printf 'console=tty1 cfg80211.ieee80211_regdom=GB\n' >"$BOOTFS/cmdline.txt"
printf 'options brcmfmac roamoff=1\n' >"$ROOTFS/etc/modprobe.d/99-ev-zero-brcmfmac.conf"

run_install --hw-watchdog
check "Trixie: --hw-watchdog does not add dtparam=watchdog=on" cfg_is "$BASE_CFG$BT_BLOCK$UART_BLOCK"
check "Trixie: RuntimeWatchdogSec=1m" has "$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" "RuntimeWatchdogSec=1m"
check "Trixie: RebootWatchdogSec=2m" has "$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" "RebootWatchdogSec=2m"
check "Trixie: summary omits dtparam=watchdog=on" hasnt "$F/out" "remove dtparam=watchdog=on from config.txt"
check "Trixie: zz-ev-zero-brcmfmac.conf written" has "$ROOTFS/etc/modprobe.d/zz-ev-zero-brcmfmac.conf" "options brcmfmac roamoff=1"
check "Trixie: legacy 99-ev-zero-brcmfmac.conf removed" test ! -e "$ROOTFS/etc/modprobe.d/99-ev-zero-brcmfmac.conf"
check "Trixie: zz-ev-zero-rfkill.conf written" has "$ROOTFS/etc/modprobe.d/zz-ev-zero-rfkill.conf" "options rfkill default_state=1"
check "Trixie: logs disabled brcmfmac firmware roaming" has "$F/out" "disabled brcmfmac firmware roaming"
check "Trixie: logs enabled rfkill default_state=1" has "$F/out" "enabled rfkill default_state=1"
check "Trixie: logs enabled the hardware watchdog" has "$F/out" "enabled the hardware watchdog"
check "Trixie: summary prints hardware watchdog note" has "$F/out" "The hardware watchdog stays armed (1m/2m)"
run_install
check "Trixie idempotent: does not re-log hardware watchdog" hasnt "$F/out" "enabled the hardware watchdog"
check "Trixie idempotent: does not re-log rfkill default_state=1" hasnt "$F/out" "enabled rfkill default_state=1"

# Plain upgrade on Trixie over legacy 14s/15s + dtparam=watchdog=on rewrites to 1m/2m and removes dtparam.
printf '%s' "$BASE_CFG$BT_BLOCK$UART_BLOCK$WD_BLOCK" >"$CFG"
printf '[Manager]\nRuntimeWatchdogSec=14s\nRebootWatchdogSec=15s\n' >"$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf"
run_install
check "Trixie upgrade: removes EV-Zero dtparam=watchdog=on" cfg_is "$BASE_CFG$BT_BLOCK$UART_BLOCK"
check "Trixie upgrade: 14s -> 1m" has "$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" "RuntimeWatchdogSec=1m"
check "Trixie upgrade: logs enabled the hardware watchdog" has "$F/out" "enabled the hardware watchdog"

# --no-hw-watchdog writes 0, removes dtparam=watchdog=on, and plain upgrade preserves off state.
printf '%s' "$BASE_CFG$BT_BLOCK$UART_BLOCK$WD_BLOCK" >"$CFG"
run_install --no-hw-watchdog
check "--no-hw-watchdog succeeds" same "$RC" 0
check "--no-hw-watchdog writes RuntimeWatchdogSec=0" has "$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" "RuntimeWatchdogSec=0"
check "--no-hw-watchdog writes RebootWatchdogSec=0" has "$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" "RebootWatchdogSec=0"
check "--no-hw-watchdog removes dtparam=watchdog=on" cfg_is "$BASE_CFG$BT_BLOCK$UART_BLOCK"
check "--no-hw-watchdog logs disabled the systemd hardware watchdog" has "$F/out" "disabled the systemd hardware watchdog"
check "--no-hw-watchdog prints disabled watchdog summary" has "$F/out" "The systemd hardware watchdog is explicitly disabled"
run_install
check "plain upgrade keeps disabled watchdog" has "$ROOTFS/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" "RuntimeWatchdogSec=0"

# --keep-wifi-roaming on Trixie overrides rpi-brcmfmac.conf with roamoff=0; without rpi-brcmfmac.conf it removes it.
run_install --keep-wifi-roaming
check "Trixie --keep-wifi-roaming writes roamoff=0" has "$ROOTFS/etc/modprobe.d/zz-ev-zero-brcmfmac.conf" "options brcmfmac roamoff=0"
rm -f "$ROOTFS/usr/lib/modprobe.d/rpi-brcmfmac.conf"
run_install
check "Bookworm --keep-wifi-roaming removes zz-ev-zero-brcmfmac.conf" test ! -e "$ROOTFS/etc/modprobe.d/zz-ev-zero-brcmfmac.conf"

# Conflicting or invalid watchdog flags fail.
run_install --hw-watchdog --no-hw-watchdog 2>/dev/null
check "--hw-watchdog + --no-hw-watchdog rejected" test "$RC" -ne 0
RC=0
bash "$INSTALL" --uninstall --no-hw-watchdog --sd-root "$ROOTFS" >"$F/out" 2>"$F/err" || RC=$?
check "--uninstall + --no-hw-watchdog rejected" test "$RC" -ne 0

# Without regdom in cmdline.txt, zz-ev-zero-rfkill.conf is not left installed.
printf 'console=tty1\n' >"$BOOTFS/cmdline.txt"
run_install --no-wifi-roaming --hw-watchdog
check "no regdom skips zz-ev-zero-rfkill.conf" test ! -e "$ROOTFS/etc/modprobe.d/zz-ev-zero-rfkill.conf"

echo "== 9b. config.txt board sections"
new_fixture $'[cm5]\ndtoverlay=disable-bt\ndtparam=spi=on\nenable_uart=1\ndtparam=watchdog=on\n\n[all]\n'
run_install --hw-watchdog
check "section-aware: [cm5] does not suppress [all] blocks" has "$CFG" "dtparam=spi=on"
check "section-aware: dtoverlay=disable-bt added under [all]" has "$CFG" "dtoverlay=disable-bt"
check "section-aware: enable_uart=0 added under [all]" has "$CFG" "enable_uart=0"
check "section-aware: dtparam=watchdog=on added under [all]" has "$CFG" "dtparam=watchdog=on"
check "section-aware: [cm5] enable_uart=1 causes no warning" same "$(cat "$F/err")" ""

echo "== 10. --uninstall"
printf 'options rfkill default_state=1\n' >"$ROOTFS/etc/modprobe.d/zz-ev-zero-rfkill.conf"
printf 'options brcmfmac roamoff=1\n' >"$ROOTFS/etc/modprobe.d/99-ev-zero-brcmfmac.conf"
cfg_before=$(cat "$CFG"; echo x)
RC=0
bash "$INSTALL" --uninstall --sd-root "$ROOTFS" >"$F/out" 2>"$F/err" || RC=$?
check "uninstall succeeds" same "$RC" 0
check "config.txt untouched" same "$(cat "$CFG"; echo x)" "$cfg_before"
check "hciuart drop-in kept" test -f "$HCIUART"
check "message names the kept settings" has "$F/out" "enable_uart=0"
for p in usr/local/bin/ev-zero etc/systemd/system/ev-zero.service etc/systemd/system/ev-zero-firstboot.service \
	etc/systemd/system/ev-zero-wifi-watchdog.timer etc/systemd/system.conf.d/99-ev-zero-watchdog.conf \
	etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd \
	etc/modprobe.d/zz-ev-zero-brcmfmac.conf etc/modprobe.d/99-ev-zero-brcmfmac.conf etc/modprobe.d/zz-ev-zero-rfkill.conf \
	etc/systemd/system/multi-user.target.wants/ev-zero.service usr/local/share/ev-zero; do
	check "removed /$p" test ! -e "$ROOTFS/$p"
done
check "key kept" test -f "$ROOTFS/etc/ev-zero/noise.key"

echo "== 11. MAC address resolution"
new_fixture
run_install
check "offline install needs no MAC" same "$RC" 0
check "no mDNS file, no warning" same "$(cat "$F/err")" ""
# The functions are tested in-process with stubs: install.sh minus its last line (main "$@").
sed '/^main "\$@"$/d' "$INSTALL" >"$T/lib.sh"
SYS=$F/sys
cat >"$T/mac.sh" <<'EOF'
source "$1"
ROOT=$2
SYS_CLASS_NET=$3
IP_OUT=${4:-}
ip() { [[ -n $IP_OUT ]] && printf '%s\n' "$IP_OUT"; }
read_mac
EOF
# mac [IP_OUTPUT]: what read_mac prints (or "none").
mac() { bash "$T/mac.sh" "$T/lib.sh" "$ROOTFS" "$SYS" "${1:-}" 2>/dev/null || echo none; }
iface() { mkdir -p "$SYS/$1" && printf '%s\n' "$2" >"$SYS/$1/address" && if [[ -n ${3:-} ]]; then printf '%s\n' "$3" >"$SYS/$1/addr_assign_type"; fi; }
mkdir -p "$(dirname "$IDENTITY")"
check "none" same "$(mac)" none
iface eth0 02:00:00:00:00:05 0
check "eth0 last" same "$(mac)" 020000000005
iface wlan0 02:00:00:00:00:03 3
check "current wlan0 over eth0" same "$(mac)" 020000000003
printf 'version=1\r\nwlan_mac=02:00:00:00:00:04\r\n' >"$IDENTITY"
check "saved identity over current wlan0" same "$(mac)" 020000000004
printf '0\n' >"$SYS/wlan0/addr_assign_type"
check "permanent wlan0 (addr_assign_type 0) over saved" same "$(mac)" 020000000003
printf '3\n' >"$SYS/wlan0/addr_assign_type"
check "ip permaddr over all" same "$(mac '3: wlan0: <UP> mtu 1500 qdisc pfifo_fast state UP mode DORMANT link/ether 02:00:00:00:00:03 permaddr 02:00:00:00:00:06')" 020000000006
printf 'version=1\nwlan_mac=00:00:00:00:00:00\n' >"$IDENTITY"
check "all-zero saved MAC ignored" same "$(mac)" 020000000003
rm -f "$IDENTITY" "$SYS/wlan0/addr_assign_type"
check "missing addr_assign_type is not permanent" same "$(mac '3: wlan0: <UP> link/ether 02:00:00:00:00:03')" 020000000003
printf '00:00:00:00:00:00\n' >"$SYS/wlan0/address"
check "all-zero wlan0 skipped" same "$(mac)" 020000000005

# First boot with no MAC: mDNS skipped with a warning, the flag kept for the next boot.
rm -rf "$SYS"
cat >"$T/firstboot.sh" <<'EOF'
source "$1"
ROOT=$2
SYS_CLASS_NET=$3
systemd-sysusers() { :; }
udevadm() { :; }
systemctl() { :; }
sleep() { :; }
ip() { :; }
do_firstboot
EOF
firstboot() { RC=0; bash "$T/firstboot.sh" "$T/lib.sh" "$ROOTFS" "$SYS" >"$F/out" 2>"$F/err" || RC=$?; }
AVAHI_FILE=$ROOTFS/etc/avahi/services/ev-zero.service
firstboot
check "first boot without a MAC succeeds" same "$RC" 0
check "no mDNS file written" test ! -e "$AVAHI_FILE"
check "warns" has "$F/err" "no MAC address on wlan0 or eth0 yet"
check "flag kept for the next boot" test -e "$ROOTFS/usr/local/share/ev-zero/firstboot-pending"
printf 'version=1\nwlan_mac=02:00:00:00:00:04\n' >"$IDENTITY"
firstboot
check "first boot with a saved MAC" has "$AVAHI_FILE" "<txt-record>mac=020000000004</txt-record>"
check "flag removed" test ! -e "$ROOTFS/usr/local/share/ev-zero/firstboot-pending"
cat >"$T/avahi.sh" <<'EOF'
source "$1"
ROOT=$2
render_avahi "" 1.0
EOF
rm -f "$AVAHI_FILE"
avahi_skipped() { bash "$T/avahi.sh" "$T/lib.sh" "$ROOTFS" 2>/dev/null && [[ ! -e $AVAHI_FILE ]]; }
check "render_avahi without a MAC writes nothing" avahi_skipped

echo "== 12. --wifi-watchdog-target"
rejected() { [[ $RC -ne 0 ]] && has "$F/err" "is not a usable IPv4 address"; }
target_is() { [[ $RC -eq 0 ]] && grep -qx "Environment=WATCHDOG_TARGET=$1" "$DROPIN"; }
no_target() { grep -qx "WIFI_WATCHDOG_TARGET=" "$OPTIONS" && ! grep -q WATCHDOG_TARGET "$DROPIN"; }
ok_and_warned() { [[ $RC -eq 0 ]] && has "$F/err" "$1"; }
new_fixture
for bad in router.example host 2001:db8::1 192.0.2.010 192.0.2.1.5 192.0.2 127.0.0.1 0.1.2.3 224.0.0.1 255.255.255.255 \
	256.0.0.1 ' 192.0.2.1' -192.0.2.1; do
	run_install --wifi-watchdog-target "$bad" 2>/dev/null
	check "rejects '$bad'" rejected
done
check "nothing installed by the rejected runs" test ! -e "$ROOTFS/usr/local/bin/ev-zero"
for good in 192.0.2.1 198.51.100.254 203.0.113.9; do
	run_install --wifi-watchdog-target "$good"
	check "accepts $good" target_is "$good"
done
check "target saved" has "$OPTIONS" "WIFI_WATCHDOG_TARGET=203.0.113.9"
run_install
check "target is sticky" has "$DROPIN" "Environment=WATCHDOG_TARGET=203.0.113.9"
run_install --wifi-watchdog-target auto
check "auto succeeds" same "$RC" 0
check "auto clears the target" no_target
# An earlier version saved host names: an upgrade warns, clears it and carries on.
sed -i 's/^WIFI_WATCHDOG_TARGET=.*/WIFI_WATCHDOG_TARGET=router.example/' "$OPTIONS"
run_install
check "upgrade with a saved host name succeeds" same "$RC" 0
check "upgrade warns" has "$F/err" "ignoring the saved Wi-Fi watchdog target 'router.example'"
check "saved host name cleared" no_target
run_install
check "no warning once cleared" same "$(cat "$F/err")" ""
# The same from the pre-options 10-target.conf drop-in.
LEGACY=$ROOTFS/etc/systemd/system/ev-zero-wifi-watchdog.service.d/10-target.conf
rm -f "$OPTIONS"
printf '[Service]\nEnvironment=WATCHDOG_TARGET=router.example\n' >"$LEGACY"
run_install
check "legacy host name: succeeds and warns" ok_and_warned "ignoring the saved Wi-Fi watchdog target 'router.example'"
check "legacy drop-in removed" test ! -e "$LEGACY"
check "legacy host name cleared" no_target
rm -f "$OPTIONS"
printf '[Service]\nEnvironment=WATCHDOG_TARGET=198.51.100.7\n' >"$LEGACY"
run_install
check "legacy IPv4 target kept" has "$OPTIONS" "WIFI_WATCHDOG_TARGET=198.51.100.7"

echo "== 13. NM dispatcher alias warning"
new_fixture
printf '#!/bin/sh\n' >"$ROOTFS/usr/sbin/NetworkManager"
chmod 0755 "$ROOTFS/usr/sbin/NetworkManager"
run_install
check "NM without dispatcher alias succeeds" same "$RC" 0
check "NM without dispatcher alias warns" has "$F/err" "NetworkManager-dispatcher.service is not enabled"
mkdir -p "$ROOTFS/etc/systemd/system" "$ROOTFS/usr/lib/systemd/system"
printf '[Unit]\n' >"$ROOTFS/usr/lib/systemd/system/NetworkManager-dispatcher.service"
ln -s /usr/lib/systemd/system/NetworkManager-dispatcher.service \
	"$ROOTFS/etc/systemd/system/dbus-org.freedesktop.nm-dispatcher.service"
run_install
check "NM with dispatcher alias succeeds" same "$RC" 0
check "NM with dispatcher alias has no warning" same "$(cat "$F/err")" ""

echo "== 14. serial console in cmdline.txt"
CMDLINE=$BOOTFS/cmdline.txt
SAVED_CMDLINE=$ROOTFS/usr/local/share/ev-zero/cmdline-serial-console
ORIG_CMDLINE='console=serial0,115200 console=tty1 root=PARTUUID=0000abcd-02 rootfstype=ext4 fsck.repair=yes rootwait resize cfg80211.ieee80211_regdom=GB rfkill.default_state=1'
STRIPPED_CMDLINE='console=tty1 root=PARTUUID=0000abcd-02 rootfstype=ext4 fsck.repair=yes rootwait resize cfg80211.ieee80211_regdom=GB rfkill.default_state=1'
cmdline_is() { same "$(cat "$CMDLINE"; echo x)" "$1"x; }

# 14.1 Fresh install strips console=serial0,115200, keeps remaining order, saves mode 0644.
new_fixture
printf '%s\n' "$ORIG_CMDLINE" >"$CMDLINE"
run_install
check "cmdline: fresh install succeeds" same "$RC" 0
check "cmdline: serial0 stripped in exact order" cmdline_is "$STRIPPED_CMDLINE"$'\n'
check "cmdline: saved file exists" test -f "$SAVED_CMDLINE"
check "cmdline: saved file mode 0644" mode_is "$SAVED_CMDLINE" 644
check "cmdline: saved file holds serial0" same "$(cat "$SAVED_CMDLINE")" "console=serial0,115200"
check "cmdline: no warnings" same "$(cat "$F/err")" ""

# 14.2 Re-run is idempotent.
before=$(snapshot)
run_install
check "cmdline: re-run succeeds" same "$RC" 0
check "cmdline: re-run is idempotent" same "$(snapshot)" "$before"

# 14.3 --keep-bt restores byte-identical original cmdline.txt and removes saved file.
run_install --keep-bt
check "cmdline: --keep-bt succeeds" same "$RC" 0
check "cmdline: --keep-bt restores original ahead of tty1" cmdline_is "$ORIG_CMDLINE"$'\n'
check "cmdline: --keep-bt removes saved file" test ! -e "$SAVED_CMDLINE"

# 14.4 --disable-bt strips it again.
run_install --disable-bt
check "cmdline: --disable-bt succeeds" same "$RC" 0
check "cmdline: --disable-bt strips serial0 again" cmdline_is "$STRIPPED_CMDLINE"$'\n'
check "cmdline: --disable-bt re-creates saved file" same "$(cat "$SAVED_CMDLINE")" "console=serial0,115200"

# 14.5 Two serial tokens stripped, saved, and restored in exact order ahead of console=tty1.
TWO_ORIG="console=serial0,115200 console=ttyS0,115200 $STRIPPED_CMDLINE"
new_fixture
printf '%s\n' "$TWO_ORIG" >"$CMDLINE"
run_install
check "cmdline two serial: stripped" cmdline_is "$STRIPPED_CMDLINE"$'\n'
check "cmdline two serial: both saved" same "$(cat "$SAVED_CMDLINE")" "console=serial0,115200 console=ttyS0,115200"
run_install --keep-bt
check "cmdline two serial: restored in order ahead of tty1" cmdline_is "$TWO_ORIG"$'\n'
check "cmdline two serial: saved file removed" test ! -e "$SAVED_CMDLINE"

# 14.6 User enable_uart=1 leaves cmdline.txt untouched; adding it later restores saved serial console.
new_fixture "${BASE_CFG}enable_uart=1"$'\n'
printf '%s\n' "$ORIG_CMDLINE" >"$CMDLINE"
run_install
check "cmdline with enable_uart=1: untouched" cmdline_is "$ORIG_CMDLINE"$'\n'
check "cmdline with enable_uart=1: no saved file" test ! -e "$SAVED_CMDLINE"
check "cmdline with enable_uart=1: warns" has "$F/err" "sets enable_uart=1"
new_fixture
printf '%s\n' "$ORIG_CMDLINE" >"$CMDLINE"
run_install
printf 'enable_uart=1\n' >>"$CFG"
run_install
check "cmdline after adding enable_uart=1: restored" cmdline_is "$ORIG_CMDLINE"$'\n'
check "cmdline after adding enable_uart=1: saved file removed" test ! -e "$SAVED_CMDLINE"

# 14.7 Two-line cmdline.txt is untouched and emits a warning.
new_fixture
printf '%s\nextra=1\n' "$ORIG_CMDLINE" >"$CMDLINE"
run_install
check "cmdline two lines: untouched" cmdline_is "$ORIG_CMDLINE"$'\nextra=1\n'
check "cmdline two lines: warns" has "$F/err" "has 2 lines, not 1"

# 14.8 No trailing newline and CRLF input produce clean LF single line.
new_fixture
printf '%s' "$ORIG_CMDLINE" >"$CMDLINE"
run_install
check "cmdline no trailing LF: stripped cleanly with LF" cmdline_is "$STRIPPED_CMDLINE"$'\n'
new_fixture
printf '%s\r\n' "$ORIG_CMDLINE" >"$CMDLINE"
run_install
check "cmdline CRLF: stripped cleanly with LF" cmdline_is "$STRIPPED_CMDLINE"$'\n'

# 14.9 console=tty1 only: untouched and no saved file created.
new_fixture
printf '%s\n' "$STRIPPED_CMDLINE" >"$CMDLINE"
run_install
check "cmdline tty1 only: untouched" cmdline_is "$STRIPPED_CMDLINE"$'\n'
check "cmdline tty1 only: no saved file" test ! -e "$SAVED_CMDLINE"

# 14.10 User manually re-adds console=serial0,115200 then runs --keep-bt: no duplicate, saved file removed.
new_fixture
printf '%s\n' "$ORIG_CMDLINE" >"$CMDLINE"
run_install
printf '%s\n' "$ORIG_CMDLINE" >"$CMDLINE"
run_install --keep-bt
check "cmdline manual re-add: no duplicate serial0" cmdline_is "$ORIG_CMDLINE"$'\n'
check "cmdline manual re-add: saved file removed" test ! -e "$SAVED_CMDLINE"

# 14.11 --uninstall after stripping leaves cmdline.txt unchanged, removes saved file, prints restore hint.
new_fixture
printf '%s\n' "$ORIG_CMDLINE" >"$CMDLINE"
run_install
RC=0
bash "$INSTALL" --uninstall --sd-root "$ROOTFS" >"$F/out" 2>"$F/err" || RC=$?
check "cmdline uninstall: succeeds" same "$RC" 0
check "cmdline uninstall: cmdline.txt unchanged" cmdline_is "$STRIPPED_CMDLINE"$'\n'
check "cmdline uninstall: saved file removed with share dir" test ! -e "$SAVED_CMDLINE"
check "cmdline uninstall: output names stripped token" has "$F/out" "console=serial0,115200"
check "cmdline uninstall: output mentions adding back at start" has "$F/out" "at the start of the single line"

# 14.12 Missing cmdline.txt produces no warnings.
new_fixture
run_install
check "missing cmdline.txt: succeeds" same "$RC" 0
check "missing cmdline.txt: no warnings" same "$(cat "$F/err")" ""

echo
if [[ $failures -ne 0 ]]; then
	echo "test-install: $failures FAILED" >&2
	exit 1
fi
echo "test-install: all passed"
