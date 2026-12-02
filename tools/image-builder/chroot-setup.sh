#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Runs inside the Raspberry Pi OS Lite (32-bit) image under qemu-arm on behalf
# of build-image.sh. Configuration arrives via environment variables and
# /tmp/ev-zero-build/.

set -Eeuo pipefail
umask 022

log() { printf '\n\033[1;36m>> [image] %s\033[0m\n' "$*"; }
warn() { printf '\033[1;33mWARNING: [image] %s\033[0m\n' "$*" >&2; }
die() { printf '\033[1;31mERROR: %s\033[0m\n' "$*" >&2; exit 1; }

BUILD=/tmp/ev-zero-build
APT_OPTS=(-y -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold)
CONFIG_TXT=/boot/firmware/config.txt

# Read secrets from mode-0600 files instead of env/argv so they never appear in /proc/*/cmdline.
WIFI_PSK=""
if [[ -f $BUILD/wifi_psk ]]; then
	IFS= read -r WIFI_PSK <"$BUILD/wifi_psk" || [[ -n $WIFI_PSK ]]
fi
USER_PASSWORD_HASH=""
if [[ -f $BUILD/user_password_hash ]]; then
	IFS= read -r USER_PASSWORD_HASH <"$BUILD/user_password_hash" || [[ -n $USER_PASSWORD_HASH ]]
fi

# Packages EV-Zero, Wi-Fi stability, or remote access rely on.
# The slim-down aborts if any removal would take one of these with it.
PROTECTED=(
	network-manager
	sudo
	openssh-server
	systemd-timesyncd
	avahi-daemon
	raspi-config
	raspberrypi-sys-mods
	tzdata-legacy
	iputils-ping
	iw
	wpasupplicant
	firmware-brcm80211
	wireless-regdb
	rfkill
	'linux-image-*'
)

check_removals() {
	local pkg pat
	for pkg in $(apt-get -s "$@" | awk '$1 == "Purg" || $1 == "Remv" {print $2}'); do
		for pat in "${PROTECTED[@]}"; do
			# shellcheck disable=SC2053  # $pat is intentionally a glob pattern
			[[ $pkg == $pat ]] && die "apt-get $* would remove protected package '$pkg'"
		done
	done
	return 0
}

# BEGIN set_config
set_config() {
	local key="$1" val="$2" tmp rc=3
	if [[ -f $CONFIG_TXT ]]; then
		tmp=$(mktemp "$CONFIG_TXT.ev-zero.XXXXXX") || return 1
		rc=0
		awk -v key="$key" -v val="$val" '
			BEGIN { active = 1; found = 0 }
			{
				cr = ($0 ~ /\r$/) ? "\r" : ""
				sub(/\r$/, "")
				if ($0 ~ /^[[:space:]]*\[[^]]*\][[:space:]]*(#.*)?$/) {
					s = $0
					sub(/^[[:space:]]*\[/, "", s)
					sub(/\].*$/, "", s)
					s = tolower(s)
					active = (s == "all" || s == "pi0" || s == "pi0w")
					print $0 cr
					next
				}
				if (active) {
					t = $0
					sub(/^[[:space:]]+/, "", t)
					if (index(t, key "=") == 1) {
						print key "=" val cr
						found = 1
						next
					}
				}
				print $0 cr
			}
			END { exit (found ? 0 : 3) }
		' "$CONFIG_TXT" >"$tmp" || rc=$?
		if ((rc == 0)); then
			chmod --reference="$CONFIG_TXT" "$tmp" 2>/dev/null || true
			mv -f "$tmp" "$CONFIG_TXT"
			return 0
		fi
		rm -f "$tmp"
		((rc == 3)) || return "$rc"
	fi
	if [[ -s $CONFIG_TXT && -n $(tail -c 1 "$CONFIG_TXT") ]]; then
		printf '\n' >>"$CONFIG_TXT"
	fi
	printf '\n[all]\n%s=%s\n' "$key" "$val" >>"$CONFIG_TXT"
}
# END set_config

# nm_state_set KEY VALUE sets one [main] key of NetworkManager.state and keeps the others.
nm_state_set() {
	local f=/var/lib/NetworkManager/NetworkManager.state
	mkdir -p /var/lib/NetworkManager
	if [[ -f $f ]] && grep -q "^$1=" "$f"; then
		sed -i "s/^$1=.*/$1=$2/" "$f"
	elif [[ -f $f ]] && grep -qx '\[main\]' "$f"; then
		sed -i "/^\[main\]\$/a $1=$2" "$f"
	else
		printf '[main]\n%s=%s\n' "$1" "$2" >>"$f"
	fi
}

# sshd_effective_check confirms what sshd will really do for the admin user, with the image's
# own sshd_config and drop-ins and a throwaway host key (the image's keys are made on first boot).
sshd_effective_check() {
	local key_only=$1 tmp out made_run=0
	[[ -x /usr/sbin/sshd ]] || die "/usr/sbin/sshd is missing although ENABLE_SSH=yes"
	[[ -d /run/sshd ]] || made_run=1
	mkdir -p /run/sshd
	tmp=$(mktemp -d)
	ssh-keygen -q -t ed25519 -N '' -C ev-zero-build-check -f "$tmp/host_key" >/dev/null
	out=$(/usr/sbin/sshd -T -h "$tmp/host_key" -C "user=$ADMIN_USER,host=localhost,addr=127.0.0.1") ||
		die "sshd -T rejected the image's SSH configuration"
	rm -rf "$tmp"
	((made_run == 0)) || rmdir /run/sshd 2>/dev/null || true
	grep -qx 'pubkeyauthentication yes' <<<"$out" || die "sshd would not accept public keys for $ADMIN_USER"
	if [[ $key_only == yes ]]; then
		grep -qx 'passwordauthentication no' <<<"$out" || die "sshd would still accept passwords for $ADMIN_USER"
		grep -qx 'kbdinteractiveauthentication no' <<<"$out" ||
			die "sshd would still accept keyboard-interactive login for $ADMIN_USER"
	fi
	log "sshd effective settings checked (key-only: $key_only)"
}

# --- Check the Wi-Fi country (before the long upgrade) -------------------------
iso_tab=/usr/share/zoneinfo/iso3166.tab
[[ -f $iso_tab ]] || die "$iso_tab is missing, so WIFI_COUNTRY cannot be checked"
awk -F'\t' -v cc="$WIFI_COUNTRY" '$1 == cc { found = 1 } END { exit !found }' "$iso_tab" ||
	die "WIFI_COUNTRY '$WIFI_COUNTRY' is not an ISO 3166 country code (see $iso_tab; the United Kingdom is GB)"

# --- Update package lists ----------------------------------------------------
log "Updating package lists"
apt-get update

# Trixie's initramfs.conf defaults to MODULES=dep, which inspects /sys for the running kernel
# (the build host inside chroot, not the Pi) and fails during slim-down or full-upgrade rebuilds.
INITRAMFS_CHROOT_CONF=/etc/initramfs-tools/conf.d/99-ev-zero-chroot-modules.conf
cleanup_chroot_temp() {
	rm -f "$INITRAMFS_CHROOT_CONF"
}
trap cleanup_chroot_temp EXIT
if [[ -f /etc/initramfs-tools/initramfs.conf ]] &&
	grep -Eq '^[[:space:]]*MODULES=dep([[:space:]]|#|$)' /etc/initramfs-tools/initramfs.conf; then
	log "Temporarily overriding MODULES=dep to MODULES=most for chroot initramfs updates"
	mkdir -p /etc/initramfs-tools/conf.d
	printf '# Temporary chroot override written by EV-Zero chroot-setup.sh.\nMODULES=most\n' >"$INITRAMFS_CHROOT_CONF"
	chmod 0644 "$INITRAMFS_CHROOT_CONF"
fi

# Prevent autoremove from purging auto-installed Wi-Fi runtime dependencies.
for pkg in wpasupplicant firmware-brcm80211 wireless-regdb rfkill; do
	if [[ $(dpkg-query -W -f='${db:Status-Status}' "$pkg" 2>/dev/null || true) == installed ]]; then
		apt-mark manual "$pkg" >/dev/null
	fi
done

# --- Slim down ---------------------------------------------------------------
if [[ $SLIM_IMAGE == yes ]]; then
	log "Removing unnecessary packages"
	candidates=(rpi-connect-lite man-db modemmanager triggerhappy)
	if [[ $DISABLE_BT == yes ]]; then
		candidates+=(bluez pi-bluetooth)
	fi
	remove=()
	for pkg in "${candidates[@]}"; do
		if [[ $(dpkg-query -W -f='${db:Status-Status}' "$pkg" 2>/dev/null || true) == installed ]]; then
			remove+=("$pkg")
		fi
	done
	if ((${#remove[@]} > 0)); then
		echo "Removing: ${remove[*]}"
		check_removals purge "${remove[@]}"
		apt-get "${APT_OPTS[@]}" purge "${remove[@]}"
	fi
	check_removals autoremove --purge
	apt-get "${APT_OPTS[@]}" autoremove --purge

	log "Disabling background apt timers"
	systemctl disable apt-daily.timer apt-daily-upgrade.timer 2>/dev/null || true

	log "Disabling audio and camera/display auto-detection in config.txt"
	set_config dtparam=audio off
	set_config camera_auto_detect 0
	set_config display_auto_detect 0
fi

# --- Full OS upgrade ---------------------------------------------------------
log "Upgrading all packages (runs under qemu-arm; expect 15-45 minutes)"
apt-get "${APT_OPTS[@]}" full-upgrade
check_removals autoremove --purge
apt-get "${APT_OPTS[@]}" autoremove --purge
rm -f "$INITRAMFS_CHROOT_CONF"

# --- Hostname, Wi-Fi country, timezone, locale -------------------------------
log "Configuring hostname '$IMAGE_HOSTNAME', timezone '$TIMEZONE', Wi-Fi country '$WIFI_COUNTRY'"
[[ -e /usr/share/zoneinfo/$TIMEZONE ]] || die "unknown timezone: $TIMEZONE"
raspi-config nonint do_hostname "$IMAGE_HOSTNAME"
# iw and rfkill would act on the build host's own radio, so they are no-ops for this call; the
# regulatory domain still lands in cmdline.txt for the Pi.
stubs=$BUILD/stubs
mkdir -p "$stubs"
printf '#!/bin/sh\nexit 0\n' >"$stubs/iw"
printf '#!/bin/sh\nexit 0\n' >"$stubs/rfkill"
chmod 0755 "$stubs/iw" "$stubs/rfkill"
PATH="$stubs:$PATH" raspi-config nonint do_wifi_country "$WIFI_COUNTRY" || die "invalid Wi-Fi country: $WIFI_COUNTRY"
rm -rf "$stubs"
raspi-config nonint do_change_timezone "$TIMEZONE"
if [[ -n $LOCALE ]]; then
	raspi-config nonint do_change_locale "$LOCALE"
fi

cmdline=/boot/firmware/cmdline.txt
grep -Eq "(^|[[:space:]])cfg80211\.ieee80211_regdom=$WIFI_COUNTRY([[:space:]]|\$)" "$cmdline" ||
	die "raspi-config did not set cfg80211.ieee80211_regdom=$WIFI_COUNTRY in $cmdline"

line=$(tr '\r\n' '  ' <"$cmdline")
read -r -a toks <<<"$line"
cleaned=()
has_one=0
need_rewrite=0
for tok in "${toks[@]}"; do
	if [[ $tok == rfkill.default_state=1 ]]; then
		if ((has_one == 0)); then
			cleaned+=("$tok")
			has_one=1
		else
			need_rewrite=1
		fi
		continue
	elif [[ $tok == rfkill.default_state=* ]]; then
		need_rewrite=1
		continue
	fi
	cleaned+=("$tok")
done
if ((has_one == 0)); then
	cleaned+=(rfkill.default_state=1)
	need_rewrite=1
fi
if ((need_rewrite == 1)); then
	printf '%s\n' "${cleaned[*]}" >"$cmdline.ev-zero-new"
	chmod --reference="$cmdline" "$cmdline.ev-zero-new" 2>/dev/null || true
	mv -f "$cmdline.ev-zero-new" "$cmdline"
fi

# The radio must not start soft-blocked. systemd-rfkill restores /var/lib/systemd/rfkill/*:wlan on
# boot. raspi-config writes 0 to each of those files with an unquoted glob; in a fresh image none
# exist, so it creates a file literally named '*:wlan' instead. Remove that, and seed the Pi Zero W's
# radio (platform-20300000.mmcnr), any existing *:wlan entry, and generic wlan with 0 (unblocked).
# /etc/modprobe.d/zz-ev-zero-rfkill.conf is owned by deploy/install.sh.
rfkill_dir=/var/lib/systemd/rfkill
rm -f "$rfkill_dir/*:wlan"
install -d -m 0755 "$rfkill_dir"
for f in "$rfkill_dir"/*:wlan; do
	[[ -f $f ]] && printf '0\n' >"$f"
done
printf '0\n' >"$rfkill_dir/platform-20300000.mmcnr:wlan"
printf '0\n' >"$rfkill_dir/wlan"
chmod 0644 "$rfkill_dir"/*:wlan "$rfkill_dir/wlan"

# NetworkManager must not start with Wi-Fi or networking turned off; keep its other keys.
nm_state_set WirelessEnabled true
nm_state_set NetworkingEnabled true

# --- Wi-Fi profile -----------------------------------------------------------
if [[ -n $WIFI_SSID ]]; then
	log "Adding NetworkManager Wi-Fi profile"
	nm_args=(
		type wifi
		con-name custom-wifi
		ifname wlan0
		ssid "$WIFI_SSID"
		connection.autoconnect yes
		connection.autoconnect-retries 0
		wifi.hidden "$WIFI_HIDDEN"
	)
	case $WIFI_BAND in
	2.4) nm_args+=(wifi.band bg) ;;
	any) ;;
	*) die "unsupported WIFI_BAND '$WIFI_BAND': the Pi Zero W only supports 2.4 GHz ('2.4' or 'any')" ;;
	esac
	if [[ $WIFI_POWER_SAVE == no ]]; then
		nm_args+=(wifi.powersave 2)
	fi
	mkdir -p /etc/NetworkManager/system-connections
	conn=/etc/NetworkManager/system-connections/custom-wifi.nmconnection
	(
		umask 077
		nmcli --offline connection add "${nm_args[@]}" >"$conn"
		if [[ -n $WIFI_PSK ]]; then
			# Inject PSK directly so it never appears on nmcli's command line.
			psk_escaped=${WIFI_PSK//\\/\\\\}
			if [[ $psk_escaped == " "* ]]; then
				psk_escaped="\\s${psk_escaped# }"
			fi
			printf '\n[wifi-security]\nkey-mgmt=wpa-psk\npsk=%s\n' "$psk_escaped" >>"$conn"
		fi
	)
	chown 0:0 "$conn"
	chmod 0600 "$conn"
	if [[ $WIFI_BAND == 2.4 ]]; then
		grep -qx 'band=bg' "$conn" || die "Wi-Fi band=bg was not written to $conn"
	fi
	if [[ -n $WIFI_PSK ]]; then
		if [[ $(grep -cx '\[wifi-security\]' "$conn") -ne 1 ]] || ! grep -qx 'key-mgmt=wpa-psk' "$conn"; then
			die "the Wi-Fi security section was not written correctly to $conn"
		fi
	fi
else
	log "No WIFI_SSID configured; skipping Wi-Fi profile creation"
fi

# --- Admin user and SSH ------------------------------------------------------
install_ssh_keys() {
	local user=$1 home_dir=$2 grp
	[[ -f $BUILD/authorized_keys ]] || return 0
	grp=$(id -gn "$user")
	log "Installing SSH authorized_keys for $user"
	install -d -m 0700 -o "$user" -g "$grp" "$home_dir/.ssh"
	install -m 0600 -o "$user" -g "$grp" "$BUILD/authorized_keys" "$home_dir/.ssh/authorized_keys"
}

# set_admin_password sets the hash from build-image.sh via stdin (never argv, which other users on
# the build host can read with ps), or locks password login when there is none.
set_admin_password() {
	if [[ -n $USER_PASSWORD_HASH ]]; then
		printf '%s:%s\n' "$ADMIN_USER" "$USER_PASSWORD_HASH" | chpasswd -e
	else
		usermod -p '*' "$ADMIN_USER"
	fi
}

if id -u "$ADMIN_USER" >/dev/null 2>&1; then
	log "Configuring existing admin user '$ADMIN_USER'"
	usermod -s /bin/bash "$ADMIN_USER"
	set_admin_password
	user_home=$(getent passwd "$ADMIN_USER" | cut -d: -f6)
	install_ssh_keys "$ADMIN_USER" "$user_home"
	rm -f /boot/firmware/userconf.txt
elif id -u pi >/dev/null 2>&1; then
	# Rename now rather than through userconf.txt on first boot, so the result does not depend
	# on the base image's first-boot tooling (which differs between releases).
	log "Renaming the image's 'pi' user to '$ADMIN_USER'"
	[[ ! -e /home/$ADMIN_USER ]] || die "/home/$ADMIN_USER already exists; cannot rename 'pi'"
	usermod -l "$ADMIN_USER" pi
	if getent group pi >/dev/null 2>&1; then
		groupmod -n "$ADMIN_USER" pi
	fi
	usermod -d "/home/$ADMIN_USER" -m "$ADMIN_USER"
	usermod -s /bin/bash "$ADMIN_USER"
	for subf in /etc/subuid /etc/subgid; do
		if [[ -f $subf ]]; then
			sed -i "s/^pi:/$ADMIN_USER:/" "$subf"
		fi
	done
	if [[ -f /etc/sudoers.d/010_pi-nopasswd ]]; then
		sed -i -E "s/^pi([[:space:]])/$ADMIN_USER\1/" /etc/sudoers.d/010_pi-nopasswd
		if command -v visudo >/dev/null 2>&1; then
			visudo -cf /etc/sudoers.d/010_pi-nopasswd || die "invalid /etc/sudoers.d/010_pi-nopasswd after the rename"
		fi
	fi
	set_admin_password
	install_ssh_keys "$ADMIN_USER" "/home/$ADMIN_USER"
	rm -f /boot/firmware/userconf.txt
else
	log "Creating admin user '$ADMIN_USER' directly (image has no pre-created 'pi' user)"
	extra_groups=()
	for g in adm dialout cdrom sudo audio video plugdev games users input render netdev gpio i2c spi; do
		if getent group "$g" >/dev/null 2>&1; then
			extra_groups+=("$g")
		fi
	done
	if ((${#extra_groups[@]} > 0)); then
		groups_csv=$(
			IFS=,
			printf '%s' "${extra_groups[*]}"
		)
		useradd -m -s /bin/bash -G "$groups_csv" "$ADMIN_USER"
	else
		useradd -m -s /bin/bash "$ADMIN_USER"
	fi
	set_admin_password
	install_ssh_keys "$ADMIN_USER" "/home/$ADMIN_USER"
	rm -f /boot/firmware/userconf.txt
fi

# The user is fully set up, so the base image's first-boot user wizard and its SSH banner
# ("SSH may not work until a valid user has been set up") must not run. Enable local console login.
systemctl disable userconfig.service 2>/dev/null || true
if [[ -f /usr/lib/systemd/system/getty@.service || -f /lib/systemd/system/getty@.service ]]; then
	systemctl enable getty@tty1.service
fi
rm -f /etc/ssh/sshd_config.d/rename_user.conf

# build-image.sh removes the SSH host keys so every card gets its own. Always install a fallback
# first-boot generator ordered after any stock generator so SSH always has host keys.
if command -v ssh-keygen >/dev/null 2>&1; then
	log "Adding first-boot SSH host key generator"
	cat >/etc/systemd/system/ev-zero-ssh-hostkeys.service <<'EOF'
# Written by EV-Zero image builder: generate missing SSH host keys on first boot.
[Unit]
Description=EV-Zero: generate missing SSH host keys
ConditionPathExistsGlob=!/etc/ssh/ssh_host_*_key
After=regenerate_ssh_host_keys.service sshd-keygen.service
Before=ssh.service

[Service]
Type=oneshot
ExecStart=/usr/bin/ssh-keygen -A

[Install]
WantedBy=multi-user.target
EOF
	chmod 0644 /etc/systemd/system/ev-zero-ssh-hostkeys.service
	systemctl enable ev-zero-ssh-hostkeys.service
fi

# --- First-boot timeouts and SSH keygen ordering (Pi Zero W single core) -----
# Raise the systemd device timeout so first-boot work cannot trip boot-firmware.mount into
# emergency mode, keep stock SSH host key regeneration out of early boot, and give the first-boot
# oneshots that commit the machine-id and create system accounts time to finish.
log "Raising DefaultDeviceTimeoutSec to 5min"
mkdir -p /etc/systemd/system.conf.d
cat >/etc/systemd/system.conf.d/90-ev-zero-device-timeout.conf <<'EOF'
# Written by EV-Zero image builder: a Pi Zero W's first boot (filesystem growth, swap file, SSH host
# keys) can hold systemd-udevd back past 90 s; the device timeout then fails boot-firmware.mount
# and leaves the charger in emergency mode.
[Manager]
DefaultDeviceTimeoutSec=5min
EOF
chmod 0644 /etc/systemd/system.conf.d/90-ev-zero-device-timeout.conf

if [[ -f /usr/lib/systemd/system/regenerate_ssh_host_keys.service || -f /lib/systemd/system/regenerate_ssh_host_keys.service ]]; then
	log "Ordering regenerate_ssh_host_keys.service after sysinit.target (Nice=19)"
	mkdir -p /etc/systemd/system/regenerate_ssh_host_keys.service.d
	cat >/etc/systemd/system/regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf <<'EOF'
# Written by EV-Zero image builder: make first-boot SSH key generation wait until early boot
# (udev, local file systems, swap/zram) is done instead of competing with it on the single core.
[Unit]
After=sysinit.target

[Service]
Nice=19
EOF
	chmod 0644 /etc/systemd/system/regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf
fi

# On a real Pi Zero W first boot, systemd-machine-id-commit.service (90 s) and systemd-sysusers.service
# timed out while early boot was busy on the SD card. A killed machine-id commit leaves the ID only in
# /run, so the next boot is a first boot again with a new machine-id. Give both 5 minutes to start.
for unit in systemd-machine-id-commit.service systemd-sysusers.service; do
	[[ -f /usr/lib/systemd/system/$unit || -f /lib/systemd/system/$unit ]] || continue
	log "Raising $unit start timeout to 5min"
	mkdir -p "/etc/systemd/system/$unit.d"
	cat >"/etc/systemd/system/$unit.d/50-ev-zero-first-boot-timeout.conf" <<'EOF'
# Written by EV-Zero image builder: a Pi Zero W's first boot can keep this oneshot waiting on the SD
# card past systemd's default timeout; it is killed and fails, leaving its work undone.
[Service]
TimeoutStartSec=5min
EOF
	chmod 0644 "/etc/systemd/system/$unit.d/50-ev-zero-first-boot-timeout.conf"
done

if [[ -z $USER_PASSWORD_HASH ]]; then
	log "Configuring passwordless sudo for '$ADMIN_USER' (password login is locked)"
	mkdir -p /etc/sudoers.d
	(
		umask 077
		printf '%s ALL=(ALL) NOPASSWD: ALL\n' "$ADMIN_USER" >/etc/sudoers.d/010_ev-zero-admin
	)
	chown 0:0 /etc/sudoers.d/010_ev-zero-admin
	chmod 0440 /etc/sudoers.d/010_ev-zero-admin
	if command -v visudo >/dev/null 2>&1; then
		visudo -cf /etc/sudoers.d/010_ev-zero-admin || die "invalid sudoers drop-in /etc/sudoers.d/010_ev-zero-admin"
	fi
fi

# --- First-boot services that would undo the setup ----------------------------
# Trixie images can carry cloud-init, systemd-firstboot and netplan; Imager customisation drives
# them. The image is already configured, so they must not rename users or rewrite the network.
if [[ -d /etc/cloud ]]; then
	log "Disabling cloud-init"
	: >/etc/cloud/cloud-init.disabled
	chmod 0644 /etc/cloud/cloud-init.disabled
fi
if [[ -f /usr/lib/systemd/system/systemd-firstboot.service || -f /lib/systemd/system/systemd-firstboot.service ]]; then
	systemctl mask systemd-firstboot.service
fi
for unit in systemd-networkd.service systemd-networkd.socket systemd-networkd-wait-online.service; do
	if systemctl -q is-enabled "$unit" 2>/dev/null; then
		log "Disabling $unit (NetworkManager manages the network)"
		systemctl disable "$unit"
	fi
done
log "Enabling NetworkManager-dispatcher.service"
systemctl enable NetworkManager-dispatcher.service
for f in /etc/netplan/*.yaml; do
	[[ -f $f ]] || continue
	! grep -Eq '^[[:space:]]*wifis:' "$f" ||
		die "$f defines Wi-Fi networks (wifis:); the image's NetworkManager profile would conflict with it"
done

# --- SSH ---------------------------------------------------------------------
# 00- sorts first, and sshd keeps the first value it reads for each setting, so no later drop-in
# (the old 99- name lost to Raspberry Pi OS's own files) can turn password login back on.
SSHD_DROPIN=/etc/ssh/sshd_config.d/00-ev-zero-ssh.conf
rm -f /etc/ssh/sshd_config.d/99-ev-zero-ssh.conf
if [[ $ENABLE_SSH == yes ]]; then
	log "Enabling SSH (ssh.service; ssh.socket off)"
	touch /boot/firmware/ssh
	systemctl enable ssh.service
	systemctl disable ssh.socket 2>/dev/null || true
	key_only=no
	if [[ -f $BUILD/authorized_keys && -z $USER_PASSWORD_HASH ]]; then
		key_only=yes
		log "Enforcing key-only SSH authentication"
		mkdir -p /etc/ssh/sshd_config.d
		cat >"$SSHD_DROPIN" <<'EOF'
# Written by EV-Zero image builder: key-only SSH authentication.
PasswordAuthentication no
KbdInteractiveAuthentication no
EOF
		chmod 0644 "$SSHD_DROPIN"
	else
		rm -f "$SSHD_DROPIN"
	fi
	sshd_effective_check "$key_only"
else
	log "Disabling SSH"
	rm -f /boot/firmware/ssh "$SSHD_DROPIN"
	systemctl disable ssh.service ssh.socket 2>/dev/null || true
fi

# With uninitialized /etc/machine-id, systemd 257 can apply preset-all on first boot using
# 90-systemd.preset. Pin our disabled/enabled choices ahead of it in 00-ev-zero.preset.
mkdir -p /etc/systemd/system-preset
{
	printf '# Written by EV-Zero image builder: keep unit states across first-boot preset-all.\n'
	printf 'disable userconfig.service\n'
	printf 'disable systemd-networkd.service\n'
	printf 'disable systemd-networkd.socket\n'
	printf 'disable systemd-networkd-wait-online.service\n'
	printf 'enable NetworkManager-dispatcher.service\n'
	printf 'disable ssh.socket\n'
	printf 'enable getty@tty1.service\n'
	if [[ -f /etc/systemd/system/ev-zero-ssh-hostkeys.service ]]; then
		printf 'enable ev-zero-ssh-hostkeys.service\n'
	fi
	if [[ $SLIM_IMAGE == yes ]]; then
		printf 'disable apt-daily.timer\n'
		printf 'disable apt-daily-upgrade.timer\n'
	fi
	if [[ $ENABLE_SSH == yes ]]; then
		printf 'enable ssh.service\n'
	else
		printf 'disable ssh.service\n'
	fi
} >/etc/systemd/system-preset/00-ev-zero.preset
chmod 0644 /etc/systemd/system-preset/00-ev-zero.preset

# --- Check the slim-down -----------------------------------------------------
if [[ $SLIM_IMAGE == yes ]]; then
	for pkg in "${candidates[@]}"; do
		if [[ $(dpkg-query -W -f='${db:Status-Status}' "$pkg" 2>/dev/null || true) == installed ]]; then
			die "slimmed package '$pkg' is still installed"
		fi
	done
fi

# --- Clean package caches ----------------------------------------------------
log "Cleaning apt package caches"
apt-get clean
rm -rf /var/lib/apt/lists/*
