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
- **Timer windows and Smart mode's slots depend on NTP.** The Pi Zero W has no battery-backed clock. If NTP has not synced the clock on
  the current boot, for example after a power cut while the router is down, or has not synced it for 7 days,
  Timer mode charges at the fixed maximum instead of on schedule. After a boot, it waits 5 minutes first.
  EV-Zero does not measure how far the clock drifts while it is offline, and it does not notice a manual
  change of the clock. See [install.md](install.md#clock-and-timer-mode).
- **Smart is only the name of a mode.** It does not make the charger a smart charge point under the Regulations, and nothing in this project claims that it meets them.
- **Smart mode depends on Home Assistant for the plan.** The charger never contacts the supplier. It follows the last list it was sent; a slot planned or cancelled while Home Assistant or Wi-Fi is down is not seen until they are back. With no slot held it follows its timers.
- **The charger cannot see why the car is not charging.** In Smart mode it only allows or blocks power; the supplier and the car decide the rest.
- **IPv4 only** for the Home Assistant connection.
- **Restart from Home Assistant reboots the whole Pi.** It stops any charge, the charger is offline for about a
  minute, and mode On comes back as Off. There is no button to restart only the EV-Zero service. See
  [install.md](install.md#restart-from-home-assistant).
- **No hard memory cap on Raspberry Pi OS.** The unit sets `MemoryMax=32M`, but Raspberry Pi OS disables the
  kernel's memory cgroup (`cgroup_disable=memory`), so systemd cannot enforce it. EV-Zero's buffers and session
  counts are fixed, and Go's `GOMEMLIMIT=12MiB` applies. Typical use is about 7 MB.
- **Charging cost is an estimate, not a bill.** It comes from the charger's own readings and from the rates and slots it was given. See [charging-cost.md](charging-cost.md#limits).
