# Installing EV-Zero

> ⚠️ **Unofficial, and mains voltage.** EV-Zero is an independent hobby project, not affiliated with EO
> Charging. Fitting the SD card means opening a mains-powered charger, and **that step must be carried out by a
> qualified electrician** (§2). Read the disclaimer in the [README](../README.md) first.

## 1. Prepare the SD card

The charger's computer is a **Raspberry Pi Zero W**. It needs the **32-bit Lite** edition of Raspberry Pi
OS:
- The Zero W cannot run 64-bit.
- The Lite edition has no desktop, and EV-Zero doesn't need one.

### What you need
- A microSD card, 8 GB or larger. An "endurance" or A1-rated card lasts longer in an always-on device.
- A computer with an SD card reader.
- **Raspberry Pi Imager**, from <https://www.raspberrypi.com/software/>. It is available for Windows, macOS
  and Linux; on Debian/Ubuntu you can also run `sudo apt install rpi-imager`.
- Your Wi-Fi name (SSID) and password. **The Pi Zero W only supports 2.4 GHz Wi-Fi.** Use a WPA2 or WPA2/WPA3
  mixed network; WPA3-only networks may not work.
- An SSH key pair on your computer. If you don't have one, create it with:
  ```sh
  ssh-keygen -t ed25519 -C "ev-zero"
  ```
  The public key is `~/.ssh/id_ed25519.pub`. Never share the file without `.pub`.

### Write the image
1. Open Raspberry Pi Imager.
2. **Device:** *Raspberry Pi Zero*. The Zero W is listed under this entry.
3. **Operating system:** *Raspberry Pi OS (other)*, then **Raspberry Pi OS Lite (32-bit)**. Take the latest
   release listed.
4. **Storage:** your microSD card. Double-check that it's the right drive, because it will be erased.
5. When Imager offers **OS customisation**, apply these settings. Newer Imager versions show them as wizard
   steps; older ones have them under *Edit settings*.

   | Setting | Value |
   |---|---|
   | Hostname | e.g. `ev-zero`, which makes the charger reachable as `ev-zero.local` |
   | Username and password | Your own choice. Use a strong password. |
   | Wireless LAN | Your 2.4 GHz SSID and password |
   | **Wireless LAN country** | Your country, e.g. `GB`. **Wi-Fi stays off until this is set.** |
   | Locale: **time zone** | e.g. `Europe/London`. **The charging timers use local time.** |
   | Locale: keyboard | Your layout |
   | SSH | Enable SSH with **public-key authentication only**, and paste the contents of your `.pub` file |

6. Write the card and let Imager verify it, then eject it.

### Optional: build a ready-to-flash image (Linux or WSL2)
If you have Linux or Windows with Ubuntu on WSL2, you can build a complete, pre-upgraded Raspberry Pi OS Lite
(32-bit) image with EV-Zero, your Wi-Fi credentials, SSH key, and Wi-Fi stability hardening already baked in.
Flash the resulting `.img.xz` with Raspberry Pi Imager (**Use custom**, skipping OS customisation), and skip
the deploy step in §3. Check your settings first with `./build-image.sh -n` (no root, no download): it refuses,
for example, an image nobody could log in to, or `WIFI_COUNTRY="UK"` (use `GB`). The builder works on Bookworm
and Trixie base images and turns off Trixie's cloud-init first-boot setup, which would otherwise redo the
settings. See [tools/image-builder/README.md](../tools/image-builder/README.md).

### Optional: install EV-Zero onto a freshly flashed card
On Linux, the card's two partitions mount automatically after writing (`bootfs` and `rootfs`). You can
install EV-Zero onto the card offline. It finishes setting itself up on first boot.

```sh
make pi
sudo deploy/install.sh --sd-root /media/$USER/rootfs --sd-boot /media/$USER/bootfs
```

macOS and Windows can't mount the `rootfs` ext4 partition directly, so either use the WSL2 image builder above
or the online install in §3 instead.

## 2. Fit the card in the charger (qualified electrician only)

> ⚠️ **Danger: mains voltage.** The Raspberry Pi is inside the charger, behind covers that protect against
> 230 V. **This step must be carried out by a qualified electrician.** Do not open the charger yourself.

**What to ask your electrician for:** replace the microSD card in the charger's internal Raspberry Pi Zero W
with the one you have prepared. No other changes are needed. Ask for the original card back, and label it:
it is your way back to the original software.

## 3. First boot and install

1. Wait **3–5 minutes**. The first boot of a Pi Zero W is slow, because it expands the filesystem and applies
   your settings.
2. Find the charger:
   ```sh
   ping ev-zero.local
   ```
   If that fails, look for the hostname in your router's list of connected devices.
3. Connect, and bring the OS up to date. Do this before isolating the charger from the internet (§4):
   ```sh
   ssh <user>@ev-zero.local
   sudo apt update && sudo apt full-upgrade -y && sudo reboot
   ```
4. From your computer, in this repository:
   ```sh
   make deploy HOST=<user>@ev-zero.local
   ```
   - The install runs on the Pi as a background job, so it finishes even if Wi-Fi or SSH drops. If the
     connection drops, wait a few minutes, then read the result with
     `ssh -t <user>@ev-zero.local sudo cat /root/ev-zero-install.log`, and delete that file afterwards.
   - On a fresh card it has just enabled SPI, so the Pi **reboots by itself 30 s after the install**.
   - **Save the encryption key it prints.** Home Assistant needs it. You can show it again at any time with
     `ssh -t <user>@ev-zero.local sudo cat /etc/ev-zero/noise.key`.
5. Check that it is running:
   ```sh
   ssh <user>@ev-zero.local sudo -u ev-zero ev-zero status
   ```
   You should see `controller: connected`.
6. Run the read-only device check from your computer. It changes nothing on the Pi, and prints a PASS, WARN or
   FAIL line for each service, Wi-Fi, UART, SSH, clock and watchdog setting:
   ```sh
   make device-check HOST=<user>@ev-zero.local
   ```
   It should end with `device-check: OK`. WARN lines (NTP not synced yet, say) are fine on a fresh boot; a FAIL
   line names what to look at.

**Tip:** reserve the charger's IP address in your router (a DHCP reservation), so Home Assistant always
finds it at the same address.

## 4. Keep it secure

### Updates
- **If the charger can reach the internet,** turn on automatic security updates. They don't reboot the
  charger by themselves.
  ```sh
  sudo apt install -y unattended-upgrades
  sudo dpkg-reconfigure -plow unattended-upgrades   # answer "Yes"
  ```
- **If the charger is firewalled from the internet** (recommended, see below), `unattended-upgrades` can't reach
  the package mirrors. Update by hand on a schedule instead, using one of two approaches:
  - temporarily allow internet access, run `sudo apt update && sudo apt full-upgrade`, then close it again;
  - point apt at a LAN package cache, such as `apt-cacher-ng`, that the firewall allows.

### Wi-Fi reliability defaults
The Pi Zero W lives inside a wall-mounted charger enclosure and only has 2.4 GHz Wi-Fi. By default,
`deploy/install.sh` (including upgrades of existing installs) applies five stability measures (the first four
have opt-out flags; the NTP dispatcher hook is always installed):

- **Unlimited reconnect retries & power saving off** (`/etc/NetworkManager/conf.d/99-ev-zero-wifi.conf`):
  sets `autoconnect-retries-default=0` so NetworkManager never gives up after router reboots, and sets
  `wifi.powersave=2` (and runs `iw dev wlan0 set power_save off` on live installs). Pass
  `--keep-wifi-powersave` to leave power saving to the OS (unlimited reconnect retries stay enabled), or
  `--wifi-powersave-off` later to turn power saving off again.
- **Firmware roaming off** (`/etc/modprobe.d/zz-ev-zero-brcmfmac.conf`): writes `options brcmfmac roamoff=1`
  to stop the Wi-Fi chip dropping off while hunting between access points (and removes any legacy
  `99-ev-zero-brcmfmac.conf`). Pass `--keep-wifi-roaming` to keep driver default roaming (writing `roamoff=0`
  if the OS enables `roamoff=1` in `/usr/lib/modprobe.d/rpi-brcmfmac.conf`), or `--no-wifi-roaming` later to
  disable it again. Also installs `/etc/modprobe.d/zz-ev-zero-rfkill.conf` (`options rfkill default_state=1`)
  when the OS defaults rfkill to blocked and `cmdline.txt` has a Wi-Fi country code (`cfg80211.ieee80211_regdom=`).
- **Bluetooth off** (`dtoverlay=disable-bt` in `config.txt`): reduces 2.4 GHz radio contention on the shared
  Pi Zero W antenna. Pass `--keep-bt` to leave Bluetooth enabled (it also removes the line if EV-Zero added it
  earlier; a line you added yourself is left alone), or `--disable-bt` later to add the overlay again. Either
  change takes effect after the next reboot.
  - Disabling Bluetooth frees the Pi's main UART, which the firmware would then turn on, with a serial console,
    on GPIO14/15. What the charger's board connects there is unknown, so the installer also adds
    `enable_uart=0` to `config.txt` (in its own marked block), installs a drop-in
    (`/etc/systemd/system/hciuart.service.d/10-ev-zero.conf`) that stops `hciuart.service` from starting and
    failing without Bluetooth, and strips any serial `console=` argument (`serial*`, `ttyAMA*`, `ttyS*`) from
    `cmdline.txt` (saving the removed tokens in `/usr/local/share/ev-zero/cmdline-serial-console`). If you set
    `enable_uart=1` yourself, it is kept (with a warning) and `cmdline.txt` is left alone (or restored if EV-Zero
    stripped it earlier).
  - `--keep-bt` removes the UART block and `hciuart` drop-in again (unless another `config.txt` line still
    disables Bluetooth) and restores any saved serial `console=` tokens ahead of `console=tty1` in `cmdline.txt`.
- **Immediate NTP sync on Wi-Fi up** (`/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd`): always installed
  (including on upgrades and regardless of `--ntp`). Whenever a non-loopback interface comes up or gets a DHCPv4
  lease while the clock is not yet NTP-synchronised, it nudges `systemd-timesyncd` (with a 60 s cooldown) so
  Timer mode gets a trusted clock within seconds instead of waiting through `timesyncd` retry backoff after a
  reboot or router outage. If NetworkManager is installed without `NetworkManager-dispatcher.service` enabled,
  the installer warns so you can enable it (`sudo systemctl enable NetworkManager-dispatcher.service`); images
  from `tools/image-builder/` enable it automatically.
- **Local-gateway Wi-Fi watchdog** (`ev-zero-wifi-watchdog.timer`): starting 3 minutes after boot, and then
  2 minutes after each check finishes, it pings the charger's IPv4 default gateway (or the IPv4 address given
  with `--wifi-watchdog-target <lan-ip>`, for example `192.0.2.1`; `--wifi-watchdog-target auto` goes back to
  the gateway). It never pings anything on the internet. A check also counts as fine if Home Assistant is
  connected, or if the host answers on the local network (ARP) but ignores pings. For a target on another VLAN
  or subnet, that local answer comes from the gateway the charger reaches it through. Recovery steps, by the
  number of failed checks in a row:
  - 3 (and 12, 21, …): reconnect Wi-Fi;
  - 6 (and 15, 24, …): switch the Wi-Fi radio off and on and, only if that doesn't bring it back, restart
    NetworkManager;
  - 9 (and 18, 27, …), at most 3 times per outage: **restart the Wi-Fi driver** (unbind and rebind the Wi-Fi
    chip's driver, logged as "level 2.5"). This clears the known Pi Zero W fault where the chip stays
    associated but stops passing traffic, so it runs even while the charger is charging or reboots are off.
  - It reboots the Pi only as a last resort: at most once per outage, from the 12th failed check (about 28
    minutes into the outage), and only if Wi-Fi itself is down, meaning not connected **and** not associated
    with your access point. It never reboots while the car is charging, while the mode is **On** (which comes
    back as Off after a restart), while **Boost** is on, or in Timer or Smart mode with a car plugged in and the clock trusted (a reboot loses
    clock trust, see [Clock and Timer mode](#clock-and-timer-mode)). If Wi-Fi is up but the router or internet
    is down, a reboot can't help, so it doesn't reboot.
  - The target must be an **IPv4 address**; hostnames are refused. If an older install saved a hostname, an
    upgrade drops it with a warning and goes back to the gateway; set an address with
    `--wifi-watchdog-target <lan-ip>`.
  - The radio is never left off: if a recovery step is interrupted (the unit stopped, a crash), it turns the
    radio back on and rebinds the driver on the way out or at the next check. After a power cut during a
    recovery step, Wi-Fi comes back at the latest at the first check, about 3 minutes after boot.
  - Pass `--no-wifi-watchdog-reboot` to keep the Wi-Fi recovery but never reboot (`--wifi-watchdog-reboot`
    allows it again), or `--no-wifi-watchdog` to turn the watchdog off (`--wifi-watchdog` turns it back on).
    These settings are kept on later runs.

Your Wi-Fi and watchdog choices are recorded in `/usr/local/share/ev-zero/options` and preserved across plain
upgrades (`make deploy` without repeating those flags), and the installer prints them at the end. Use the
counter-flags above (`--wifi-powersave-off`, `--no-wifi-roaming`, `--disable-bt`, `--wifi-watchdog`,
`--wifi-watchdog-target auto`, `--wifi-watchdog-reboot`) to change them later; `--uninstall` removes the saved
options and the watchdog's state directory.

### Recover from a frozen Pi (recommended)
`--hw-watchdog` is opt-in when running `deploy/install.sh` on an existing Pi (because it changes a
system-wide systemd setting), and enabled by default in `tools/image-builder` (`ENABLE_HW_WATCHDOG="yes"`).
When enabled, it configures systemd's BCM2835 hardware watchdog (`RuntimeWatchdogSec=1m`,
`RebootWatchdogSec=2m`) so a frozen kernel resets within ~16 s (the driver's hardware heartbeat ceiling)
while giving PID 1 a full minute to boot and 2 min to shut down. On older kernels/DTBs without firmware
`early-watchdog` (Bookworm), it also adds `dtparam=watchdog=on` in `config.txt`; on Trixie (`early-watchdog`
in `bcm2708-rpi-zero-w.dtb`) it omits `dtparam=watchdog=on`. Later installs keep it, and `--uninstall`
removes EV-Zero's drop-in. To disable systemd's watchdog explicitly, run `install.sh` with `--no-hw-watchdog`
(which writes `0` into `99-ev-zero-watchdog.conf`), or remove the drop-in to fall back to the OS default (`1m`
on Raspberry Pi OS Trixie, disarmed on Bookworm):

```sh
sudo rm /etc/systemd/system.conf.d/99-ev-zero-watchdog.conf
sudo systemctl daemon-reexec
systemctl show -p RuntimeWatchdogUSec -p RebootWatchdogUSec
```

`RuntimeWatchdogUSec=0` confirms it is disarmed (on Trixie the OS `40-rpi-enable-watchdog.conf` keeps it at `1min` unless `--no-hw-watchdog` is passed). `dtparam=watchdog=on` (if present on Bookworm) can stay.

### SSH
Keep SSH **key-only**, as set in Imager. sshd uses the **first** value it reads for each setting, and reads the
files in `/etc/ssh/sshd_config.d/` in name order before the rest of `sshd_config`. So a key-only setting must sit
in a file that sorts first: images from `tools/image-builder` write `/etc/ssh/sshd_config.d/00-ev-zero-ssh.conf`
(`PasswordAuthentication no`, `KbdInteractiveAuthentication no`). If you set it by hand, use a `00-` name too, not
`99-`. Check what is really in effect, for both settings:

```sh
sudo sshd -T -C user=<user>,host=localhost,addr=127.0.0.1 | grep -Ei '^(passwordauthentication|kbdinteractiveauthentication) '
```

Both lines should end in `no`.

### Network isolation (recommended)
EV-Zero only ever *accepts* connections. It never connects out, apart from NTP for the clock and (when the
Wi-Fi watchdog is enabled) local ICMP pings to its gateway. That makes it easy to isolate:

| Allow | Purpose |
|---|---|
| Home Assistant → charger, TCP **6053** | ESPHome API |
| Your admin machines → charger, TCP **22** | SSH |
| Charger → your router or LAN NTP server, UDP **123** | Clock sync. **Timer mode needs it to keep to its windows** (see [Clock and Timer mode](#clock-and-timer-mode)). |
| Charger → router / default gateway, ICMP echo (ping) | Local-gateway Wi-Fi watchdog (or to the host given to `--wifi-watchdog-target`). Recommended, not required: a router that drops pings but answers on the LAN (ARP) still counts as reachable. Not needed with `--no-wifi-watchdog`. |
| Charger → internet | **Block**, over IPv4 *and* IPv6 |

Things to know when you isolate it:
- **mDNS does not cross VLANs or subnets.** If Home Assistant is on a different network from the charger,
  auto-discovery won't happen. Add the device by IP address (next section), or run an mDNS reflector on
  your router.
- **NTP:** if internet access is blocked, the charger must use a local time server. Pass `--ntp <router-ip>`
  (for example `--ntp 192.0.2.1`) to the installer, or set it yourself in
  `/etc/systemd/timesyncd.conf`, for example `NTP=<router-ip>`, then run
  `sudo systemctl restart systemd-timesyncd`. Either way, `/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd`
  nudges `systemd-timesyncd` as soon as Wi-Fi connects (including when `timesyncd.conf` is edited by hand).
  Check the result with `timedatectl` (it should show "System clock synchronized: yes").
- **Wi-Fi watchdog:** a gateway that blocks ICMP echo from IoT clients is normally fine, because the watchdog
  also accepts an ARP answer from it or a connected Home Assistant. A `--wifi-watchdog-target` on another VLAN
  works the same way: the ARP answer then comes from the gateway (the next hop) the charger reaches it through. If your network blocks those too (for
  example with client isolation), allow ICMP echo to the gateway, point `--wifi-watchdog-target <lan-ip>` at an
  always-on LAN host that answers pings (such as Home Assistant), or pass `--no-wifi-watchdog-reboot` or
  `--no-wifi-watchdog`.
- **Give the charger a fixed IP address** (a DHCP reservation), so firewall rules and Home Assistant can
  rely on it.

### Clock and Timer mode
The Pi Zero W has no battery-backed clock. After a power cut it starts from the time it last saved, so its clock
runs late by about the length of the cut until NTP corrects it. EV-Zero therefore keeps to the timer windows only
while the clock is **trusted**, meaning NTP has synced it on this boot within the last 7 days. Home Assistant's
**Clock Synced** entity shows whether the clock is trusted. `ev-zero status` shows it as `clock_synced`, with
`clock_last_sync` giving how long ago the last sync was seen, or `none this boot`.

- **Wi-Fi or NTP outage with the power on:** Timer mode keeps to its windows for at least 7 days after the last
  sync. After about 9 hours without NTP, `timedatectl` reports "System clock synchronized: no". This is the
  kernel's own flag, and EV-Zero keeps its trust.
- **Reboot or power cut with no NTP:** for the first 5 minutes after boot, Timer mode does not charge. This gives
  the router time to come back after a whole-house power cut. If the clock is still not trusted after that,
  Timer mode charges at the fixed maximum whenever the car is plugged in. This is a fallback, so the
  randomised start delay does not apply. The car still gets charged, but **not on schedule**. Once NTP syncs, Timer mode returns to its
  windows, and charging stops within about 15 s if the time is outside them.
- **No sync for 7 days:** Timer mode charges at the fixed maximum in the same way, until NTP syncs again.
- **Restarting the service** keeps the trust. **Rebooting the Pi** loses it until NTP syncs again.

If charging must keep to the windows, make sure the charger can reach its time server soon after a reboot.
In mode Off it does not charge.

Smart mode follows the same rules: with a trusted clock it follows its list of slots, or the timers when the list is empty; with an untrusted clock it waits 5 minutes after boot and then charges.

## 5. Add it to Home Assistant

Home Assistant should show a newly discovered **ESPHome** device called **EO Mini Pro 2**. Choose
**Configure** and paste the encryption key.

If it doesn't appear, go to **Settings → Devices & services → Add integration → ESPHome** and enter the
charger's IP address with port `6053`.

For a ready-made card with the status, mode buttons, timers and power graphs, see
[Home Assistant dashboard](dashboard.md). The full list of entities is in the
[specification](SPEC.md#96-entities). Use them in dashboards and automations, and add
`sensor.eo_mini_pro_2_total_energy` to the Energy dashboard.

To follow charging slots planned by your supplier, see [Smart mode](smart-mode.md). Its extra entities are added disabled; that page says which to enable.

To see an estimate of what charging costs, see [Charging cost](charging-cost.md).

### Restart from Home Assistant

The device page's **Configuration** card has a **Restart** button (`button.eo_mini_pro_2_restart`). It reboots
the charger's Raspberry Pi, so you don't need SSH or the circuit breaker. HA asks for no confirmation.

- Any charge stops first, and the Pi is offline for about a minute while it reboots.
- **Mode On comes back as Off**, as after any restart or power cut. Set it to On again if you want the charge
  to continue. Timer mode stays on Timer.
- After the reboot the clock is not trusted until NTP syncs. Timer mode waits up to 5 minutes for that, as after
  a power cut (see [Clock and Timer mode](#clock-and-timer-mode)).
- A press in the first 5 minutes after a boot is refused, so an automation cannot cause a reboot loop.

The installer sets this up with two small systemd units, `ev-zero-reboot.path` and `ev-zero-reboot.service`.
EV-Zero itself stays unprivileged.

## Logs

EV-Zero logs only events (state changes, connections, faults), a few KB a day.

- **On the charger:** read them with `journalctl -u ev-zero`, adding `-f` to follow. Raspberry Pi OS keeps the
  journal **in RAM by default**, so logs are cleared at each reboot, including after a power cut or crash.
  **Recommended:** install with `--persistent-logs` (opt-in in `deploy/install.sh` because it changes a
  system-wide journald setting; enabled by default in `tools/image-builder` via `PERSISTENT_LOGS="yes"`).
  Logs then survive reboots, capped at 32 MB, with the oldest
  deleted automatically; the wear on the SD card is negligible at EV-Zero's rate. To undo it, delete
  `/etc/systemd/journald.conf.d/90-ev-zero-logs.conf` and restart `systemd-journald`.
- **In Home Assistant:** go to *Settings → Devices & services → ESPHome → EO Mini Pro 2 → Configure* and turn on
  **"Subscribe to logs from the device"**. The charger's log lines then appear in *Settings → System → Logs*.
  Lines logged while HA was disconnected (up to 256) are sent when it reconnects, marked `[replayed hh:mm:ss]`.
  Anything lost in a crash or power cut is only in the charger's persistent journal.

## Troubleshooting

| Symptom | Check |
|---|---|
| Never joins Wi-Fi | That the Wireless LAN country is set (the United Kingdom is `GB`, not `UK`). That the network is 2.4 GHz, not WPA3-only. That the SSID and password are exact (case-sensitive). |
| Wi-Fi is "blocked" or the radio stays off after a reboot | `rfkill list` (look for `Soft blocked: yes`), `nmcli radio wifi`, and `cat /proc/cmdline` for `cfg80211.ieee80211_regdom=`. `sudo raspi-config nonint do_wifi_country GB` (your country) and `sudo rfkill unblock wifi` fix a missing country or a block. The Wi-Fi watchdog turns a NetworkManager-disabled radio back on at its next failed check, but leaves an rfkill block alone. |
| `ev-zero.local` not found | Wait longer on first boot. Look the device up in your router. Older Windows versions may need the IP address instead of `.local`. |
| SSH asks for a password or rejects the key | That the `.pub` key was pasted in Imager, and that you connect as the username you set |
| `controller: disconnected` | That SPI is enabled and you rebooted after the install. Then `journalctl -u ev-zero -n 50`. |
| HA says the key is wrong | Use the key printed at install time, or read it with `sudo cat /etc/ev-zero/noise.key` |
| Restart does nothing, and after a minute the log says "reboot did not happen within 1m0s" | `systemctl status ev-zero-reboot.path`. Re-run the installer to enable it again. |
| `make deploy` says "Unit ev-zero-install.service already exists" | An earlier install is still running. Wait for it, then read `/root/ev-zero-install.log`. |
| Timer mode charges outside its windows | Whether **Clock Synced** is off in HA. If so, check `timedatectl` and that UDP 123 to the time server is allowed (see [Clock and Timer mode](#clock-and-timer-mode)). |
| Clock Synced stays off for minutes after a reboot | Run `journalctl -b -o short-monotonic -u systemd-timesyncd -t ev-zero-timesyncd`. Check that `/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd` exists, `systemctl is-enabled NetworkManager-dispatcher.service` is `enabled`, and `systemd-timesyncd.service` is active. |
| Emergency mode on first boot of a Raspberry Pi Imager card | On a single-core Pi Zero W, stock first-boot filesystem growth, swap setup and SSH key generation can exceed systemd's 90 s device timeout for `/boot/firmware`. Power-cycle the Pi once so first boot continues. Images built with `tools/image-builder/` include `DefaultDeviceTimeoutSec=5min` and order `regenerate_ssh_host_keys.service` after `sysinit.target` (`Nice=19`) to prevent this. |
| Switches or modes in Home Assistant snap back, and the log has `Home Assistant command rejected: context deadline exceeded` | The command took more than 10 s. Before v0.1.3 every settings change waited for the state file to reach the SD card, and a slow card can take seconds per write. Since v0.1.3 the write happens in the background, so this should no longer appear. If it still does, check the card: `awk '$3=="mmcblk0"{printf "%.0f ms per write\n", $11/$8}' /proc/diskstats` should print tens of milliseconds at most, not thousands; if not, replace the card with a branded A1/A2 card (an "endurance" card is best). |
| `make device-check` reports "failed units: systemd-machine-id-commit.service" or "machine-id is not saved" | First boot was too slow for systemd's 90 s timeout, so the new machine-id is held only in memory, and the next boot would be a first boot again. Save it now with `sudo systemctl start systemd-machine-id-commit.service`, then `sudo systemctl reset-failed`. `findmnt /etc/machine-id` should then print nothing. Images built with `tools/image-builder/` give this service and `systemd-sysusers.service` 5 minutes. |
| Wi-Fi reconnects or the Pi rebooted by itself | `journalctl -u ev-zero-wifi-watchdog -n 50`. "level 1/2" lines mean the gateway didn't answer; "level 2.5" is a Wi-Fi driver restart (normal, at most 3 per outage); "level 3: rebooting" is a watchdog reboot (at most once per outage, logged again after the boot). "no reboot: … associated" means Wi-Fi itself works and the router or the network behind it is down, so the watchdog won't reboot. If the router blocks pings and ARP replies too, set `--wifi-watchdog-target <lan-ip>` to a host that answers (such as Home Assistant), or pass `--no-wifi-watchdog-reboot` or `--no-wifi-watchdog`. |
| A second EO Mini Pro 2 device appears in HA after a repair | The Wi-Fi hardware (the Pi) was replaced, so its MAC changed: `journalctl -u ev-zero` shows a WRN "permanent MAC address changed … Home Assistant will see a new device". Remove the old device in HA. With the same Pi, EV-Zero keeps the MAC in `/var/lib/ev-zero/identity`, so a slow-starting wlan0 never creates a new device. |
| HA can't connect right after boot, then can | EV-Zero waits for wlan0's MAC before serving the API ("ESPHome API waits for a MAC address") and refuses connections meanwhile; charging works regardless. HA retries by itself. |

## Update or roll back

Re-run `make deploy HOST=<user>@ev-zero.local` to update. Your Wi-Fi and watchdog choices are kept (see
[Wi-Fi reliability defaults](#wi-fi-reliability-defaults)), so you don't need to repeat those flags. The previous
version is kept, and you can switch back to it with:

```sh
ssh <user>@ev-zero.local sudo /usr/local/share/ev-zero/install.sh --rollback
```

A version before Smart mode reads `mode=Smart` in the state file as Off, with a warning in the log, and drops the dispatch list, the rates and the cost totals when it next saves. The half-hour log is left as it is. Set the mode again after rolling back.

## Uninstall

```sh
ssh <user>@ev-zero.local sudo /usr/local/share/ev-zero/install.sh --uninstall           # keeps key and state
ssh <user>@ev-zero.local sudo /usr/local/share/ev-zero/install.sh --uninstall --purge   # removes them too
```

Uninstalling also stops and removes the Restart button's reboot units, the Wi-Fi watchdog timer, service,
drop-in and state, the NetworkManager timesyncd dispatcher hook (`/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd`),
the saved options, the NetworkManager drop-in, and the `brcmfmac` modprobe drop-in. Any `config.txt` lines (`dtparam=spi=on`,
`dtoverlay=disable-bt`, `enable_uart=0`, `dtparam=watchdog=on`), the `hciuart.service.d/10-ev-zero.conf` drop-in,
and `cmdline.txt` are left in place, and the installer lists them (including any serial `console=` tokens EV-Zero
previously removed from `cmdline.txt`, noting to add them back at the start of the single line if you re-enable
the serial console): with `disable-bt` still there, removing `enable_uart=0` would put the UART back on
GPIO14/15. `--purge` also removes the key, the state file, the identity file and the half-hour log.
