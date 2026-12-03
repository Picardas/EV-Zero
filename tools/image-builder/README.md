# EV-Zero SD Card Image Builder

Builds a ready-to-flash Raspberry Pi OS Lite (32-bit) SD card image with EV-Zero, Wi-Fi stability hardening,
and your network/SSH settings pre-installed.

The builder is inspired by [OpenEO](https://github.com/minceheid/openeo)'s ready-to-flash SD card images. It is
an independent implementation and copies no OpenEO code.

## What `build-image.sh` does

1. Resolves (or builds via `make pi`) the 32-bit ARMv6 `ev-zero` binary.
2. Downloads the latest official **Raspberry Pi OS Lite (32-bit)** image (cached in `cache/`) and verifies its
   SHA-256 checksum, and also against `BASE_IMAGE_SHA256` when you pin one. After mounting it, it reads
   `VERSION_CODENAME` from the image's `os-release` (as text, never sourced) and stops unless it is `bookworm`
   or `trixie` (override with `ALLOW_UNSUPPORTED_BASE="yes"`).
3. Grows the root filesystem, slims down unnecessary packages (when `SLIM_IMAGE="yes"`), disables background
   apt timers, and runs a full `apt full-upgrade` inside the image under `qemu-arm`.
4. Configures hostname, timezone, Wi-Fi regulatory domain, optional locale, a NetworkManager 2.4 GHz Wi-Fi
   profile (`custom-wifi`), admin user, and SSH access. The admin user is finished at build time (an
   existing `pi` user is renamed in the image), so first boot never asks for a user. Without
   `USER_PASSWORD` it gets passwordless `sudo`; the base image's first-boot user wizard is turned off.
   - `WIFI_COUNTRY` is checked against the image's `iso3166.tab` before the long upgrade, and
     `cfg80211.ieee80211_regdom=<CC>` must end up in `cmdline.txt`.
   - The radio cannot start soft-blocked: the builder adds `rfkill.default_state=1` to `cmdline.txt`,
     removes the file literally named `*:wlan` that `raspi-config` leaves in `/var/lib/systemd/rfkill/` in a
     fresh image, seeds `platform-20300000.mmcnr:wlan` and `wlan` with `0`, writes
     `/etc/modprobe.d/zz-ev-zero-rfkill.conf` (`options rfkill default_state=1`) to override Trixie's
     `rfkill_default.conf`, and sets `WirelessEnabled=true` and `NetworkingEnabled=true` in `NetworkManager.state`
     without dropping its other keys.
   - Trixie first-boot services are neutralised, because the image is already configured: cloud-init is
     disabled (`/etc/cloud/cloud-init.disabled`), `systemd-firstboot` is masked, `systemd-networkd` is
     disabled, `NetworkManager-dispatcher.service` is enabled (so the NTP sync hook runs on interface up),
     `/etc/systemd/system-preset/00-ev-zero.preset` pins disabled/enabled unit states ahead of
     `90-systemd.preset`, `getty@tty1.service` and `/bin/bash` login shell (plus `/etc/subuid`/`/etc/subgid` on
     rename) are configured, and a netplan file that defines `wifis:` stops the build.
   - Single-core Pi Zero W first-boot timeout protection: writes
     `/etc/systemd/system.conf.d/90-ev-zero-device-timeout.conf` (`DefaultDeviceTimeoutSec=5min`) so slow
     first-boot work cannot trip `boot-firmware.mount` into `emergency.target`, and (when
     `regenerate_ssh_host_keys.service` is installed) writes
     `/etc/systemd/system/regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf`
     (`After=sysinit.target`, `Nice=19`) so SSH key generation does not compete with early boot. It also writes
     `50-ev-zero-first-boot-timeout.conf` (`TimeoutStartSec=5min`) drop-ins for
     `systemd-machine-id-commit.service` and `systemd-sysusers.service`. On a real Pi Zero W first boot both hit
     their 90 s timeout; a killed machine-id commit leaves the ID only in `/run`, so the next boot is a first
     boot again with a new machine-id.
   - SSH uses `ssh.service` (not `ssh.socket`). Key-only login is written to
     `/etc/ssh/sshd_config.d/00-ev-zero-ssh.conf`: sshd keeps the first value it reads, and `00-` sorts before
     the base image's own drop-ins. The builder then runs `sshd -T` inside the image to confirm what sshd
     will really do for the admin user.
5. Restores pristine first-boot state (`machine-id`, SSH host keys) so every flashed card generates unique
   identifiers on first boot, and always installs `ev-zero-ssh-hostkeys.service` (ordered after stock
   generators) so SSH host keys are present on first boot.
6. Runs `deploy/install.sh --sd-root` offline to install EV-Zero, enable SPI, disable Bluetooth (by default,
   with `enable_uart=0`, a `hciuart.service` drop-in, and serial `console=` tokens stripped from `cmdline.txt`
   so the UART stays off GPIO14/15), install the NetworkManager timesyncd dispatcher hook
   (`/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd`), configure Wi-Fi stability
   (`autoconnect-retries-default=0`, `wifi.powersave=2`, `brcmfmac roamoff=1`),
   enable the local-gateway Wi-Fi watchdog (with or without its last-resort reboot, `WIFI_WATCHDOG_REBOOT`),
   enable persistent logs and the BCM2835 hardware watchdog (both on by default for dedicated charger images), and
   generate (or install) `/etc/ev-zero/noise.key`.
7. Writes `/etc/ev-zero-image-release` (build facts, no secrets), checks the image with
   [`verify-image.sh`](verify-image.sh) (files and units including `90-ev-zero-timesyncd` and
   `NetworkManager-dispatcher.service`, `cmdline.txt` including `root=` and no serial `console=`, rfkill and
   NetworkManager state, SSH, the admin user, first-boot services including `DefaultDeviceTimeoutSec=5min`,
   `regenerate_ssh_host_keys.service` ordering and the machine-id commit and sysusers start timeouts, the Wi-Fi profile, UART/Bluetooth and the watchdog settings),
   byte-compares `90-ev-zero-timesyncd` and `ev-zero-wifi-watchdog.sh` with `deploy/`, runs
   `scripts/test-wifi-watchdog.sh --dropin` on the rendered watchdog settings, trims free space, and writes:
   - `out/ev-zero_<version>_<date>[_wifi].img.xz`
   - `out/ev-zero_<version>_<date>[_wifi].img.xz.sha256`
   - `out/ev-zero_<version>_<date>[_wifi].noise.key` (mode `0600`)

## Host setup (Linux and Ubuntu on WSL2)

### Requirements

- **Native Linux** (Debian/Ubuntu or similar) **or Windows with Ubuntu on WSL2**.
- **WSL2 is required on Windows** — WSL1 does not support loop devices (`losetup`) or `binfmt_misc`. Check
  with `wsl -l -v` in PowerShell and verify `VERSION` is `2`.
- **Keep the repository inside the Linux filesystem** (e.g. `~/EV-Zero`), **not** under `/mnt/c/`. Loop
  mounts, Linux file ownership, and `chroot` break or crawl on Windows DrvFs mounts.

Install the host packages:

```bash
sudo apt update
sudo apt install -y curl xz-utils fdisk util-linux e2fsprogs openssl qemu-user-static
```

On newer Debian releases, where `qemu-user-static` is only a transitional package, install `qemu-user` and
`qemu-user-binfmt` instead.

In minimal Linux container kernels that lack a built-in `vfat` driver, also install `mtools` and `dosfstools`
(`sudo apt install -y mtools dosfstools`). `build-image.sh` automatically falls back to extracting the FAT32
boot partition to a staging directory bind-mounted at `/boot/firmware`, writing it back with `mkfs.vfat` and
`mcopy`, and verifying the result with `fsck.vfat -n` and a full SHA-256 round-trip check.

Verify that 32-bit ARM emulation is registered and enabled:

```bash
cat /proc/sys/fs/binfmt_misc/qemu-arm
```

The first line should print `enabled`, and the `flags:` line should contain `F`. Without the `F` flag the
interpreter must be a static binary, and `build-image.sh` stops with an explanation if it isn't. If the file is
missing or disabled:

```bash
sudo systemctl restart systemd-binfmt
# On WSL2 without systemd, or systems using binfmt-support instead (sudo apt install binfmt-support):
sudo update-binfmts --enable qemu-arm
```

On WSL2, `systemd-binfmt` only runs when systemd is enabled (`[boot] systemd=true` in `/etc/wsl.conf`).

If you want `build-image.sh` to compile `ev-zero` automatically, also install Go (or pre-build
`build/pi/ev-zero` on another machine and point `EV_ZERO_BIN` at it).

## Building an image

1. Copy the example configuration and restrict its permissions (it holds your Wi-Fi password and optionally
   a Noise key or user password):

   ```bash
   cd tools/image-builder
   cp ev-zero-image.conf.example ev-zero-image.conf
   chmod 600 ev-zero-image.conf
   ```

2. Edit `ev-zero-image.conf` with your Wi-Fi SSID/password, country code (`WIFI_COUNTRY`), timezone
   (`TIMEZONE`), SSH public key (`SSH_AUTHORIZED_KEYS`), and optional LAN `NTP_SERVER` (for example
   `192.0.2.1` or `<router-ip>`).

3. Check the config. This needs no root, downloads nothing and prints a summary without secrets:

   ```bash
   ./build-image.sh -n
   ```

4. Run the builder (from the Linux filesystem):

   ```bash
   sudo ./build-image.sh
   # Or with a custom config file:
   sudo ./build-image.sh -c /path/to/charger2.conf
   ```

   Because `apt full-upgrade` runs inside `qemu-arm` emulation, expect the build to take roughly 20–45 minutes.
   The base Raspberry Pi OS download is cached in `cache/` for subsequent runs. A root-only build log is
   written to `out/build-*.log` (secrets are never echoed into the log).

## Configuration reference

| Setting | Default | Description |
|---|---|---|
| `WIFI_SSID` / `WIFI_PSK` | `""` | 2.4 GHz Wi-Fi network credentials written to NetworkManager (`custom-wifi.nmconnection`). `WIFI_PSK` accepts an 8–63 character passphrase, a 64-character hex PSK, or empty for an open network; it must not start or end with a space or contain control characters. |
| `WIFI_HIDDEN` | `"no"` | Set `"yes"` for a hidden SSID. |
| `WIFI_COUNTRY` | `"GB"` | Two-letter ISO 3166 country code. Required to unblock the Wi-Fi radio. The United Kingdom is `GB`; `UK` is rejected. |
| `WIFI_BAND` | `"2.4"` | `"2.4"` sets `wifi.band=bg`; `"any"` leaves band unset (`"5"` is rejected because the Pi Zero W only supports 2.4 GHz). |
| `WIFI_POWER_SAVE` | `"no"` | `"no"` disables Wi-Fi power saving (`wifi.powersave=2`) in NetworkManager. |
| `WIFI_ROAMING` | `"no"` | `"no"` writes `/etc/modprobe.d/zz-ev-zero-brcmfmac.conf` (`options brcmfmac roamoff=1`), sorting after `/usr/lib/modprobe.d/rpi-brcmfmac.conf`. |
| `IMAGE_HOSTNAME` | `"ev-zero"` | Hostname announced over mDNS as `<hostname>.local`. |
| `TIMEZONE` | `"Europe/London"` | System timezone used by EV-Zero's charging timers. |
| `LOCALE` | `"en_GB.UTF-8"` | System locale. Empty keeps the base image default. |
| `ADMIN_USER` | `"pi"` | Non-root admin username (cannot be `root` or `ev-zero`). |
| `USER_PASSWORD` | `""` | Optional login password (hashed with SHA-512). Empty locks password login and configures passwordless `sudo` (`/etc/sudoers.d/010_ev-zero-admin`). |
| `SSH_AUTHORIZED_KEYS` | `""` | OpenSSH public key text or path to a `.pub` file (e.g. `"~/.ssh/id_ed25519.pub"`). |
| `ENABLE_SSH` | `"yes"` | Enables `ssh.service` at first boot; enforces key-only auth (`00-ev-zero-ssh.conf`) when keys are set and `USER_PASSWORD` is empty. With `"yes"`, the build stops unless `SSH_AUTHORIZED_KEYS` or `USER_PASSWORD` is set. |
| `EV_ZERO_BIN` | `""` | Path to 32-bit ARM `ev-zero` binary. Empty uses `../../build/pi/ev-zero` (building via `make pi` if Go is installed). |
| `NOISE_KEY` | `""` | Optional 32-byte Base64 ESPHome Noise PSK. Empty generates a fresh key during the build. |
| `NTP_SERVER` | `""` | Optional LAN NTP server IP/hostname (e.g. `192.0.2.1` or `<router-ip>`). Recommended for firewalled chargers. |
| `PERSISTENT_LOGS` | `"yes"` | Keeps `systemd-journald` logs across reboots, capped at 32 MB. |
| `WIFI_WATCHDOG` | `"yes"` | Enables the local-gateway Wi-Fi watchdog timer (pings the IPv4 default gateway every 2 minutes, zero external internet pings). Allowing ICMP echo (ping) from the charger to its gateway (or `WIFI_WATCHDOG_TARGET`) is recommended, not required: a gateway that answers ARP, or a connected Home Assistant, also counts as healthy. |
| `WIFI_WATCHDOG_TARGET` | `""` | Optional IPv4 address (e.g. `192.0.2.1`) for the Wi-Fi watchdog instead of the default gateway. Hostnames are rejected; `""` or `"auto"` means the gateway. |
| `WIFI_WATCHDOG_REBOOT` | `"yes"` | Allows the watchdog's last-resort reboot at the 12th failed check (about 28 min), after the Wi-Fi driver restart at check 9. It is guarded: never while charging, in mode On, with Boost on, or during a Timer or Smart schedule with a car plugged in; at most once per outage; and only when Wi-Fi is really down, not just a gateway that ignores pings. `"no"` never reboots (Wi-Fi recovery still runs). |
| `ENABLE_HW_WATCHDOG` | `"yes"` | Enables the BCM2835 hardware watchdog (`RuntimeWatchdogSec=1m`, `RebootWatchdogSec=2m`; adds `dtparam=watchdog=on` only on older kernels/DTBs without `early-watchdog`). Enabled by default for dedicated charger images; set `"no"` to disable (`0`/`0`). |
| `DISABLE_BT` | `"yes"` | Adds `dtoverlay=disable-bt` with `enable_uart=0`, strips serial `console=` tokens from `cmdline.txt` (saved in `/usr/local/share/ev-zero/cmdline-serial-console`), adds the `hciuart.service.d/10-ev-zero.conf` drop-in, and removes `bluez`/`pi-bluetooth` when `SLIM_IMAGE="yes"` to reduce 2.4 GHz contention. |
| `BASE_IMAGE_URL` | `raspios_lite_armhf_latest` | Official 32-bit Raspberry Pi OS Lite download URL. The `_latest` link follows new releases. |
| `BASE_IMAGE_SHA256` | `""` | Optional SHA-256 of the base `.img.xz`. When set, the build stops if the download's published checksum differs, so a pinned build cannot silently move to a newer release. |
| `ALLOW_UNSUPPORTED_BASE` | `"no"` | `"yes"` lets the build continue on a base release other than `bookworm` or `trixie`. |
| `SLIM_IMAGE` | `"yes"` | Purges unnecessary packages (`rpi-connect-lite`, `man-db`, `modemmanager`, `triggerhappy`, plus Bluetooth packages when `DISABLE_BT="yes"`), disables apt timers, and turns off audio/camera/display auto-detection. |
| `GROW_MB` | `1024` | Extra space (MB) added to the root partition before upgrading packages. |
| `XZ_LEVEL` | `6` | `xz` compression level (`0`–`9`). |
| `OUTPUT_DIR` | `./out` | Output directory for the `.img.xz`, `.sha256`, `.noise.key`, and build log. |
| `WORK_DIR` | `""` (`./work`) | Working directory for the unpacked/mounted image (deleted after build). Empty uses `./work`; point at a local Linux path (e.g. `"/var/tmp/ev-zero-work"`) when the repo is on a shared/container mount (`virtiofs`, `/mnt/c`). |
| `CACHE_DIR` | `""` (`./cache`) | Cache directory for the downloaded base Raspberry Pi OS image. Empty uses `./cache`. |
| `COPY_TO` | `""` | Optional folder to also copy `.img.xz` and `.sha256` into (e.g. `"/mnt/c/Users/<user>/Downloads"` on WSL2). `.noise.key` is intentionally **not** copied. |

## Base image releases

The builder accepts Raspberry Pi OS Lite (32-bit) **trixie** (the reference charger's release) and
**bookworm** bases. The default `_latest` URL always fetches the newest release, so a later Raspberry Pi OS can arrive
without warning; the codename check stops the build then. For a repeatable build, set `BASE_IMAGE_URL` to one
dated release from the Raspberry Pi download archive and `BASE_IMAGE_SHA256` to its published checksum.

Trixie images can include cloud-init, `systemd-firstboot` and netplan, which Raspberry Pi Imager's
customisation drives. The builder turns them off, so skip Imager's customisation (below); the image's settings
would otherwise be overwritten.

When `DISABLE_BT="yes"`, `deploy/install.sh` both sets `enable_uart=0` in `config.txt` and strips any serial
`console=` token (`serial*`, `ttyAMA*`, `ttyS*`) from `cmdline.txt` (saving the removed tokens in
`/usr/local/share/ev-zero/cmdline-serial-console`), so no serial console or `serial-getty@*` can reach GPIO14/15
even if firmware behaviour changes. Passing `--keep-bt` later restores the saved tokens ahead of `console=tty1`.

## Flashing with Raspberry Pi Imager

1. Open **Raspberry Pi Imager** on Linux, macOS, or Windows.
2. **Choose Device:** *Raspberry Pi Zero* (or any; ignored for custom images).
3. **Choose OS → Use custom:** select `out/ev-zero_<version>_<date>_wifi.img.xz`.
   - From Windows when building in WSL2, either set `COPY_TO="/mnt/c/Users/<user>/Downloads"` in your config
     or browse to `\\wsl.localhost\Ubuntu\home\<user>\EV-Zero\tools\image-builder\out`.
4. **Choose Storage:** your microSD card (8 GB or larger).
5. **When prompted for OS customisation, choose No (skip it).** Your Wi-Fi, hostname, timezone, user, and SSH
   settings are already baked into the image, and Imager customisation would overwrite them.

> **Mains safety:** Fitting the SD card inside the EO Mini Pro 2 exposes mains voltage and **must be carried
> out by a qualified electrician**. See [docs/install.md](../../docs/install.md).

## First boot and Home Assistant pairing

1. On first boot, the Pi expands its root filesystem, generates unique SSH host keys and `machine-id`, joins
   your Wi-Fi, and runs `ev-zero-firstboot.service` once (creating the `ev-zero` system user, loading udev
   rules, rendering the Avahi mDNS service file, and disabling itself). Wait **3–5 minutes**.
2. Verify EV-Zero is running, then run the read-only device check from the repository:
   ```bash
   ssh <user>@ev-zero.local sudo -u ev-zero ev-zero status
   make device-check HOST=<user>@ev-zero.local
   ```
3. Pair with Home Assistant:
   - Open **Settings → Devices & services** and configure the discovered **EO Mini Pro 2** ESPHome device (or
     add it manually by IP address on port `6053`).
   - Paste the encryption key from `out/ev-zero_<version>_<date>[_wifi].noise.key` (you can also read it on
     the charger with `sudo cat /etc/ev-zero/noise.key`).

## Security and secret handling

- **Treat `ev-zero-image.conf`, `out/*.noise.key`, and `out/*.img.xz` as secrets.** Keep the config at mode
  `0600`: `build-image.sh` runs it as root, refuses it if other users can change it, and warns if they can
  read it. The image and the work files are written with mode `0600`, and a failed build removes `work/`. The built image contains
  your Wi-Fi password, your ESPHome Noise encryption key, and any configured user password hash. Never upload
  or share them.
- `COPY_TO` copies only the `.img.xz` image and its `.sha256` checksum, never the `.noise.key` file, so the
  key stays inside your local `out/` directory with mode `0600`.
- `.gitignore` excludes `tools/image-builder/*.conf`, `out/`, `cache/`, `work/` and disk images, and
  `make check-private` rejects them (and filled-in passwords or keys) even if force-added.
- `WORK_DIR` is deleted with `rm -rf`, so the builder refuses a `WORK_DIR` that is, or contains, the
  repository, your home, `OUTPUT_DIR`, `CACHE_DIR` or `COPY_TO`, and one that has files it didn't create.
- If a build is killed abruptly and leaves mounts behind under `work/`, unmount them (`findmnt | grep work`)
  before running `build-image.sh` again.
