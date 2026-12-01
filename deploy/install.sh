#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# EV-Zero installer for a freshly flashed Raspberry Pi OS Lite (32-bit) card in the charger's
# Pi Zero W (SPEC §12.3). Run it as root. See docs/install.md.
#
#   install.sh --live [OPTIONS]                       on the Pi (make deploy HOST=user@charger)
#   install.sh --sd-root DIR --sd-boot DIR [OPTIONS]  offline, onto a mounted SD card
#   install.sh --rollback                             swap back to the previous binary
#   install.sh --uninstall [--purge]                  remove EV-Zero (--purge: key and state too)
#
# It is idempotent: running it again with the same options changes nothing.

set -euo pipefail

usage() {
	cat <<'EOF'
Usage:
  install.sh --live [OPTIONS]
  install.sh --sd-root ROOTFS --sd-boot BOOTFS [OPTIONS]
  install.sh --rollback [--sd-root ROOTFS]
  install.sh --uninstall [--purge] [--sd-root ROOTFS]

Install options:
  --from DIR                     Directory with the deploy files (and optionally the ev-zero
                                 binary; default: this script's directory, with binary fallback
                                 at ../build/pi/ev-zero)
  --bin FILE                     Explicit path to the 32-bit ARM ev-zero binary
  --rotate-key                   Replace an existing /etc/ev-zero/noise.key with a new key
  --quiet-key                    Do not print a newly generated Noise key to stdout
  --hw-watchdog                  Arm the BCM2835 hardware watchdog (RuntimeWatchdogSec=1m,
                                 RebootWatchdogSec=2m; adds dtparam=watchdog=on only on
                                 kernels/DTBs without early-watchdog)
  --no-hw-watchdog               Explicitly disable the systemd hardware watchdog
                                 (RuntimeWatchdogSec=0, RebootWatchdogSec=0) and remove
                                 EV-Zero's dtparam=watchdog=on block
  --ntp SERVER                   Use SERVER for time sync (for chargers without internet access)
  --persistent-logs              Keep the journal across reboots (capped at 32 MB)
  --keep-wifi-powersave          Leave Wi-Fi power saving as the OS configures it
  --wifi-powersave-off           Disable Wi-Fi power saving (overrides --keep-wifi-powersave)
  --keep-wifi-roaming            Do not disable brcmfmac firmware roaming
  --no-wifi-roaming              Disable brcmfmac firmware roaming (overrides --keep-wifi-roaming)
  --keep-bt                      Do not add dtoverlay=disable-bt to config.txt
  --disable-bt                   Add dtoverlay=disable-bt to config.txt (overrides --keep-bt)
  --no-wifi-watchdog             Do not install or enable the local-gateway Wi-Fi watchdog
  --wifi-watchdog                Install and enable the Wi-Fi watchdog (overrides --no-wifi-watchdog)
  --wifi-watchdog-target IPV4    Ping IPV4 instead of auto-discovering the IPv4 default gateway
                                 (pass 'auto' to return to dynamic gateway auto-discovery)
  --no-wifi-watchdog-reboot      Never let the Wi-Fi watchdog reboot the Pi (it still recovers Wi-Fi)
  --wifi-watchdog-reboot         Allow its guarded last-resort reboot again (the default)

Wi-Fi and watchdog choices are saved in /usr/local/share/ev-zero/options and preserved across
plain upgrades; use the counter-flags above to change them later. Other configuration flags
(--hw-watchdog, --no-hw-watchdog, --ntp, --persistent-logs) also stay in place on later runs
without repeating them; --uninstall removes them.
EOF
}

# Installed paths, relative to the target root ($ROOT is empty for --live).
readonly BIN=/usr/local/bin/ev-zero
readonly UNIT_DIR=/etc/systemd/system
readonly UNIT=$UNIT_DIR/ev-zero.service
readonly FIRSTBOOT_UNIT=$UNIT_DIR/ev-zero-firstboot.service
readonly REBOOT_PATH_UNIT=$UNIT_DIR/ev-zero-reboot.path
readonly REBOOT_UNIT=$UNIT_DIR/ev-zero-reboot.service
readonly REBOOT_REQUEST=/run/ev-zero/reboot-request
readonly WANTS=$UNIT_DIR/multi-user.target.wants
readonly TIMERS_WANTS=$UNIT_DIR/timers.target.wants
readonly WIFI_WATCHDOG_UNIT=$UNIT_DIR/ev-zero-wifi-watchdog.service
readonly WIFI_WATCHDOG_TIMER=$UNIT_DIR/ev-zero-wifi-watchdog.timer
readonly WIFI_WATCHDOG_DROPIN_DIR=$UNIT_DIR/ev-zero-wifi-watchdog.service.d
readonly WIFI_WATCHDOG_DROPIN=$WIFI_WATCHDOG_DROPIN_DIR/10-ev-zero.conf
readonly WIFI_WATCHDOG_LEGACY_DROPIN=$WIFI_WATCHDOG_DROPIN_DIR/10-target.conf
readonly SYSUSERS=/etc/sysusers.d/ev-zero.conf
readonly UDEV_RULES=/etc/udev/rules.d/99-ev-zero-hw.rules
readonly AVAHI=/etc/avahi/services/ev-zero.service
readonly SHARE=/usr/local/share/ev-zero
readonly OPTIONS_FILE=$SHARE/options
readonly WIFI_WATCHDOG_SCRIPT=$SHARE/ev-zero-wifi-watchdog.sh
readonly AVAHI_TEMPLATE=$SHARE/avahi-ev-zero.service.in
readonly FIRSTBOOT_FLAG=$SHARE/firstboot-pending
readonly CMDLINE_SAVED=$SHARE/cmdline-serial-console
readonly SERIAL_CONSOLE_RE='^console=(serial|ttyAMA|ttyS)[0-9]+(,.*)?$'
readonly KEY_DIR=/etc/ev-zero
readonly KEY=$KEY_DIR/noise.key
readonly STATE_DIR=/var/lib/ev-zero
readonly IDENTITY=$STATE_DIR/identity
readonly WIFI_WATCHDOG_STATE_DIR=/var/lib/ev-zero-wifi-watchdog
readonly NM_CONF=/etc/NetworkManager/conf.d/99-ev-zero-wifi.conf
readonly NM_TIMESYNC_HOOK=/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd
readonly BRCMFMAC_CONF=/etc/modprobe.d/zz-ev-zero-brcmfmac.conf
readonly BRCMFMAC_LEGACY_CONF=/etc/modprobe.d/99-ev-zero-brcmfmac.conf
readonly RFKILL_CONF=/etc/modprobe.d/zz-ev-zero-rfkill.conf
readonly RPI_BRCMFMAC_CONF=/usr/lib/modprobe.d/rpi-brcmfmac.conf
readonly RPI_WATCHDOG_CONF=/usr/lib/systemd/system.conf.d/40-rpi-enable-watchdog.conf
readonly HCIUART_DROPIN_DIR=$UNIT_DIR/hciuart.service.d
readonly HCIUART_DROPIN=$HCIUART_DROPIN_DIR/10-ev-zero.conf
readonly WATCHDOG_CONF=/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf
readonly NTP_CONF=/etc/systemd/timesyncd.conf.d/99-ev-zero.conf
readonly LOGS_CONF=/etc/systemd/journald.conf.d/90-ev-zero-logs.conf
readonly SPIDEV=/dev/spidev0.0
# Where read_mac looks for network interfaces (the running system's, also for --firstboot).
SYS_CLASS_NET=/sys/class/net

SCRIPT_PATH=$(readlink -f "${BASH_SOURCE[0]}")
SCRIPT_DIR=$(dirname "$SCRIPT_PATH")
readonly SCRIPT_PATH SCRIPT_DIR

MODE=""
ROOT=""
BOOT=""
FROM=""
BIN_FILE=""
PURGE=0
ROTATE_KEY=0
QUIET_KEY=0
CLI_HW_WATCHDOG=""
NTP_SERVER=""
PERSISTENT_LOGS=0
KEEP_WIFI_POWERSAVE=0
KEEP_WIFI_ROAMING=0
KEEP_BT=0
NO_WIFI_WATCHDOG=0
WIFI_WATCHDOG_TARGET=""
WIFI_WATCHDOG_REBOOT=yes

# The blocks EV-Zero appends to config.txt. --keep-bt removes Bluetooth/UART again.
readonly BT_MARK='# Added by EV-Zero: disable Bluetooth to reduce 2.4 GHz radio contention'
readonly UART_MARK='# Added by EV-Zero: keep the PL011 UART off GPIO14/15 (disable-bt would turn it on)'
readonly WATCHDOG_MARK='# Added by EV-Zero: enable the BCM2835 hardware watchdog'
# An active dtoverlay=disable-bt line, whoever wrote it.
readonly BT_RE='^[[:space:]]*dtoverlay=(pi3-)?disable-bt([[:space:],#]|$)'

# Explicit CLI choices for sticky options (applied over saved options in do_install).
CLI_WIFI_POWERSAVE=""
CLI_WIFI_ROAMING=""
CLI_BT=""
CLI_WIFI_WATCHDOG=""
CLI_WIFI_WATCHDOG_TARGET_SET=0
CLI_WIFI_WATCHDOG_TARGET=""
CLI_WIFI_WATCHDOG_REBOOT=""

# Set while installing.
SRC_BIN=""
VERSION="unknown"
NEW_KEY=""
SPI_CHANGED=0
BT_CHANGED=0
BT_REMOVED=0
UART_CHANGED=0
UART_REMOVED=0
CMDLINE_CHANGED=0
CMDLINE_RESTORED=0
WATCHDOG_DT_CHANGED=0
WATCHDOG_DT_REMOVED=0
REBOOT_REQUIRED=0
CHANGED=0 # set by put_file / remove_file
CHANGED_NM=0
CHANGED_BRCMFMAC=0
CHANGED_RFKILL=0
RFKILL_REMOVED=0
CHANGED_WATCHDOG=0
CHANGED_NTP=0
CHANGED_LOGS=0

# valid_ipv4 ADDR: true for a dotted-quad IPv4 address without leading zeros that can be pinged
# as the Wi-Fi watchdog target: not 0.x, 127.x (loopback) or 224.x and above (multicast, reserved).
# BEGIN valid_ipv4
valid_ipv4() {
	local o='(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])'
	[[ $1 =~ ^$o\.$o\.$o\.$o$ ]] || return 1
	local a=${1%%.*}
	((a != 0 && a != 127 && a < 224))
}
# END valid_ipv4

info() { printf '==> %s\n' "$*"; }
warn() { printf 'WARNING: %s\n' "$*" >&2; }
die() {
	printf 'ERROR: %s\n' "$*" >&2
	exit 1
}

# t PATH prints PATH inside the target root.
t() { printf '%s%s' "$ROOT" "$1"; }

set_mode() {
	if [[ -n $MODE && $MODE != "$1" ]]; then
		die "--$MODE and --$1 cannot be combined"
	fi
	MODE=$1
}

need_arg() {
	[[ $# -ge 2 && -n $2 ]] || die "$1 needs an argument"
}

parse_args() {
	local sd_root_given=0
	while [[ $# -gt 0 ]]; do
		case $1 in
		--live) set_mode live ;;
		--sd-root)
			need_arg "$@"
			ROOT=$2
			sd_root_given=1
			shift
			;;
		--sd-boot)
			need_arg "$@"
			BOOT=$2
			shift
			;;
		--rollback) set_mode rollback ;;
		--uninstall) set_mode uninstall ;;
		--firstboot) set_mode firstboot ;; # internal: run by ev-zero-firstboot.service
		--purge) PURGE=1 ;;
		--from)
			need_arg "$@"
			FROM=$2
			shift
			;;
		--bin)
			need_arg "$@"
			BIN_FILE=$2
			shift
			;;
		--rotate-key) ROTATE_KEY=1 ;;
		--quiet-key) QUIET_KEY=1 ;;
		--hw-watchdog)
			[[ $CLI_HW_WATCHDOG != off ]] || die "--hw-watchdog and --no-hw-watchdog cannot be combined"
			CLI_HW_WATCHDOG=on
			;;
		--no-hw-watchdog)
			[[ $CLI_HW_WATCHDOG != on ]] || die "--hw-watchdog and --no-hw-watchdog cannot be combined"
			CLI_HW_WATCHDOG=off
			;;
		--ntp)
			need_arg "$@"
			NTP_SERVER=$2
			shift
			;;
		--persistent-logs) PERSISTENT_LOGS=1 ;;
		--keep-wifi-powersave)
			[[ $CLI_WIFI_POWERSAVE != off ]] || die "--keep-wifi-powersave and --wifi-powersave-off cannot be combined"
			CLI_WIFI_POWERSAVE=keep
			;;
		--wifi-powersave-off)
			[[ $CLI_WIFI_POWERSAVE != keep ]] || die "--keep-wifi-powersave and --wifi-powersave-off cannot be combined"
			CLI_WIFI_POWERSAVE=off
			;;
		--keep-wifi-roaming)
			[[ $CLI_WIFI_ROAMING != off ]] || die "--keep-wifi-roaming and --no-wifi-roaming cannot be combined"
			CLI_WIFI_ROAMING=keep
			;;
		--no-wifi-roaming)
			[[ $CLI_WIFI_ROAMING != keep ]] || die "--keep-wifi-roaming and --no-wifi-roaming cannot be combined"
			CLI_WIFI_ROAMING=off
			;;
		--keep-bt)
			[[ $CLI_BT != off ]] || die "--keep-bt and --disable-bt cannot be combined"
			CLI_BT=keep
			;;
		--disable-bt)
			[[ $CLI_BT != keep ]] || die "--keep-bt and --disable-bt cannot be combined"
			CLI_BT=off
			;;
		--no-wifi-watchdog)
			[[ $CLI_WIFI_WATCHDOG != on ]] || die "--wifi-watchdog and --no-wifi-watchdog cannot be combined"
			CLI_WIFI_WATCHDOG=off
			;;
		--wifi-watchdog)
			[[ $CLI_WIFI_WATCHDOG != off ]] || die "--wifi-watchdog and --no-wifi-watchdog cannot be combined"
			CLI_WIFI_WATCHDOG=on
			;;
		--wifi-watchdog-reboot)
			[[ $CLI_WIFI_WATCHDOG_REBOOT != no ]] || die "--wifi-watchdog-reboot and --no-wifi-watchdog-reboot cannot be combined"
			CLI_WIFI_WATCHDOG_REBOOT=yes
			;;
		--no-wifi-watchdog-reboot)
			[[ $CLI_WIFI_WATCHDOG_REBOOT != yes ]] || die "--wifi-watchdog-reboot and --no-wifi-watchdog-reboot cannot be combined"
			CLI_WIFI_WATCHDOG_REBOOT=no
			;;
		--wifi-watchdog-target)
			need_arg "$@"
			CLI_WIFI_WATCHDOG_TARGET_SET=1
			if [[ $2 == auto ]]; then
				CLI_WIFI_WATCHDOG_TARGET=""
			else
				valid_ipv4 "$2" ||
					die "--wifi-watchdog-target: '$2' is not a usable IPv4 address (a.b.c.d, not 0.x, 127.x or multicast), or 'auto'"
				CLI_WIFI_WATCHDOG_TARGET=$2
			fi
			shift
			;;
		-h | --help)
			usage
			exit 0
			;;
		*)
			usage >&2
			exit 2
			;;
		esac
		shift
	done

	if [[ $sd_root_given -eq 1 && -z $MODE ]]; then
		MODE=sd
	fi
	case $MODE in
	"")
		usage >&2
		exit 2
		;;
	live | firstboot)
		[[ $sd_root_given -eq 0 && -z $BOOT ]] || die "--$MODE cannot be combined with --sd-root/--sd-boot"
		;;
	sd)
		[[ -n $BOOT ]] || die "--sd-root needs --sd-boot (the card's boot partition)"
		;;
	rollback | uninstall)
		[[ -z $BOOT ]] || die "--sd-boot is not used with --$MODE"
		;;
	esac
	if [[ $PURGE -eq 1 && $MODE != uninstall ]]; then
		die "--purge only applies to --uninstall"
	fi
	if [[ $MODE != live && $MODE != sd ]]; then
		if [[ -n $FROM || -n $BIN_FILE || $ROTATE_KEY -eq 1 || $QUIET_KEY -eq 1 || \
			-n $CLI_HW_WATCHDOG || -n $NTP_SERVER || $PERSISTENT_LOGS -eq 1 || \
			-n $CLI_WIFI_POWERSAVE || -n $CLI_WIFI_ROAMING || -n $CLI_BT || \
			-n $CLI_WIFI_WATCHDOG || $CLI_WIFI_WATCHDOG_TARGET_SET -eq 1 || -n $CLI_WIFI_WATCHDOG_REBOOT ]]; then
			die "install options only apply to --live and --sd-root"
		fi
	fi
	if [[ -n $NTP_SERVER ]] && [[ $NTP_SERVER == -* || ! $NTP_SERVER =~ ^[A-Za-z0-9._:-]+$ ]]; then
		die "--ntp: invalid server name '$NTP_SERVER'"
	fi
	if [[ -n $CLI_WIFI_WATCHDOG_REBOOT && $CLI_WIFI_WATCHDOG == off ]]; then
		die "--wifi-watchdog-reboot/--no-wifi-watchdog-reboot cannot be combined with --no-wifi-watchdog"
	fi
	if [[ $CLI_WIFI_WATCHDOG_TARGET_SET -eq 1 ]]; then
		if [[ $CLI_WIFI_WATCHDOG == off ]]; then
			die "--wifi-watchdog-target cannot be combined with --no-wifi-watchdog"
		fi
	fi
	if [[ -n $ROOT ]]; then
		[[ -d $ROOT ]] || die "--sd-root: $ROOT is not a directory"
		ROOT=$(readlink -f "$ROOT")
		[[ $ROOT != / ]] || die "--sd-root must not be /; run with --live on the charger instead"
	fi
	if [[ -n $BOOT ]]; then
		[[ -d $BOOT ]] || die "--sd-boot: $BOOT is not a directory"
		BOOT=$(readlink -f "$BOOT")
	fi
}

# put_file DEST MODE: write stdin to DEST (in the target root) atomically, root-owned, and set
# CHANGED=1 if the content or mode differed. An identical file is left alone.
put_file() {
	local dest tmp
	dest=$(t "$1")
	tmp=$(mktemp)
	cat >"$tmp"
	CHANGED=0
	if [[ -f $dest ]] && cmp -s "$tmp" "$dest" && [[ $(stat -c %a "$dest") == "${2#0}" ]]; then
		rm -f "$tmp"
		return 0
	fi
	install -D -m "$2" -o 0 -g 0 "$tmp" "$dest.ev-zero-new"
	mv -f "$dest.ev-zero-new" "$dest"
	rm -f "$tmp"
	CHANGED=1
}

# remove_file DEST: delete DEST (in the target root) and set CHANGED=1 if it existed.
remove_file() {
	CHANGED=0
	if [[ -e $(t "$1") || -L $(t "$1") ]]; then
		rm -f "$(t "$1")"
		CHANGED=1
	fi
}

# is_arm32_elf FILE: true for a 32-bit little-endian ARM ELF executable.
is_arm32_elf() {
	local h
	h=$(od -An -tx1 -N20 "$1" 2>/dev/null | tr -d ' \n')
	[[ ${h:0:8} == 7f454c46 && ${h:8:2} == 01 && ${h:10:2} == 01 && ${h:36:4} == 2800 ]]
}

valid_key() {
	[[ $(printf '%s' "$1" | base64 -d 2>/dev/null | wc -c) -eq 32 ]]
}

# norm_mac MAC prints MAC (colon form, any case) as 12 lower-case hex digits. It fails unless MAC
# is a 48-bit unicast address other than all zeros, as the daemon requires.
norm_mac() {
	local m=${1,,}
	[[ $m =~ ^[0-9a-f]{2}(:[0-9a-f]{2}){5}$ ]] || return 1
	m=${m//:/}
	[[ $m != 000000000000 ]] && (((16#${m:0:2} & 1) == 0)) || return 1
	printf '%s\n' "$m"
}

# iface_mac IFACE prints IFACE's current MAC address (see norm_mac).
iface_mac() {
	local a
	a=$(head -c 64 "$SYS_CLASS_NET/$1/address" 2>/dev/null) || return 1
	norm_mac "${a//[[:space:]]/}"
}

# wlan_perm_mac prints wlan0's permanent MAC address: the permaddr ip(8) shows when the current
# address differs from it, else the current address if the kernel says it was never changed
# (addr_assign_type 0). A missing addr_assign_type counts as not permanent.
wlan_perm_mac() {
	local line t
	if command -v ip >/dev/null 2>&1 && line=$(ip -o link show wlan0 2>/dev/null) &&
		[[ $line =~ [[:space:]]permaddr[[:space:]]+([0-9A-Fa-f:]+) ]] && norm_mac "${BASH_REMATCH[1]}"; then
		return 0
	fi
	t=$(head -c 8 "$SYS_CLASS_NET/wlan0/addr_assign_type" 2>/dev/null) || return 1
	[[ ${t//[[:space:]]/} == 0 ]] && iface_mac wlan0
}

# saved_mac prints the wlan0 MAC the daemon saved in its identity file.
saved_mac() {
	local f line m=""
	f=$(t "$IDENTITY")
	[[ -f $f ]] || return 1
	while IFS= read -r line || [[ -n $line ]]; do
		line=${line%$'\r'}
		if [[ $line =~ ^[[:space:]]*wlan_mac[[:space:]]*=[[:space:]]*([^[:space:]]*)[[:space:]]*$ ]]; then
			m=${BASH_REMATCH[1]}
		fi
	done < <(head -c 1024 "$f")
	norm_mac "$m"
}

# read_mac prints the MAC address the daemon reports, as 12 lower-case hex digits (SPEC §9.7), in
# the daemon's order: wlan0's permanent address, the saved identity, wlan0's current address,
# eth0's address. It fails if there is none.
read_mac() {
	wlan_perm_mac || saved_mac || iface_mac wlan0 || iface_mac eth0
}

# binary_version BIN prints the version reported by BIN, or fails.
binary_version() {
	local v
	v=$("$1" version 2>/dev/null | awk 'NR == 1 { print $2 }') || return 1
	[[ $v =~ ^[A-Za-z0-9._+-]+$ ]] || return 1
	printf '%s\n' "$v"
}

# render_avahi MAC VERSION: generate the mDNS service file from the template (SPEC §9.8). With
# no MAC yet it writes nothing: an advertisement without a MAC would not identify the charger.
render_avahi() {
	if [[ -z $1 ]]; then
		warn "no MAC address on wlan0 or eth0 yet, and none saved: $AVAHI was not written, so Home Assistant cannot discover the charger yet (add it by IP address, or run the installer again once Wi-Fi is up). Charge control works regardless."
		return 0
	fi
	put_file "$AVAHI" 0644 < <(sed -e "s|@MAC@|$1|g" -e "s|@VERSION@|$2|g" "$(t "$AVAHI_TEMPLATE")")
}

locate_sources() {
	local src=${FROM:-$SCRIPT_DIR} f
	[[ -d $src ]] || die "--from: $src is not a directory"
	SRC=$(readlink -f "$src")
	for f in ev-zero.service ev-zero-reboot.path ev-zero-reboot.service \
		ev-zero-wifi-watchdog.sh ev-zero-wifi-watchdog.service ev-zero-wifi-watchdog.timer \
		ev-zero-timesyncd-dispatcher.sh \
		sysusers-ev-zero.conf 99-ev-zero-hw.rules avahi-ev-zero.service.in; do
		[[ -f $SRC/$f ]] || die "missing $SRC/$f"
	done
	if [[ -n $BIN_FILE ]]; then
		[[ -f $BIN_FILE ]] || die "--bin: $BIN_FILE not found"
		SRC_BIN=$(readlink -f "$BIN_FILE")
	elif [[ -f $SRC/ev-zero ]]; then
		SRC_BIN=$SRC/ev-zero
	elif [[ -f $SRC/../build/pi/ev-zero ]]; then
		SRC_BIN=$(readlink -f "$SRC/../build/pi/ev-zero")
	else
		die "no ev-zero binary in $SRC or $SRC/../build/pi (run 'make pi' first, or pass --bin FILE)"
	fi
	is_arm32_elf "$SRC_BIN" || die "$SRC_BIN is not a 32-bit ARM binary (build it with 'make pi')"
}

# find_extra NAME prints the path of LICENSE or NOTICE next to the sources or in the repo root.
find_extra() {
	local p
	for p in "$SRC/$1" "$SRC/../$1"; do
		if [[ -f $p ]]; then
			printf '%s\n' "$p"
			return 0
		fi
	done
	return 1
}

preflight_live() {
	local arch
	arch=$(uname -m)
	[[ $arch == armv6l || $arch == armv7l ]] ||
		die "this machine is $arch; run --live on the charger's Raspberry Pi Zero W (armv6l), or use --sd-root"
	[[ -d /run/systemd/system ]] || die "systemd is not running on this machine"
	command -v avahi-daemon >/dev/null 2>&1 || [[ -x /usr/sbin/avahi-daemon ]] ||
		die "avahi-daemon is missing (it is part of Raspberry Pi OS Lite; reinstall it with: apt install avahi-daemon)"
	check_spidev_free
	VERSION=$(binary_version "$SRC_BIN") || die "$SRC_BIN does not run on this machine"
}

# check_spidev_free refuses to continue if another program (not EV-Zero's own service) has the
# bridge's SPI device open, e.g. a leftover OpenEO install or another controller daemon.
check_spidev_free() {
	local pids main others="" p
	[[ -e $SPIDEV ]] || return 0
	if ! command -v fuser >/dev/null 2>&1; then
		warn "fuser not found (package psmisc); cannot check whether $SPIDEV is in use"
		return 0
	fi
	pids=$(fuser "$SPIDEV" 2>/dev/null || true)
	main=$(systemctl show -p MainPID --value ev-zero.service 2>/dev/null || echo 0)
	for p in $pids; do
		[[ $p == "$main" ]] || others="$others $p"
	done
	[[ -z $others ]] ||
		die "$SPIDEV is in use by another process (PID$others). Stop and disable it first (for example an earlier OpenEO install or another charger controller)."
}

preflight_sd() {
	[[ -f $ROOT/etc/os-release ]] || die "--sd-root $ROOT does not look like a Raspberry Pi OS root filesystem"
	[[ -e $ROOT/usr/lib/systemd/systemd || -e $ROOT/lib/systemd/systemd ]] || die "no systemd in $ROOT"
	[[ -d $ROOT/usr/lib/arm-linux-gnueabihf || -d $ROOT/lib/arm-linux-gnueabihf ]] ||
		die "$ROOT is not a 32-bit ARM image; use Raspberry Pi OS Lite (32-bit)"
	[[ -x $ROOT/usr/sbin/avahi-daemon ]] || die "avahi-daemon is missing from the image in $ROOT"
	[[ -f $BOOT/config.txt ]] || die "--sd-boot $BOOT has no config.txt"
	# The binary is for the Pi; it only runs here under binfmt emulation.
	VERSION=$(binary_version "$SRC_BIN") || VERSION=unknown
}

install_binary() {
	local dest
	dest=$(t "$BIN")
	if [[ -f $dest ]] && cmp -s "$SRC_BIN" "$dest"; then
		info "binary unchanged ($BIN)"
		return 0
	fi
	if [[ -f $dest ]]; then
		cp -p "$dest" "$dest.prev.ev-zero-new"
		mv -f "$dest.prev.ev-zero-new" "$dest.prev"
		info "kept the previous binary as $BIN.prev (install.sh --rollback restores it)"
	fi
	install -D -m 0755 -o 0 -g 0 "$SRC_BIN" "$dest.ev-zero-new"
	mv -f "$dest.ev-zero-new" "$dest"
	info "installed $BIN"
}

install_files() {
	local f p
	install_binary
	put_file "$UNIT" 0644 <"$SRC/ev-zero.service"
	# The reboot helper for the Home Assistant Restart button (SPEC §8.8).
	put_file "$REBOOT_PATH_UNIT" 0644 <"$SRC/ev-zero-reboot.path"
	put_file "$REBOOT_UNIT" 0644 <"$SRC/ev-zero-reboot.service"
	put_file "$SYSUSERS" 0644 <"$SRC/sysusers-ev-zero.conf"
	put_file "$UDEV_RULES" 0644 <"$SRC/99-ev-zero-hw.rules"
	put_file "$AVAHI_TEMPLATE" 0644 <"$SRC/avahi-ev-zero.service.in"
	put_file "$NM_TIMESYNC_HOOK" 0755 <"$SRC/ev-zero-timesyncd-dispatcher.sh"
	[[ $CHANGED -eq 0 ]] || info "installed NetworkManager timesyncd hook ($NM_TIMESYNC_HOOK)"
	if [[ -x $(t /usr/sbin/NetworkManager) || -x $(t /sbin/NetworkManager) ]]; then
		if [[ $MODE == live ]]; then
			if [[ $(systemctl is-enabled NetworkManager-dispatcher.service 2>/dev/null || true) != enabled ]]; then
				warn "NetworkManager-dispatcher.service is not enabled; $NM_TIMESYNC_HOOK will not run on interface changes (enable it with: sudo systemctl enable NetworkManager-dispatcher.service)"
			fi
		elif [[ ! -L $(t /etc/systemd/system/dbus-org.freedesktop.nm-dispatcher.service) ]]; then
			warn "NetworkManager-dispatcher.service is not enabled; $NM_TIMESYNC_HOOK will not run on interface changes (enable it with: sudo systemctl enable NetworkManager-dispatcher.service)"
		fi
	fi
	# Keep the installer on the device, so --rollback and --uninstall are available there.
	if [[ $SCRIPT_PATH != "$(t "$SHARE/install.sh")" ]]; then
		put_file "$SHARE/install.sh" 0755 <"$SCRIPT_PATH"
	fi
	for f in LICENSE NOTICE; do
		if p=$(find_extra "$f"); then
			put_file "$SHARE/$f" 0644 <"$p"
		fi
	done
	install -d -m 0700 -o 0 -g 0 "$(t "$KEY_DIR")"
	info "installed the units, sysusers, udev rules and mDNS template"
}

# append_block CFG MARK LINE appends EV-Zero's three-line block (MARK, [all], LINE) to CFG, after
# a blank line. [all] makes sure LINE is not caught by a model filter such as [cm4] above it.
append_block() {
	if [[ -s $1 && -n $(tail -c 1 "$1") ]]; then
		printf '\n' >>"$1" # end an unterminated last line first
	fi
	printf '\n%s\n[all]\n%s\n' "$2" "$3" >>"$1"
}

# block_at MARK LINE I: true if lines[I..I+2] (an array in the caller) are the block append_block
# wrote. Lines are compared without a trailing CR, so a config.txt saved with CRLF still matches.
block_at() {
	local a=${lines[$3]:-} b=${lines[$3 + 1]:-} c=${lines[$3 + 2]:-}
	[[ ${a%$'\r'} == "$1" && ${b%$'\r'} == "[all]" && ${c%$'\r'} == "$2" ]]
}

# has_block CFG MARK LINE: true if CFG contains the block append_block wrote.
has_block() {
	local lines=() i
	[[ -f $1 ]] || return 1
	mapfile -t lines <"$1"
	for ((i = 0; i + 2 < ${#lines[@]}; i++)); do
		if block_at "$2" "$3" "$i"; then
			return 0
		fi
	done
	return 1
}

# remove_block CFG MARK LINE takes out every block append_block wrote, with the blank line in
# front of it, and leaves everything else as it was (CRLF included). It fails if there was none.
remove_block() {
	local cfg=$1 lines=() out=() i n found=0
	[[ -f $cfg ]] || return 1
	mapfile -t lines <"$cfg"
	n=${#lines[@]}
	for ((i = 0; i < n; i++)); do
		if block_at "$2" "$3" "$i"; then
			if ((${#out[@]} > 0)) && [[ -z ${out[-1]%$'\r'} ]]; then
				unset 'out[-1]'
			fi
			i=$((i + 2))
			found=1
			continue
		fi
		out+=("${lines[i]}")
	done
	[[ $found -eq 1 ]] || return 1
	if ((${#out[@]} > 0)); then
		printf '%s\n' "${out[@]}" >"$cfg.ev-zero-new"
	else
		: >"$cfg.ev-zero-new"
	fi
	# Keep config.txt's mode.
	chmod --reference="$cfg" "$cfg.ev-zero-new" 2>/dev/null || true
	mv -f "$cfg.ev-zero-new" "$cfg"
}

# pi0w_active_config CFG prints config.txt lines active on a Pi Zero W (initial untagged header
# plus [all], [pi0], and [pi0w] sections, case-insensitive, CR stripped). Any other section
# ([pi4], [pi5], [cm4], [cm5], [gpio...], [EDID=...], [tryboot], [none], serial filters) stays
# inactive until [all], [pi0], or [pi0w].
pi0w_active_config() {
	[[ -f $1 ]] || return 1
	awk '
		{
			sub(/\r$/, "")
			if ($0 ~ /^[[:space:]]*\[[^]]*\][[:space:]]*(#.*)?$/) {
				s = $0
				sub(/^[[:space:]]*\[/, "", s)
				sub(/\].*$/, "", s)
				s = tolower(s)
				active = (s == "all" || s == "pi0" || s == "pi0w")
				next
			}
			if (active) print
		}
	' active=1 "$1"
}

# bt_disabled_in_cfg CFG: true if any active Pi Zero W line in CFG disables Bluetooth.
bt_disabled_in_cfg() {
	pi0w_active_config "$1" | grep -E "$BT_RE" >/dev/null
}

# user_enable_uart CFG prints the value of every active Pi Zero W enable_uart= line in CFG other
# than the one in EV-Zero's own block, one per line. It fails if there are none. Commented-out
# lines and lines under other-board sections (e.g. [cm4], [cm5]) never match.
user_enable_uart() {
	local lines=() i n l s active=1 found=1
	[[ -f $1 ]] || return 1
	mapfile -t lines <"$1"
	n=${#lines[@]}
	for ((i = 0; i < n; i++)); do
		l=${lines[i]%$'\r'}
		if [[ $l =~ ^[[:space:]]*\[([^]]*)\][[:space:]]*(#.*)?$ ]]; then
			s=${BASH_REMATCH[1],,}
			if [[ $s == all || $s == pi0 || $s == pi0w ]]; then
				active=1
			else
				active=0
			fi
			continue
		fi
		((active == 1)) || continue
		[[ $l =~ ^[[:space:]]*enable_uart=([^[:space:]#]*) ]] || continue
		if ((i >= 2)) && block_at "$UART_MARK" enable_uart=0 $((i - 2)); then
			continue
		fi
		printf '%s\n' "${BASH_REMATCH[1]}"
		found=0
	done
	return $found
}

ensure_spi() {
	local cfg=$BOOT/config.txt
	if [[ ! -f $cfg ]]; then
		die "$cfg not found; cannot enable SPI"
	fi
	# dtparam=spi=on, possibly in a comma list such as dtparam=i2c_arm=on,spi=on.
	if pi0w_active_config "$cfg" | grep -E '^[[:space:]]*dtparam=([^#]*,)?spi=on([[:space:],#]|$)' >/dev/null; then
		info "SPI already enabled in $cfg"
		return 0
	fi
	append_block "$cfg" '# Added by EV-Zero: SPI for the SC16IS7xx RS-485 bridge' dtparam=spi=on
	SPI_CHANGED=1
	info "enabled dtparam=spi=on in $cfg"
}

ensure_bt_disabled() {
	local cfg=$BOOT/config.txt
	if [[ ! -f $cfg ]]; then
		die "$cfg not found; cannot disable Bluetooth"
	fi
	if bt_disabled_in_cfg "$cfg"; then
		info "Bluetooth already disabled in $cfg"
		return 0
	fi
	append_block "$cfg" "$BT_MARK" dtoverlay=disable-bt
	BT_CHANGED=1
	info "added dtoverlay=disable-bt to $cfg"
}

# remove_bt_block takes out the block ensure_bt_disabled appended (for --keep-bt). A
# disable-bt line written by anyone else is left alone, with a warning.
remove_bt_block() {
	local cfg=$BOOT/config.txt
	[[ -f $cfg ]] || return 0
	if remove_block "$cfg" "$BT_MARK" dtoverlay=disable-bt; then
		BT_REMOVED=1
		info "removed EV-Zero's dtoverlay=disable-bt from $cfg (--keep-bt)"
	fi
	if bt_disabled_in_cfg "$cfg"; then
		warn "$cfg disables Bluetooth with a line EV-Zero did not add; it was left in place, and so are EV-Zero's enable_uart=0 and hciuart settings that go with it"
	fi
}

# reconcile_serial_console OFF strips serial console= tokens (serialN, ttyAMAN, ttySN) from
# cmdline.txt when OFF=1, saving them first in CMDLINE_SAVED. When OFF=0 and CMDLINE_SAVED exists,
# it prepends the saved tokens back ahead of console=tty1 (unless a serial console is already
# present) and removes CMDLINE_SAVED.
reconcile_serial_console() {
	local off=$1 f=$BOOT/cmdline.txt n line="" tok t2 saved_file
	[[ -f $f ]] || return 0
	n=$(grep -c '' "$f" 2>/dev/null || true)
	if ((n != 1)); then
		warn "$f has $n lines, not 1; its serial console settings were left unchanged"
		return 0
	fi
	IFS= read -r line <"$f" || true
	line=${line%$'\r'}
	local -a toks=() serial=() keep=()
	read -r -a toks <<<"$line"
	for tok in "${toks[@]}"; do
		if [[ $tok =~ $SERIAL_CONSOLE_RE ]]; then
			serial+=("$tok")
		else
			keep+=("$tok")
		fi
	done
	saved_file=$(t "$CMDLINE_SAVED")
	if ((off == 1)); then
		if ((${#serial[@]} > 0)); then
			if ((${#keep[@]} == 0)); then
				warn "$f contains only serial console arguments; left unchanged"
				return 0
			fi
			local existing_line="" dup
			local -a existing_toks=() merged=()
			if [[ -f $saved_file ]]; then
				IFS= read -r existing_line <"$saved_file" || true
				existing_line=${existing_line%$'\r'}
				read -r -a existing_toks <<<"$existing_line"
				for tok in "${existing_toks[@]}"; do
					[[ $tok =~ $SERIAL_CONSOLE_RE ]] || continue
					dup=0
					for t2 in "${merged[@]}"; do
						if [[ $t2 == "$tok" ]]; then
							dup=1
							break
						fi
					done
					if ((dup == 0)); then
						merged+=("$tok")
					fi
				done
			fi
			for tok in "${serial[@]}"; do
				dup=0
				for t2 in "${merged[@]}"; do
					if [[ $t2 == "$tok" ]]; then
						dup=1
						break
					fi
				done
				if ((dup == 0)); then
					merged+=("$tok")
				fi
			done
			# Save before rewriting cmdline.txt so a crash cannot lose the removed tokens.
			put_file "$CMDLINE_SAVED" 0644 < <(
				IFS=' '
				printf '%s\n' "${merged[*]}"
			)
			(
				IFS=' '
				printf '%s\n' "${keep[*]}"
			) >"$f.ev-zero-new"
			chmod --reference="$f" "$f.ev-zero-new" 2>/dev/null || true
			sync "$f.ev-zero-new" 2>/dev/null || true
			mv -f "$f.ev-zero-new" "$f"
			sync "$BOOT" 2>/dev/null || true
			CMDLINE_CHANGED=1
			info "removed ${serial[*]} from $f (saved in $CMDLINE_SAVED)"
		fi
	elif [[ -f $saved_file ]]; then
		local saved_line="" dup
		local -a saved_toks=() restore=() out=()
		IFS= read -r saved_line <"$saved_file" || true
		saved_line=${saved_line%$'\r'}
		read -r -a saved_toks <<<"$saved_line"
		for tok in "${saved_toks[@]}"; do
			[[ $tok =~ $SERIAL_CONSOLE_RE ]] || continue
			dup=0
			for t2 in "${restore[@]}"; do
				if [[ $t2 == "$tok" ]]; then
					dup=1
					break
				fi
			done
			if ((dup == 0)); then
				restore+=("$tok")
			fi
		done
		if ((${#restore[@]} > 0 && ${#serial[@]} == 0)); then
			# Prepend ahead of console=tty1: Linux makes the last console= /dev/console.
			out=("${restore[@]}" "${toks[@]}")
			(
				IFS=' '
				printf '%s\n' "${out[*]}"
			) >"$f.ev-zero-new"
			chmod --reference="$f" "$f.ev-zero-new" 2>/dev/null || true
			sync "$f.ev-zero-new" 2>/dev/null || true
			mv -f "$f.ev-zero-new" "$f"
			sync "$BOOT" 2>/dev/null || true
			CMDLINE_RESTORED=1
			info "restored ${restore[*]} to $f"
		fi
		remove_file "$CMDLINE_SAVED"
	fi
}

# reconcile_uart keeps the serial port as it was before Bluetooth was disabled. dtoverlay=disable-bt
# moves the PL011 UART to GPIO14/15, where the firmware then enables it (and the serial console
# with it), and leaves hciuart.service failing. So, whenever any active line disables Bluetooth:
# EV-Zero's enable_uart=0 block is present unless config.txt sets enable_uart itself, an hciuart
# drop-in stops hciuart.service from starting, and serial console= tokens are stripped from
# cmdline.txt (saved first in CMDLINE_SAVED) unless the user's last active enable_uart= is non-zero.
# When Bluetooth or the UART is re-enabled, the UART block, drop-in and saved serial console= tokens
# are restored.
reconcile_uart() {
	local cfg=$BOOT/config.txt bt=0 user="" v last_user="" uart_off=0
	[[ -f $cfg ]] || return 0
	bt_disabled_in_cfg "$cfg" && bt=1
	user=$(user_enable_uart "$cfg") || user=""
	if [[ $bt -eq 1 && -z $user ]]; then
		if has_block "$cfg" "$UART_MARK" enable_uart=0; then
			info "UART already kept off GPIO14/15 in $cfg"
		else
			append_block "$cfg" "$UART_MARK" enable_uart=0
			UART_CHANGED=1
			info "added enable_uart=0 to $cfg (disable-bt would otherwise enable the UART on GPIO14/15)"
		fi
	elif remove_block "$cfg" "$UART_MARK" enable_uart=0; then
		UART_REMOVED=1
		if [[ $bt -eq 1 ]]; then
			info "removed EV-Zero's enable_uart=0 from $cfg (config.txt sets enable_uart itself)"
		else
			info "removed EV-Zero's enable_uart=0 from $cfg (Bluetooth is no longer disabled)"
		fi
	fi
	if [[ $bt -eq 1 && -n $user ]]; then
		for v in $user; do
			if [[ $v != 0 ]]; then
				warn "$cfg disables Bluetooth and sets enable_uart=$v: the PL011 UART (and any serial console) stays enabled on GPIO14/15"
				break
			fi
		done
	fi
	if [[ $bt -eq 1 ]]; then
		put_file "$HCIUART_DROPIN" 0644 <<'EOF'
[Unit]
ConditionPathExists=!/
EOF
		[[ $CHANGED -eq 0 ]] || info "stopped hciuart.service from starting with Bluetooth disabled ($HCIUART_DROPIN)"
	else
		remove_file "$HCIUART_DROPIN"
		rmdir "$(t "$HCIUART_DROPIN_DIR")" 2>/dev/null || true
		[[ $CHANGED -eq 0 ]] || info "removed $HCIUART_DROPIN (Bluetooth is no longer disabled)"
	fi
	if [[ -n $user ]]; then
		last_user=$(tail -n 1 <<<"$user")
	fi
	if [[ $bt -eq 1 && (-z $last_user || $last_user == 0) ]]; then
		uart_off=1
	fi
	reconcile_serial_console "$uart_off"
}

ensure_hw_watchdog_dtparam() {
	local cfg=$BOOT/config.txt
	if [[ ! -f $cfg ]]; then
		die "$cfg not found; cannot enable hardware watchdog dtparam"
	fi
	if pi0w_active_config "$cfg" | grep -E '^[[:space:]]*dtparam=([^#]*,)?watchdog=on([[:space:],#]|$)' >/dev/null; then
		info "hardware watchdog already enabled in $cfg"
		return 0
	fi
	append_block "$cfg" "$WATCHDOG_MARK" dtparam=watchdog=on
	WATCHDOG_DT_CHANGED=1
	info "enabled dtparam=watchdog=on in $cfg"
}

# dtb_has_early_watchdog: true when dtparam=watchdog=on maps to the firmware early boot watchdog
# rather than enabling the watchdog device (which is already active by default on Pi Zero W).
# Falls back to 40-rpi-enable-watchdog.conf when the DTB is absent (minimal test fixtures).
dtb_has_early_watchdog() {
	if [[ -f $BOOT/bcm2708-rpi-zero-w.dtb ]]; then
		grep -aq 'early-watchdog' "$BOOT/bcm2708-rpi-zero-w.dtb"
		return
	fi
	[[ -f $(t "$RPI_WATCHDOG_CONF") ]]
}

# watchdog_conf_state FILE prints "absent", "off", or "on" for a systemd system.conf.d drop-in.
watchdog_conf_state() {
	local f=$1 line val=""
	[[ -f $f ]] || {
		printf 'absent\n'
		return 0
	}
	while IFS= read -r line || [[ -n $line ]]; do
		line=${line%$'\r'}
		[[ $line =~ ^[[:space:]]*RuntimeWatchdogSec[[:space:]]*=[[:space:]]*([^[:space:]#]*) ]] || continue
		val=${BASH_REMATCH[1]}
	done <"$f"
	case $val in
	0 | 0s | off) printf 'off\n' ;;
	*) printf 'on\n' ;;
	esac
}

gen_key() {
	local k
	if k=$("$SRC_BIN" keygen 2>/dev/null) && valid_key "$k"; then
		printf '%s\n' "$k"
	elif command -v openssl >/dev/null 2>&1; then
		openssl rand -base64 32
	else
		head -c 32 /dev/urandom | base64
	fi
}

setup_key() {
	local key k
	key=$(t "$KEY")
	if [[ -s $key && $ROTATE_KEY -eq 0 ]]; then
		valid_key "$(tr -d '[:space:]' <"$key")" ||
			warn "$KEY is not a valid 32-byte Base64 key; the daemon will refuse it (use --rotate-key)"
		chown 0:0 "$key"
		chmod 0600 "$key"
		info "kept the existing key $KEY"
		return 0
	fi
	k=$(gen_key)
	valid_key "$k" || die "key generation failed"
	(
		umask 077
		printf '%s\n' "$k" >"$key.ev-zero-new"
	)
	chown 0:0 "$key.ev-zero-new"
	chmod 0600 "$key.ev-zero-new"
	mv -f "$key.ev-zero-new" "$key"
	NEW_KEY=$k
	info "generated a new key $KEY"
}

load_saved_options() {
	local opt_file line key val
	opt_file=$(t "$OPTIONS_FILE")
	if [[ -f $opt_file ]]; then
		while IFS= read -r line || [[ -n $line ]]; do
			line=${line%$'\r'}
			[[ -z $line || $line == \#* ]] && continue
			[[ $line == *=* ]] || continue
			key=${line%%=*}
			val=${line#*=}
			case $key in
			KEEP_WIFI_POWERSAVE)
				if [[ $val == 0 || $val == 1 ]]; then KEEP_WIFI_POWERSAVE=$val; fi
				;;
			KEEP_WIFI_ROAMING)
				if [[ $val == 0 || $val == 1 ]]; then KEEP_WIFI_ROAMING=$val; fi
				;;
			KEEP_BT)
				if [[ $val == 0 || $val == 1 ]]; then KEEP_BT=$val; fi
				;;
			NO_WIFI_WATCHDOG)
				if [[ $val == 0 || $val == 1 ]]; then NO_WIFI_WATCHDOG=$val; fi
				;;
			WIFI_WATCHDOG_TARGET)
				if [[ -z $val ]] || valid_ipv4 "$val"; then
					WIFI_WATCHDOG_TARGET=$val
				else
					ignore_saved_target "$val" "$OPTIONS_FILE"
				fi
				;;
			WIFI_WATCHDOG_REBOOT)
				if [[ $val == yes || $val == no ]]; then WIFI_WATCHDOG_REBOOT=$val; fi
				;;
			esac
		done <"$opt_file"
	elif [[ -f $(t "$WIFI_WATCHDOG_LEGACY_DROPIN") ]]; then
		# Preserve an explicit watchdog target when upgrading from an install that pre-dates
		# /usr/local/share/ev-zero/options (it kept the target in 10-target.conf).
		val=$(sed -n 's/^Environment=WATCHDOG_TARGET=//p' "$(t "$WIFI_WATCHDOG_LEGACY_DROPIN")" | head -n 1)
		val=${val%$'\r'}
		if [[ -n $val ]] && valid_ipv4 "$val"; then
			WIFI_WATCHDOG_TARGET=$val
		elif [[ -n $val ]]; then
			ignore_saved_target "$val" "$WIFI_WATCHDOG_LEGACY_DROPIN"
		fi
	fi
}

# ignore_saved_target VALUE FILE: an earlier version accepted a host name as the Wi-Fi watchdog
# target. It is dropped, not fatal, so a plain upgrade carries on; the cleared choice is saved.
ignore_saved_target() {
	warn "ignoring the saved Wi-Fi watchdog target '$1' from $2: it is not an IPv4 address; the watchdog now pings the default gateway (choose another target with --wifi-watchdog-target IPV4)"
	WIFI_WATCHDOG_TARGET=""
}

resolve_sticky_options() {
	load_saved_options
	case $CLI_WIFI_POWERSAVE in
	keep) KEEP_WIFI_POWERSAVE=1 ;;
	off) KEEP_WIFI_POWERSAVE=0 ;;
	esac
	case $CLI_WIFI_ROAMING in
	keep) KEEP_WIFI_ROAMING=1 ;;
	off) KEEP_WIFI_ROAMING=0 ;;
	esac
	case $CLI_BT in
	keep) KEEP_BT=1 ;;
	off) KEEP_BT=0 ;;
	esac
	case $CLI_WIFI_WATCHDOG in
	off)
		NO_WIFI_WATCHDOG=1
		WIFI_WATCHDOG_TARGET=""
		;;
	on)
		NO_WIFI_WATCHDOG=0
		;;
	esac
	if [[ $CLI_WIFI_WATCHDOG_TARGET_SET -eq 1 ]]; then
		if [[ $NO_WIFI_WATCHDOG -eq 1 ]]; then
			die "Wi-Fi watchdog is disabled from a previous install; pass --wifi-watchdog with --wifi-watchdog-target"
		fi
		WIFI_WATCHDOG_TARGET=$CLI_WIFI_WATCHDOG_TARGET
	fi
	if [[ -n $CLI_WIFI_WATCHDOG_REBOOT ]]; then
		if [[ $NO_WIFI_WATCHDOG -eq 1 ]]; then
			die "Wi-Fi watchdog is disabled from a previous install; pass --wifi-watchdog as well"
		fi
		WIFI_WATCHDOG_REBOOT=$CLI_WIFI_WATCHDOG_REBOOT
	fi
}

save_options() {
	put_file "$OPTIONS_FILE" 0644 <<EOF
# Written by EV-Zero install.sh: sticky install options preserved across upgrades.
KEEP_WIFI_POWERSAVE=$KEEP_WIFI_POWERSAVE
KEEP_WIFI_ROAMING=$KEEP_WIFI_ROAMING
KEEP_BT=$KEEP_BT
NO_WIFI_WATCHDOG=$NO_WIFI_WATCHDOG
WIFI_WATCHDOG_TARGET=$WIFI_WATCHDOG_TARGET
WIFI_WATCHDOG_REBOOT=$WIFI_WATCHDOG_REBOOT
EOF
}

# render_watchdog_dropin prints the Wi-Fi watchdog drop-in for the saved options (SPEC §12.5).
render_watchdog_dropin() {
	printf '# Written by EV-Zero install.sh: Wi-Fi watchdog settings (change them with install.sh flags).\n[Service]\n'
	printf 'Environment=WATCHDOG_ALLOW_REBOOT=%s\n' "$WIFI_WATCHDOG_REBOOT"
	if [[ -n $WIFI_WATCHDOG_TARGET ]]; then
		printf 'Environment=WATCHDOG_TARGET=%s\n' "$WIFI_WATCHDOG_TARGET"
	fi
}

configure_options() {
	if [[ $KEEP_WIFI_POWERSAVE -eq 1 ]]; then
		put_file "$NM_CONF" 0644 <<'EOF'
# Written by EV-Zero install.sh: unlimited Wi-Fi reconnect retries.
[main]
autoconnect-retries-default=0
EOF
		CHANGED_NM=$CHANGED
		[[ $CHANGED -eq 0 ]] || info "updated $NM_CONF (unlimited reconnect retries; Wi-Fi power saving left to the OS)"
	else
		# The Pi Zero W's Wi-Fi drops connections with power saving on (SPEC §12.3 step 4).
		put_file "$NM_CONF" 0644 <<'EOF'
# Written by EV-Zero install.sh: unlimited Wi-Fi reconnect retries and power saving off.
[main]
autoconnect-retries-default=0

[connection-ev-zero-wifi]
match-device=type:wifi
wifi.powersave=2
EOF
		CHANGED_NM=$CHANGED
		[[ $CHANGED -eq 0 ]] || info "updated $NM_CONF (unlimited reconnect retries and Wi-Fi power saving off)"
	fi

	remove_file "$BRCMFMAC_LEGACY_CONF"
	if [[ $CHANGED -eq 1 ]]; then
		CHANGED_BRCMFMAC=1
		info "removed legacy $BRCMFMAC_LEGACY_CONF"
	fi
	if [[ $KEEP_WIFI_ROAMING -eq 1 ]]; then
		local rpi_brcm
		rpi_brcm=$(t "$RPI_BRCMFMAC_CONF")
		if [[ -f $rpi_brcm ]] &&
			grep -Eq '^[[:space:]]*options[[:space:]]+brcmfmac[[:space:]](.*[[:space:]])?roamoff=1([[:space:]#]|$)' "$rpi_brcm"; then
			put_file "$BRCMFMAC_CONF" 0644 <<'EOF'
# Written by EV-Zero install.sh: re-enable brcmfmac firmware roaming (--keep-wifi-roaming).
options brcmfmac roamoff=0
EOF
			((CHANGED == 0)) || CHANGED_BRCMFMAC=1
			[[ $CHANGED -eq 0 ]] || info "kept brcmfmac roaming enabled ($BRCMFMAC_CONF overrides $RPI_BRCMFMAC_CONF)"
		else
			remove_file "$BRCMFMAC_CONF"
			((CHANGED == 0)) || CHANGED_BRCMFMAC=1
			[[ $CHANGED -eq 0 ]] || info "removed $BRCMFMAC_CONF (brcmfmac roaming left to the driver)"
		fi
	else
		put_file "$BRCMFMAC_CONF" 0644 <<'EOF'
# Written by EV-Zero install.sh: disable brcmfmac firmware roaming.
options brcmfmac roamoff=1
EOF
		((CHANGED == 0)) || CHANGED_BRCMFMAC=1
		[[ $CHANGED -eq 0 ]] || info "disabled brcmfmac firmware roaming ($BRCMFMAC_CONF)"
	fi

	local rfkill_default_off=0 mf mbase
	for mf in "$(t /etc/modprobe.d)"/*.conf "$(t /usr/lib/modprobe.d)"/*.conf; do
		[[ -f $mf ]] || continue
		mbase=${mf##*/}
		[[ $mbase != "${RFKILL_CONF##*/}" ]] || continue
		if grep -Eq '^[[:space:]]*options[[:space:]]+rfkill[[:space:]](.*[[:space:]])?default_state=0([[:space:]#]|$)' "$mf"; then
			rfkill_default_off=1
			break
		fi
	done
	if [[ $rfkill_default_off -eq 1 && -f $BOOT/cmdline.txt ]] &&
		grep -Eq '(^|[[:space:]])cfg80211\.ieee80211_regdom=[A-Za-z]{2}([[:space:]]|$)' "$BOOT/cmdline.txt"; then
		put_file "$RFKILL_CONF" 0644 <<'EOF'
# Written by EV-Zero install.sh: keep rfkill unblocked when regulatory domain is configured.
options rfkill default_state=1
EOF
		CHANGED_RFKILL=$CHANGED
		[[ $CHANGED -eq 0 ]] || info "enabled rfkill default_state=1 ($RFKILL_CONF)"
	else
		remove_file "$RFKILL_CONF"
		RFKILL_REMOVED=$CHANGED
		[[ $CHANGED -eq 0 ]] || info "removed $RFKILL_CONF"
	fi

	if [[ $NO_WIFI_WATCHDOG -eq 1 ]]; then
		if [[ $MODE == live ]]; then
			systemctl disable --now ev-zero-wifi-watchdog.timer ev-zero-wifi-watchdog.service >/dev/null 2>&1 || true
		fi
		remove_file "$TIMERS_WANTS/ev-zero-wifi-watchdog.timer"
		remove_file "$WIFI_WATCHDOG_DROPIN"
		remove_file "$WIFI_WATCHDOG_LEGACY_DROPIN"
		rmdir "$(t "$WIFI_WATCHDOG_DROPIN_DIR")" 2>/dev/null || true
		remove_file "$WIFI_WATCHDOG_TIMER"
		remove_file "$WIFI_WATCHDOG_UNIT"
		remove_file "$WIFI_WATCHDOG_SCRIPT"
		rm -rf "$(t "$WIFI_WATCHDOG_STATE_DIR")"
		info "Wi-Fi watchdog disabled"
	else
		put_file "$WIFI_WATCHDOG_SCRIPT" 0755 <"$SRC/ev-zero-wifi-watchdog.sh"
		put_file "$WIFI_WATCHDOG_UNIT" 0644 <"$SRC/ev-zero-wifi-watchdog.service"
		put_file "$WIFI_WATCHDOG_TIMER" 0644 <"$SRC/ev-zero-wifi-watchdog.timer"
		put_file "$WIFI_WATCHDOG_DROPIN" 0644 < <(render_watchdog_dropin)
		[[ $CHANGED -eq 0 ]] ||
			info "set the Wi-Fi watchdog target to ${WIFI_WATCHDOG_TARGET:-the default gateway}, reboot $WIFI_WATCHDOG_REBOOT ($WIFI_WATCHDOG_DROPIN)"
		remove_file "$WIFI_WATCHDOG_LEGACY_DROPIN"
		[[ $CHANGED -eq 0 ]] || info "removed the old $WIFI_WATCHDOG_LEGACY_DROPIN"
	fi

	local existing_wd wd_action=keep
	existing_wd=$(watchdog_conf_state "$(t "$WATCHDOG_CONF")")
	if [[ $CLI_HW_WATCHDOG == on ]]; then
		wd_action=on
	elif [[ $CLI_HW_WATCHDOG == off ]]; then
		wd_action=off
	elif [[ $existing_wd == on ]]; then
		wd_action=on
	fi
	if [[ $wd_action == on ]]; then
		put_file "$WATCHDOG_CONF" 0644 <<'EOF'
# Written by EV-Zero install.sh: arm the BCM2835 hardware watchdog.
[Manager]
RuntimeWatchdogSec=1m
RebootWatchdogSec=2m
EOF
		CHANGED_WATCHDOG=$CHANGED
		[[ $CHANGED -eq 0 ]] || info "enabled the hardware watchdog ($WATCHDOG_CONF)"
		if dtb_has_early_watchdog; then
			if remove_block "$BOOT/config.txt" "$WATCHDOG_MARK" dtparam=watchdog=on; then
				WATCHDOG_DT_REMOVED=1
				info "removed EV-Zero's dtparam=watchdog=on from $BOOT/config.txt (not needed with this kernel/DTB)"
			fi
		else
			ensure_hw_watchdog_dtparam
		fi
	elif [[ $wd_action == off ]]; then
		put_file "$WATCHDOG_CONF" 0644 <<'EOF'
# Written by EV-Zero install.sh: disable the systemd hardware watchdog.
[Manager]
RuntimeWatchdogSec=0
RebootWatchdogSec=0
EOF
		CHANGED_WATCHDOG=$CHANGED
		[[ $CHANGED -eq 0 ]] || info "disabled the systemd hardware watchdog ($WATCHDOG_CONF)"
		if remove_block "$BOOT/config.txt" "$WATCHDOG_MARK" dtparam=watchdog=on; then
			WATCHDOG_DT_REMOVED=1
			info "removed EV-Zero's dtparam=watchdog=on from $BOOT/config.txt (--no-hw-watchdog)"
		fi
	fi
	if [[ -n $NTP_SERVER ]]; then
		put_file "$NTP_CONF" 0644 <<EOF
# Written by EV-Zero install.sh: time server for Timer mode.
[Time]
NTP=$NTP_SERVER
EOF
		CHANGED_NTP=$CHANGED
		[[ $CHANGED -eq 0 ]] || info "set the NTP server to $NTP_SERVER ($NTP_CONF)"
	fi
	if [[ $PERSISTENT_LOGS -eq 1 ]]; then
		put_file "$LOGS_CONF" 0644 <<'EOF'
# Written by EV-Zero install.sh: keep the journal across reboots, capped.
[Journal]
Storage=persistent
SystemMaxUse=32M
SystemMaxFileSize=4M
EOF
		CHANGED_LOGS=$CHANGED
		[[ $CHANGED -eq 0 ]] || info "enabled persistent logs ($LOGS_CONF)"
	fi
	save_options
}

# The steps that need the running system run on the first boot of an offline install.
install_firstboot_unit() {
	put_file "$FIRSTBOOT_UNIT" 0644 <<EOF
# Written by EV-Zero install.sh --sd-root: finishes an offline install on first boot.
[Unit]
Description=EV-Zero first-boot setup (system user, udev rules, mDNS)
After=local-fs.target systemd-udevd.service
Before=ev-zero.service
ConditionPathExists=$FIRSTBOOT_FLAG

[Service]
Type=oneshot
ExecStart=/bin/bash $SHARE/install.sh --firstboot

[Install]
WantedBy=multi-user.target
EOF
	put_file "$FIRSTBOOT_FLAG" 0644 </dev/null
	install -d -m 0755 "$(t "$WANTS")"
	# What "systemctl enable" would do, without a running systemd.
	ln -sfn "$UNIT" "$(t "$WANTS/ev-zero.service")"
	ln -sfn "$FIRSTBOOT_UNIT" "$(t "$WANTS/ev-zero-firstboot.service")"
	ln -sfn "$REBOOT_PATH_UNIT" "$(t "$WANTS/ev-zero-reboot.path")"
	if [[ $NO_WIFI_WATCHDOG -eq 0 ]]; then
		install -d -m 0755 "$(t "$TIMERS_WANTS")"
		ln -sfn "$WIFI_WATCHDOG_TIMER" "$(t "$TIMERS_WANTS/ev-zero-wifi-watchdog.timer")"
		info "enabled ev-zero.service, ev-zero-reboot.path, ev-zero-wifi-watchdog.timer and the first-boot setup"
	else
		info "enabled ev-zero.service, ev-zero-reboot.path and the first-boot setup"
	fi
}

# apply_udev_rules applies the hardware rules to the existing devices and waits for udev, so the
# dev-spidev0.0.device and dev-gpiochip0.device units ev-zero.service waits for appear only once
# the group and mode are set.
apply_udev_rules() {
	udevadm control --reload-rules
	udevadm trigger --subsystem-match=spidev --subsystem-match=gpio || true
	udevadm settle --timeout=10 || true
}

reload_networkmanager_conf() {
	if systemctl is-active --quiet NetworkManager.service 2>/dev/null; then
		if command -v nmcli >/dev/null 2>&1; then
			nmcli general reload conf >/dev/null 2>&1 || systemctl reload NetworkManager.service >/dev/null 2>&1 || true
		else
			systemctl reload NetworkManager.service >/dev/null 2>&1 || true
		fi
	fi
}

apply_live() {
	systemd-sysusers "$SYSUSERS"
	apply_udev_rules
	if [[ -e $FIRSTBOOT_FLAG ]]; then # a live install supersedes an unfinished offline one
		rm -f "$FIRSTBOOT_FLAG"
		systemctl disable ev-zero-firstboot.service >/dev/null 2>&1 || true
	fi
	systemctl daemon-reload
	# A hciuart.service that failed before its drop-in existed would stay listed as failed.
	if [[ -e $HCIUART_DROPIN ]] && systemctl is-failed --quiet hciuart.service 2>/dev/null; then
		systemctl reset-failed hciuart.service || true
	fi
	if [[ $CHANGED_NM -eq 1 ]]; then
		reload_networkmanager_conf
	fi
	if [[ $KEEP_WIFI_POWERSAVE -eq 0 ]] && command -v iw >/dev/null 2>&1 && [[ -d /sys/class/net/wlan0 ]]; then
		iw dev wlan0 set power_save off 2>/dev/null ||
			warn "could not turn wlan0 power_save off immediately (takes effect on next reconnect)"
	fi
	if [[ $CHANGED_WATCHDOG -eq 1 ]]; then
		systemctl daemon-reexec
	fi
	if [[ $CHANGED_NTP -eq 1 ]]; then
		systemctl try-restart systemd-timesyncd.service || true
	fi
	if [[ $CHANGED_LOGS -eq 1 ]]; then
		systemctl restart systemd-journald.service
	fi
	systemctl reload-or-restart avahi-daemon.service || warn "could not reload avahi-daemon"
	# Enabled on every run, so an upgrade from a version without it gets it too.
	systemctl enable ev-zero-reboot.path >/dev/null
	systemctl restart ev-zero-reboot.path
	if [[ $NO_WIFI_WATCHDOG -eq 0 ]]; then
		systemctl enable ev-zero-wifi-watchdog.timer >/dev/null
		systemctl restart ev-zero-wifi-watchdog.timer
	fi
	systemctl enable ev-zero.service >/dev/null
	if [[ $REBOOT_REQUIRED -eq 1 ]]; then
		info "ev-zero.service enabled; it starts after the reboot"
	else
		systemctl restart ev-zero.service
		info "ev-zero.service (re)started"
	fi
}

do_install() {
	locate_sources
	if [[ $MODE == live ]]; then
		BOOT=/boot/firmware
		[[ -d $BOOT ]] || BOOT=/boot
		preflight_live
	else
		preflight_sd
	fi
	resolve_sticky_options
	install_files
	ensure_spi
	if [[ $KEEP_BT -eq 0 ]]; then
		ensure_bt_disabled
	else
		remove_bt_block
	fi
	reconcile_uart
	setup_key
	configure_options
	if [[ $MODE == live ]]; then
		local mac
		mac=$(read_mac || true)
		render_avahi "$mac" "$VERSION"
		if [[ $SPI_CHANGED -eq 1 || ! -e $SPIDEV ]]; then
			REBOOT_REQUIRED=1
		fi
		apply_live
	else
		remove_file "$AVAHI" # rendered on first boot, when wlan0's MAC is known
		install_firstboot_unit
	fi
	print_summary
}

# print_saved_options shows the Wi-Fi choices kept for later upgrades (in OPTIONS_FILE).
print_saved_options() {
	local ps roam bt wd
	ps=$([[ $KEEP_WIFI_POWERSAVE -eq 1 ]] && echo "left to the OS" || echo off)
	roam=$([[ $KEEP_WIFI_ROAMING -eq 1 ]] && echo "driver default" || echo off)
	bt=$([[ $KEEP_BT -eq 1 ]] && echo "left on" || echo disabled)
	if [[ $NO_WIFI_WATCHDOG -eq 1 ]]; then
		wd=off
	else
		wd="on (target ${WIFI_WATCHDOG_TARGET:-auto}, reboot $WIFI_WATCHDOG_REBOOT)"
	fi
	echo "Saved Wi-Fi settings, kept on upgrades: power saving $ps, roaming $roam, Bluetooth $bt,"
	echo "watchdog $wd. Change them with the install.sh flags (--help)."
}

print_summary() {
	local advisory=()
	echo
	echo "========================================================================"
	echo "EV-Zero $VERSION installed."
	if [[ $REBOOT_REQUIRED -eq 1 ]]; then
		echo
		echo "  REBOOT REQUIRED: SPI has just been enabled. Run: sudo reboot"
	elif [[ $MODE == live ]]; then
		[[ $BT_CHANGED -eq 1 ]] && advisory+=("dtoverlay=disable-bt")
		[[ $BT_REMOVED -eq 1 ]] && advisory+=("Bluetooth re-enabled")
		[[ $UART_CHANGED -eq 1 ]] && advisory+=("enable_uart=0")
		[[ $UART_REMOVED -eq 1 ]] && advisory+=("EV-Zero's enable_uart=0 removed")
		[[ $CMDLINE_CHANGED -eq 1 ]] && advisory+=("serial console removed from cmdline.txt")
		[[ $CMDLINE_RESTORED -eq 1 ]] && advisory+=("serial console restored in cmdline.txt")
		if [[ $CHANGED_BRCMFMAC -eq 1 ]]; then
			if [[ $KEEP_WIFI_ROAMING -eq 0 ]]; then
				advisory+=("brcmfmac roamoff=1")
			else
				advisory+=("brcmfmac roaming setting updated")
			fi
		fi
		[[ $CHANGED_RFKILL -eq 1 ]] && advisory+=("rfkill default_state=1")
		[[ $RFKILL_REMOVED -eq 1 ]] && advisory+=("EV-Zero's rfkill default_state=1 removed")
		[[ $WATCHDOG_DT_CHANGED -eq 1 ]] && advisory+=("dtparam=watchdog=on")
		[[ $WATCHDOG_DT_REMOVED -eq 1 ]] && advisory+=("EV-Zero's dtparam=watchdog=on removed")
		if ((${#advisory[@]} > 0)); then
			echo
			echo "  Note: newly added boot/kernel settings (${advisory[*]}) will take effect"
			echo "  after the next reboot (no immediate reboot was triggered)."
		fi
	fi
	if [[ $CHANGED_WATCHDOG -eq 1 || $WATCHDOG_DT_CHANGED -eq 1 || $WATCHDOG_DT_REMOVED -eq 1 ]]; then
		echo
		if [[ $(watchdog_conf_state "$(t "$WATCHDOG_CONF")") == off ]]; then
			echo "  The systemd hardware watchdog is explicitly disabled ($WATCHDOG_CONF) and stays off"
			echo "  on later runs. To turn it on later, run with --hw-watchdog (or delete $WATCHDOG_CONF"
			echo "  and run 'sudo systemctl daemon-reexec' to return to the OS default)."
		else
			echo "  The hardware watchdog stays armed (1m/2m) on later runs. To turn it off explicitly,"
			echo "  run with --no-hw-watchdog. Deleting $WATCHDOG_CONF and running"
			echo "  'sudo systemctl daemon-reexec' returns to the OS default (1m on Raspberry Pi OS Trixie,"
			echo "  disarmed on Bookworm)."
			if [[ $WATCHDOG_DT_CHANGED -eq 1 ]] || has_block "$BOOT/config.txt" "$WATCHDOG_MARK" dtparam=watchdog=on; then
				echo "  (dtparam=watchdog=on may stay, or optionally remove dtparam=watchdog=on from config.txt)."
			fi
		fi
	fi
	echo
	print_saved_options
	echo
	if [[ -n $NEW_KEY ]]; then
		if [[ $QUIET_KEY -eq 1 ]]; then
			echo "Generated a new encryption key at $KEY (output suppressed by --quiet-key)."
		else
			echo "Home Assistant encryption key (ESPHome integration, paste when asked):"
			echo "  $NEW_KEY"
			echo "It is stored in $KEY. Keep it private."
		fi
	else
		echo "The existing encryption key was kept; read it with: sudo cat $KEY"
	fi
	echo
	if [[ $MODE == live ]]; then
		echo "Check it with:  sudo -u ev-zero ev-zero status"
	else
		echo "Setup finishes on the first boot. Fitting the card in the charger must be"
		echo "carried out by a qualified electrician (docs/install.md)."
		echo "After boot, check it with:  sudo -u ev-zero ev-zero status"
	fi
	echo "========================================================================"
}

# wait_mac waits up to 15 s for the Wi-Fi driver to bring wlan0 up on first boot.
wait_mac() {
	local i
	for ((i = 0; i < 15; i++)); do
		if read_mac; then
			return 0
		fi
		sleep 1
	done
	return 1
}

# do_firstboot finishes an offline install. Without a MAC address it skips mDNS and keeps the
# first-boot flag, so the next boot tries again; ev-zero.service starts either way.
do_firstboot() {
	local mac version
	systemd-sysusers "$SYSUSERS"
	apply_udev_rules
	if ! mac=$(wait_mac); then
		render_avahi "" ""
		warn "first-boot setup incomplete: it runs again on the next boot"
		return 0
	fi
	version=$(binary_version "$(t "$BIN")") || version=unknown
	render_avahi "$mac" "$version"
	systemctl try-reload-or-restart avahi-daemon.service || true
	rm -f "$(t "$FIRSTBOOT_FLAG")"
	systemctl disable ev-zero-firstboot.service >/dev/null 2>&1 || true
	info "EV-Zero first-boot setup done"
}

do_rollback() {
	local bin prev
	bin=$(t "$BIN")
	prev=$(t "$BIN.prev")
	[[ -f $prev ]] || die "no previous binary at $BIN.prev"
	[[ -f $bin ]] || die "no installed binary at $BIN"
	# Swap, keeping the current binary as the new .prev, so a second rollback undoes the first.
	cp -p "$bin" "$bin.ev-zero-swap"
	mv -f "$prev" "$bin"
	mv -f "$bin.ev-zero-swap" "$prev"
	info "restored the previous binary; the replaced one is now $BIN.prev"
	if [[ -z $ROOT ]]; then
		local mac version
		if [[ -f $AVAHI_TEMPLATE ]] && mac=$(read_mac) && version=$(binary_version "$BIN"); then
			render_avahi "$mac" "$version"
			systemctl reload-or-restart avahi-daemon.service || true
		fi
		systemctl restart ev-zero.service
		info "ev-zero.service restarted"
	fi
}

do_uninstall() {
	local live=0 f reexec=0 ntp=0 logs=0 nm=0
	[[ -n $ROOT ]] || live=1
	if [[ $live -eq 1 ]]; then
		# The reboot helper and Wi-Fi watchdog go first, so nothing below can trigger a reboot.
		systemctl disable --now ev-zero-reboot.path >/dev/null 2>&1 || true
		systemctl disable --now ev-zero-wifi-watchdog.timer ev-zero-wifi-watchdog.service >/dev/null 2>&1 || true
		# Stopping runs ExecStopPost=ev-zero stop-charge, so the binary must still be there.
		systemctl disable --now ev-zero.service >/dev/null 2>&1 || true
		systemctl disable ev-zero-firstboot.service >/dev/null 2>&1 || true
		rm -f "$REBOOT_REQUEST" # normally gone with the RuntimeDirectory already
	fi
	for f in "$BIN" "$BIN.prev" "$UNIT" "$FIRSTBOOT_UNIT" "$REBOOT_PATH_UNIT" "$REBOOT_UNIT" \
		"$WIFI_WATCHDOG_UNIT" "$WIFI_WATCHDOG_TIMER" "$WIFI_WATCHDOG_DROPIN" "$WIFI_WATCHDOG_LEGACY_DROPIN" \
		"$WIFI_WATCHDOG_SCRIPT" \
		"$WANTS/ev-zero.service" "$WANTS/ev-zero-firstboot.service" "$WANTS/ev-zero-reboot.path" \
		"$TIMERS_WANTS/ev-zero-wifi-watchdog.timer" \
		"$SYSUSERS" "$UDEV_RULES" "$AVAHI" "$NM_TIMESYNC_HOOK" "$BRCMFMAC_CONF" "$BRCMFMAC_LEGACY_CONF" "$RFKILL_CONF"; do
		remove_file "$f"
	done
	rmdir "$(t "$WIFI_WATCHDOG_DROPIN_DIR")" 2>/dev/null || true
	remove_file "$NM_CONF"
	nm=$CHANGED
	remove_file "$WATCHDOG_CONF"
	reexec=$CHANGED
	remove_file "$NTP_CONF"
	ntp=$CHANGED
	remove_file "$LOGS_CONF"
	logs=$CHANGED
	local saved_cmdline="" sc_line="" sc_tok
	local -a sc_toks=() sc_keep=()
	if [[ -f $(t "$CMDLINE_SAVED") ]]; then
		IFS= read -r sc_line <"$(t "$CMDLINE_SAVED")" || true
		sc_line=${sc_line%$'\r'}
		read -r -a sc_toks <<<"$sc_line"
		for sc_tok in "${sc_toks[@]}"; do
			if [[ $sc_tok =~ $SERIAL_CONSOLE_RE ]]; then
				sc_keep+=("$sc_tok")
			fi
		done
		if ((${#sc_keep[@]} > 0)); then
			saved_cmdline=$(
				IFS=' '
				printf '%s' "${sc_keep[*]}"
			)
		fi
	fi
	rm -rf "$(t "$SHARE")" "$(t "$WIFI_WATCHDOG_STATE_DIR")"
	if [[ $PURGE -eq 1 ]]; then
		rm -rf "$(t "$KEY_DIR")" "$(t "$STATE_DIR")"
		if [[ $live -eq 1 ]] && getent passwd ev-zero >/dev/null; then
			userdel ev-zero || warn "could not remove the ev-zero user"
		fi
		info "removed the key, the state and the ev-zero user"
	else
		info "kept $KEY and $STATE_DIR (use --purge to remove them)"
	fi
	if [[ $live -eq 1 ]]; then
		rm -f /run/ev-zero-timesyncd-kick
		systemctl daemon-reload
		[[ $nm -eq 0 ]] || reload_networkmanager_conf
		[[ $reexec -eq 0 ]] || systemctl daemon-reexec
		[[ $ntp -eq 0 ]] || systemctl try-restart systemd-timesyncd.service || true
		[[ $logs -eq 0 ]] || systemctl restart systemd-journald.service || true
		udevadm control --reload-rules || true
		systemctl reload-or-restart avahi-daemon.service || true
	fi
	info "EV-Zero removed. Removing $WATCHDOG_CONF returns the systemd hardware watchdog to the OS default (1m on Raspberry Pi OS Trixie, disarmed on Bookworm). Any config.txt lines (dtparam=spi=on, dtoverlay=disable-bt, enable_uart=0, dtparam=watchdog=on) were left in place, and so was $HCIUART_DROPIN, which goes with dtoverlay=disable-bt."
	if [[ -n $saved_cmdline ]]; then
		info "EV-Zero previously removed '$saved_cmdline' from cmdline.txt; cmdline.txt was left in place. If you re-enable the serial console, add '$saved_cmdline' back at the start of the single line in /boot/firmware/cmdline.txt."
	fi
}

main() {
	parse_args "$@"
	[[ $EUID -eq 0 ]] || die "run as root (sudo), so that ownership and 0600 permissions are exact"
	umask 022
	case $MODE in
	live | sd) do_install ;;
	firstboot) do_firstboot ;;
	rollback) do_rollback ;;
	uninstall) do_uninstall ;;
	esac
}

# Everything above is only definitions, so bash has parsed the whole file before main runs;
# replacing this file during a run cannot change what runs.
main "$@"
