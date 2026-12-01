#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Fails if tracked (or staged) files contain personal data or secrets. See SPEC §15.3.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

# Documented placeholders, plus the example MACs in the pinned upstream api.proto.
allowed_macs='02[:-]00[:-]00[:-]00[:-]00[:-]0[0-9]|00[:-]00[:-]00[:-]00[:-]00[:-]00|AA:BB:CC:DD:EE:FF|AC:BC:32:89:0E:A[9A]'
allowed_bare_macs='02000000000[0-9]|000000000000'
fail=0
files=$(git ls-files --cached --others --exclude-standard | grep -vE '^scripts/check-private\.sh$' || true)
[ -z "$files" ] && exit 0

report() { echo "check-private: $1" >&2; fail=1; }
search() { echo "$files" | tr '\n' '\0' | xargs -0 -r grep "$@" 2>/dev/null; }

# Files that must never be committed, even with git add -f.
# That includes image-builder configs and outputs, disk images, Wi-Fi or user setup files, and the
# daemon's state and identity files (but not identity.go or identity_test.go).
if hits=$(echo "$files" | grep -E -e '(^|/)(noise\.key|[^/]*\.key|state|state\.tmp\.[^/]*|[^/]*\.pyc)$|(^|/)(identity|identity\.tmp\.[^/]*)$|(^|/)__pycache__/|\.DS_Store$' \
	-e '^tools/image-builder/[^/]*\.conf$' -e '^tools/image-builder/(out|cache|work)/' -e '\.img(\.xz)?$' \
	-e '\.nmconnection$' -e '(^|/)(userconf\.txt|authorized_keys)$'); then
	report "file that must not be committed:"; echo "$hits" >&2
fi
# MAC addresses (colon or dash form) other than the placeholders.
if hits=$(search -nIoE '\b([0-9a-fA-F]{2}[:-]){5}[0-9a-fA-F]{2}\b' | grep -vE ":($allowed_macs)$"); then
	report "MAC-like address found:"; echo "$hits" >&2
fi
# MACs written as 12 hex digits after a "mac" label (mDNS TXT, logs).
if hits=$(search -nIoiE 'mac[=: ]+[0-9a-f]{12}\b' | grep -viE "($allowed_bare_macs)$"); then
	report "bare MAC found:"; echo "$hits" >&2
fi
# PEM blocks and OpenSSH private keys.
if hits=$(search -nIlE -- '-----BEGIN ([A-Z]+ )*PRIVATE KEY-----'); then
	report "private key material in:"; echo "$hits" >&2
fi
# 32-byte Base64 keys in key-like files.
if hits=$(echo "$files" | grep -iE '(\.key|psk|secret)' | tr '\n' '\0' | xargs -0 -r grep -nIE '^[A-Za-z0-9+/]{43}=$' 2>/dev/null); then
	report "Base64 key in key-like file:"; echo "$hits" >&2
fi
# Wi-Fi credentials in wpa_supplicant or NetworkManager syntax.
if hits=$(search -nIE '(^|[^A-Za-z_])(psk|wpa_passphrase)="[^"]+"|^[[:space:]]*psk=[^[:space:]]+'); then
	report "Wi-Fi credential found:"; echo "$hits" >&2
fi
# Image-builder secrets: a filled-in Wi-Fi password, user password or Noise key, other than the
# example's placeholder, and SHA-512 crypt password hashes.
# shellcheck disable=SC2016 # '$6$' is literal crypt syntax, not an expansion.
if hits=$(search -nIE '(WIFI_PSK|USER_PASSWORD)="[^"]+"|NOISE_KEY="[A-Za-z0-9+/]{43}="|\$6\$[./A-Za-z0-9]{1,16}\$[./A-Za-z0-9]{86}' |
	grep -vE 'WIFI_PSK="my-wifi-password"'); then
	report "image-builder secret found:"; echo "$hits" >&2
fi
# Private (RFC 1918) IPv4 addresses.
if hits=$(search -nIoE '\b(10\.[0-9]{1,3}|192\.168|172\.(1[6-9]|2[0-9]|3[01]))\.[0-9]{1,3}\.[0-9]{1,3}\b'); then
	report "private IPv4 address found:"; echo "$hits" >&2
fi
# Absolute home paths, other than documentation placeholders.
# shellcheck disable=SC2016 # '$USER' is a literal placeholder in the docs, not an expansion.
if hits=$(search -nIE '(/Users/|/home/)[A-Za-z0-9_.-]+/' | grep -vE '/home/pi/|/home/\$USER|/home/<|/Users/<'); then
	report "absolute home path:"; echo "$hits" >&2
fi
# Optional local deny-list (never committed): one fixed string per line. In a linked worktree
# .git is a file, so look in the common git directory.
deny="$(git rev-parse --git-common-dir)/info/private-patterns"
if [ -s "$deny" ]; then
	if hits=$(search -nIiF -f "$deny"); then
		report "deny-listed private value found:"; echo "$hits" >&2
	fi
fi
exit $fail
