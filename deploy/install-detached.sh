#!/bin/bash
# SPDX-License-Identifier: MIT
# EV-Zero (SPEC §12.3): `make deploy` starts this as a transient systemd unit, so the install runs
# outside the SSH session and a Wi-Fi drop cannot kill it halfway. The output goes to a root-only
# log, because it can contain the new encryption key. If the installer asks for a reboot (SPI has
# just been enabled), the reboot is scheduled 30 s after success, so `make deploy` can show the log
# first. Arguments are passed to install.sh unchanged.
set -u

readonly LOG=/root/ev-zero-install.log
umask 077

dir=$(dirname "$(readlink -f "$0")")
rc=0
bash "$dir/install.sh" "$@" >"$LOG" 2>&1 || rc=$?

if [[ $rc -eq 0 ]] && grep -q "REBOOT REQUIRED" "$LOG"; then
	if systemd-run --quiet --unit=ev-zero-install-reboot --on-active=30s systemctl reboot; then
		echo "The Pi reboots in 30 s to finish the install." >>"$LOG"
	else
		echo "Could not schedule the reboot; run: sudo reboot" >>"$LOG"
	fi
fi
exit "$rc"
