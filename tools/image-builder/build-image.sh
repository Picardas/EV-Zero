#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Build a ready-to-flash EV-Zero SD card image for the EO Mini Pro 2's
# Raspberry Pi Zero W (32-bit ARMv6).
#
# Inspired by OpenEO's ready-to-flash SD card images (https://github.com/minceheid/openeo);
# independently implemented for EV-Zero.
#
# Usage: sudo ./build-image.sh [-c CONFIG]
#        ./build-image.sh -n [-c CONFIG]     validate the config only (no root needed)

set -Eeuo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd -P)
CONFIG="$SCRIPT_DIR/ev-zero-image.conf"
DRY_RUN=0

log() { printf '\n\033[1;34m>> %s\033[0m\n' "$*"; }
warn() { printf '\033[1;33mWARNING: %s\033[0m\n' "$*" >&2; }
die() { printf '\033[1;31mERROR: %s\033[0m\n' "$*" >&2; exit 1; }

usage() {
	echo "Usage: sudo $0 [-c CONFIG]   (default config: $CONFIG)"
	echo "       $0 -n [-c CONFIG]   check the config and print a summary; builds nothing"
	exit "${1:-0}"
}

while getopts "c:nh" opt; do
	case $opt in
	c) CONFIG=$(realpath -- "$OPTARG") ;;
	n) DRY_RUN=1 ;;
	h) usage 0 ;;
	*) usage 1 ;;
	esac
done

((DRY_RUN == 1 || EUID == 0)) || die "this script requires root for loop devices and chroot: sudo $0 $*"
[[ -f $CONFIG ]] || die "config not found: $CONFIG (copy ev-zero-image.conf.example to start)"

# The config is sourced as root and holds the Wi-Fi password: refuse one that others could edit.
cfg_uid=$(stat -c %u -- "$CONFIG")
cfg_mode=$(stat -c %a -- "$CONFIG")
[[ $cfg_uid == 0 || $cfg_uid == "${SUDO_UID:-0}" ]] || { ((DRY_RUN == 1)) && [[ $cfg_uid == "$EUID" ]]; } ||
	die "$CONFIG must be owned by you or root, because it is run as root"
(((8#$cfg_mode & 8#022) == 0)) || die "$CONFIG can be changed by other users; run: chmod 600 $CONFIG"
(((8#$cfg_mode & 8#044) == 0)) ||
	warn "$CONFIG is readable by other users and holds your Wi-Fi password; run: chmod 600 $CONFIG"

# --- Defaults ----------------------------------------------------------------
WIFI_SSID=""
WIFI_PSK=""
WIFI_HIDDEN="no"
WIFI_COUNTRY="GB"
WIFI_BAND="2.4"
WIFI_POWER_SAVE="no"
WIFI_ROAMING="no"
IMAGE_HOSTNAME="ev-zero"
TIMEZONE="Europe/London"
LOCALE="en_GB.UTF-8"
ADMIN_USER="pi"
USER_PASSWORD=""
SSH_AUTHORIZED_KEYS=""
ENABLE_SSH="yes"
EV_ZERO_BIN=""
NOISE_KEY=""
NTP_SERVER=""
PERSISTENT_LOGS="yes"
WIFI_WATCHDOG="yes"
WIFI_WATCHDOG_TARGET=""
WIFI_WATCHDOG_REBOOT="yes"
ENABLE_HW_WATCHDOG="yes"
DISABLE_BT="yes"
BASE_IMAGE_URL="https://downloads.raspberrypi.org/raspios_lite_armhf_latest"
BASE_IMAGE_SHA256=""
ALLOW_UNSUPPORTED_BASE="no"
SLIM_IMAGE="yes"
GROW_MB=1024
XZ_LEVEL=6
OUTPUT_DIR="$SCRIPT_DIR/out"
COPY_TO=""
CACHE_DIR="$SCRIPT_DIR/cache"
WORK_DIR="$SCRIPT_DIR/work"

# Under sudo, let "$HOME" and "~" in the config mean the invoking user's home, not /root.
if [[ -n ${SUDO_USER:-} ]]; then
	HOME=$(getent passwd "$SUDO_USER" | cut -d: -f6)
fi

# shellcheck source-path=SCRIPTDIR
# shellcheck source=ev-zero-image.conf.example
source "$CONFIG"

# --- Helpers -----------------------------------------------------------------
is_arm32_elf() {
	local h
	h=$(od -An -tx1 -N20 "$1" 2>/dev/null | tr -d ' \n')
	[[ ${h:0:8} == 7f454c46 && ${h:8:2} == 01 && ${h:10:2} == 01 && ${h:36:4} == 2800 ]]
}

valid_noise_key() {
	[[ $(printf '%s' "$1" | base64 -d 2>/dev/null | wc -c) -eq 32 ]]
}

check_yes_no() {
	[[ $2 =~ ^(yes|no)$ ]] || die "$1 must be 'yes' or 'no' (got '$2')"
}

# The same block is in deploy/install.sh and deploy/ev-zero-wifi-watchdog.sh;
# scripts/test-image-builder.sh checks that the copies match.
# BEGIN valid_ipv4
valid_ipv4() {
	local o='(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])'
	[[ $1 =~ ^$o\.$o\.$o\.$o$ ]] || return 1
	local a=${1%%.*}
	((a != 0 && a != 127 && a < 224))
}
# END valid_ipv4

# Fallback for hosts whose kernel lacks a vfat driver (e.g. minimal Linux containers).
# Extracted and tested directly by scripts/test-image-builder.sh.
# BEGIN boot_fat_fallback
kernel_has_vfat() {
	if awk '$NF == "vfat" { found = 1 } END { exit !found }' /proc/filesystems 2>/dev/null; then
		return 0
	fi
	if command -v modprobe >/dev/null 2>&1; then
		modprobe vfat 2>/dev/null || true
		if awk '$NF == "vfat" { found = 1 } END { exit !found }' /proc/filesystems 2>/dev/null; then
			return 0
		fi
	fi
	return 1
}

boot_fat_validate_staging() {
	local dir=$1 bad="" dup=""
	# FAT32 cannot hold symlinks, FIFOs, sockets, or device nodes.
	bad=$(find "$dir" -mindepth 1 ! -type f ! -type d -print -quit)
	[[ -z $bad ]] || die "boot partition contains non-FAT entry: ${bad#"$dir"/}"
	# Reject characters forbidden in FAT32 filenames (awk reads to EOF to avoid SIGPIPE under pipefail).
	bad=$(
		cd "$dir" &&
			find . -mindepth 1 -print |
			LC_ALL=C awk '/[\\:*?"<>|]/ { if (!found) { print; found = 1 } }'
	)
	[[ -z $bad ]] || die "boot partition contains illegal FAT32 filename: ${bad#./}"
	# ext4 is case-sensitive while FAT32 is case-insensitive; catch collisions before mcopy.
	dup=$(
		cd "$dir" &&
			find . -mindepth 1 -print |
			LC_ALL=C tr '[:upper:]' '[:lower:]' |
			LC_ALL=C sort | uniq -d |
			LC_ALL=C awk 'NR == 1 { print }'
	)
	[[ -z $dup ]] || die "boot partition has case-colliding names on FAT32: ${dup#./}"
}

boot_fat_extract() {
	local dev=$1 dir=$2
	local entries=() line
	mkdir -p "$dir"
	# mdir -a -b lists every root entry (including FAT-hidden files) as "::/name" or "::/dir/".
	while IFS= read -r line; do
		line=${line%/}
		[[ -n $line && $line != "::/." && $line != "::/.." ]] && entries+=("$line")
	done < <(MTOOLS_SKIP_CHECK=1 mdir -a -b -i "$dev" ::/ </dev/null)
	((${#entries[@]} > 0)) || die "boot partition $dev appears empty"
	MTOOLS_SKIP_CHECK=1 mcopy -s -m -Q -i "$dev" "${entries[@]}" "$dir/" </dev/null
	[[ -f $dir/config.txt && -f $dir/cmdline.txt ]] ||
		die "extracted boot partition is missing config.txt or cmdline.txt"
}

boot_fat_read_bpb() {
	local dev=$1 spc="" rsvd="" hidden="" b0 b1 b2 b3 val
	spc=$(od -An -tu1 -j13 -N1 "$dev" 2>/dev/null | tr -d '[:space:]' || true)
	case $spc in
	1 | 2 | 4 | 8 | 16 | 32 | 64 | 128) ;;
	*) spc="" ;;
	esac
	if read -r b0 b1 < <(od -An -tx1 -j14 -N2 "$dev" 2>/dev/null); then
		if [[ $b0 =~ ^[0-9a-fA-F]{2}$ && $b1 =~ ^[0-9a-fA-F]{2}$ ]]; then
			val=$((16#$b1 * 256 + 16#$b0))
			((val >= 1)) && rsvd=$val
		fi
	fi
	if read -r b0 b1 b2 b3 < <(od -An -tx1 -j28 -N4 "$dev" 2>/dev/null); then
		if [[ $b0 =~ ^[0-9a-fA-F]{2}$ && $b1 =~ ^[0-9a-fA-F]{2}$ && \
			$b2 =~ ^[0-9a-fA-F]{2}$ && $b3 =~ ^[0-9a-fA-F]{2}$ ]]; then
			hidden=$(((16#$b3 << 24) | (16#$b2 << 16) | (16#$b1 << 8) | 16#$b0))
		fi
	fi
	printf '%s:%s:%s\n' "$spc" "$rsvd" "$hidden"
}

boot_fat_writeback() {
	local dev=$1 dir=$2 label=${3:-} volid=${4:-} spc=${5:-} rsvd=${6:-} hidden=${7:-}
	boot_fat_validate_staging "$dir"

	local mkfs_args=(-F 32)
	case $spc in
	1 | 2 | 4 | 8 | 16 | 32 | 64 | 128) mkfs_args+=(-s "$spc") ;;
	esac
	if [[ $rsvd =~ ^[1-9][0-9]*$ ]]; then
		mkfs_args+=(-R "$rsvd")
	fi
	if [[ $hidden =~ ^(0|[1-9][0-9]*)$ ]]; then
		mkfs_args+=(-h "$hidden")
	fi
	# FAT32 volume label is up to 11 ASCII characters; volume ID is 8 hex digits.
	if [[ -n $label && ${#label} -le 11 ]]; then
		mkfs_args+=(-n "$label")
	fi
	volid=${volid//-/}
	if [[ $volid =~ ^[0-9A-Fa-f]{8}$ ]]; then
		mkfs_args+=(-i "$volid")
	fi
	mkfs.vfat "${mkfs_args[@]}" "$dev" >/dev/null

	local entries=() restore_shopt
	restore_shopt=$(shopt -p dotglob nullglob || true)
	shopt -s dotglob nullglob
	entries=("$dir"/*)
	eval "$restore_shopt"
	((${#entries[@]} > 0)) || die "refusing to write an empty boot partition to $dev"
	MTOOLS_SKIP_CHECK=1 mcopy -s -m -Q -i "$dev" "${entries[@]}" ::/ </dev/null

	# Verify FAT32 structure (allocation tables, clusters, directory entries, no dirty bit).
	fsck.vfat -n "$dev" >/dev/null || die "fsck.vfat reported errors on $dev after writing boot files"

	# Verify exact round-trip directory tree and SHA-256 digests against the staging directory.
	local check_dir want_dirs got_dirs want_sum got_sum rc=0
	check_dir=$(mktemp -d "$(dirname -- "$dir")/boot-verify.XXXXXX")
	if (boot_fat_extract "$dev" "$check_dir"); then
		want_dirs=$(cd "$dir" && find . -type d | LC_ALL=C sort)
		got_dirs=$(cd "$check_dir" && find . -type d | LC_ALL=C sort)
		want_sum=$(cd "$dir" && find . -type f -print0 | LC_ALL=C sort -z | xargs -0 -r sha256sum)
		got_sum=$(cd "$check_dir" && find . -type f -print0 | LC_ALL=C sort -z | xargs -0 -r sha256sum)
		if [[ $want_dirs != "$got_dirs" || $want_sum != "$got_sum" ]]; then
			rc=1
		fi
	else
		rc=1
	fi
	rm -rf "$check_dir"
	((rc == 0)) || die "boot partition round-trip verification failed on $dev"
}
# END boot_fat_fallback

has_mounts_under() {
	local dir=${1%/} target
	while IFS= read -r target; do
		target=${target//\\x20/ }
		if [[ $target == "$dir" || $target == "$dir/"* ]]; then
			return 0
		fi
	done < <(findmnt -rn -o TARGET 2>/dev/null || true)
	return 1
}

is_static_elf() {
	local bin=$1 out=""
	if command -v readelf >/dev/null 2>&1; then
		out=$(readelf -l "$bin" 2>/dev/null) || return 1
		if printf '%s\n' "$out" | grep -qw INTERP; then
			return 1
		fi
		return 0
	elif command -v file >/dev/null 2>&1; then
		file -L "$bin" 2>/dev/null | grep -Eq 'statically linked|static-pie linked'
	elif command -v ldd >/dev/null 2>&1; then
		if ldd "$bin" 2>/dev/null | grep -q '=>'; then
			return 1
		fi
		return 0
	else
		return 1
	fi
}

# --- Validate configuration --------------------------------------------------
SSH_KEY_RE='^(ssh-(ed25519|rsa|dss)|ecdsa-sha2-nistp(256|384|521)|sk-(ssh-ed25519|ecdsa-sha2-nistp256)@openssh\.com)[[:space:]]+[A-Za-z0-9+/]+=*([[:space:]].*)?$'

[[ -z $WIFI_SSID || ${#WIFI_SSID} -le 32 ]] || die "WIFI_SSID is longer than 32 characters"
if [[ -n $WIFI_PSK ]]; then
	[[ -n $WIFI_SSID ]] || die "WIFI_PSK is set but WIFI_SSID is empty"
	[[ $WIFI_PSK != *[[:cntrl:]]* ]] || die "WIFI_PSK must not contain control characters (such as newlines)"
	[[ $WIFI_PSK != [[:space:]]* && $WIFI_PSK != *[[:space:]] ]] || die "WIFI_PSK must not start or end with a space"
	if ! ((${#WIFI_PSK} >= 8 && ${#WIFI_PSK} <= 63)) && ! [[ $WIFI_PSK =~ ^[0-9a-fA-F]{64}$ ]]; then
		die "WIFI_PSK must be an 8-63 character passphrase or a 64-character hex PSK"
	fi
fi
check_yes_no WIFI_HIDDEN "$WIFI_HIDDEN"
if [[ $WIFI_BAND == 5 ]]; then
	die "WIFI_BAND=5 is not supported: the Raspberry Pi Zero W only supports 2.4 GHz Wi-Fi (use '2.4' or 'any')"
fi
[[ $WIFI_BAND =~ ^(2\.4|any)$ ]] || die "WIFI_BAND must be '2.4' or 'any' (the Pi Zero W only supports 2.4 GHz)"
check_yes_no WIFI_POWER_SAVE "$WIFI_POWER_SAVE"
check_yes_no WIFI_ROAMING "$WIFI_ROAMING"
WIFI_COUNTRY=${WIFI_COUNTRY^^}
[[ $WIFI_COUNTRY != UK ]] || die "WIFI_COUNTRY=UK is not an ISO 3166 code; use GB for the United Kingdom"
[[ $WIFI_COUNTRY =~ ^[A-Z]{2}$ ]] || die "WIFI_COUNTRY must be a two-letter country code such as GB, DE or US"
[[ $IMAGE_HOSTNAME =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || die "invalid IMAGE_HOSTNAME: $IMAGE_HOSTNAME"
[[ $ADMIN_USER =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || die "invalid ADMIN_USER: $ADMIN_USER"
[[ $ADMIN_USER != root && $ADMIN_USER != ev-zero ]] || die "ADMIN_USER cannot be 'root' or 'ev-zero'"
check_yes_no ENABLE_SSH "$ENABLE_SSH"
check_yes_no PERSISTENT_LOGS "$PERSISTENT_LOGS"
check_yes_no WIFI_WATCHDOG "$WIFI_WATCHDOG"
check_yes_no WIFI_WATCHDOG_REBOOT "$WIFI_WATCHDOG_REBOOT"
check_yes_no ENABLE_HW_WATCHDOG "$ENABLE_HW_WATCHDOG"
check_yes_no DISABLE_BT "$DISABLE_BT"
check_yes_no SLIM_IMAGE "$SLIM_IMAGE"
check_yes_no ALLOW_UNSUPPORTED_BASE "$ALLOW_UNSUPPORTED_BASE"
[[ -z $BASE_IMAGE_SHA256 || $BASE_IMAGE_SHA256 =~ ^[0-9a-fA-F]{64}$ ]] ||
	die "BASE_IMAGE_SHA256 must be empty or the 64-hex-digit SHA-256 of the .img.xz download"
BASE_IMAGE_SHA256=${BASE_IMAGE_SHA256,,}
[[ $GROW_MB =~ ^[0-9]+$ ]] || die "GROW_MB must be a non-negative integer"
[[ $XZ_LEVEL =~ ^[0-9]$ ]] || die "XZ_LEVEL must be 0-9"

if [[ -n $NTP_SERVER ]] && [[ $NTP_SERVER == -* || ! $NTP_SERVER =~ ^[A-Za-z0-9._:-]+$ ]]; then
	die "invalid NTP_SERVER: $NTP_SERVER"
fi
# "auto" means the default gateway, the same as install.sh --wifi-watchdog-target auto.
[[ $WIFI_WATCHDOG_TARGET != auto ]] || WIFI_WATCHDOG_TARGET=""
if [[ -n $WIFI_WATCHDOG_TARGET ]]; then
	[[ $WIFI_WATCHDOG == yes ]] || die "WIFI_WATCHDOG_TARGET cannot be set when WIFI_WATCHDOG=no"
	valid_ipv4 "$WIFI_WATCHDOG_TARGET" ||
		die "WIFI_WATCHDOG_TARGET must be a unicast IPv4 address such as 192.0.2.1, or empty for the gateway (got '$WIFI_WATCHDOG_TARGET'; hostnames are not supported)"
fi
if [[ -n $NOISE_KEY ]]; then
	NOISE_KEY=${NOISE_KEY//[[:space:]]/}
	valid_noise_key "$NOISE_KEY" || die "NOISE_KEY must be a valid 32-byte Base64 string"
fi

# SSH_AUTHORIZED_KEYS is either the public key text itself (one key per line)
# or the path to a file containing them.
SSH_KEYS=""
if [[ $SSH_AUTHORIZED_KEYS =~ ^[[:space:]]*(ssh-|ecdsa-|sk-) ]]; then
	SSH_KEYS=$SSH_AUTHORIZED_KEYS
elif [[ -n $SSH_AUTHORIZED_KEYS ]]; then
	key_file="${SSH_AUTHORIZED_KEYS/#\~/$HOME}"
	[[ -s $key_file ]] || die "SSH_AUTHORIZED_KEYS must be a public key or path to one; no such file: $key_file"
	SSH_KEYS=$(<"$key_file")
fi
n_keys=0
while IFS= read -r line; do
	line="${line#"${line%%[![:space:]]*}"}"
	[[ -z $line || $line == \#* ]] && continue
	[[ $line =~ $SSH_KEY_RE ]] || die "SSH_AUTHORIZED_KEYS contains a line that is not an OpenSSH public key: ${line:0:40}..."
	n_keys=$((n_keys + 1))
done <<<"$SSH_KEYS"
[[ -z $SSH_KEYS ]] || ((n_keys > 0)) || die "SSH_AUTHORIZED_KEYS contains no public keys"
# Fail before any download or build: an image nobody can log in to cannot be fixed without
# opening the charger again.
if [[ $ENABLE_SSH == yes && $n_keys -eq 0 && -z $USER_PASSWORD ]]; then
	die "ENABLE_SSH=yes but neither SSH_AUTHORIZED_KEYS nor USER_PASSWORD is set: nobody could log in over SSH"
fi
if [[ $ENABLE_SSH == no && -z $USER_PASSWORD ]]; then
	warn "ENABLE_SSH=no and USER_PASSWORD is empty: the only way in is a keyboard and screen, and the password is locked."
fi
if [[ -z $WIFI_SSID ]]; then
	warn "WIFI_SSID is empty; EV-Zero has no captive portal and the Pi Zero W has no Ethernet."
fi

# Facts recorded in /etc/ev-zero-image-release and checked by verify-image.sh and device-check.sh.
WIFI_PROFILE=$([[ -n $WIFI_SSID ]] && echo yes || echo no)
SSH_KEY_ONLY=$([[ $ENABLE_SSH == yes && $n_keys -gt 0 && -z $USER_PASSWORD ]] && echo yes || echo no)
PASSWORDLESS_SUDO=$([[ -z $USER_PASSWORD ]] && echo yes || echo no)
RFKILL_SEED=platform-20300000.mmcnr:wlan

: "${OUTPUT_DIR:=$SCRIPT_DIR/out}"
: "${CACHE_DIR:=$SCRIPT_DIR/cache}"
: "${WORK_DIR:=$SCRIPT_DIR/work}"
OUTPUT_DIR="${OUTPUT_DIR/#\~/$HOME}"
CACHE_DIR="${CACHE_DIR/#\~/$HOME}"
WORK_DIR="${WORK_DIR/#\~/$HOME}"
[[ -n $WORK_DIR ]] || die "WORK_DIR must not be empty"
[[ $WORK_DIR == /* ]] || die "WORK_DIR must be an absolute path (got '$WORK_DIR')"
WORK_DIR=$(realpath -m -- "$WORK_DIR")
[[ $WORK_DIR != / && $WORK_DIR != "$HOME" && $WORK_DIR != /root && $WORK_DIR != /tmp && $WORK_DIR != /var/tmp ]] ||
	die "WORK_DIR must not be '/', '$HOME', '/root', '/tmp', or '/var/tmp' (got '$WORK_DIR')"

if [[ -n $COPY_TO ]]; then
	COPY_TO="${COPY_TO/#\~/$HOME}"
	[[ -d $COPY_TO ]] || die "COPY_TO directory does not exist: $COPY_TO"
	COPY_TO=$(realpath -- "$COPY_TO")
fi

# WORK_DIR is deleted with rm -rf, so it must not be (or contain) anything worth keeping, and an
# existing non-empty WORK_DIR must carry the marker an earlier build left in it.
OUTPUT_DIR=$(realpath -m -- "$OUTPUT_DIR")
CACHE_DIR=$(realpath -m -- "$CACHE_DIR")
WORK_MARKER=.ev-zero-image-builder-work
path_within() { [[ $2 == "$1" || $2 == "$1"/* ]]; } # true if $2 is $1 or inside it
for keep in "$REPO_ROOT" "$SCRIPT_DIR" "$OUTPUT_DIR" "$CACHE_DIR" "$HOME" ${COPY_TO:+"$COPY_TO"}; do
	! path_within "$WORK_DIR" "$keep" || die "WORK_DIR ($WORK_DIR) must not be or contain $keep"
done
[[ ! -e $WORK_DIR || -d $WORK_DIR ]] || die "WORK_DIR ($WORK_DIR) exists and is not a directory"
if [[ -d $WORK_DIR && -n $(ls -A -- "$WORK_DIR") && ! -e $WORK_DIR/$WORK_MARKER ]]; then
	die "WORK_DIR ($WORK_DIR) is not empty and was not created by build-image.sh; choose another WORK_DIR"
fi

# --- Validate-only run (-n) ------------------------------------------------------
# No secrets: the Wi-Fi SSID, passwords and keys are only reported as set or not.
if ((DRY_RUN == 1)); then
	cat <<EOF
Configuration OK: $CONFIG
  hostname:          $IMAGE_HOSTNAME
  admin user:        $ADMIN_USER
  wifi profile:      $WIFI_PROFILE (password $([[ -n $WIFI_PSK ]] && echo set || echo "not set"), hidden $WIFI_HIDDEN, band $WIFI_BAND)
  wifi country:      $WIFI_COUNTRY
  timezone:          $TIMEZONE
  ssh:               $ENABLE_SSH (keys $n_keys, key-only $SSH_KEY_ONLY)
  passwordless sudo: $PASSWORDLESS_SUDO
  wifi watchdog:     $WIFI_WATCHDOG (target ${WIFI_WATCHDOG_TARGET:-default gateway}, reboot $WIFI_WATCHDOG_REBOOT)
  hw watchdog:       $ENABLE_HW_WATCHDOG
  disable bt:        $DISABLE_BT
  base image:        $BASE_IMAGE_URL
  base image sha256: ${BASE_IMAGE_SHA256:-not pinned}
  unsupported base:  $ALLOW_UNSUPPORTED_BASE
  output dir:        $OUTPUT_DIR
  cache dir:         $CACHE_DIR
  work dir:          $WORK_DIR
EOF
	exit 0
fi

# --- Host requirements -------------------------------------------------------
missing=()
for cmd in curl xz sfdisk losetup e2fsck resize2fs fstrim mountpoint findmnt chroot sha256sum openssl; do
	command -v "$cmd" >/dev/null 2>&1 || missing+=("$cmd")
done
((${#missing[@]} == 0)) || die "missing host tools: ${missing[*]}
  sudo apt install curl xz-utils fdisk util-linux e2fsprogs openssl qemu-user-static"

BOOT_FALLBACK=0
BOOT_STAGING=""
BOOT_FAT_LABEL=""
BOOT_FAT_UUID=""
BOOT_FAT_SPC=""
BOOT_FAT_RSVD=""
BOOT_FAT_HIDDEN=""
if ! kernel_has_vfat; then
	BOOT_FALLBACK=1
	fat_missing=()
	for cmd in blkid mdir mcopy mkfs.vfat fsck.vfat; do
		command -v "$cmd" >/dev/null 2>&1 || fat_missing+=("$cmd")
	done
	((${#fat_missing[@]} == 0)) || die "host kernel has no vfat driver and fallback tools are missing: ${fat_missing[*]}
  sudo apt install mtools dosfstools"
	warn "host kernel has no vfat driver; using mtools/dosfstools fallback for the FAT32 boot partition"
fi

# Never delete WORK_DIR while anything (including bind-mounted /dev) is mounted inside it.
if has_mounts_under "$WORK_DIR"; then
	die "something is still mounted under $WORK_DIR; unmount it (see 'findmnt | grep $WORK_DIR') and retry"
fi

# --- Resolve or build EV_ZERO_BIN (fail fast before image work) --------------
if [[ -n $EV_ZERO_BIN ]]; then
	EV_ZERO_BIN="${EV_ZERO_BIN/#\~/$HOME}"
	[[ -f $EV_ZERO_BIN ]] || die "EV_ZERO_BIN not found: $EV_ZERO_BIN"
else
	EV_ZERO_BIN="$REPO_ROOT/build/pi/ev-zero"
	if [[ ! -f $EV_ZERO_BIN ]]; then
		if [[ -n ${SUDO_USER:-} && $SUDO_USER != root ]] &&
			sudo -u "$SUDO_USER" bash -lc 'command -v go >/dev/null 2>&1'; then
			log "Building 32-bit ARM ev-zero binary as $SUDO_USER (make pi)"
			sudo -u "$SUDO_USER" bash -lc 'make -C "$1" pi' _ "$REPO_ROOT"
		elif command -v go >/dev/null 2>&1; then
			log "Building 32-bit ARM ev-zero binary (make pi)"
			make -C "$REPO_ROOT" pi
		else
			die "EV_ZERO_BIN not found at $EV_ZERO_BIN and 'go' is not available; run 'make pi' first or set EV_ZERO_BIN"
		fi
	fi
fi
EV_ZERO_BIN=$(realpath -- "$EV_ZERO_BIN")
is_arm32_elf "$EV_ZERO_BIN" || die "$EV_ZERO_BIN is not a 32-bit ARM ELF executable (build with 'make pi')"

# --- Logging (root-only mode 0600; secrets are never echoed) -----------------
CREATED_OUTPUT_DIR=0
[[ -d $OUTPUT_DIR ]] || CREATED_OUTPUT_DIR=1
mkdir -p "$OUTPUT_DIR"
LOG_FILE="$OUTPUT_DIR/build-$(date +%Y%m%d-%H%M%S).log"
(
	umask 077
	: >"$LOG_FILE"
)
exec > >(tee "$LOG_FILE") 2>&1

# --- Cleanup (runs on success, failure, and Ctrl-C) --------------------------
ROOT=""
LOOP=""
WORK_DIR_CREATED=0

unmount_all() {
	[[ -n $ROOT ]] || return 0
	local p m rc=0
	for p in /proc/[0-9]*; do
		if [[ $(readlink "$p/root" 2>/dev/null) == "$ROOT" ]]; then
			kill -9 "${p#/proc/}" 2>/dev/null || true
		fi
	done
	for m in dev/pts dev sys proc boot/firmware ""; do
		if mountpoint -q "$ROOT/$m"; then
			umount "$ROOT/$m" || umount -l "$ROOT/$m" || rc=1
		fi
	done
	if ((rc == 0)); then
		ROOT=""
	fi
	return "$rc"
}

cleanup() {
	trap - ERR
	set +e
	local unmount_ok=1 loop_ok=1
	if ! unmount_all; then
		unmount_ok=0
	fi
	if [[ -n $LOOP ]]; then
		if losetup -d "$LOOP"; then
			LOOP=""
		else
			loop_ok=0
		fi
	fi
	if [[ $WORK_DIR_CREATED -eq 1 && $unmount_ok -eq 1 && $loop_ok -eq 1 ]]; then
		if [[ -n $WORK_DIR && $WORK_DIR == /* && $WORK_DIR != / && $WORK_DIR != "$HOME" && $WORK_DIR != /root && $WORK_DIR != /tmp && $WORK_DIR != /var/tmp ]] &&
			[[ -e $WORK_DIR/$WORK_MARKER ]] && ! has_mounts_under "$WORK_DIR"; then
			rm -rf "$WORK_DIR"
		else
			warn "leaving $WORK_DIR in place because mounts may still be active"
		fi
	fi
}
trap cleanup EXIT
trap 'die "build failed at line $LINENO"' ERR

# shellcheck source-path=SCRIPTDIR source=verify-image.sh
source "$SCRIPT_DIR/verify-image.sh"

# --- Base image --------------------------------------------------------------
log "Resolving base image from $BASE_IMAGE_URL"
BASE_URL=$(curl -sSfIL -o /dev/null -w '%{url_effective}' "$BASE_IMAGE_URL")
BASE_NAME=$(basename "$BASE_URL")
BASE_XZ="$CACHE_DIR/$BASE_NAME"
echo "Base image: $BASE_NAME"

CREATED_CACHE_DIR=0
DOWNLOADED_BASE_XZ=0
[[ -d $CACHE_DIR ]] || CREATED_CACHE_DIR=1
mkdir -p "$CACHE_DIR"
EXPECTED_SHA=$(curl -sSfL "$BASE_URL.sha256" | awk '{print $1}')
[[ $EXPECTED_SHA =~ ^[0-9a-fA-F]{64}$ ]] || die "could not read SHA-256 checksum for $BASE_NAME"
EXPECTED_SHA=${EXPECTED_SHA,,}
if [[ -n $BASE_IMAGE_SHA256 && $EXPECTED_SHA != "$BASE_IMAGE_SHA256" ]]; then
	die "$BASE_NAME has SHA-256 $EXPECTED_SHA, not the pinned BASE_IMAGE_SHA256 ($BASE_IMAGE_SHA256).
  The _latest download has probably moved on: pin BASE_IMAGE_URL to that release, or update BASE_IMAGE_SHA256."
fi
if [[ -f $BASE_XZ ]] && [[ $(sha256sum "$BASE_XZ" | awk '{print $1}') == "$EXPECTED_SHA" ]]; then
	echo "Using cached download: $BASE_XZ"
else
	log "Downloading $BASE_NAME"
	curl -fL --retry 3 -o "$BASE_XZ.part" "$BASE_URL"
	[[ $(sha256sum "$BASE_XZ.part" | awk '{print $1}') == "$EXPECTED_SHA" ]] ||
		die "checksum mismatch for $BASE_NAME"
	mv "$BASE_XZ.part" "$BASE_XZ"
	DOWNLOADED_BASE_XZ=1
fi

log "Unpacking and growing the image by ${GROW_MB} MB"
rm -rf "$WORK_DIR"
(
	umask 077
	mkdir -p "$WORK_DIR/root"
	: >"$WORK_DIR/$WORK_MARKER"
)
WORK_DIR_CREATED=1
IMG="$WORK_DIR/ev-zero.img"
(
	umask 077
	xz -dc -T0 "$BASE_XZ" >"$IMG"
)
if ((GROW_MB > 0)); then
	truncate -s "+${GROW_MB}M" "$IMG"
	echo ', +' | sfdisk -q -N 2 "$IMG"
fi

# --- Mount -------------------------------------------------------------------
log "Mounting the image"
LOOP=$(losetup --show -fP "$IMG")
for _ in {1..20}; do
	[[ -b ${LOOP}p2 ]] && break
	sleep 0.25
done
[[ -b ${LOOP}p2 ]] || die "partition devices for $LOOP did not appear"

rc=0
e2fsck -fy "${LOOP}p2" >/dev/null || rc=$?
((rc <= 1)) || die "e2fsck failed on the root filesystem ($rc)"
resize2fs "${LOOP}p2"

ROOT="$WORK_DIR/root"
mount "${LOOP}p2" "$ROOT"
if ((BOOT_FALLBACK == 0)); then
	mount "${LOOP}p1" "$ROOT/boot/firmware"
else
	BOOT_FAT_TYPE=$(blkid -o value -s TYPE "${LOOP}p1" 2>/dev/null || true)
	[[ $BOOT_FAT_TYPE == vfat ]] || die "expected vfat boot partition on ${LOOP}p1, got '${BOOT_FAT_TYPE:-unknown}'"
	BOOT_FAT_LABEL=$(blkid -o value -s LABEL "${LOOP}p1" 2>/dev/null || true)
	BOOT_FAT_UUID=$(blkid -o value -s UUID "${LOOP}p1" 2>/dev/null || true)
	IFS=: read -r BOOT_FAT_SPC BOOT_FAT_RSVD BOOT_FAT_HIDDEN < <(boot_fat_read_bpb "${LOOP}p1")
	BOOT_STAGING="$WORK_DIR/boot"
	mkdir -m 0755 "$BOOT_STAGING"
	log "Extracting boot partition from ${LOOP}p1 via mtools (host kernel lacks vfat)"
	boot_fat_extract "${LOOP}p1" "$BOOT_STAGING"
	mount --bind "$BOOT_STAGING" "$ROOT/boot/firmware"
fi
mount -t proc proc "$ROOT/proc"
mount -t sysfs sysfs "$ROOT/sys"
mount --bind /dev "$ROOT/dev"
mount --bind /dev/pts "$ROOT/dev/pts"

# --- Base release ------------------------------------------------------------
# Read VERSION_CODENAME as text; os-release is never sourced. It is normally a relative link to
# ../usr/lib/os-release; an absolute one would point at the build host's file.
OS_RELEASE=$ROOT/etc/os-release
if [[ -L $OS_RELEASE && $(readlink -- "$OS_RELEASE") == /* ]]; then
	OS_RELEASE=$ROOT$(readlink -- "$OS_RELEASE")
fi
[[ -f $OS_RELEASE ]] || OS_RELEASE=$ROOT/usr/lib/os-release
BASE_RELEASE=$(sed -n 's/^VERSION_CODENAME=//p' "$OS_RELEASE" 2>/dev/null | head -n 1 | tr -d "\"'")
[[ $BASE_RELEASE =~ ^[a-z]+$ ]] || BASE_RELEASE=unknown
log "Base image release: $BASE_RELEASE"
case $BASE_RELEASE in
bookworm | trixie) ;;
*)
	[[ $ALLOW_UNSUPPORTED_BASE == yes ]] ||
		die "base image release '$BASE_RELEASE' is not bookworm or trixie, the releases this builder accepts; set ALLOW_UNSUPPORTED_BASE=\"yes\" to try it anyway"
	warn "building on an untested base release ($BASE_RELEASE) because ALLOW_UNSUPPORTED_BASE=yes"
	;;
esac

# --- Emulation (32-bit ARM) --------------------------------------------------
arch_byte=$(od -An -tx1 -j18 -N1 "$ROOT/usr/bin/bash" | tr -d ' \n')
[[ $arch_byte == 28 ]] || die "base image is not 32-bit ARM (ELF machine byte: $arch_byte); Pi Zero W requires 32-bit Raspberry Pi OS Lite"

BINFMT_FILE=/proc/sys/fs/binfmt_misc/qemu-arm
if [[ ! -f $BINFMT_FILE ]] || ! grep -qx enabled "$BINFMT_FILE"; then
	die "qemu-arm emulation is not registered with binfmt_misc.
  sudo apt install qemu-user-static && sudo systemctl restart systemd-binfmt"
fi
QEMU_INTERP=$(awk '/^interpreter/ {print $2}' "$BINFMT_FILE")
QEMU_COPIED=""
# Without the F (fix-binary) flag the kernel resolves the interpreter inside the chroot.
if ! awk '/^flags/ {print $2}' "$BINFMT_FILE" | grep -q F; then
	[[ -x $QEMU_INTERP ]] || die "qemu-arm interpreter not found: $QEMU_INTERP"
	if ! is_static_elf "$QEMU_INTERP"; then
		die "binfmt_misc qemu-arm lacks the F (fix-binary) flag and $QEMU_INTERP is dynamically linked, so it cannot run inside the chroot.
  Install qemu-user-static (it registers qemu-arm with the F flag) and retry."
	fi
	install -D -m 0755 "$QEMU_INTERP" "$ROOT$QEMU_INTERP"
	QEMU_COPIED="$ROOT$QEMU_INTERP"
fi

# --- Prepare the chroot ------------------------------------------------------
log "Preparing the chroot"
SAVE="$WORK_DIR/saved"
mkdir -p "$SAVE"
cp -a "$ROOT/etc/resolv.conf" "$SAVE/resolv.conf"
rm -f "$ROOT/etc/resolv.conf"
cp -L /etc/resolv.conf "$ROOT/etc/resolv.conf"

# libarmmem preloading produces noise/errors under qemu.
if [[ -e $ROOT/etc/ld.so.preload ]]; then
	mv "$ROOT/etc/ld.so.preload" "$SAVE/ld.so.preload"
fi

# Prevent package maintainer scripts from starting services inside the chroot.
printf '#!/bin/sh\nexit 101\n' >"$ROOT/usr/sbin/policy-rc.d"
chmod 0755 "$ROOT/usr/sbin/policy-rc.d"

# Preserve pristine first-boot identity state so every card generates its own.
cp -a "$ROOT/etc/machine-id" "$SAVE/machine-id"
HAD_DBUS_ID=$([[ -e $ROOT/var/lib/dbus/machine-id || -L $ROOT/var/lib/dbus/machine-id ]] && echo yes || echo no)

BUILD_IN="$ROOT/tmp/ev-zero-build"
mkdir -p "$BUILD_IN"
chmod 0700 "$BUILD_IN"
cp "$SCRIPT_DIR/chroot-setup.sh" "$BUILD_IN/chroot-setup.sh"
chmod 0755 "$BUILD_IN/chroot-setup.sh"
if [[ -n $SSH_KEYS ]]; then
	(
		umask 077
		printf '%s\n' "$SSH_KEYS" >"$BUILD_IN/authorized_keys"
	)
fi
if [[ -n $WIFI_PSK ]]; then
	(
		umask 077
		printf '%s' "$WIFI_PSK" >"$BUILD_IN/wifi_psk"
	)
fi
if [[ -n $USER_PASSWORD ]]; then
	(
		umask 077
		openssl passwd -6 -stdin <<<"$USER_PASSWORD" >"$BUILD_IN/user_password_hash"
	)
fi

# --- Run OS setup inside the image -------------------------------------------
log "Running chroot OS setup"
chroot "$ROOT" /usr/bin/env -i \
	PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
	HOME=/root LANG=C.UTF-8 TERM=dumb DEBIAN_FRONTEND=noninteractive \
	IMAGE_HOSTNAME="$IMAGE_HOSTNAME" TIMEZONE="$TIMEZONE" LOCALE="$LOCALE" \
	ADMIN_USER="$ADMIN_USER" \
	WIFI_COUNTRY="$WIFI_COUNTRY" WIFI_SSID="$WIFI_SSID" \
	WIFI_HIDDEN="$WIFI_HIDDEN" WIFI_BAND="$WIFI_BAND" WIFI_POWER_SAVE="$WIFI_POWER_SAVE" \
	ENABLE_SSH="$ENABLE_SSH" DISABLE_BT="$DISABLE_BT" SLIM_IMAGE="$SLIM_IMAGE" \
	/bin/bash /tmp/ev-zero-build/chroot-setup.sh

# --- Restore first-boot state ------------------------------------------------
log "Restoring first-boot state"
rm -rf "$BUILD_IN"
rm -f "$ROOT/usr/sbin/policy-rc.d"
rm -f "$ROOT/etc/resolv.conf"
cp -a "$SAVE/resolv.conf" "$ROOT/etc/resolv.conf"
if [[ -e $SAVE/ld.so.preload ]]; then
	mv "$SAVE/ld.so.preload" "$ROOT/etc/ld.so.preload"
fi
cp -a "$SAVE/machine-id" "$ROOT/etc/machine-id"
if [[ $HAD_DBUS_ID == no ]]; then
	rm -f "$ROOT/var/lib/dbus/machine-id"
fi
rm -f "$ROOT"/etc/ssh/ssh_host_*
if [[ -n $QEMU_COPIED ]]; then
	rm -f "$QEMU_COPIED"
fi
rm -f "$ROOT/root/.bash_history"

# --- Install EV-Zero offline via deploy/install.sh ---------------------------
log "Installing EV-Zero into the image"
if [[ -n $NOISE_KEY ]]; then
	install -d -m 0700 -o 0 -g 0 "$ROOT/etc/ev-zero"
	(
		umask 077
		printf '%s\n' "$NOISE_KEY" >"$ROOT/etc/ev-zero/noise.key"
	)
	chown 0:0 "$ROOT/etc/ev-zero/noise.key"
	chmod 0600 "$ROOT/etc/ev-zero/noise.key"
fi

install_args=(
	--sd-root "$ROOT"
	--sd-boot "$ROOT/boot/firmware"
	--from "$REPO_ROOT/deploy"
	--bin "$EV_ZERO_BIN"
	--quiet-key
)
[[ $WIFI_POWER_SAVE == yes ]] && install_args+=(--keep-wifi-powersave)
[[ $WIFI_ROAMING == yes ]] && install_args+=(--keep-wifi-roaming)
[[ $DISABLE_BT == no ]] && install_args+=(--keep-bt)
if [[ $WIFI_WATCHDOG == no ]]; then
	install_args+=(--no-wifi-watchdog)
else
	[[ -z $WIFI_WATCHDOG_TARGET ]] || install_args+=(--wifi-watchdog-target "$WIFI_WATCHDOG_TARGET")
	if [[ $WIFI_WATCHDOG_REBOOT == yes ]]; then
		install_args+=(--wifi-watchdog-reboot)
	else
		install_args+=(--no-wifi-watchdog-reboot)
	fi
fi
if [[ $ENABLE_HW_WATCHDOG == yes ]]; then
	install_args+=(--hw-watchdog)
else
	install_args+=(--no-hw-watchdog)
fi
[[ -n $NTP_SERVER ]] && install_args+=(--ntp "$NTP_SERVER")
[[ $PERSISTENT_LOGS == yes ]] && install_args+=(--persistent-logs)

bash "$REPO_ROOT/deploy/install.sh" "${install_args[@]}"

EV_ZERO_VERSION=$("$EV_ZERO_BIN" version 2>/dev/null | awk 'NR == 1 { print $2 }' || true)
if [[ -z $EV_ZERO_VERSION || ! $EV_ZERO_VERSION =~ ^[A-Za-z0-9._+-]+$ ]]; then
	EV_ZERO_VERSION=$(git -C "$REPO_ROOT" describe --tags --always 2>/dev/null || echo "dev")
fi
SAFE_VERSION=$(printf '%s' "$EV_ZERO_VERSION" | tr -c 'A-Za-z0-9._-' '_')

WIFI_PSK_SET=$([[ -n $WIFI_PSK ]] && echo yes || echo no)

# Build facts for verify-image.sh and scripts/device-check.sh. Never put a secret here: the file
# is world-readable on the charger.
cat >"$ROOT/etc/ev-zero-image-release" <<EOF
# Written by EV-Zero build-image.sh. No secrets.
EV_ZERO_VERSION=$EV_ZERO_VERSION
BASE_IMAGE=$BASE_NAME
BASE_RELEASE=$BASE_RELEASE
BASE_IMAGE_SHA256=$EXPECTED_SHA
BUILD_DATE=$(date -u +%Y-%m-%dT%H:%M:%SZ)
IMAGE_HOSTNAME=$IMAGE_HOSTNAME
ADMIN_USER=$ADMIN_USER
WIFI_PROFILE=$WIFI_PROFILE
WIFI_PSK_SET=$WIFI_PSK_SET
WIFI_COUNTRY=$WIFI_COUNTRY
WIFI_BAND=$WIFI_BAND
WIFI_POWER_SAVE=$WIFI_POWER_SAVE
WIFI_ROAMING=$WIFI_ROAMING
RFKILL_SEED=$RFKILL_SEED
ENABLE_SSH=$ENABLE_SSH
SSH_KEYS=$n_keys
SSH_KEY_ONLY=$SSH_KEY_ONLY
PASSWORDLESS_SUDO=$PASSWORDLESS_SUDO
DISABLE_BT=$DISABLE_BT
SLIM_IMAGE=$SLIM_IMAGE
WIFI_WATCHDOG=$WIFI_WATCHDOG
WIFI_WATCHDOG_REBOOT=$WIFI_WATCHDOG_REBOOT
WIFI_WATCHDOG_TARGET=$WIFI_WATCHDOG_TARGET
ENABLE_HW_WATCHDOG=$ENABLE_HW_WATCHDOG
PERSISTENT_LOGS=$PERSISTENT_LOGS
EOF
chmod 0644 "$ROOT/etc/ev-zero-image-release"

# --- Post-install verification inside $ROOT ----------------------------------
log "Verifying the image contents"
# The release file must say what this config asked for, since verify_image_root trusts it.
vi_load_release "$ROOT/etc/ev-zero-image-release" || die "/etc/ev-zero-image-release was not written"
for k in ADMIN_USER WIFI_PROFILE WIFI_PSK_SET WIFI_COUNTRY WIFI_BAND WIFI_POWER_SAVE WIFI_ROAMING RFKILL_SEED ENABLE_SSH \
	SSH_KEY_ONLY PASSWORDLESS_SUDO DISABLE_BT WIFI_WATCHDOG WIFI_WATCHDOG_REBOOT WIFI_WATCHDOG_TARGET \
	ENABLE_HW_WATCHDOG BASE_RELEASE; do
	[[ ${VI_REL[$k]-} == "${!k}" ]] || die "/etc/ev-zero-image-release has $k='${VI_REL[$k]-}', but the build used '${!k}'"
done
[[ ${VI_REL[SSH_KEYS]-} == "$n_keys" ]] || die "/etc/ev-zero-image-release has the wrong SSH_KEYS count"
verify_image_root "$ROOT" "$ROOT/boot/firmware" || die "the image failed verification (see the verify-image lines above)"
IMAGE_NOISE_KEY=$(tr -d '[:space:]' <"$ROOT/etc/ev-zero/noise.key")
cmp -s "$REPO_ROOT/deploy/ev-zero-timesyncd-dispatcher.sh" "$ROOT/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd" ||
	die "the timesyncd dispatcher hook in the image differs from deploy/ev-zero-timesyncd-dispatcher.sh"
if [[ $WIFI_WATCHDOG == yes ]]; then
	cmp -s "$REPO_ROOT/deploy/ev-zero-wifi-watchdog.sh" "$ROOT/usr/local/share/ev-zero/ev-zero-wifi-watchdog.sh" ||
		die "the Wi-Fi watchdog in the image differs from deploy/ev-zero-wifi-watchdog.sh"
	wd_test=$REPO_ROOT/scripts/test-wifi-watchdog.sh
	if [[ -f $wd_test ]] && grep -q -- '--dropin' "$wd_test"; then
		log "Testing the rendered Wi-Fi watchdog settings"
		bash "$wd_test" --dropin "$ROOT/etc/systemd/system/ev-zero-wifi-watchdog.service.d/10-ev-zero.conf" ||
			die "scripts/test-wifi-watchdog.sh failed on the image's watchdog drop-in"
	fi
fi

# The slimmed packages are checked inside the image, by chroot-setup.sh.

# Discard freed blocks so they compress cleanly.
fstrim "$ROOT" || true
if ((BOOT_FALLBACK == 0)); then
	fstrim "$ROOT/boot/firmware" || true
fi

unmount_all
if ((BOOT_FALLBACK == 1)); then
	log "Writing boot partition back to ${LOOP}p1 via mtools and verifying FAT32"
	boot_fat_writeback "${LOOP}p1" "$BOOT_STAGING" "$BOOT_FAT_LABEL" "$BOOT_FAT_UUID" \
		"$BOOT_FAT_SPC" "$BOOT_FAT_RSVD" "$BOOT_FAT_HIDDEN"
fi
losetup -d "$LOOP"
LOOP=""

# --- Package -----------------------------------------------------------------
OUT_NAME="ev-zero_${SAFE_VERSION}_$(date +%Y%m%d)"
[[ -n $WIFI_SSID ]] && OUT_NAME+="_wifi"
OUT="$OUTPUT_DIR/$OUT_NAME.img.xz"
KEY_OUT="$OUTPUT_DIR/$OUT_NAME.noise.key"

log "Compressing to $OUT"
(
	umask 077
	xz -T0 "-$XZ_LEVEL" -c "$IMG" >"$OUT.part"
)
mv -f "$OUT.part" "$OUT"
(cd "$OUTPUT_DIR" && sha256sum "$OUT_NAME.img.xz" >"$OUT_NAME.img.xz.sha256")

(
	umask 077
	printf '%s\n' "$IMAGE_NOISE_KEY" >"$KEY_OUT"
)
chmod 0600 "$KEY_OUT"
rm -rf "$WORK_DIR"
WORK_DIR_CREATED=0

if [[ -n $COPY_TO ]]; then
	log "Copying image and checksum (not noise.key) to $COPY_TO"
	(
		umask 077
		cp "$OUT" "$COPY_TO/$OUT_NAME.img.xz"
	)
	cp "$OUT.sha256" "$COPY_TO/$OUT_NAME.img.xz.sha256"
	if [[ -n ${SUDO_UID:-} && -n ${SUDO_GID:-} ]]; then
		chown "$SUDO_UID:$SUDO_GID" "$COPY_TO/$OUT_NAME.img.xz" "$COPY_TO/$OUT_NAME.img.xz.sha256" 2>/dev/null || true
	fi
fi

if [[ -n ${SUDO_UID:-} && -n ${SUDO_GID:-} ]]; then
	chown "$SUDO_UID:$SUDO_GID" "$OUT" "$OUT.sha256" "$KEY_OUT" "$LOG_FILE"
	if [[ $CREATED_OUTPUT_DIR -eq 1 ]]; then
		chown "$SUDO_UID:$SUDO_GID" "$OUTPUT_DIR"
	fi
	if [[ $CREATED_CACHE_DIR -eq 1 ]]; then
		chown -R "$SUDO_UID:$SUDO_GID" "$CACHE_DIR"
	elif [[ $DOWNLOADED_BASE_XZ -eq 1 ]]; then
		chown "$SUDO_UID:$SUDO_GID" "$BASE_XZ"
	fi
fi

log "Done: $OUT"
echo "EV-Zero $EV_ZERO_VERSION on $BASE_NAME"
echo "Home Assistant Noise encryption key saved to: $KEY_OUT (mode 0600)"
echo "SECURITY WARNING: The image contains your ESPHome Noise key${WIFI_SSID:+ and Wi-Fi credentials}."
echo "Treat both the .img.xz image and the .noise.key file as secrets and never publish them."
echo "Flash with Raspberry Pi Imager: Choose OS > Use custom, and SKIP OS customisation."
