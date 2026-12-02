# shellcheck shell=bash
# SPDX-License-Identifier: MIT
#
# Offline checks of a built EV-Zero image (SPEC §13.6). Sourced by build-image.sh and by
# scripts/test-image-builder.sh; it defines functions only and changes nothing.
#
#   verify_image_root ROOT BOOT
#
# ROOT is the mounted root filesystem and BOOT the mounted boot partition. The expectations come
# from ROOT/etc/ev-zero-image-release, which is parsed as key=value lines, never sourced. Every
# failure is printed as "verify-image: Vn: ..." on stderr; the function returns 1 if any failed.
#
# The image's symlinks are absolute paths inside the image (for example
# /etc/systemd/system/multi-user.target.wants/ev-zero.service -> /etc/systemd/system/ev-zero.service),
# so the helpers resolve them under ROOT and never test them with -e, which would follow them on
# the build host.
#
# VERIFY_IMAGE_ROOT_UID (default 0) is the owner expected for root-owned files; the host tests set
# it to their own UID.

# vi_norm prints the absolute path $1 with "." and ".." removed lexically (".." stops at /).
vi_norm() {
	local -a out=() parts=()
	local part
	IFS=/ read -r -a parts <<<"$1"
	for part in "${parts[@]}"; do
		case $part in
		'' | .) ;;
		..) ((${#out[@]} == 0)) || unset 'out[${#out[@]}-1]' ;;
		*) out+=("$part") ;;
		esac
	done
	local IFS=/
	printf '/%s\n' "${out[*]}"
}

# vi_resolve ROOT PATH resolves symlinks (both intermediate directories and the final component)
# safely inside ROOT, never following links onto the build host.
vi_resolve() {
	local root=$1 p=$2 links=0 target seg cand cur=""
	local -a queue=() sub=()
	p=${p#/}
	IFS=/ read -r -a queue <<<"$p"
	while ((${#queue[@]} > 0)); do
		seg=${queue[0]}
		queue=("${queue[@]:1}")
		case $seg in
		'' | .) continue ;;
		..)
			cur=${cur%/*}
			continue
			;;
		esac
		cand=$cur/$seg
		if [[ -L $root$cand ]]; then
			links=$((links + 1))
			((links <= 32)) || return 1
			target=$(readlink -- "$root$cand") || return 1
			if [[ $target == /* ]]; then
				cur=""
				target=${target#/}
			fi
			IFS=/ read -r -a sub <<<"$target"
			queue=("${sub[@]}" "${queue[@]}")
		else
			cur=$cand
		fi
	done
	printf '%s\n' "${cur:-/}"
}

# vi_file ROOT PATH: PATH is (or links, inside ROOT, to) a regular file.
vi_file() {
	local r
	r=$(vi_resolve "$1" "$2") && [[ -f $1$r && ! -L $1$r ]]
}

# vi_exec ROOT PATH: PATH resolves inside ROOT to a regular executable file.
vi_exec() {
	local r
	r=$(vi_resolve "$1" "$2") && [[ -f $1$r && ! -L $1$r && -x $1$r ]]
}

# vi_present ROOT PATH: something (a file, a directory or any symlink, even a dangling one) is there.
vi_present() { [[ -L $1$2 || -e $1$2 ]]; }

vi_mode() { stat -c %a -- "$1" 2>/dev/null; }
vi_uid() { stat -c %u -- "$1" 2>/dev/null; }

# vi_masked ROOT UNIT: /etc/systemd/system/UNIT links to /dev/null.
vi_masked() {
	local l=$1/etc/systemd/system/$2
	[[ -L $l && $(readlink -- "$l") == /dev/null ]]
}

# vi_wanted ROOT UNIT: some target in /etc wants or requires UNIT.
vi_wanted() {
	local l
	for l in "$1"/etc/systemd/system/*.wants/"$2" "$1"/etc/systemd/system/*.requires/"$2"; do
		[[ -L $l || -f $l ]] && return 0
	done
	return 1
}

# vi_unit_file ROOT UNIT: a unit file for UNIT is installed (in /etc or the vendor directories).
vi_unit_file() {
	local d rd
	for d in /etc/systemd/system /usr/lib/systemd/system /lib/systemd/system; do
		rd=$(vi_resolve "$1" "$d") || continue
		[[ -L $1$rd/$2 || -f $1$rd/$2 ]] && return 0
	done
	return 1
}

vi_is_arm32_elf() {
	local h
	h=$(od -An -tx1 -N20 -- "$1" 2>/dev/null | tr -d ' \n')
	[[ ${h:0:8} == 7f454c46 && ${h:8:2} == 01 && ${h:10:2} == 01 && ${h:36:4} == 2800 ]]
}

vi_valid_noise_key() {
	[[ $(printf '%s' "$1" | base64 -d 2>/dev/null | wc -c) -eq 32 ]]
}

# vi_load_release FILE fills VI_REL from the key=value lines of FILE.
declare -gA VI_REL=()
vi_load_release() {
	local line key
	VI_REL=()
	[[ -f $1 && ! -L $1 ]] || return 1
	while IFS= read -r line || [[ -n $line ]]; do
		[[ -z $line || $line == \#* || $line != *=* ]] && continue
		key=${line%%=*}
		[[ $key =~ ^[A-Z0-9_]+$ ]] || continue
		VI_REL[$key]=${line#*=}
	done <"$1"
}

vi_rel() { printf '%s' "${VI_REL[$1]-}"; }

# vi_active_config FILE prints config.txt lines active on Pi Zero W (initial untagged header
# plus [all], [pi0], and [pi0w] sections, case-insensitive, CR stripped). Any other section
# ([pi4], [pi5], [cm4], [cm5], [gpio...], [EDID=...], [tryboot], [none], serial filters) is skipped.
vi_active_config() {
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

# vi_conf_value FILE KEY prints the value of the last active Pi Zero W "KEY=..." line.
vi_conf_value() {
	vi_active_config "$1" 2>/dev/null | sed -nE "s/^[[:space:]]*$2=([^[:space:]#]*).*/\1/p" | tail -n 1
}

# vi_dtb_has_early_watchdog ROOT BOOT matches deploy/install.sh's discriminator.
vi_dtb_has_early_watchdog() {
	if [[ -f $2/bcm2708-rpi-zero-w.dtb ]]; then
		grep -aq 'early-watchdog' "$2/bcm2708-rpi-zero-w.dtb"
		return
	fi
	vi_file "$1" /usr/lib/systemd/system.conf.d/40-rpi-enable-watchdog.conf
}

# vi_collect_dropins ROOT RELDIRS... echoes sorted "base<TAB>hostfile" lines (hostfile empty if
# masked to /dev/null), honoring systemd/kmod directory precedence and usrmerge deduplication.
vi_collect_dropins() {
	local root=$1
	shift
	local -A seen_dir=() by_base=()
	local d rd f base r
	for d in "$@"; do
		rd=$(vi_resolve "$root" "$d") || continue
		[[ -d $root$rd ]] || continue
		[[ -z ${seen_dir[$rd]+x} ]] || continue
		seen_dir[$rd]=1
		for f in "$root$rd"/*.conf; do
			[[ -L $f || -e $f ]] || continue
			base=${f##*/}
			[[ -z ${by_base[$base]+x} ]] || continue
			if r=$(vi_resolve "$root" "$rd/$base"); then
				if [[ $r == /dev/null ]]; then
					by_base[$base]=""
				elif [[ -f $root$r && ! -L $root$r ]]; then
					by_base[$base]=$root$r
				fi
			fi
		done
	done
	((${#by_base[@]} > 0)) || return 0
	while IFS= read -r base; do
		printf '%s\t%s\n' "$base" "${by_base[$base]}"
	done < <(printf '%s\n' "${!by_base[@]}" | LC_ALL=C sort)
}

# vi_effective_modprobe_opt ROOT MODULE PARAM prints the winning PARAM value across modprobe.d
# directories using LC_ALL=C basename ordering and last-option-wins semantics.
vi_effective_modprobe_opt() {
	local root=$1 mod=${2//-/_} param=$3 base f line word m opt ans=""
	local -a words=()
	while IFS=$'\t' read -r base f; do
		[[ -n $f ]] || continue
		while IFS= read -r line || [[ -n $line ]]; do
			line=${line%$'\r'}
			line=${line#"${line%%[![:space:]]*}"}
			[[ -n $line && $line != \#* ]] || continue
			read -r -a words <<<"$line"
			((${#words[@]} >= 3)) || continue
			[[ ${words[0]} == options ]] || continue
			m=${words[1]//-/_}
			[[ $m == "$mod" ]] || continue
			for word in "${words[@]:2}"; do
				[[ $word == \#* ]] && break
				if [[ $word == "$param="* ]]; then
					opt=${word#*=}
					ans=$opt
				fi
			done
		done <"$f"
	done < <(vi_collect_dropins "$root" /etc/modprobe.d /run/modprobe.d /usr/local/lib/modprobe.d /usr/lib/modprobe.d /lib/modprobe.d)
	printf '%s\n' "$ans"
}

# vi_effective_systemd_conf ROOT KEY prints "<basename>=<value>" of the winning drop-in in
# systemd system.conf.d directories under [Manager] in LC_ALL=C basename order.
vi_effective_systemd_conf() {
	local root=$1 key=$2 base f line sec="" winner=""
	while IFS=$'\t' read -r base f; do
		[[ -n $f ]] || continue
		sec=""
		while IFS= read -r line || [[ -n $line ]]; do
			line=${line%$'\r'}
			[[ $line =~ ^[[:space:]]*($|[#;]) ]] && continue
			if [[ $line =~ ^[[:space:]]*\[([^]]*)\] ]]; then
				sec=${BASH_REMATCH[1]}
				continue
			fi
			[[ $sec == Manager ]] || continue
			if [[ $line =~ ^[[:space:]]*([^=[:space:]]+)[[:space:]]*=[[:space:]]*([^[:space:]#;]*) ]] &&
				[[ ${BASH_REMATCH[1]} == "$key" ]]; then
				winner="$base=${BASH_REMATCH[2]}"
			fi
		done <"$f"
	done < <(vi_collect_dropins "$root" /etc/systemd/system.conf.d /run/systemd/system.conf.d /usr/local/lib/systemd/system.conf.d /usr/lib/systemd/system.conf.d /lib/systemd/system.conf.d)
	printf '%s\n' "$winner"
}

# vi_effective_start_timeout ROOT UNIT prints "<basename>=<value>" of the last TimeoutStartSec= or
# TimeoutSec= under [Service], reading UNIT's unit file and then its UNIT.d drop-ins in LC_ALL=C
# basename order (later wins, as in systemd). Empty if neither is set anywhere.
vi_effective_start_timeout() {
	local root=$1 unit=$2 base f line entry sec="" winner="" d rd uf=""
	local -a files=()
	for d in /etc/systemd/system /run/systemd/system /usr/local/lib/systemd/system /usr/lib/systemd/system /lib/systemd/system; do
		rd=$(vi_resolve "$root" "$d/$unit") || continue
		if [[ -f $root$rd && ! -L $root$rd ]]; then
			uf=$root$rd
			break
		fi
	done
	[[ -z $uf ]] || files+=("$unit"$'\t'"$uf")
	while IFS= read -r entry; do
		files+=("$entry")
	done < <(vi_collect_dropins "$root" "/etc/systemd/system/$unit.d" "/run/systemd/system/$unit.d" \
		"/usr/local/lib/systemd/system/$unit.d" "/usr/lib/systemd/system/$unit.d" "/lib/systemd/system/$unit.d")
	for entry in "${files[@]}"; do
		base=${entry%%$'\t'*}
		f=${entry#*$'\t'}
		[[ -n $f ]] || continue
		sec=""
		while IFS= read -r line || [[ -n $line ]]; do
			line=${line%$'\r'}
			[[ $line =~ ^[[:space:]]*($|[#;]) ]] && continue
			if [[ $line =~ ^[[:space:]]*\[([^]]*)\] ]]; then
				sec=${BASH_REMATCH[1]}
				continue
			fi
			[[ $sec == Service ]] || continue
			if [[ $line =~ ^[[:space:]]*(TimeoutStartSec|TimeoutSec)[[:space:]]*=[[:space:]]*([^[:space:]#;]*) ]]; then
				winner="$base=${BASH_REMATCH[2]}"
			fi
		done <"$f"
	done
	printf '%s\n' "$winner"
}

verify_image_root() {
	local root=$1 boot=$2 rid=${VERIFY_IMAGE_ROOT_UID:-0}
	local VI_FAILS=0 f u l n home uid want got first conf r rf
	local etc_sd=/etc/systemd/system
	vi_fail() {
		printf 'verify-image: %s\n' "$*" >&2
		VI_FAILS=$((VI_FAILS + 1))
	}

	if ! vi_load_release "$root/etc/ev-zero-image-release"; then
		vi_fail "V1: /etc/ev-zero-image-release is missing"
		return 1
	fi
	local k
	for k in ADMIN_USER WIFI_COUNTRY WIFI_PROFILE ENABLE_SSH SSH_KEY_ONLY SSH_KEYS PASSWORDLESS_SUDO \
		DISABLE_BT WIFI_WATCHDOG WIFI_WATCHDOG_REBOOT RFKILL_SEED WIFI_POWER_SAVE WIFI_ROAMING ENABLE_HW_WATCHDOG; do
		[[ -v VI_REL[$k] ]] || vi_fail "V1: /etc/ev-zero-image-release has no $k"
	done
	((VI_FAILS == 0)) || return 1
	local admin cc_want
	admin=$(vi_rel ADMIN_USER)
	cc_want=$(vi_rel WIFI_COUNTRY)

	# --- V1: EV-Zero files, units, key and the tools it relies on ---------------------------
	f=$root/usr/local/bin/ev-zero
	if [[ -f $f && ! -L $f ]]; then
		[[ $(vi_mode "$f") == 755 ]] || vi_fail "V1: /usr/local/bin/ev-zero mode is $(vi_mode "$f"), not 0755"
		vi_is_arm32_elf "$f" || vi_fail "V1: /usr/local/bin/ev-zero is not a 32-bit ARM ELF executable"
	else
		vi_fail "V1: /usr/local/bin/ev-zero is missing"
	fi
	for f in $etc_sd/ev-zero.service $etc_sd/ev-zero-firstboot.service $etc_sd/ev-zero-reboot.path \
		$etc_sd/ev-zero-reboot.service /usr/local/share/ev-zero/firstboot-pending \
		/usr/local/share/ev-zero/install.sh /usr/local/share/ev-zero/options \
		/etc/NetworkManager/conf.d/99-ev-zero-wifi.conf; do
		vi_file "$root" "$f" || vi_fail "V1: expected file missing: $f"
	done
	for u in ev-zero.service ev-zero-firstboot.service ev-zero-reboot.path; do
		l=$etc_sd/multi-user.target.wants/$u
		if ! [[ -L $root$l ]] || ! vi_file "$root" "$l"; then
			vi_fail "V1: $u is not enabled (multi-user.target.wants/$u)"
		fi
	done
	f=$root/etc/ev-zero/noise.key
	if [[ -f $f && ! -L $f ]]; then
		[[ $(vi_mode "$f") == 600 && $(vi_uid "$f") == "$rid" ]] || vi_fail "V1: /etc/ev-zero/noise.key is not root-owned mode 0600"
		[[ $(vi_mode "$root/etc/ev-zero") == 700 ]] || vi_fail "V1: /etc/ev-zero is not mode 0700"
		vi_valid_noise_key "$(tr -d '[:space:]' <"$f")" || vi_fail "V1: /etc/ev-zero/noise.key is not a 32-byte Base64 key"
	else
		vi_fail "V1: /etc/ev-zero/noise.key is missing"
	fi
	vi_file "$root" /usr/bin/ping || vi_file "$root" /bin/ping || vi_fail "V1: ping is missing (iputils-ping is required)"
	[[ $(vi_mode "$root/etc/ev-zero-image-release") == 644 ]] || vi_fail "V1: /etc/ev-zero-image-release is not mode 0644"
	conf=$boot/config.txt
	vi_active_config "$conf" 2>/dev/null | grep -E '^[[:space:]]*dtparam=([^#]*,)?spi=on([[:space:],#]|$)' >/dev/null ||
		vi_fail "V1: SPI is not enabled in config.txt"
	f=$root/etc/NetworkManager/conf.d/99-ev-zero-wifi.conf
	grep -qx 'autoconnect-retries-default=0' "$f" 2>/dev/null || vi_fail "V1: autoconnect-retries-default=0 missing from 99-ev-zero-wifi.conf"
	if [[ $(vi_rel WIFI_POWER_SAVE) == no ]]; then
		grep -qx 'wifi.powersave=2' "$f" 2>/dev/null || vi_fail "V1: wifi.powersave=2 missing from 99-ev-zero-wifi.conf"
	fi
	f=$root/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd
	if [[ -f $f && ! -L $f ]]; then
		[[ $(vi_mode "$f") == 755 && $(vi_uid "$f") == "$rid" ]] ||
			vi_fail "V1: /etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd is not root-owned mode 0755"
		[[ $(head -n 1 -- "$f") == '#!/bin/bash' ]] ||
			vi_fail "V1: /etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd does not start with #!/bin/bash"
	else
		vi_fail "V1: /etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd is missing"
	fi
	l=$etc_sd/dbus-org.freedesktop.nm-dispatcher.service
	if [[ -L $root$l ]]; then
		r=$(vi_resolve "$root" "$l" 2>/dev/null || true)
		if [[ $r != */NetworkManager-dispatcher.service ]] || ! vi_file "$root" "$r" ||
			vi_masked "$root" NetworkManager-dispatcher.service; then
			vi_fail "V1: NetworkManager-dispatcher.service alias ($l) does not resolve to an unmasked NetworkManager-dispatcher.service"
		fi
	else
		vi_fail "V1: NetworkManager-dispatcher.service is not enabled ($l missing)"
	fi
	! vi_present "$root" /etc/modprobe.d/99-ev-zero-brcmfmac.conf ||
		vi_fail "V1: legacy /etc/modprobe.d/99-ev-zero-brcmfmac.conf is present"
	got=$(vi_effective_modprobe_opt "$root" brcmfmac roamoff)
	if [[ $(vi_rel WIFI_ROAMING) == no ]]; then
		[[ $got == 1 ]] || vi_fail "V1: effective brcmfmac roamoff is '${got:-unset}', expected 1"
	else
		[[ $got != 1 ]] || vi_fail "V1: effective brcmfmac roamoff is 1 despite WIFI_ROAMING=yes"
	fi
	if vi_dtb_has_early_watchdog "$root" "$boot"; then
		if vi_active_config "$conf" 2>/dev/null | grep -E '^[[:space:]]*dtparam=([^#]*,)?watchdog=on([[:space:],#]|$)' >/dev/null; then
			vi_fail "V1: config.txt enables dtparam=watchdog=on on an early-watchdog DTB/kernel"
		fi
	elif [[ $(vi_rel ENABLE_HW_WATCHDOG) == yes ]]; then
		vi_active_config "$conf" 2>/dev/null | grep -E '^[[:space:]]*dtparam=([^#]*,)?watchdog=on([[:space:],#]|$)' >/dev/null ||
			vi_fail "V1: dtparam=watchdog=on missing from config.txt"
	fi
	if [[ $(vi_rel ENABLE_HW_WATCHDOG) == yes ]]; then
		got=$(vi_effective_systemd_conf "$root" RuntimeWatchdogSec)
		[[ $got == "99-ev-zero-watchdog.conf=1m" ]] ||
			vi_fail "V1: winning RuntimeWatchdogSec is '${got:-unset}', expected '99-ev-zero-watchdog.conf=1m'"
		got=$(vi_effective_systemd_conf "$root" RebootWatchdogSec)
		[[ $got == "99-ev-zero-watchdog.conf=2m" ]] ||
			vi_fail "V1: winning RebootWatchdogSec is '${got:-unset}', expected '99-ev-zero-watchdog.conf=2m'"
	else
		got=$(vi_effective_systemd_conf "$root" RuntimeWatchdogSec)
		[[ $got == "99-ev-zero-watchdog.conf=0" ]] ||
			vi_fail "V1: winning RuntimeWatchdogSec is '${got:-unset}', expected '99-ev-zero-watchdog.conf=0'"
		got=$(vi_effective_systemd_conf "$root" RebootWatchdogSec)
		[[ $got == "99-ev-zero-watchdog.conf=0" ]] ||
			vi_fail "V1: winning RebootWatchdogSec is '${got:-unset}', expected '99-ev-zero-watchdog.conf=0'"
	fi
	! vi_present "$root" /etc/initramfs-tools/conf.d/99-ev-zero-chroot-modules.conf ||
		vi_fail "V1: temporary chroot initramfs override 99-ev-zero-chroot-modules.conf was left behind"
	for f in bootcode.bin start.elf fixup.dat kernel.img initramfs bcm2708-rpi-zero-w.dtb; do
		[[ -s $boot/$f ]] || vi_fail "V1: boot file /boot/firmware/$f is missing or empty"
	done
	if [[ $(vi_rel DISABLE_BT) == yes ]]; then
		[[ -s $boot/overlays/disable-bt.dtbo ]] || vi_fail "V1: /boot/firmware/overlays/disable-bt.dtbo is missing or empty"
	fi
	local vmlinuz="" kver="" mod_dir="" brcm_ko=""
	vmlinuz=$(compgen -G "$root/boot/vmlinuz-*-rpi-v6" 2>/dev/null | LC_ALL=C sort -V | tail -n 1 || true)
	if [[ -n $vmlinuz ]]; then
		kver=${vmlinuz#"$root/boot/vmlinuz-"}
		if [[ ! -s $boot/kernel.img ]] || ! cmp -s "$vmlinuz" "$boot/kernel.img"; then
			vi_fail "V1: /boot/firmware/kernel.img does not match /boot/vmlinuz-$kver"
		fi
		if [[ ! -f $root/boot/initrd.img-$kver ]] || [[ ! -s $boot/initramfs ]] || ! cmp -s "$root/boot/initrd.img-$kver" "$boot/initramfs"; then
			vi_fail "V1: /boot/firmware/initramfs does not match /boot/initrd.img-$kver"
		fi
		if [[ $(vi_rel WIFI_PROFILE) == yes ]]; then
			for u in "/usr/lib/modules/$kver" "/lib/modules/$kver"; do
				mod_dir=$(vi_resolve "$root" "$u" 2>/dev/null || true)
				if [[ -n $mod_dir && -d $root$mod_dir ]]; then
					brcm_ko=$(find "$root$mod_dir" -type f -name 'brcmfmac.ko*' -print -quit 2>/dev/null || true)
					[[ -z $brcm_ko ]] || break
				fi
			done
			[[ -n $brcm_ko ]] || vi_fail "V1: brcmfmac.ko* missing in Pi Zero W module tree for $kver"
		fi
	elif [[ $(vi_rel WIFI_PROFILE) == yes ]]; then
		local has_v6_mod_dir=0
		for u in /usr/lib/modules /lib/modules; do
			mod_dir=$(vi_resolve "$root" "$u" 2>/dev/null || true)
			[[ -n $mod_dir && -d $root$mod_dir ]] || continue
			while IFS= read -r l; do
				[[ -d $l ]] || continue
				has_v6_mod_dir=1
				brcm_ko=$(find "$l" -type f -name 'brcmfmac.ko*' -print -quit 2>/dev/null || true)
				[[ -z $brcm_ko ]] || break 2
			done < <({ compgen -G "$root$mod_dir/*-rpi-v6" || true; compgen -G "$root$mod_dir/*-v6+" || true; })
		done
		if ((has_v6_mod_dir == 1)) && [[ -z $brcm_ko ]]; then
			vi_fail "V1: brcmfmac.ko* missing from Pi Zero W kernel module tree"
		fi
	fi

	# --- V2: cmdline.txt is one line and carries the regulatory domain ----------------------
	f=$boot/cmdline.txt
	if [[ -f $f ]]; then
		[[ $(grep -c '' "$f") -eq 1 ]] || vi_fail "V2: cmdline.txt must be exactly one line"
		grep -Eq '(^|[[:space:]])root=[^[:space:]]+' "$f" || vi_fail "V2: cmdline.txt has no root= parameter"
		got=$(grep -oE '(^|[[:space:]])cfg80211\.ieee80211_regdom=[^[:space:]]*' "$f" | sed 's/.*=//' | sort -u)
		[[ $got == "$cc_want" ]] || vi_fail "V2: cmdline.txt cfg80211.ieee80211_regdom is '${got//$'\n'/,}', not '$cc_want'"
		got=$(grep -oE '(^|[[:space:]])rfkill\.default_state=[^[:space:]]*' "$f" | sed 's/.*=//' | sort -u)
		[[ $got == 1 ]] || vi_fail "V2: cmdline.txt rfkill.default_state is '${got//$'\n'/,}', not '1'"
	else
		vi_fail "V2: cmdline.txt is missing"
	fi

	# --- V3: the Wi-Fi radio is not soft-blocked on first boot ------------------------------
	local rk=$root/var/lib/systemd/rfkill
	! vi_present "$rk" '/*:wlan' || vi_fail "V3: a literal '*:wlan' file is left in /var/lib/systemd/rfkill"
	for f in "$rk"/*:wlan; do
		[[ $f == "$rk/*:wlan" ]] && continue
		[[ $(cat -- "$f" 2>/dev/null) == 0 ]] || vi_fail "V3: ${f#"$root"} does not hold 0 (radio would start blocked)"
	done
	[[ -f $rk/$(vi_rel RFKILL_SEED) ]] || vi_fail "V3: rfkill seed /var/lib/systemd/rfkill/$(vi_rel RFKILL_SEED) is missing"
	[[ -f $rk/wlan && $(cat -- "$rk/wlan" 2>/dev/null) == 0 ]] || vi_fail "V3: /var/lib/systemd/rfkill/wlan is missing or does not hold 0"
	if [[ $(vi_effective_modprobe_opt "$root" rfkill default_state) == 0 ]]; then
		vi_fail "V3: effective modprobe rfkill default_state is 0 (would soft-block Wi-Fi)"
	fi
	f=$root/var/lib/NetworkManager/NetworkManager.state
	grep -qx 'WirelessEnabled=true' "$f" 2>/dev/null || vi_fail "V3: NetworkManager.state lacks WirelessEnabled=true"
	! grep -qx 'NetworkingEnabled=false' "$f" 2>/dev/null || vi_fail "V3: NetworkManager.state has NetworkingEnabled=false"

	# --- V4: SSH service state -------------------------------------------------------------
	if compgen -G "$root/etc/ssh/ssh_host_*_key" >/dev/null; then
		vi_fail "V4: pre-baked /etc/ssh/ssh_host_*_key files are present (must be generated on first boot)"
	fi
	if [[ $(vi_rel ENABLE_SSH) == yes ]]; then
		vi_wanted "$root" ssh.service || vi_fail "V4: ssh.service is not enabled"
		! vi_masked "$root" ssh.service || vi_fail "V4: ssh.service is masked"
		vi_wanted "$root" ev-zero-ssh-hostkeys.service || vi_fail "V4: ev-zero-ssh-hostkeys.service is not enabled"
		! vi_masked "$root" ev-zero-ssh-hostkeys.service || vi_fail "V4: ev-zero-ssh-hostkeys.service is masked"
		vi_file "$boot" /ssh || vi_fail "V4: /boot/firmware/ssh is missing"
	else
		! vi_wanted "$root" ssh.service || vi_fail "V4: ssh.service is enabled but ENABLE_SSH=no"
		! vi_present "$boot" /ssh || vi_fail "V4: /boot/firmware/ssh exists but ENABLE_SSH=no"
	fi
	! vi_wanted "$root" ssh.socket || vi_fail "V4: ssh.socket is enabled (ssh.service is used instead)"

	# --- V5: key-only sshd settings take effect ---------------------------------------------
	local sd=$root/etc/ssh/sshd_config.d ours=00-ev-zero-ssh.conf
	for f in 99-ev-zero-ssh.conf rename_user.conf; do
		! vi_present "$sd" "/$f" || vi_fail "V5: stale /etc/ssh/sshd_config.d/$f is present"
	done
	if [[ $(vi_rel SSH_KEY_ONLY) == yes ]]; then
		if [[ -f $sd/$ours ]]; then
			if ! grep -qx 'PasswordAuthentication no' "$sd/$ours" || ! grep -qx 'KbdInteractiveAuthentication no' "$sd/$ours"; then
				vi_fail "V5: $ours does not turn off password and keyboard-interactive login"
			fi
			[[ $(vi_mode "$sd/$ours") == 644 ]] || vi_fail "V5: $ours is not mode 0644"
		else
			vi_fail "V5: /etc/ssh/sshd_config.d/$ours is missing"
		fi
		# sshd keeps the first value it reads, so nothing that sorts earlier may set these.
		while IFS= read -r f; do
			[[ $f == "$ours" ]] && break
			! grep -Eiq '^[[:space:]]*(PasswordAuthentication|KbdInteractiveAuthentication|ChallengeResponseAuthentication)[[:space:]]' "$sd/$f" ||
				vi_fail "V5: /etc/ssh/sshd_config.d/$f sorts before $ours and sets password authentication"
		done < <(cd "$sd" 2>/dev/null && LC_ALL=C ls -1 -- *.conf 2>/dev/null)
		f=$root/etc/ssh/sshd_config
		first=$(grep -nEi '^[[:space:]]*(Include[[:space:]]+/etc/ssh/sshd_config\.d/\*\.conf|PasswordAuthentication|KbdInteractiveAuthentication)([[:space:]]|$)' "$f" 2>/dev/null |
			head -n 1)
		[[ $first =~ ^[0-9]+:[[:space:]]*[Ii]nclude ]] ||
			vi_fail "V5: sshd_config does not include sshd_config.d/*.conf before its own password settings"
	else
		! vi_present "$sd" "/$ours" || vi_fail "V5: $ours is present but SSH_KEY_ONLY=no"
	fi

	# --- V6: admin user, keys and sudo -----------------------------------------------------
	local shell resolved_shells
	l=$(grep -E "^$admin:" "$root/etc/passwd" 2>/dev/null | head -n 1)
	if [[ -n $l ]]; then
		uid=$(cut -d: -f3 <<<"$l")
		home=$(cut -d: -f6 <<<"$l")
		shell=$(cut -d: -f7 <<<"$l")
		if [[ -z $shell || $shell == */nologin || $shell == */false ]]; then
			vi_fail "V6: $admin has non-interactive login shell '${shell:-empty}'"
		elif ! vi_exec "$root" "$shell"; then
			vi_fail "V6: $admin login shell '$shell' is missing or not executable"
		elif vi_file "$root" /etc/shells; then
			resolved_shells=$root$(vi_resolve "$root" /etc/shells)
			grep -qxF -- "$shell" "$resolved_shells" ||
				vi_fail "V6: $admin login shell '$shell' is not listed in /etc/shells"
		fi
		n=$(vi_rel SSH_KEYS)
		f=$root$home/.ssh/authorized_keys
		if [[ $n =~ ^[1-9][0-9]*$ ]]; then
			if [[ -f $f && ! -L $f ]]; then
				[[ $(vi_mode "$f") == 600 && $(vi_uid "$f") == "$uid" ]] ||
					vi_fail "V6: authorized_keys is not mode 0600 owned by $admin"
				[[ $(vi_mode "$root$home/.ssh") == 700 ]] || vi_fail "V6: ~$admin/.ssh is not mode 0700"
				got=$(grep -cvE '^[[:space:]]*(#|$)' "$f" || true)
				[[ $got == "$n" ]] || vi_fail "V6: authorized_keys holds $got keys, expected $n"
			else
				vi_fail "V6: ~$admin/.ssh/authorized_keys is missing"
			fi
		fi
		got=$(grep -E "^$admin:" "$root/etc/shadow" 2>/dev/null | cut -d: -f2)
		if [[ $(vi_rel PASSWORDLESS_SUDO) == yes ]]; then
			f=$root/etc/sudoers.d/010_ev-zero-admin
			if [[ -f $f && ! -L $f ]]; then
				[[ $(vi_mode "$f") == 440 && $(vi_uid "$f") == "$rid" ]] || vi_fail "V6: 010_ev-zero-admin is not root-owned mode 0440"
				grep -qx "$admin ALL=(ALL) NOPASSWD: ALL" "$f" || vi_fail "V6: 010_ev-zero-admin does not grant $admin passwordless sudo"
			else
				vi_fail "V6: /etc/sudoers.d/010_ev-zero-admin is missing"
			fi
			[[ $got == '*' ]] || vi_fail "V6: $admin's password is not locked ('*') although sudo is passwordless"
		else
			[[ $got == \$* ]] || vi_fail "V6: $admin has no password hash although USER_PASSWORD was set"
		fi
	else
		vi_fail "V6: admin user '$admin' is missing from /etc/passwd"
	fi
	if [[ $admin != pi ]]; then
		! grep -q '^pi:' "$root/etc/passwd" 2>/dev/null ||
			vi_fail "V6: the base image's 'pi' user is still present"
		for f in /etc/subuid /etc/subgid; do
			if [[ -f $root$f ]] && grep -q '^pi:' "$root$f" 2>/dev/null; then
				vi_fail "V6: $f still has a 'pi:' entry after rename to '$admin'"
			fi
		done
	fi
	l=$etc_sd/getty.target.wants/getty@tty1.service
	if ! [[ -L $root$l ]] || ! vi_file "$root" "$l" || vi_masked "$root" getty@tty1.service; then
		vi_fail "V6: getty@tty1.service is not enabled for local console login"
	fi
	for f in "$root"/var/lib/ev-zero/identity "$root"/var/lib/ev-zero/identity.tmp.*; do
		[[ -L $f || -e $f ]] && vi_fail "V6: ${f#"$root"} is pre-baked (it must be written on the charger)"
	done

	# --- V7: no Trixie first-boot service fights NetworkManager or the user setup ----------
	if [[ -f $root/etc/machine-id && ! -L $root/etc/machine-id ]]; then
		got=$(tr -d '[:space:]' <"$root/etc/machine-id")
		[[ -z $got || $got == uninitialized ]] ||
			vi_fail "V7: /etc/machine-id is '$got' (expected empty or 'uninitialized')"
	else
		vi_fail "V7: /etc/machine-id is missing or a symlink"
	fi
	! vi_wanted "$root" userconfig.service || vi_fail "V7: userconfig.service is still enabled"
	if [[ -d $root/etc/cloud ]]; then
		[[ -f $root/etc/cloud/cloud-init.disabled ]] || vi_fail "V7: /etc/cloud/cloud-init.disabled is missing"
	fi
	if vi_unit_file "$root" systemd-firstboot.service; then
		vi_masked "$root" systemd-firstboot.service || vi_fail "V7: systemd-firstboot.service is not masked"
	fi
	for u in systemd-networkd.service systemd-networkd.socket systemd-networkd-wait-online.service; do
		! vi_wanted "$root" "$u" || vi_fail "V7: $u is enabled"
	done
	for f in "$root"/etc/netplan/*.yaml; do
		[[ -f $f ]] || continue
		! grep -Eq '^[[:space:]]*wifis:' "$f" || vi_fail "V7: netplan ${f#"$root"} defines wifis:"
	done
	f=/etc/systemd/system-preset/00-ev-zero.preset
	if vi_file "$root" "$f"; then
		got=$root$(vi_resolve "$root" "$f")
		for u in 'disable userconfig.service' 'disable systemd-networkd.service' \
			'disable systemd-networkd.socket' 'disable systemd-networkd-wait-online.service' \
			'enable NetworkManager-dispatcher.service' \
			'disable ssh.socket' 'enable getty@tty1.service'; do
			grep -qxF "$u" "$got" || vi_fail "V7: $f lacks '$u'"
		done
		if [[ $(vi_rel ENABLE_SSH) == yes ]]; then
			grep -qxF 'enable ssh.service' "$got" || vi_fail "V7: $f lacks 'enable ssh.service'"
		else
			grep -qxF 'disable ssh.service' "$got" || vi_fail "V7: $f lacks 'disable ssh.service'"
		fi
	else
		vi_fail "V7: $f is missing"
	fi
	got=$(vi_effective_systemd_conf "$root" DefaultDeviceTimeoutSec)
	[[ $got == "90-ev-zero-device-timeout.conf=5min" ]] ||
		vi_fail "V7: winning DefaultDeviceTimeoutSec is '${got:-unset}', expected '90-ev-zero-device-timeout.conf=5min'"
	if vi_unit_file "$root" regenerate_ssh_host_keys.service && ! vi_masked "$root" regenerate_ssh_host_keys.service; then
		f=$etc_sd/regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf
		if vi_file "$root" "$f"; then
			rf=$root$(vi_resolve "$root" "$f")
			if ! grep -qxF 'After=sysinit.target' "$rf" || ! grep -qxF 'Nice=19' "$rf"; then
				vi_fail "V7: regenerate_ssh_host_keys.service lacks the After=sysinit.target / Nice=19 drop-in"
			fi
		else
			vi_fail "V7: regenerate_ssh_host_keys.service lacks the After=sysinit.target / Nice=19 drop-in"
		fi
	fi
	for u in systemd-machine-id-commit.service systemd-sysusers.service; do
		if ! vi_unit_file "$root" "$u" || vi_masked "$root" "$u"; then
			continue
		fi
		got=$(vi_effective_start_timeout "$root" "$u")
		[[ $got == "50-ev-zero-first-boot-timeout.conf=5min" ]] ||
			vi_fail "V7: winning $u start timeout is '${got:-unset}', expected '50-ev-zero-first-boot-timeout.conf=5min'"
	done

	# --- V8: the Wi-Fi profile ---------------------------------------------------------------
	f=$root/etc/NetworkManager/system-connections/custom-wifi.nmconnection
	if [[ $(vi_rel WIFI_PROFILE) == yes ]]; then
		if [[ -f $f && ! -L $f ]]; then
			[[ $(vi_mode "$f") == 600 && $(vi_uid "$f") == "$rid" ]] || vi_fail "V8: custom-wifi.nmconnection is not root-owned mode 0600"
			grep -qx '\[connection\]' "$f" || vi_fail "V8: custom-wifi.nmconnection lacks [connection]"
			grep -qx 'type=wifi' "$f" || vi_fail "V8: custom-wifi.nmconnection lacks type=wifi"
			grep -qx '\[wifi\]' "$f" || vi_fail "V8: custom-wifi.nmconnection lacks [wifi]"
			grep -Eq '^ssid=.+' "$f" || vi_fail "V8: custom-wifi.nmconnection lacks ssid="
			if [[ $(vi_rel WIFI_BAND) == 2.4 ]]; then
				grep -qx 'band=bg' "$f" || vi_fail "V8: custom-wifi.nmconnection lacks band=bg"
			fi
			if [[ $(vi_rel WIFI_PSK_SET) == yes ]]; then
				grep -qx '\[wifi-security\]' "$f" || vi_fail "V8: custom-wifi.nmconnection lacks [wifi-security]"
				grep -qx 'key-mgmt=wpa-psk' "$f" || vi_fail "V8: custom-wifi.nmconnection lacks key-mgmt=wpa-psk"
				grep -Eq '^psk=.+' "$f" || vi_fail "V8: custom-wifi.nmconnection lacks psk="
			fi
		else
			vi_fail "V8: custom-wifi.nmconnection is missing"
		fi
		vi_exec "$root" /usr/sbin/wpa_supplicant || vi_exec "$root" /sbin/wpa_supplicant ||
			vi_fail "V8: wpa_supplicant binary is missing"
		vi_file "$root" /usr/lib/firmware/regulatory.db || vi_file "$root" /lib/firmware/regulatory.db ||
			vi_fail "V8: regulatory.db is missing"
		local fw_found=0 nv_found=0 ext fw_dir
		for fw_dir in /usr/lib/firmware/brcm /lib/firmware/brcm; do
			for ext in .bin .bin.xz .bin.zst; do
				vi_file "$root" "$fw_dir/brcmfmac43430-sdio$ext" && fw_found=1
			done
			for ext in .txt .txt.xz .txt.zst; do
				vi_file "$root" "$fw_dir/brcmfmac43430-sdio.raspberrypi,model-zero-w$ext" && nv_found=1
			done
		done
		((fw_found == 1)) || vi_fail "V8: brcmfmac43430-sdio firmware binary is missing"
		((nv_found == 1)) || vi_fail "V8: brcmfmac43430-sdio Zero W NVRAM file is missing"
	else
		! vi_present "$f" '' || vi_fail "V8: custom-wifi.nmconnection exists but no WIFI_SSID was set"
	fi

	# --- V9: Bluetooth off and the UART off GPIO14/15 (install.sh owns these) --------------
	# Belt-and-braces: enable_uart=0 keeps the PL011 off GPIO14/15 and install.sh strips serial
	# console= tokens from cmdline.txt.
	if [[ $(vi_rel DISABLE_BT) == yes ]]; then
		vi_active_config "$conf" 2>/dev/null | grep -E '^[[:space:]]*dtoverlay=(pi3-)?disable-bt([[:space:],#]|$)' >/dev/null ||
			vi_fail "V9: dtoverlay=disable-bt missing from config.txt"
		got=$(vi_conf_value "$conf" enable_uart)
		[[ $got == 0 ]] || vi_fail "V9: the last enable_uart in config.txt is '${got:-unset}', not 0"
		if [[ -f $boot/cmdline.txt ]]; then
			got=$(grep -oE '(^|[[:space:]])console=(serial|ttyAMA|ttyS)[0-9]+[^[:space:]]*' "$boot/cmdline.txt" | sed 's/^[[:space:]]*//' | paste -sd' ' - || true)
			[[ -z $got ]] || vi_fail "V9: cmdline.txt still has a serial console ($got)"
		fi
		f=$root$etc_sd/hciuart.service.d/10-ev-zero.conf
		if vi_unit_file "$root" hciuart.service && ! vi_masked "$root" hciuart.service && vi_wanted "$root" hciuart.service; then
			if ! grep -qx '\[Unit\]' "$f" 2>/dev/null || ! grep -qx 'ConditionPathExists=!/' "$f"; then
				vi_fail "V9: hciuart.service is enabled without the 10-ev-zero.conf drop-in (it would fail on boot)"
			fi
		fi
	fi

	# --- V10: Wi-Fi watchdog settings --------------------------------------------------------
	f=$root$etc_sd/ev-zero-wifi-watchdog.service.d/10-ev-zero.conf
	if [[ $(vi_rel WIFI_WATCHDOG) == yes ]]; then
		l=/usr/local/share/ev-zero/ev-zero-wifi-watchdog.sh
		if ! vi_file "$root" "$l" || [[ $(vi_mode "$root$l") != 755 ]]; then
			vi_fail "V10: $l is missing or not mode 0755"
		fi
		vi_file "$root" $etc_sd/ev-zero-wifi-watchdog.service || vi_fail "V10: ev-zero-wifi-watchdog.service is missing"
		vi_file "$root" $etc_sd/ev-zero-wifi-watchdog.timer || vi_fail "V10: ev-zero-wifi-watchdog.timer is missing"
		[[ -L $root$etc_sd/timers.target.wants/ev-zero-wifi-watchdog.timer ]] || vi_fail "V10: ev-zero-wifi-watchdog.timer is not enabled"
		want="WATCHDOG_ALLOW_REBOOT=$(vi_rel WIFI_WATCHDOG_REBOOT)"
		[[ -z $(vi_rel WIFI_WATCHDOG_TARGET) ]] || want+=$'\n'"WATCHDOG_TARGET=$(vi_rel WIFI_WATCHDOG_TARGET)"
		got=$(sed -n 's/^Environment=//p' "$f" 2>/dev/null | LC_ALL=C sort)
		want=$(LC_ALL=C sort <<<"$want")
		[[ $got == "$want" ]] || vi_fail "V10: 10-ev-zero.conf sets '${got//$'\n'/ }', expected '${want//$'\n'/ }'"
	else
		! vi_present "$root" $etc_sd/ev-zero-wifi-watchdog.service || vi_fail "V10: watchdog service installed but WIFI_WATCHDOG=no"
		! vi_present "$root" $etc_sd/timers.target.wants/ev-zero-wifi-watchdog.timer ||
			vi_fail "V10: watchdog timer enabled but WIFI_WATCHDOG=no"
	fi

	unset -f vi_fail
	((VI_FAILS == 0))
}
