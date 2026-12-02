# Limitations

- **EO's controller board is outside EV-Zero's control.** EV-Zero only sends it a current limit. The board's own
  limits, protections and communications watchdog are EO's, and EV-Zero does not verify them. In particular,
  how quickly the board stops charging if the Raspberry Pi goes silent has not been measured. The board's
  firmware is proprietary and EV-Zero does not try to read or change it. One field observation: for months
  in 2026, after EO's servers stopped answering, the original software rebooted the Pi about every 2 hours,
  leaving the board unpolled for about 2 minutes each time, and the owner saw charging carry on throughout.
  So the board most likely keeps its last current limit through a silence of at least that long. That is why
  EV-Zero sends 0 A on every way it stops, and why the optional hardware watchdog matters: if the Pi freezes
  during a charge, the charge probably carries on until the Pi is reset.
- **Tested on one unit.** EV-Zero was developed against a single EO Mini Pro 2. Other hardware revisions or
  firmware versions may behave differently.
- **Single phase only.** There are no CT clamp, solar or load-balancing features.
- **No CT clamp load management.** EO's original software could measure the house's incoming current with a
  CT clamp and lower the charging current so the main fuse is never overloaded. EV-Zero does not do this. If
  your installer fitted a CT clamp for the charger (a clip-on sensor around the meter tails, wired back to
  the charger), the charger may have relied on it to stay within your supply's limit, and **you lose that
  protection with EV-Zero**. Ask your installer before switching, or check a backup of the original SD card:
  load management was on if `/home/pi/LM_Smart_Home_Config.json` has `"LM_Mode": 4` (`0` means off). Solar
  matching (`S` slots in the same file's schedule) is not supported either.
- **Not regulation-compliant.** EV-Zero does not make a charger compliant with the Electric Vehicles (Smart
  Charge Points) Regulations 2021.
- **Fixed current.** The charging current is the board's hardware maximum and cannot be adjusted.
- **Timer windows depend on NTP.** The Pi Zero W has no battery-backed clock. If NTP has not synced the clock on
  the current boot, for example after a power cut while the router is down, or has not synced it for 7 days,
  Timer mode charges at the fixed maximum instead of on schedule. After a boot, it waits 5 minutes first.
  EV-Zero does not measure how far the clock drifts while it is offline, and it does not notice a manual
  change of the clock. See [install.md](install.md#clock-and-timer-mode).
- **IPv4 only** for the Home Assistant connection.
- **Restart from Home Assistant reboots the whole Pi.** It stops any charge, the charger is offline for about a
  minute, and mode On comes back as Off. There is no button to restart only the EV-Zero service. See
  [install.md](install.md#restart-from-home-assistant).
- **No hard memory cap on Raspberry Pi OS.** The unit sets `MemoryMax=32M`, but Raspberry Pi OS disables the
  kernel's memory cgroup (`cgroup_disable=memory`), so systemd cannot enforce it. EV-Zero's buffers and session
  counts are fixed, and Go's `GOMEMLIMIT=12MiB` applies. Typical use is about 7 MB.
