#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Host tests for tools/image-builder (SPEC §13.3). No root, no network, no image: config checks
# through build-image.sh -n, the shared valid_ipv4 block, and verify-image.sh against a synthetic
# root filesystem and mutations of it. Run with: make test-scripts
#
# Addresses are RFC 5737 documentation addresses; keys and passwords are dummies.
set -euo pipefail

REPO=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
IB=$REPO/tools/image-builder
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
FAILS=0
PASSES=0

fail() {
	echo "FAIL: $*" >&2
	FAILS=$((FAILS + 1))
}
pass() { PASSES=$((PASSES + 1)); }
# check MSG CMD...: pass if CMD succeeds, else fail with MSG.
check() {
	local msg=$1
	shift
	if "$@"; then pass; else fail "$msg"; fi
}

# --- Syntax --------------------------------------------------------------------
for f in "$IB"/build-image.sh "$IB"/chroot-setup.sh "$IB"/verify-image.sh; do
	if bash -n "$f"; then pass; else fail "bash -n $f"; fi
done

# --- build-image.sh -n (validate only) ---------------------------------------
KEY='ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleKeyForTestsOnly test@example'
# cfg NAME [LINE]... writes a mode-0600 config: a working base, then the given overrides.
cfg() {
	local f=$T/$1.conf
	shift
	{
		echo 'WIFI_SSID="TestNet"'
		echo 'WIFI_PSK="my-wifi-password"'
		echo "SSH_AUTHORIZED_KEYS=\"$KEY\""
		echo "OUTPUT_DIR=\"$T/out\""
		echo "CACHE_DIR=\"$T/cache\""
		echo "WORK_DIR=\"$T/work\""
		printf '%s\n' "$@"
	} >"$f"
	chmod 600 "$f"
	printf '%s\n' "$f"
}
# dry NAME EXPECT_RC PATTERN [LINE]...: build-image.sh -n exits EXPECT_RC and prints PATTERN.
dry() {
	local name=$1 want=$2 pat=$3 f rc=0
	shift 3
	f=$(cfg "$name" "$@")
	bash "$IB/build-image.sh" -n -c "$f" >"$T/out.txt" 2>&1 || rc=$?
	if [[ $rc != "$want" ]]; then
		fail "dry-run $name: exit $rc, want $want"
		sed 's/^/    /' "$T/out.txt" >&2
	elif ! grep -qE -- "$pat" "$T/out.txt"; then
		fail "dry-run $name: output lacks /$pat/"
		sed 's/^/    /' "$T/out.txt" >&2
	else
		pass
	fi
}

dry good 0 '^Configuration OK'
dry no-secrets 0 'password set'
if grep -qE 'my-wifi-password|TestNet|AAAAC3' "$T/out.txt"; then fail "dry-run summary leaks a secret or the SSID"; else pass; fi
dry lockout 1 'nobody could log in' 'SSH_AUTHORIZED_KEYS=""' 'USER_PASSWORD=""'
dry password-only 0 'key-only no' 'SSH_AUTHORIZED_KEYS=""' "USER_PASSWORD='example-only'"
dry ssh-off 0 'ENABLE_SSH=no and USER_PASSWORD is empty' 'ENABLE_SSH="no"' 'SSH_AUTHORIZED_KEYS=""'
dry uk 1 'use GB for the United Kingdom' 'WIFI_COUNTRY="UK"'
dry uk-lower 1 'use GB for the United Kingdom' 'WIFI_COUNTRY="uk"'
dry gb-lower 0 'wifi country: +GB$' 'WIFI_COUNTRY="gb"'
dry country-bad 1 'two-letter country code' 'WIFI_COUNTRY="GBR"'
dry target-auto 0 'target default gateway' 'WIFI_WATCHDOG_TARGET="auto"'
dry target-ip 0 'target 198\.51\.100\.7' 'WIFI_WATCHDOG_TARGET="198.51.100.7"'
dry target-host 1 'hostnames are not supported' 'WIFI_WATCHDOG_TARGET="router.example"'
dry target-loopback 1 'unicast IPv4' 'WIFI_WATCHDOG_TARGET="127.0.0.1"'
dry target-no-wd 1 'cannot be set when WIFI_WATCHDOG=no' 'WIFI_WATCHDOG="no"' 'WIFI_WATCHDOG_TARGET="192.0.2.1"'
dry sha-bad 1 'BASE_IMAGE_SHA256 must be' 'BASE_IMAGE_SHA256="abc123"'
dry sha-good 0 'sha256: +[0-9a-f]{64}$' "BASE_IMAGE_SHA256=\"$(printf 'A%.0s' {1..64})\""
dry unsupported-bad 1 'ALLOW_UNSUPPORTED_BASE must be' 'ALLOW_UNSUPPORTED_BASE="maybe"'
dry band-5 1 'only supports 2.4 GHz' 'WIFI_BAND="5"'
dry hw-wd-default 0 'hw watchdog: +yes$'
dry hw-wd-off 0 'hw watchdog: +no$' 'ENABLE_HW_WATCHDOG="no"'
dry work-dir-empty 0 'work dir: .*/tools/image-builder/work$' 'WORK_DIR=""' 'CACHE_DIR=""'
dry cache-dir-empty 0 'cache dir: .*/tools/image-builder/cache$' 'WORK_DIR=""' 'CACHE_DIR=""'
dry work-dir-custom 0 'work dir: +/var/tmp/ev-zero-work$' 'WORK_DIR="/var/tmp/ev-zero-work"'
dry work-dir-var-tmp 1 'WORK_DIR must not be' 'WORK_DIR="/var/tmp"'
# The shipped example has no key or password yet, so it must stop on the SSH lockout.
f=$T/example.conf
cp "$IB/ev-zero-image.conf.example" "$f"
chmod 600 "$f"
if bash "$IB/build-image.sh" -n -c "$f" >"$T/out.txt" 2>&1; then
	fail "the unedited example config passed although nobody could log in"
else
	check "example config: wrong failure" grep -q 'nobody could log in' "$T/out.txt"
fi

f=$(cfg perms-group-write)
chmod 620 "$f"
if bash "$IB/build-image.sh" -n -c "$f" >"$T/out.txt" 2>&1; then
	fail "dry-run accepted a group-writable config"
elif grep -q 'can be changed by other users' "$T/out.txt"; then pass; else fail "dry-run perms: wrong message"; fi
f=$(cfg perms-readable)
chmod 644 "$f"
if bash "$IB/build-image.sh" -n -c "$f" >"$T/out.txt" 2>&1 && grep -q 'readable by other users' "$T/out.txt"; then
	pass
else
	fail "dry-run should accept a world-readable config with a warning"
fi
if ((EUID != 0)); then
	if bash "$IB/build-image.sh" -c "$(cfg needs-root)" >"$T/out.txt" 2>&1; then
		fail "a real build ran without root"
	elif grep -q 'requires root' "$T/out.txt"; then pass; else fail "non-root build: wrong message"; fi
fi
check "dry-run created output, work or cache directories" test ! -e "$T/out" -a ! -e "$T/work" -a ! -e "$T/cache"

# --- valid_ipv4: one block, the same everywhere ------------------------------
extract() { sed -n '/^# BEGIN valid_ipv4$/,/^# END valid_ipv4$/p' "$1"; }
ref=$(extract "$IB/build-image.sh")
check "build-image.sh has no '# BEGIN valid_ipv4' block" test -n "$ref"
for f in "$REPO/deploy/install.sh" "$REPO/deploy/ev-zero-wifi-watchdog.sh"; do
	check "valid_ipv4 in ${f#"$REPO"/} differs from build-image.sh" test "$(extract "$f")" == "$ref"
done
eval "$ref"
for ip in 192.0.2.1 198.51.100.254 203.0.113.10 1.2.3.4 223.255.255.255; do
	check "valid_ipv4 rejected $ip" valid_ipv4 "$ip"
done
for ip in '' 0.0.0.0 0.1.2.3 127.0.0.1 224.0.0.1 239.1.2.3 255.255.255.255 192.0.2.256 192.0.2 \
	192.0.2.1.5 192.0.02.1 ' 192.0.2.1' '192.0.2.1 ' 192.0.2.-1 router.example 2001:db8::1 '-c 1'; do
	if valid_ipv4 "$ip"; then fail "valid_ipv4 accepted '$ip'"; else pass; fi
done

# --- verify-image.sh against a synthetic root --------------------------------
# shellcheck source-path=SCRIPTDIR/../tools/image-builder source=verify-image.sh
source "$IB/verify-image.sh"
export VERIFY_IMAGE_ROOT_UID
VERIFY_IMAGE_ROOT_UID=$(id -u)
ME=$(id -u)

mk() { # mk PATH MODE CONTENT
	mkdir -p "$(dirname -- "$1")"
	printf '%b' "$3" >"$1"
	chmod "$2" "$1"
}
G=$T/good
B=$G/boot/firmware
S=$G/etc/systemd/system
mk "$G/etc/ev-zero-image-release" 644 "# test\nEV_ZERO_VERSION=0.0.0-test\nBASE_RELEASE=trixie\nADMIN_USER=admin\n\
WIFI_PROFILE=yes\nWIFI_PSK_SET=yes\nWIFI_COUNTRY=GB\nWIFI_BAND=2.4\nWIFI_POWER_SAVE=no\nWIFI_ROAMING=no\n\
RFKILL_SEED=platform-20300000.mmcnr:wlan\nENABLE_SSH=yes\nSSH_KEYS=1\nSSH_KEY_ONLY=yes\n\
PASSWORDLESS_SUDO=yes\nDISABLE_BT=yes\nWIFI_WATCHDOG=yes\nWIFI_WATCHDOG_REBOOT=yes\n\
WIFI_WATCHDOG_TARGET=192.0.2.1\nENABLE_HW_WATCHDOG=yes\n"
ln -s /usr/lib "$G/lib"
mk "$G/usr/local/bin/ev-zero" 755 '\x7fELF\x01\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x28\x00\x01\x00\x00\x00'
for u in ev-zero.service ev-zero-firstboot.service ev-zero-reboot.path ev-zero-reboot.service \
	ev-zero-wifi-watchdog.service ev-zero-wifi-watchdog.timer ev-zero-ssh-hostkeys.service; do
	mk "$S/$u" 644 '[Unit]\n'
done
mkdir -p "$S/multi-user.target.wants" "$S/timers.target.wants" "$S/sockets.target.wants" "$S/getty.target.wants"
for u in ev-zero.service ev-zero-firstboot.service ev-zero-reboot.path ev-zero-ssh-hostkeys.service; do
	ln -s "/etc/systemd/system/$u" "$S/multi-user.target.wants/$u"
done
ln -s /etc/systemd/system/ev-zero-wifi-watchdog.timer "$S/timers.target.wants/ev-zero-wifi-watchdog.timer"
mk "$G/usr/lib/systemd/system/getty@.service" 644 '[Unit]\n'
ln -s /usr/lib/systemd/system/getty@.service "$S/getty.target.wants/getty@tty1.service"
mk "$G/usr/local/share/ev-zero/firstboot-pending" 644 ''
mk "$G/usr/local/share/ev-zero/install.sh" 644 '#!/bin/bash\n'
mk "$G/usr/local/share/ev-zero/options" 644 'KEEP_BT=0\n'
mk "$G/usr/local/share/ev-zero/ev-zero-wifi-watchdog.sh" 755 '#!/bin/bash\n'
mk "$S/ev-zero-wifi-watchdog.service.d/10-ev-zero.conf" 644 \
	'[Service]\nEnvironment=WATCHDOG_ALLOW_REBOOT=yes\nEnvironment=WATCHDOG_TARGET=192.0.2.1\n'
mk "$G/etc/NetworkManager/conf.d/99-ev-zero-wifi.conf" 644 '[main]\nautoconnect-retries-default=0\nwifi.powersave=2\n'
mk "$G/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd" 755 '#!/bin/bash\n'
mk "$G/usr/lib/systemd/system/NetworkManager-dispatcher.service" 644 '[Unit]\n'
ln -s /usr/lib/systemd/system/NetworkManager-dispatcher.service "$S/dbus-org.freedesktop.nm-dispatcher.service"
mk "$G/etc/modprobe.d/rfkill_default.conf" 644 'options rfkill default_state=0\n'
mk "$G/etc/modprobe.d/zz-ev-zero-rfkill.conf" 644 'options rfkill default_state=1\n'
mk "$G/usr/lib/modprobe.d/rpi-brcmfmac.conf" 644 'options brcmfmac roamoff=1 feature_disable=0x282000\n'
mk "$G/etc/modprobe.d/zz-ev-zero-brcmfmac.conf" 644 'options brcmfmac roamoff=1\n'
mk "$G/usr/lib/systemd/system.conf.d/40-rpi-enable-watchdog.conf" 644 '[Manager]\nRuntimeWatchdogSec=1m\nRebootWatchdogSec=2m\n'
mk "$G/etc/systemd/system.conf.d/90-ev-zero-device-timeout.conf" 644 '[Manager]\nDefaultDeviceTimeoutSec=5min\n'
mk "$G/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf" 644 '[Manager]\nRuntimeWatchdogSec=1m\nRebootWatchdogSec=2m\n'
mk "$G/usr/lib/systemd/system/regenerate_ssh_host_keys.service" 644 '[Unit]\n'
mk "$S/regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf" 644 '[Unit]\nAfter=sysinit.target\n\n[Service]\nNice=19\n'
for u in systemd-machine-id-commit.service systemd-sysusers.service; do
	mk "$G/usr/lib/systemd/system/$u" 644 '[Service]\nType=oneshot\nTimeoutSec=90s\n'
	mk "$S/$u.d/50-ev-zero-first-boot-timeout.conf" 644 '[Service]\nTimeoutStartSec=5min\n'
done
mk "$G/etc/ev-zero/noise.key" 600 "$(head -c 32 /dev/urandom | base64)\n"
chmod 700 "$G/etc/ev-zero"
mk "$G/usr/bin/ping" 755 ''
mk "$G/usr/sbin/wpa_supplicant" 755 ''
mk "$G/usr/lib/firmware/regulatory.db-debian" 644 'regdb\n'
mkdir -p "$G/etc/alternatives"
ln -s /usr/lib/firmware/regulatory.db-debian "$G/etc/alternatives/regulatory.db"
ln -s /etc/alternatives/regulatory.db "$G/usr/lib/firmware/regulatory.db"
mk "$G/usr/lib/firmware/brcm/brcmfmac43430-sdio.bin.xz" 644 'fw\n'
mk "$G/usr/lib/firmware/brcm/brcmfmac43430-sdio.raspberrypi,model-zero-w.txt.xz" 644 'nvram\n'
mk "$G/boot/vmlinuz-6.18.0-rpi-v6" 644 'kernel-v6\n'
mk "$G/boot/initrd.img-6.18.0-rpi-v6" 644 'initrd-v6\n'
mk "$G/usr/lib/modules/6.18.0-rpi-v6/kernel/drivers/net/wireless/broadcom/brcm80211/brcmfmac/brcmfmac.ko.xz" 644 'ko\n'
mk "$B/bootcode.bin" 644 'bootcode\n'
mk "$B/start.elf" 644 'start\n'
mk "$B/fixup.dat" 644 'fixup\n'
mk "$B/kernel.img" 644 'kernel-v6\n'
mk "$B/initramfs" 644 'initrd-v6\n'
mk "$B/bcm2708-rpi-zero-w.dtb" 644 'early-watchdog\n'
mk "$B/overlays/disable-bt.dtbo" 644 'dtbo\n'
mk "$B/config.txt" 644 '[all]\ndtparam=spi=on\nenable_uart=1\n\n# Added by EV-Zero: disable Bluetooth\n[all]\ndtoverlay=disable-bt\n\n[all]\nenable_uart=0\n'
mk "$B/cmdline.txt" 644 'console=tty1 root=PARTUUID=00000000-02 rootfstype=ext4 rootwait cfg80211.ieee80211_regdom=GB rfkill.default_state=1\n'
mk "$B/ssh" 644 ''
mk "$G/var/lib/systemd/rfkill/platform-20300000.mmcnr:wlan" 644 '0\n'
mk "$G/var/lib/systemd/rfkill/wlan" 644 '0\n'
mk "$G/var/lib/NetworkManager/NetworkManager.state" 644 '[main]\nNetworkingEnabled=true\nWirelessEnabled=true\nWWANEnabled=true\n'
mk "$G/usr/lib/systemd/system/ssh.service" 644 '[Unit]\n'
mk "$G/usr/lib/systemd/system/ssh.socket" 644 '[Unit]\n'
ln -s /lib/systemd/system/ssh.service "$S/multi-user.target.wants/ssh.service"
mk "$G/etc/ssh/sshd_config" 644 'Include /etc/ssh/sshd_config.d/*.conf\n#PasswordAuthentication yes\nKbdInteractiveAuthentication no\n'
mk "$G/etc/ssh/sshd_config.d/00-ev-zero-ssh.conf" 644 'PasswordAuthentication no\nKbdInteractiveAuthentication no\n'
mk "$G/etc/ssh/sshd_config.d/50-cloud-init.conf" 644 'PasswordAuthentication yes\n'
mk "$G/bin/bash" 755 '#!/bin/sh\n'
mk "$G/usr/sbin/nologin" 755 '#!/bin/sh\n'
mk "$G/etc/shells" 644 '/bin/sh\n/bin/bash\n'
mk "$G/etc/passwd" 644 "root:x:0:0:root:/root:/bin/bash\nadmin:x:$ME:$ME::/srv/admin:/bin/bash\n"
mk "$G/etc/shadow" 600 'root:*:20000:0:99999:7:::\nadmin:*:20000:0:99999:7:::\n'
mk "$G/etc/subuid" 644 'admin:100000:65536\n'
mk "$G/etc/subgid" 644 'admin:100000:65536\n'
mk "$G/srv/admin/.ssh/authorized_keys" 600 "# keys\n$KEY\n"
chmod 700 "$G/srv/admin/.ssh"
mk "$G/etc/sudoers.d/010_ev-zero-admin" 440 'admin ALL=(ALL) NOPASSWD: ALL\n'
mk "$G/etc/machine-id" 444 'uninitialized\n'
mk "$G/etc/cloud/cloud-init.disabled" 644 ''
mk "$G/usr/lib/systemd/system/systemd-firstboot.service" 644 '[Unit]\n'
ln -s /dev/null "$S/systemd-firstboot.service"
mk "$G/usr/lib/systemd/system/hciuart.service" 644 '[Unit]\n'
ln -s /lib/systemd/system/hciuart.service "$S/multi-user.target.wants/hciuart.service"
mk "$S/hciuart.service.d/10-ev-zero.conf" 644 '[Unit]\nConditionPathExists=!/\n'
mk "$G/etc/systemd/system-preset/00-ev-zero.preset" 644 'disable userconfig.service\ndisable systemd-networkd.service\ndisable systemd-networkd.socket\ndisable systemd-networkd-wait-online.service\nenable NetworkManager-dispatcher.service\ndisable ssh.socket\nenable getty@tty1.service\nenable ev-zero-ssh-hostkeys.service\ndisable apt-daily.timer\ndisable apt-daily-upgrade.timer\nenable ssh.service\n'
mk "$G/etc/NetworkManager/system-connections/custom-wifi.nmconnection" 600 '[connection]\ntype=wifi\n\n[wifi]\nssid=TestNet\nband=bg\n\n[wifi-security]\nkey-mgmt=wpa-psk\npsk=example\n'
mk "$G/etc/netplan/90-default.yaml" 600 'network:\n  ethernets:\n    eth0:\n      dhcp4: true\n'

# vcase NAME EXPECT [SETUP]: copy the good root, run SETUP in it, and check the verdict. EXPECT is
# "ok" or an extended regex the failure output must match.
vcase() {
	local name=$1 want=$2 setup=${3:-} r=$T/case rc=0
	rm -rf "$r"
	cp -a "$G" "$r"
	if [[ -n $setup ]]; then
		(cd "$r" && eval "$setup") || {
			fail "verify $name: setup failed"
			return
		}
	fi
	verify_image_root "$r" "$r/boot/firmware" 2>"$T/verr" || rc=$?
	if [[ $want == ok ]]; then
		if ((rc == 0)); then
			pass
		else
			fail "verify $name: expected a pass"
			sed 's/^/    /' "$T/verr" >&2
		fi
	elif ((rc == 0)); then
		fail "verify $name: expected a failure matching /$want/"
	elif grep -qE -- "$want" "$T/verr"; then
		pass
	else
		fail "verify $name: failures do not match /$want/"
		sed 's/^/    /' "$T/verr" >&2
	fi
}
rel() { sed -i "s|^$1=.*|$1=$2|" etc/ev-zero-image-release; }

vcase good ok
vcase masked-hciuart ok 'rm -r etc/systemd/system/hciuart.service.d; rm etc/systemd/system/multi-user.target.wants/hciuart.service; ln -s /dev/null etc/systemd/system/hciuart.service'
vcase no-hciuart ok 'rm -r etc/systemd/system/hciuart.service.d etc/systemd/system/multi-user.target.wants/hciuart.service usr/lib/systemd/system/hciuart.service'
vcase no-cloud ok 'rm -r etc/cloud usr/lib/systemd/system/systemd-firstboot.service etc/systemd/system/systemd-firstboot.service'
# shellcheck disable=SC2016 # the $ signs are a literal crypt hash for sed
vcase password-login ok 'rel SSH_KEY_ONLY no; rel PASSWORDLESS_SUDO no; rm -f etc/ssh/sshd_config.d/00-ev-zero-ssh.conf etc/sudoers.d/010_ev-zero-admin; sed -i "s/^admin:\*/admin:\$6\$salt\$hash/" etc/shadow'
vcase ssh-off ok 'rel ENABLE_SSH no; rel SSH_KEY_ONLY no; rm boot/firmware/ssh etc/systemd/system/multi-user.target.wants/ssh.service etc/ssh/sshd_config.d/00-ev-zero-ssh.conf; sed -i "s/^enable ssh\.service/disable ssh.service/" etc/systemd/system-preset/00-ev-zero.preset'
vcase no-watchdog ok 'rel WIFI_WATCHDOG no; rm -r etc/systemd/system/ev-zero-wifi-watchdog.* etc/systemd/system/timers.target.wants/ev-zero-wifi-watchdog.timer'
vcase watchdog-no-target ok 'rel WIFI_WATCHDOG_TARGET ""; sed -i /WATCHDOG_TARGET/d etc/systemd/system/ev-zero-wifi-watchdog.service.d/10-ev-zero.conf'
vcase no-wifi-profile ok 'rel WIFI_PROFILE no; rm etc/NetworkManager/system-connections/custom-wifi.nmconnection'
vcase keep-bt ok 'rel DISABLE_BT no; sed -i "/disable-bt/d; s/enable_uart=0/enable_uart=1/" boot/firmware/config.txt; sed -i "s/^/console=serial0,115200 /" boot/firmware/cmdline.txt'

vcase no-release 'V1: /etc/ev-zero-image-release is missing' 'rm etc/ev-zero-image-release'
vcase release-key-missing 'V1: .* has no RFKILL_SEED' 'sed -i /RFKILL_SEED/d etc/ev-zero-image-release'
vcase bin-not-arm 'V1: .*not a 32-bit ARM' 'printf "\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x3e\x00" >usr/local/bin/ev-zero'
vcase bin-mode 'V1: /usr/local/bin/ev-zero mode' 'chmod 700 usr/local/bin/ev-zero'
vcase key-mode 'V1: .*noise.key is not root-owned mode 0600' 'chmod 644 etc/ev-zero/noise.key'
vcase key-bad 'V1: .*not a 32-byte Base64' 'echo c2hvcnQ= >etc/ev-zero/noise.key'
vcase unit-missing 'V1: expected file missing: /etc/systemd/system/ev-zero.service' 'rm etc/systemd/system/ev-zero.service'
vcase wants-dangling 'V1: ev-zero.service is not enabled' 'rm etc/systemd/system/ev-zero.service'
vcase wants-missing 'V1: ev-zero-reboot.path is not enabled' 'rm etc/systemd/system/multi-user.target.wants/ev-zero-reboot.path'
vcase no-ping 'V1: ping is missing' 'rm usr/bin/ping'
vcase no-spi 'V1: SPI is not enabled' 'sed -i /spi=on/d boot/firmware/config.txt'
vcase spi-wrong-section 'V1: SPI is not enabled' 'printf "[cm5]\ndtparam=spi=on\n" >boot/firmware/config.txt'
vcase no-roamoff 'V1: effective brcmfmac roamoff is' 'rm -f etc/modprobe.d/zz-ev-zero-brcmfmac.conf usr/lib/modprobe.d/rpi-brcmfmac.conf'
vcase roamoff-legacy-99 'V1: legacy /etc/modprobe\.d/99-ev-zero-brcmfmac\.conf' 'touch etc/modprobe.d/99-ev-zero-brcmfmac.conf'
vcase roaming-yes-ok ok 'rel WIFI_ROAMING yes; printf "options brcmfmac roamoff=0\n" >etc/modprobe.d/zz-ev-zero-brcmfmac.conf'
vcase roaming-yes-98-loses 'V1: effective brcmfmac roamoff is 1 despite WIFI_ROAMING=yes' 'rel WIFI_ROAMING yes; rm -f etc/modprobe.d/zz-ev-zero-brcmfmac.conf; printf "options brcmfmac roamoff=0\n" >etc/modprobe.d/98-test-brcmfmac.conf'
vcase early-hw-dtparam 'V1: config\.txt enables dtparam=watchdog=on on an early-watchdog' 'printf "\n[all]\ndtparam=watchdog=on\n" >>boot/firmware/config.txt'
vcase hw-watchdog-stale-14s "V1: winning RuntimeWatchdogSec is '99-ev-zero-watchdog\.conf=14s'" 'sed -i "s/1m/14s/" etc/systemd/system.conf.d/99-ev-zero-watchdog.conf'
vcase hw-watchdog-shadowed "V1: winning RuntimeWatchdogSec is 'zz-override\.conf=5m'" 'printf "[Manager]\nRuntimeWatchdogSec=5m\n" >etc/systemd/system.conf.d/zz-override.conf'
vcase hw-watchdog-no-ok ok 'rel ENABLE_HW_WATCHDOG no; printf "[Manager]\nRuntimeWatchdogSec=0\nRebootWatchdogSec=0\n" >etc/systemd/system.conf.d/99-ev-zero-watchdog.conf'
vcase hw-watchdog-no-armed "V1: winning RuntimeWatchdogSec is '99-ev-zero-watchdog\.conf=1m', expected '99-ev-zero-watchdog\.conf=0'" 'rel ENABLE_HW_WATCHDOG no'
# shellcheck disable=SC2016
bookworm_setup='rel BASE_RELEASE bookworm; rm -f usr/lib/systemd/system.conf.d/40-rpi-enable-watchdog.conf etc/modprobe.d/rfkill_default.conf usr/lib/modprobe.d/rpi-brcmfmac.conf boot/vmlinuz-* boot/initrd.img-*; printf "dtparam=watchdog=on\n" >>boot/firmware/config.txt; printf "\x00\n" >boot/firmware/bcm2708-rpi-zero-w.dtb'
vcase bookworm-good ok "$bookworm_setup"
vcase bookworm-no-hw-dtparam 'V1: dtparam=watchdog=on missing' "$bookworm_setup && sed -i /watchdog=on/d boot/firmware/config.txt"
vcase leftover-chroot-modules 'V1: temporary chroot initramfs override' 'mkdir -p etc/initramfs-tools/conf.d && touch etc/initramfs-tools/conf.d/99-ev-zero-chroot-modules.conf'
vcase boot-missing-dtb 'V1: boot file /boot/firmware/bcm2708-rpi-zero-w\.dtb is missing' 'rm -f boot/firmware/bcm2708-rpi-zero-w.dtb'
vcase boot-kernel-mismatch 'V1: /boot/firmware/kernel\.img does not match /boot/vmlinuz-6\.19\.0-rpi-v6' 'printf "newer\n" >boot/vmlinuz-6.19.0-rpi-v6; printf "initrd-new\n" >boot/initrd.img-6.19.0-rpi-v6; mkdir -p usr/lib/modules/6.19.0-rpi-v6; printf "ko\n" >usr/lib/modules/6.19.0-rpi-v6/brcmfmac.ko.xz'
vcase boot-initramfs-mismatch 'V1: /boot/firmware/initramfs does not match' 'printf "wrong\n" >boot/firmware/initramfs'
vcase mod-wrong-tree-v7 'V1: brcmfmac\.ko\* missing in Pi Zero W module tree' 'rm -rf usr/lib/modules/6.18.0-rpi-v6 && mkdir -p usr/lib/modules/6.18.0-rpi-v7 && printf "ko\n" >usr/lib/modules/6.18.0-rpi-v7/brcmfmac.ko.xz'
vcase cmdline-2-lines 'V2: cmdline.txt must be exactly one line' 'echo extra >>boot/firmware/cmdline.txt'
vcase regdom-wrong "V2: .*regdom is 'US', not 'GB'" 'sed -i s/regdom=GB/regdom=US/ boot/firmware/cmdline.txt'
vcase regdom-missing "V2: .*regdom is '', not 'GB'" 'sed -i "s/ cfg80211[^ ]*//" boot/firmware/cmdline.txt'
vcase rfkill-cmdline-missing "V2: cmdline\.txt rfkill\.default_state is '', not '1'" 'sed -i "s/ rfkill\.default_state=1//" boot/firmware/cmdline.txt'
vcase rfkill-literal "V3: a literal '\\*:wlan'" 'echo 0 >"var/lib/systemd/rfkill/*:wlan"'
vcase rfkill-blocked 'V3: .*platform-20300000.mmcnr:wlan does not hold 0' 'echo 1 >var/lib/systemd/rfkill/platform-20300000.mmcnr:wlan'
vcase rfkill-other 'V3: .*other:wlan does not hold 0' 'echo 1 >var/lib/systemd/rfkill/other:wlan'
vcase rfkill-no-seed 'V3: rfkill seed' 'rm var/lib/systemd/rfkill/platform-20300000.mmcnr:wlan'
vcase rfkill-wlan-missing 'V3: /var/lib/systemd/rfkill/wlan is missing' 'rm var/lib/systemd/rfkill/wlan'
vcase rfkill-modprobe-99-loses 'V3: effective modprobe rfkill default_state is 0' 'mv etc/modprobe.d/zz-ev-zero-rfkill.conf etc/modprobe.d/99-ev-zero-rfkill.conf'
vcase nm-wireless-off 'V3: .*lacks WirelessEnabled=true' 'sed -i s/WirelessEnabled=true/WirelessEnabled=false/ var/lib/NetworkManager/NetworkManager.state'
vcase nm-networking-off 'V3: .*NetworkingEnabled=false' 'sed -i s/NetworkingEnabled=true/NetworkingEnabled=false/ var/lib/NetworkManager/NetworkManager.state'
vcase ssh-baked-hostkey 'V4: pre-baked /etc/ssh/ssh_host_\*_key' 'touch etc/ssh/ssh_host_ed25519_key'
vcase ssh-hostkeys-unit-missing 'V4: ev-zero-ssh-hostkeys\.service is not enabled' 'rm etc/systemd/system/multi-user.target.wants/ev-zero-ssh-hostkeys.service'
vcase ssh-not-enabled 'V4: ssh.service is not enabled' 'rm etc/systemd/system/multi-user.target.wants/ssh.service'
vcase ssh-masked 'V4: ssh.service is masked' 'ln -s /dev/null etc/systemd/system/ssh.service'
vcase ssh-socket 'V4: ssh.socket is enabled' 'ln -s /lib/systemd/system/ssh.socket etc/systemd/system/sockets.target.wants/ssh.socket'
vcase ssh-flag-missing 'V4: /boot/firmware/ssh is missing' 'rm boot/firmware/ssh'
vcase ssh-off-flag 'V4: /boot/firmware/ssh exists' 'rel ENABLE_SSH no; rel SSH_KEY_ONLY no; rm etc/systemd/system/multi-user.target.wants/ssh.service etc/ssh/sshd_config.d/00-ev-zero-ssh.conf'
vcase sshd-dropin-missing 'V5: .*00-ev-zero-ssh.conf is missing' 'rm etc/ssh/sshd_config.d/00-ev-zero-ssh.conf'
vcase sshd-dropin-weak 'V5: 00-ev-zero-ssh.conf does not turn off' 'sed -i /Kbd/d etc/ssh/sshd_config.d/00-ev-zero-ssh.conf'
vcase sshd-old-99 'V5: stale .*99-ev-zero-ssh.conf' 'touch etc/ssh/sshd_config.d/99-ev-zero-ssh.conf'
vcase sshd-rename-user 'V5: stale .*rename_user.conf' 'touch etc/ssh/sshd_config.d/rename_user.conf'
vcase sshd-earlier 'V5: .*00-aaa.conf sorts before' 'echo "PasswordAuthentication yes" >etc/ssh/sshd_config.d/00-aaa.conf'
vcase sshd-main-first 'V5: sshd_config does not include' 'sed -i "1i PasswordAuthentication yes" etc/ssh/sshd_config'
vcase sshd-no-include 'V5: sshd_config does not include' 'sed -i /Include/d etc/ssh/sshd_config'
vcase sshd-not-key-only 'V5: .*present but SSH_KEY_ONLY=no' 'rel SSH_KEY_ONLY no'
vcase admin-missing "V6: admin user 'admin' is missing" 'sed -i /^admin:/d etc/passwd'
vcase keys-mode 'V6: authorized_keys is not mode 0600' 'chmod 644 srv/admin/.ssh/authorized_keys'
vcase keys-count 'V6: authorized_keys holds 2 keys, expected 1' 'tail -n 1 srv/admin/.ssh/authorized_keys >>srv/admin/.ssh/authorized_keys'
vcase keys-missing 'V6: .*authorized_keys is missing' 'rm srv/admin/.ssh/authorized_keys'
vcase sudo-mode 'V6: 010_ev-zero-admin is not root-owned mode 0440' 'chmod 644 etc/sudoers.d/010_ev-zero-admin'
vcase sudo-missing 'V6: .*010_ev-zero-admin is missing' 'rm -f etc/sudoers.d/010_ev-zero-admin'
# shellcheck disable=SC2016
vcase sudo-password-set "V6: .*password is not locked" 'sed -i "s/^admin:\*/admin:\$6\$salt\$hash/" etc/shadow'
vcase pi-left "V6: the base image's 'pi' user" 'echo "pi:x:1001:1001::/home/pi:/bin/bash" >>etc/passwd'
vcase nologin-shell 'V6: admin has non-interactive login shell' 'sed -i "s|/bin/bash$|/usr/sbin/nologin|" etc/passwd'
vcase subuid-pi 'V6: /etc/subuid still has a .pi:. entry' 'echo "pi:100000:65536" >etc/subuid'
vcase getty-missing 'V6: getty@tty1\.service is not enabled' 'rm etc/systemd/system/getty.target.wants/getty@tty1.service'
vcase identity-baked 'V6: /var/lib/ev-zero/identity is pre-baked' 'mkdir -p var/lib/ev-zero && touch var/lib/ev-zero/identity'
vcase identity-tmp 'V6: /var/lib/ev-zero/identity.tmp.1 is pre-baked' 'mkdir -p var/lib/ev-zero && touch var/lib/ev-zero/identity.tmp.1'
vcase machine-id-populated 'V7: /etc/machine-id is' 'chmod 644 etc/machine-id && echo 0123456789abcdef0123456789abcdef >etc/machine-id'
vcase userconfig-enabled 'V7: userconfig\.service is still enabled' 'ln -s /usr/lib/systemd/system/userconfig.service etc/systemd/system/multi-user.target.wants/userconfig.service'
vcase preset-missing 'V7: /etc/systemd/system-preset/00-ev-zero\.preset is missing' 'rm etc/systemd/system-preset/00-ev-zero.preset'
vcase cloud-init 'V7: /etc/cloud/cloud-init.disabled is missing' 'rm etc/cloud/cloud-init.disabled'
vcase firstboot 'V7: systemd-firstboot.service is not masked' 'rm etc/systemd/system/systemd-firstboot.service'
vcase networkd 'V7: systemd-networkd.service is enabled' 'ln -s /lib/systemd/system/systemd-networkd.service etc/systemd/system/multi-user.target.wants/'
vcase networkd-wait 'V7: systemd-networkd-wait-online.service is enabled' 'mkdir -p etc/systemd/system/network-online.target.wants && ln -s /lib/systemd/system/systemd-networkd-wait-online.service etc/systemd/system/network-online.target.wants/'
vcase netplan-wifi 'V7: netplan .* defines wifis:' 'printf "network:\n  wifis:\n    wlan0: {}\n" >etc/netplan/50-cloud-init.yaml'
vcase nm-profile-mode 'V8: custom-wifi.nmconnection is not root-owned mode 0600' 'chmod 644 etc/NetworkManager/system-connections/custom-wifi.nmconnection'
vcase nm-profile-band 'V8: .*lacks band=bg' 'sed -i /band/d etc/NetworkManager/system-connections/custom-wifi.nmconnection'
vcase nm-profile-ssid 'V8: custom-wifi\.nmconnection lacks ssid=' 'sed -i /^ssid=/d etc/NetworkManager/system-connections/custom-wifi.nmconnection'
vcase nm-profile-psk 'V8: custom-wifi\.nmconnection lacks psk=' 'sed -i /^psk=/d etc/NetworkManager/system-connections/custom-wifi.nmconnection'
vcase wifi-no-wpasupplicant 'V8: wpa_supplicant binary is missing' 'rm usr/sbin/wpa_supplicant'
vcase wifi-no-regdb 'V8: regulatory\.db is missing' 'rm usr/lib/firmware/regulatory.db-debian'
vcase wifi-no-brcm-fw 'V8: brcmfmac43430-sdio firmware binary is missing' 'rm usr/lib/firmware/brcm/brcmfmac43430-sdio.bin.xz'
vcase wifi-no-brcm-nvram 'V8: brcmfmac43430-sdio Zero W NVRAM file is missing' 'rm usr/lib/firmware/brcm/brcmfmac43430-sdio.raspberrypi,model-zero-w.txt.xz'
vcase nm-profile-missing 'V8: custom-wifi.nmconnection is missing' 'rm etc/NetworkManager/system-connections/custom-wifi.nmconnection'
vcase nm-profile-extra 'V8: .*exists but no WIFI_SSID' 'rel WIFI_PROFILE no'
vcase bt-overlay 'V9: dtoverlay=disable-bt missing' 'sed -i /disable-bt/d boot/firmware/config.txt'
vcase uart-on "V9: the last enable_uart in config.txt is '1'" 'echo enable_uart=1 >>boot/firmware/config.txt'
vcase uart-unset "V9: .*'unset', not 0" 'sed -i /enable_uart/d boot/firmware/config.txt'
vcase hciuart-dropin 'V9: hciuart.service is enabled without' 'rm -r etc/systemd/system/hciuart.service.d'
vcase hciuart-dropin-weak 'V9: hciuart.service is enabled without' 'sed -i /Condition/d etc/systemd/system/hciuart.service.d/10-ev-zero.conf'
vcase wd-reboot "V10: 10-ev-zero.conf sets .*expected 'WATCHDOG_ALLOW_REBOOT=no" 'rel WIFI_WATCHDOG_REBOOT no'
vcase wd-target 'V10: 10-ev-zero.conf sets' 'rel WIFI_WATCHDOG_TARGET 203.0.113.9'
vcase wd-extra 'V10: 10-ev-zero.conf sets' 'echo Environment=WATCHDOG_REBOOT_THRESHOLD=3 >>etc/systemd/system/ev-zero-wifi-watchdog.service.d/10-ev-zero.conf'
vcase wd-dropin-missing 'V10: 10-ev-zero.conf sets' 'rm etc/systemd/system/ev-zero-wifi-watchdog.service.d/10-ev-zero.conf'
vcase wd-script-mode 'V10: .*ev-zero-wifi-watchdog.sh is missing or not mode 0755' 'chmod 644 usr/local/share/ev-zero/ev-zero-wifi-watchdog.sh'
vcase wd-timer-off 'V10: ev-zero-wifi-watchdog.timer is not enabled' 'rm etc/systemd/system/timers.target.wants/ev-zero-wifi-watchdog.timer'
vcase wd-left-over 'V10: watchdog service installed but WIFI_WATCHDOG=no' 'rel WIFI_WATCHDOG no'

# Fix 1 (timesyncd dispatcher hook & NetworkManager-dispatcher enablement)
vcase timesyncd-hook-missing 'V1: /etc/NetworkManager/dispatcher\.d/90-ev-zero-timesyncd is missing' 'rm etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd'
vcase timesyncd-hook-mode 'V1: /etc/NetworkManager/dispatcher\.d/90-ev-zero-timesyncd is not root-owned mode 0755' 'chmod 644 etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd'
vcase timesyncd-hook-shebang 'V1: /etc/NetworkManager/dispatcher\.d/90-ev-zero-timesyncd does not start with #!/bin/bash' 'printf "#!/bin/sh\n" >etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd'
vcase nm-dispatcher-alias-missing 'V1: NetworkManager-dispatcher\.service is not enabled' 'rm etc/systemd/system/dbus-org.freedesktop.nm-dispatcher.service'
vcase nm-dispatcher-preset-missing "V7: /etc/systemd/system-preset/00-ev-zero\.preset lacks 'enable NetworkManager-dispatcher\.service'" 'sed -i "/NetworkManager-dispatcher\.service/d" etc/systemd/system-preset/00-ev-zero.preset'

# Fix 2 (Finding A: first-boot DefaultDeviceTimeoutSec and regenerate_ssh_host_keys ordering)
vcase device-timeout-missing "V7: winning DefaultDeviceTimeoutSec is 'unset', expected '90-ev-zero-device-timeout\.conf=5min'" 'rm etc/systemd/system.conf.d/90-ev-zero-device-timeout.conf'
vcase device-timeout-wrong "V7: winning DefaultDeviceTimeoutSec is '90-ev-zero-device-timeout\.conf=90s'" 'sed -i "s/5min/90s/" etc/systemd/system.conf.d/90-ev-zero-device-timeout.conf'
vcase device-timeout-shadowed "V7: winning DefaultDeviceTimeoutSec is 'zz-override\.conf=90s'" 'printf "[Manager]\nDefaultDeviceTimeoutSec=90s\n" >etc/systemd/system.conf.d/zz-override.conf'
vcase regen-dropin-missing 'V7: regenerate_ssh_host_keys\.service lacks the After=sysinit\.target / Nice=19 drop-in' 'rm etc/systemd/system/regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf'
vcase regen-dropin-no-after 'V7: regenerate_ssh_host_keys\.service lacks the After=sysinit\.target / Nice=19 drop-in' 'sed -i /After=/d etc/systemd/system/regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf'
vcase regen-dropin-no-nice 'V7: regenerate_ssh_host_keys\.service lacks the After=sysinit\.target / Nice=19 drop-in' 'sed -i /Nice=/d etc/systemd/system/regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf'
vcase regen-unit-absent ok 'rm -rf usr/lib/systemd/system/regenerate_ssh_host_keys.service etc/systemd/system/regenerate_ssh_host_keys.service.d'
vcase regen-unit-masked ok 'rm -rf etc/systemd/system/regenerate_ssh_host_keys.service.d && ln -s /dev/null etc/systemd/system/regenerate_ssh_host_keys.service'

# First-boot oneshot timeouts (machine-id commit and sysusers were killed at 90 s on a real Pi Zero W)
vcase machine-id-timeout-missing "V7: winning systemd-machine-id-commit\.service start timeout is 'systemd-machine-id-commit\.service=90s'" 'rm etc/systemd/system/systemd-machine-id-commit.service.d/50-ev-zero-first-boot-timeout.conf'
vcase sysusers-timeout-wrong "V7: winning systemd-sysusers\.service start timeout is '50-ev-zero-first-boot-timeout\.conf=90s'" 'sed -i "s/5min/90s/" etc/systemd/system/systemd-sysusers.service.d/50-ev-zero-first-boot-timeout.conf'
vcase sysusers-timeout-shadowed "V7: winning systemd-sysusers\.service start timeout is 'zz-override\.conf=90s'" 'printf "[Service]\nTimeoutSec=90s\n" >etc/systemd/system/systemd-sysusers.service.d/zz-override.conf'
vcase sysusers-timeout-other-section ok 'printf "[Unit]\nTimeoutSec=1s\n" >etc/systemd/system/systemd-sysusers.service.d/zz-unit.conf'
vcase sysusers-timeout-vendor-same-name ok 'mkdir -p usr/lib/systemd/system/systemd-sysusers.service.d && printf "[Service]\nTimeoutStartSec=90s\n" >usr/lib/systemd/system/systemd-sysusers.service.d/50-ev-zero-first-boot-timeout.conf'
vcase sysusers-timeout-vendor-later "V7: winning systemd-sysusers\.service start timeout is 'zz-vendor\.conf=90s'" 'mkdir -p usr/lib/systemd/system/systemd-sysusers.service.d && printf "[Service]\nTimeoutStartSec=90s\n" >usr/lib/systemd/system/systemd-sysusers.service.d/zz-vendor.conf'
vcase machine-id-commit-absent ok 'rm -rf usr/lib/systemd/system/systemd-machine-id-commit.service etc/systemd/system/systemd-machine-id-commit.service.d'
vcase machine-id-commit-masked ok 'rm -rf etc/systemd/system/systemd-machine-id-commit.service.d && ln -s /dev/null etc/systemd/system/systemd-machine-id-commit.service'

# Fix 3 (Finding B: cmdline.txt root= and serial console stripping)
vcase cmdline-no-root 'V2: cmdline\.txt has no root= parameter' 'sed -i "s/root=[^ ]* //" boot/firmware/cmdline.txt'
vcase cmdline-serial0 'V9: cmdline\.txt still has a serial console \(console=serial0,115200\)' 'sed -i "s/^/console=serial0,115200 /" boot/firmware/cmdline.txt'
vcase cmdline-ttyAMA0 'V9: cmdline\.txt still has a serial console \(console=ttyAMA0,115200\)' 'sed -i "s/^/console=ttyAMA0,115200 /" boot/firmware/cmdline.txt'
vcase cmdline-ttyS0 'V9: cmdline\.txt still has a serial console \(console=ttyS0,115200\)' 'sed -i "s/^/console=ttyS0,115200 /" boot/firmware/cmdline.txt'

# --- chroot-setup.sh regression assertions -----------------------------------
check "chroot-setup.sh sets DefaultDeviceTimeoutSec=5min" grep -qF 'DefaultDeviceTimeoutSec=5min' "$IB/chroot-setup.sh"
check "chroot-setup.sh sets After=sysinit.target" grep -qF 'After=sysinit.target' "$IB/chroot-setup.sh"
check "chroot-setup.sh sets Nice=19" grep -qF 'Nice=19' "$IB/chroot-setup.sh"
check "chroot-setup.sh sets TimeoutStartSec=5min" grep -qF 'TimeoutStartSec=5min' "$IB/chroot-setup.sh"
check "chroot-setup.sh covers systemd-machine-id-commit.service and systemd-sysusers.service" \
	grep -qF 'for unit in systemd-machine-id-commit.service systemd-sysusers.service; do' "$IB/chroot-setup.sh"
check "chroot-setup.sh enables NetworkManager-dispatcher.service" grep -qF 'systemctl enable NetworkManager-dispatcher.service' "$IB/chroot-setup.sh"
check "chroot-setup.sh presets enable NetworkManager-dispatcher.service" grep -qF 'enable NetworkManager-dispatcher.service' "$IB/chroot-setup.sh"

# --- boot_fat_fallback helpers -----------------------------------------------
bf_block=$(sed -n '/^# BEGIN boot_fat_fallback$/,/^# END boot_fat_fallback$/p' "$IB/build-image.sh")
check "build-image.sh has no '# BEGIN boot_fat_fallback' block" test -n "$bf_block"
bf_run() {
	(
		# shellcheck disable=SC2329 # invoked by helpers evaluated from build-image.sh
		die() {
			echo "ERROR: $*" >&2
			exit 1
		}
		eval "$bf_block"
		"$@"
	) >"$T/bf.out" 2>&1
}
BF=$T/bf-good
mkdir -p "$BF/overlays"
printf 'dtparam=spi=on\n' >"$BF/config.txt"
printf 'console=tty1\n' >"$BF/cmdline.txt"
printf 'dtbo' >"$BF/overlays/test.dtbo"
printf 'dot' >"$BF/.dotfile"
check "boot_fat_validate_staging rejected clean tree" bf_run boot_fat_validate_staging "$BF"

BF_LINK=$T/bf-link
cp -a "$BF" "$BF_LINK"
ln -s config.txt "$BF_LINK/link.txt"
if bf_run boot_fat_validate_staging "$BF_LINK"; then
	fail "boot_fat_validate_staging accepted a symlink"
else
	check "boot_fat_validate_staging symlink: wrong error" grep -q 'non-FAT entry' "$T/bf.out"
fi

BF_CASE=$T/bf-case
cp -a "$BF" "$BF_CASE"
printf 'a\n' >"$BF_CASE/Foo.txt"
printf 'b\n' >"$BF_CASE/foo.txt"
if bf_run boot_fat_validate_staging "$BF_CASE"; then
	fail "boot_fat_validate_staging accepted case-colliding filenames"
else
	check "boot_fat_validate_staging case collision: wrong error" grep -q 'case-colliding names' "$T/bf.out"
fi

BF_CHAR=$T/bf-char
cp -a "$BF" "$BF_CHAR"
printf 'x\n' >"$BF_CHAR/bad:name"
if bf_run boot_fat_validate_staging "$BF_CHAR"; then
	fail "boot_fat_validate_staging accepted illegal FAT32 filename"
else
	check "boot_fat_validate_staging illegal char: wrong error" grep -q 'illegal FAT32 filename' "$T/bf.out"
fi

# Full FAT32 extract/writeback/fsck round-trip when mtools and dosfstools are installed (no root needed).
if command -v mdir >/dev/null 2>&1 && command -v mcopy >/dev/null 2>&1 &&
	command -v mkfs.vfat >/dev/null 2>&1 && command -v fsck.vfat >/dev/null 2>&1 &&
	command -v blkid >/dev/null 2>&1; then
	FAT_IMG=$T/boot.fat
	truncate -s 36M "$FAT_IMG"
	mkfs.vfat -F 32 -n bootfs -i 1234abcd "$FAT_IMG" >/dev/null 2>&1
	MTOOLS_SKIP_CHECK=1 mcopy -s -m -Q -i "$FAT_IMG" "$BF/config.txt" "$BF/cmdline.txt" "$BF/overlays" "$BF/.dotfile" ::/ </dev/null
	BF_STAGE=$T/bf-stage
	check "boot_fat_extract failed on synthetic FAT32" bf_run boot_fat_extract "$FAT_IMG" "$BF_STAGE"
	check "boot_fat_extract missed overlays/test.dtbo" cmp -s "$BF/overlays/test.dtbo" "$BF_STAGE/overlays/test.dtbo"
	check "boot_fat_extract missed .dotfile" cmp -s "$BF/.dotfile" "$BF_STAGE/.dotfile"
	printf 'dtoverlay=disable-bt\n' >>"$BF_STAGE/config.txt"
	: >"$BF_STAGE/ssh"
	check "boot_fat_writeback failed on synthetic FAT32" bf_run boot_fat_writeback "$FAT_IMG" "$BF_STAGE" "bootfs" "1234-ABCD"
	check "fsck.vfat failed after boot_fat_writeback" fsck.vfat -n "$FAT_IMG" >/dev/null
	got_label=$(blkid -o value -s LABEL "$FAT_IMG" 2>/dev/null | tr '[:upper:]' '[:lower:]')
	check "boot_fat_writeback lost FAT32 label (got '$got_label')" test "$got_label" == "bootfs"
	got_uuid=$(blkid -o value -s UUID "$FAT_IMG" 2>/dev/null | tr '[:upper:]' '[:lower:]')
	check "boot_fat_writeback lost FAT32 volume ID (got '$got_uuid')" test "$got_uuid" == "1234-abcd"
	FAT_GEOM=$T/boot-512m.fat
	truncate -s 512M "$FAT_GEOM"
	mkfs.vfat -F 32 -s 1 -R 32 -h 16384 -n bootfs -i DA0CEC97 "$FAT_GEOM" >/dev/null 2>&1
	bpb_in=$(bf_run boot_fat_read_bpb "$FAT_GEOM"; cat "$T/bf.out")
	check "boot_fat_read_bpb unexpected geometry '$bpb_in'" test "$bpb_in" == "1:32:16384"
	check "boot_fat_writeback BPB preservation failed on 512 MiB image" bf_run boot_fat_writeback "$FAT_GEOM" "$BF_STAGE" "bootfs" "DA0C-EC97" 1 32 16384
	bpb_out=$(bf_run boot_fat_read_bpb "$FAT_GEOM"; cat "$T/bf.out")
	check "boot_fat_writeback changed FAT32 BPB geometry (got '$bpb_out')" test "$bpb_out" == "1:32:16384"
	check "fsck.vfat failed on 512 MiB BPB-preserved image" fsck.vfat -n "$FAT_GEOM" >/dev/null
	FAT_EMPTY=$T/empty.fat
	truncate -s 36M "$FAT_EMPTY"
	mkfs.vfat -F 32 "$FAT_EMPTY" >/dev/null 2>&1
	if bf_run boot_fat_extract "$FAT_EMPTY" "$T/bf-empty"; then
		fail "boot_fat_extract accepted an empty FAT32 image"
	else
		check "boot_fat_extract empty: wrong error" grep -q 'appears empty' "$T/bf.out"
	fi
fi

# ── set_config tests (vc4-kms-v3d dtparam scope & active-section preservation) ──
sc_block=$(sed -n '/^# BEGIN set_config$/,/^# END set_config$/p' "$IB/chroot-setup.sh")
check "failed to extract set_config block from chroot-setup.sh" test -n "$sc_block"
sc_file=$T/sc-run.sh
printf '%s\n' "$sc_block" >"$sc_file"
cat >>"$sc_file" <<'EOF'
CONFIG_TXT=$1
set_config "$2" "$3"
EOF
sc_run() {
	env -i PATH="$PATH" bash -euo pipefail "$sc_file" "$1" "$2" "$3"
}

SC_CFG=$T/sc-trixie.txt
cat >"$SC_CFG" <<'EOF'
# For more options see /boot/firmware/overlays/README
dtparam=audio=on
camera_auto_detect=1
display_auto_detect=1
dtoverlay=vc4-kms-v3d

[cm5]
dtparam=audio=on
camera_auto_detect=1

[all]
EOF
check "set_config dtparam=audio off failed on Trixie fixture" sc_run "$SC_CFG" dtparam=audio off
check "set_config camera_auto_detect 0 failed on Trixie fixture" sc_run "$SC_CFG" camera_auto_detect 0
check "set_config display_auto_detect 0 failed on Trixie fixture" sc_run "$SC_CFG" display_auto_detect 0

audio_off_line=$(grep -n '^dtparam=audio=off$' "$SC_CFG" | cut -d: -f1 || true)
cam_off_line=$(grep -n '^camera_auto_detect=0$' "$SC_CFG" | cut -d: -f1 || true)
disp_off_line=$(grep -n '^display_auto_detect=0$' "$SC_CFG" | cut -d: -f1 || true)
kms_line=$(grep -n '^dtoverlay=vc4-kms-v3d$' "$SC_CFG" | cut -d: -f1 || true)
check "set_config did not write dtparam=audio=off" test -n "$audio_off_line"
check "set_config placed dtparam=audio=off after dtoverlay=vc4-kms-v3d" test "${audio_off_line:-999}" -lt "${kms_line:-0}"
check "set_config did not rewrite camera_auto_detect before vc4-kms-v3d" test "${cam_off_line:-999}" -lt "${kms_line:-0}"
check "set_config did not rewrite display_auto_detect before vc4-kms-v3d" test "${disp_off_line:-999}" -lt "${kms_line:-0}"
check "set_config duplicated dtparam=audio=off" test "$(grep -c '^dtparam=audio=off$' "$SC_CFG")" -eq 1
check "set_config left active dtparam=audio=on before [cm5]" awk '/^\[cm5\]/{exit} /^dtparam=audio=on$/{bad=1} END{exit bad}' "$SC_CFG"
check "set_config clobbered [cm5] dtparam=audio=on" awk '/^\[cm5\]/{s=1; next} /^\[/{s=0} s && /^dtparam=audio=on$/{ok=1} END{exit !ok}' "$SC_CFG"
check "set_config clobbered [cm5] camera_auto_detect=1" awk '/^\[cm5\]/{s=1; next} /^\[/{s=0} s && /^camera_auto_detect=1$/{ok=1} END{exit !ok}' "$SC_CFG"

SC_FALLBACK=$T/sc-fallback.txt
cat >"$SC_FALLBACK" <<'EOF'
# dtparam=audio=on
[cm5]
dtparam=audio=on
[pi4]
custom_opt=1
EOF
check "set_config append fallback failed for dtparam=audio" sc_run "$SC_FALLBACK" dtparam=audio off
check "set_config append fallback failed for custom_opt" sc_run "$SC_FALLBACK" custom_opt 2
check "set_config fallback clobbered [cm5]" awk '/^\[cm5\]/{s=1; next} /^\[/{s=0} s && /^dtparam=audio=on$/{ok=1} END{exit !ok}' "$SC_FALLBACK"
check "set_config fallback clobbered [pi4]" awk '/^\[pi4\]/{s=1; next} /^\[/{s=0} s && /^custom_opt=1$/{ok=1} END{exit !ok}' "$SC_FALLBACK"
check "set_config fallback did not append dtparam=audio=off under [all]" awk '/^\[all\]/{a=1; next} /^\[/{a=0} a && /^dtparam=audio=off$/{ok=1} END{exit !ok}' "$SC_FALLBACK"
check "set_config fallback did not append custom_opt=2 under [all]" awk '/^\[all\]/{a=1; next} /^\[/{a=0} a && /^custom_opt=2$/{ok=1} END{exit !ok}' "$SC_FALLBACK"

SC_CRLF=$T/sc-crlf.txt
printf 'dtparam=audio=on\r\ndtoverlay=vc4-kms-v3d\r\n' >"$SC_CRLF"
check "set_config CRLF rewrite failed" sc_run "$SC_CRLF" dtparam=audio off
check "set_config did not preserve CRLF" grep -q $'^dtparam=audio=off\r$' "$SC_CRLF"
cp "$SC_CRLF" "$T/sc-crlf.snap"
check "set_config idempotent re-run failed" sc_run "$SC_CRLF" dtparam=audio off
check "set_config re-run modified file" cmp -s "$SC_CRLF" "$T/sc-crlf.snap"

SC_NONL=$T/sc-nonl.txt
printf 'enable_uart=0' >"$SC_NONL"
check "set_config append without trailing newline failed" sc_run "$SC_NONL" dtparam=audio off
check "set_config glued [all] onto line without trailing newline" grep -qx 'enable_uart=0' "$SC_NONL"
check "set_config missed dtparam=audio=off on non-newline append" grep -qx 'dtparam=audio=off' "$SC_NONL"
sc_leftovers=$(find "$T" -maxdepth 1 -name '*.ev-zero.*')
check "set_config left temp files behind" test -z "$sc_leftovers"

echo "test-image-builder: $PASSES passed, $FAILS failed"
((FAILS == 0))
