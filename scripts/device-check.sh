#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Read-only health check of an installed charger (SPEC §13.4, docs/install.md §3). Run it as root on
# the Pi; from a workstation: make device-check HOST=<user>@ev-zero.local
#
# It writes nothing and changes no service. The expectations come from /etc/ev-zero-image-release
# (image builds) and /usr/local/share/ev-zero/options (install.sh). No MAC, key or password is printed.
# Exit status: 0 when nothing FAILed (WARNs are allowed), 1 otherwise.
# ok, warn, bad and info always succeed, so "test && ok ... || bad ..." never runs both.
# shellcheck disable=SC2015
set -uo pipefail
export LC_ALL=C

[[ $EUID -eq 0 ]] || { echo "device-check: run as root (sudo bash scripts/device-check.sh)" >&2; exit 2; }
FAILED=0
ok() { printf 'PASS  %s\n' "$*"; }
warn() { printf 'WARN  %s\n' "$*"; }
bad() { printf 'FAIL  %s\n' "$*"; FAILED=1; }
info() { printf 'INFO  %s\n' "$*"; }
# check DESCRIPTION CMD...: PASS if CMD succeeds, else FAIL.
check() { local d=$1; shift; if "$@" >/dev/null 2>&1; then ok "$d"; else bad "$d"; fi; }
# kv FILE KEY prints KEY's value from a key=value file (never sourced).
kv() { [[ -f $1 ]] && sed -n "s/^$2=//p" "$1" | tail -n 1; }

REL=/etc/ev-zero-image-release OPT=/usr/local/share/ev-zero/options
[[ -f $REL ]] && info "image: $(kv $REL EV_ZERO_VERSION) on $(kv $REL BASE_IMAGE) ($(kv $REL BASE_RELEASE))" ||
	info "no $REL (installed with install.sh, not an EV-Zero image)"
DISABLE_BT=$([[ $(kv $OPT KEEP_BT) == 1 ]] && echo no || echo yes)
POWERSAVE_OFF=$([[ $(kv $OPT KEEP_WIFI_POWERSAVE) == 1 ]] && echo no || echo yes)
ROAM_OFF=$([[ $(kv $OPT KEEP_WIFI_ROAMING) == 1 ]] && echo no || echo yes)
WIFI_WD=$([[ $(kv $OPT NO_WIFI_WATCHDOG) == 1 ]] && echo no || echo yes)
ADMIN=$(kv $REL ADMIN_USER)
ADMIN=${ADMIN:-${SUDO_USER:-}}
KEY_ONLY=$(kv $REL SSH_KEY_ONLY)
[[ -n $KEY_ONLY ]] || KEY_ONLY=$([[ -f /etc/ssh/sshd_config.d/00-ev-zero-ssh.conf ]] && echo yes || echo no)

echo "== Services"
check "ev-zero.service is active" systemctl is-active --quiet ev-zero.service
check "ev-zero-reboot.path is active" systemctl is-active --quiet ev-zero-reboot.path
[[ ! -e /usr/local/share/ev-zero/firstboot-pending ]] && ok "first-boot setup has finished" ||
	bad "first-boot setup is still pending (systemctl status ev-zero-firstboot.service)"
if units=$(systemctl --failed --no-legend --plain 2>/dev/null); then
	failed=$(awk '{print $1}' <<<"$units" | paste -sd' ' -)
	[[ -z $failed ]] && ok "no failed units" || bad "failed units: $failed"
else
	bad "cannot list units (systemctl --failed)"
fi
[[ ! -d /etc/cloud || -f /etc/cloud/cloud-init.disabled ]] && ok "cloud-init is off or absent" || warn "cloud-init is installed and enabled"
systemctl is-active --quiet systemd-networkd.service 2>/dev/null && bad "systemd-networkd is running next to NetworkManager" ||
	ok "systemd-networkd is not running"
getty_st=$(systemctl is-enabled getty@tty1.service 2>/dev/null || true)
[[ $getty_st == enabled || $getty_st == static ]] && ok "getty@tty1.service is enabled ($getty_st)" ||
	bad "getty@tty1.service is ${getty_st:-disabled} (no local console login)"
systemctl is-enabled --quiet userconfig.service 2>/dev/null &&
	bad "userconfig.service is enabled (first-boot user wizard active)" ||
	ok "userconfig.service is not enabled"
dev_to=$(systemctl show -p DefaultDeviceTimeoutUSec --value 2>/dev/null || true)
if [[ -f /etc/systemd/system.conf.d/90-ev-zero-device-timeout.conf ]]; then
	if [[ $dev_to == 5min ]]; then
		ok "default device timeout is 5min"
	else
		warn "default device timeout is ${dev_to:-unset}, expected 5min (run: sudo systemctl daemon-reexec)"
	fi
else
	info "default device timeout: ${dev_to:-unset}"
fi
# A first-boot systemd-machine-id-commit.service that timed out leaves the ID on a tmpfs over
# /etc/machine-id; the next boot is then a first boot again with a new machine-id.
if findmnt -n /etc/machine-id >/dev/null 2>&1; then
	bad "machine-id is not saved to the SD card (fix: sudo systemctl start systemd-machine-id-commit.service)"
else
	ok "machine-id is saved to the SD card"
fi

echo "== Wi-Fi"
blocked=0
for d in /sys/class/rfkill/rfkill*; do
	[[ $(cat "$d/type" 2>/dev/null) == wlan ]] || continue
	[[ $(cat "$d/soft") == 0 && $(cat "$d/hard") == 0 ]] || blocked=1
done
((blocked == 0)) && ok "the Wi-Fi radio is not rfkill-blocked" || bad "the Wi-Fi radio is rfkill-blocked (rfkill list)"
cc=$(grep -o 'cfg80211\.ieee80211_regdom=[A-Z]*' /proc/cmdline | sed 's/.*=//')
[[ -n $cc ]] && ok "kernel regulatory domain set: $cc" || bad "no cfg80211.ieee80211_regdom= on the kernel command line"
[[ -z $cc ]] || check "iw reports country $cc" bash -c "iw reg get | grep -q 'country $cc'"
if [[ -r /sys/module/rfkill/parameters/default_state ]]; then
	rk_def=$(tr -d '[:space:]' </sys/module/rfkill/parameters/default_state)
	[[ $rk_def == 1 ]] && ok "rfkill default_state=1" || bad "rfkill default_state is '$rk_def', expected 1"
fi
if [[ $POWERSAVE_OFF == yes ]]; then
	check "wlan0 power saving is off" bash -c "iw dev wlan0 get power_save | grep -q 'Power save: off'"
fi
if [[ $ROAM_OFF == no ]]; then
	if [[ -r /sys/module/brcmfmac/parameters/roamoff ]]; then
		check "brcmfmac roamoff=0" grep -qx 0 /sys/module/brcmfmac/parameters/roamoff
	fi
else
	check "brcmfmac roamoff=1" grep -qx 1 /sys/module/brcmfmac/parameters/roamoff
fi
check "NetworkManager.state has WirelessEnabled=true" grep -qx WirelessEnabled=true /var/lib/NetworkManager/NetworkManager.state
check "nmcli reports Wi-Fi enabled" bash -c "nmcli -t radio wifi | grep -qx enabled"

echo "== UART and Bluetooth (GPIO14/15)"
if [[ $DISABLE_BT == yes ]]; then
	check "firmware enable_uart=0" bash -c "vcgencmd get_config enable_uart | grep -qx enable_uart=0"
	cmdline_file=/boot/firmware/cmdline.txt
	[[ -f $cmdline_file ]] || cmdline_file=/boot/cmdline.txt
	if grep -Eq '(^|[[:space:]])console=(serial|ttyAMA|ttyS)[0-9]+' /proc/cmdline; then
		if [[ -f $cmdline_file ]] && grep -Eq '(^|[[:space:]])console=(serial|ttyAMA|ttyS)[0-9]+' "$cmdline_file"; then
			bad "a serial console is on the live kernel command line (re-run install.sh and reboot)"
		else
			bad "a serial console is on the live kernel command line (cmdline.txt is fixed: reboot)"
		fi
	else
		ok "no serial console on the live kernel command line"
	fi
	if [[ -f $cmdline_file ]]; then
		if grep -Eq '(^|[[:space:]])console=(serial|ttyAMA|ttyS)[0-9]+' "$cmdline_file"; then
			bad "$cmdline_file still contains a serial console (re-run install.sh and reboot)"
		else
			ok "no serial console in $cmdline_file"
		fi
	fi
	sg=$(systemctl list-units --state=active 'serial-getty@*' --no-legend --plain 2>/dev/null | awk '{print $1}' | paste -sd' ' - || true)
	[[ -z $sg ]] && ok "no serial-getty@* unit is active" || bad "active serial-getty unit(s): $sg"
	if command -v pinctrl >/dev/null; then pins=$(pinctrl get 14-15 2>/dev/null); else pins=$(raspi-gpio get 14-15 2>/dev/null); fi
	if [[ -z $pins ]]; then warn "could not read GPIO14/15 (pinctrl or raspi-gpio)"
	elif grep -Eq 'TXD|RXD' <<<"$pins"; then bad "GPIO14/15 are still muxed to a UART: $(tr '\n' ';' <<<"$pins")"
	else ok "GPIO14/15 are not UART pins"; fi
	systemctl is-active --quiet hciuart.service 2>/dev/null && bad "hciuart.service is running" || ok "hciuart.service is not running"
	[[ -f /etc/systemd/system/hciuart.service.d/10-ev-zero.conf ]] && ok "hciuart drop-in present" ||
		warn "hciuart.service.d/10-ev-zero.conf is missing"
else
	info "Bluetooth kept (--keep-bt): UART checks skipped"
fi

echo "== Access"
if systemctl is-enabled --quiet ssh.service 2>/dev/null; then
	ok "ssh.service is enabled"
	eff=$(sshd -T -C "user=${ADMIN:-root},host=localhost,addr=127.0.0.1" 2>/dev/null)
	[[ -n $eff ]] || warn "sshd -T gave no output (is /run/sshd missing because ssh.service is stopped?)"
	grep -qx 'pubkeyauthentication yes' <<<"$eff" && ok "sshd accepts keys" || bad "sshd does not accept public keys"
	if [[ $KEY_ONLY == yes ]]; then
		[[ -f /etc/ssh/sshd_config.d/00-ev-zero-ssh.conf ]] && ok "00-ev-zero-ssh.conf present" || bad "00-ev-zero-ssh.conf is missing"
		grep -qx 'passwordauthentication no' <<<"$eff" && grep -qx 'kbdinteractiveauthentication no' <<<"$eff" &&
			ok "sshd is key-only" || bad "sshd still allows password or keyboard-interactive login"
	fi
else
	info "ssh.service is not enabled"
fi
if [[ $(kv $REL PASSWORDLESS_SUDO) == yes && -n $ADMIN ]]; then
	check "$ADMIN has passwordless sudo" sudo -u "$ADMIN" sudo -n true
fi

echo "== Clock and daemon"
hook=/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd
if [[ -f $hook && ! -L $hook && -x $hook && $(stat -c '%u' "$hook" 2>/dev/null) == 0 ]] &&
	(((8#$(stat -c '%a' "$hook" 2>/dev/null || echo 777) & 8#022) == 0)); then
	ok "timesyncd dispatcher hook installed ($hook)"
else
	bad "timesyncd dispatcher hook missing or wrong permissions ($hook; re-run install.sh)"
fi
if [[ -x /usr/sbin/NetworkManager || -x /sbin/NetworkManager ]]; then
	[[ $(systemctl is-enabled NetworkManager-dispatcher.service 2>/dev/null || true) == enabled ]] &&
		ok "NetworkManager-dispatcher.service is enabled" ||
		bad "NetworkManager-dispatcher.service is not enabled (sudo systemctl enable NetworkManager-dispatcher.service)"
fi
systemctl is-active --quiet systemd-timesyncd.service 2>/dev/null &&
	ok "systemd-timesyncd.service is active" ||
	warn "systemd-timesyncd.service is not active (OK if using chrony)"
[[ $(timedatectl show -p NTPSynchronized --value 2>/dev/null) == yes ]] && ok "NTP synchronised" || warn "NTP not synchronised yet"
ts_line=$(journalctl -b -o short-monotonic -u systemd-timesyncd --grep 'Contacted time server' --no-pager 2>/dev/null | head -n 1 || true)
if [[ $ts_line =~ \[[[:space:]]*([0-9]+)\.[0-9]+\] ]]; then
	ts_sec=${BASH_REMATCH[1]}
	info "first NTP sync at boot+${ts_sec}s"
	if ((10#$ts_sec > 300)); then
		warn "first NTP sync took ${ts_sec}s (>300s)"
	fi
fi
ts_kicks=$(journalctl -b -t ev-zero-timesyncd --no-pager --output=cat 2>/dev/null | grep -c 'restarting systemd-timesyncd' || true)
info "timesyncd dispatcher restarts this boot: $ts_kicks"
st=$(ev-zero status 2>/dev/null)
[[ -n $st ]] && ok "ev-zero status answers" || bad "ev-zero status did not answer"
grep -Eq '^clock_synced: +yes' <<<"$st" && ok "clock_synced: yes" || warn "clock_synced is not yes (Timer mode waits)"
info "api_sessions: $(sed -nE 's/^api_sessions: +//p' <<<"$st")"
idf=/var/lib/ev-zero/identity
if [[ -f $idf ]]; then
	[[ $(stat -c '%U %a' "$idf") == "ev-zero 600" ]] && ok "identity file is ev-zero 0600" || bad "identity file owner/mode: $(stat -c '%U %a' "$idf")"
	saved=$(sed -n 's/^wlan_mac=//p' "$idf" | tr -d ':-' | tr 'A-F' 'a-f')
	perm=""
	if command -v ip >/dev/null 2>&1; then
		perm=$(ip -o link show wlan0 2>/dev/null | sed -nE 's/.*[[:space:]]permaddr[[:space:]]+([0-9A-Fa-f:]+).*/\1/p' | tr -d ':' | tr 'A-F' 'a-f')
	fi
	if [[ -z $perm ]] && command -v ethtool >/dev/null 2>&1; then
		perm=$(ethtool -P wlan0 2>/dev/null | awk '{print $NF}' | tr -d ':' | tr 'A-F' 'a-f')
	fi
	if [[ -z $perm && $(cat /sys/class/net/wlan0/addr_assign_type 2>/dev/null) == 0 ]]; then
		perm=$(tr -d ':\n' </sys/class/net/wlan0/address | tr 'A-F' 'a-f')
	fi
	[[ -z $perm || $perm == 000000000000 ]] && warn "cannot read wlan0's permanent MAC to compare with the identity file" ||
		{ [[ $saved == "$perm" ]] && ok "identity file matches wlan0's permanent MAC" || bad "identity file MAC differs from wlan0's permanent MAC"; }
else
	warn "no $idf yet (written once wlan0's permanent MAC is known)"
fi

echo "== Watchdogs"
wd_usec=$(systemctl show -p RuntimeWatchdogUSec --value 2>/dev/null || true)
wd_rel=$(kv "$REL" ENABLE_HW_WATCHDOG)
wd_dropin=/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf
wd_cfg=""
if [[ -f $wd_dropin ]]; then
	wd_cfg=$(sed -nE 's/\r$//; s/^[[:space:]]*RuntimeWatchdogSec[[:space:]]*=[[:space:]]*([^[:space:]#;]*).*/\1/p' "$wd_dropin" | tail -n 1)
fi
wd_expect=""
if [[ -n $wd_cfg ]]; then
	if [[ $wd_cfg =~ ^(0|0s|off)$ ]]; then
		wd_expect=off
	else
		wd_expect=on
	fi
elif [[ $wd_rel == no ]]; then
	wd_expect=off
elif [[ $wd_rel == yes ]]; then
	wd_expect=on
fi
if [[ $wd_expect == off ]]; then
	[[ -z $wd_usec || $wd_usec == 0 || $wd_usec == 0s || $wd_usec == off ]] &&
		ok "hardware watchdog is disabled (RuntimeWatchdogUSec=${wd_usec:-0})" ||
		bad "hardware watchdog is still armed (RuntimeWatchdogUSec=$wd_usec)"
elif [[ $wd_expect == on ]]; then
	if [[ -n $wd_usec && $wd_usec != 0 && $wd_usec != 0s && $wd_usec != off ]]; then
		if [[ $wd_usec == 14s || $wd_usec == 15s ]] &&
			{ [[ -f /usr/lib/systemd/system.conf.d/40-rpi-enable-watchdog.conf ]] ||
				{ [[ -f /boot/firmware/bcm2708-rpi-zero-w.dtb ]] && grep -aq 'early-watchdog' /boot/firmware/bcm2708-rpi-zero-w.dtb; }; }; then
			warn "hardware watchdog armed with legacy short timeout (RuntimeWatchdogUSec=$wd_usec; re-run install.sh to update to 1m/2m)"
		else
			ok "hardware watchdog armed (RuntimeWatchdogUSec=$wd_usec)"
		fi
		check "/dev/watchdog0 exists" test -e /dev/watchdog0
	else
		bad "hardware watchdog is not armed (RuntimeWatchdogUSec=${wd_usec:-unset})"
	fi
elif [[ -n $wd_usec && $wd_usec != 0 && $wd_usec != 0s && $wd_usec != off ]]; then
	ok "hardware watchdog armed by OS default (RuntimeWatchdogUSec=$wd_usec)"
	check "/dev/watchdog0 exists" test -e /dev/watchdog0
else
	info "hardware watchdog not armed (RuntimeWatchdogUSec=${wd_usec:-0})"
fi
if [[ $WIFI_WD == yes ]]; then
	check "ev-zero-wifi-watchdog.timer is active" systemctl is-active --quiet ev-zero-wifi-watchdog.timer
	r=$(systemctl show -p Result --value ev-zero-wifi-watchdog.service 2>/dev/null)
	[[ $r == success ]] && ok "last Wi-Fi watchdog run succeeded" || warn "last Wi-Fi watchdog run result: ${r:-unknown}"
else
	info "Wi-Fi watchdog disabled (--no-wifi-watchdog)"
fi

echo
((FAILED == 0)) && echo "device-check: OK" || echo "device-check: FAILED"
exit "$FAILED"
