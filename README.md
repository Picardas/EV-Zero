# EV-Zero

Unofficial, local-only controller for the EO Mini Pro 2 EV charger. A small Go daemon for its built-in
Raspberry Pi Zero W, controlled from Home Assistant over the encrypted ESPHome API. No cloud, no web portal.
Not affiliated with EO Charging.

EV-Zero builds on the protocol knowledge published by [OpenEO](https://github.com/minceheid/openeo): the
controller-board protocol, register sequences and field names were learned from it. Its Wi-Fi watchdog and SD
card image builder are independent designs inspired by OpenEO's Wi-Fi health monitoring and its ready-to-flash
SD card images. EV-Zero is an independent reimplementation and copies no OpenEO code. Thanks to the OpenEO
authors. See [NOTICE](NOTICE).

> **Status:** pre-release. There is no tagged release yet.

## Safety, status and disclaimer

**Unofficial.** EV-Zero is an independent hobby project. It is not made, endorsed, supported or approved by
EO Charging or anyone connected with it. "EO", "EO Charging" and "EO Mini Pro 2" are used only to identify the
charger this software works with. They belong to their respective owners.

**Mains voltage.** Installing EV-Zero means opening a fixed mains-powered charger to swap an SD card. Done
wrongly, this can kill or cause a fire. **It must be carried out by a qualified electrician.** See
[docs/install.md](docs/install.md).

**What it does and doesn't do.** EV-Zero replaces the software on the charger's Raspberry Pi. It does not
change the firmware on EO's controller board, which still enforces its own limits and protections, and it
cannot raise the current above the limit set when the charger was installed.

**No warranty.** EV-Zero is provided "as is", without warranty of any kind, under the MIT licence (see
[LICENSE](LICENSE)). To the extent the law allows, the authors accept no liability for any loss or damage
arising from its use. Nothing in this notice excludes or limits any liability that cannot be excluded or
limited by law.

## Features

- **Modes:** Off, On, Timer and Smart, with two daily timers that can cross midnight.
- **Smart mode:** follows the charging slots your supplier plans, passed on by Home Assistant and kept on the charger; falls back to the timers when there is no plan. A Boost switch supplies power now.
- **Charging cost:** an estimate of what charging cost, split into off-peak and peak, from two rates you set. Recorded on the charger in half-hour blocks.
- **Randomised start delay:** 0–600 s on timer starts, on by default, with a switch to turn it off.
- **Runs locally:** timers keep working when Home Assistant or the network is down.
- **Home Assistant integration** via the built-in ESPHome integration: a Status line saying what the charger is
  doing, current, voltage, power, energy, charger state, diagnostics and a Restart button that reboots the Pi.
- **Encrypted connection only:** Noise with a pre-shared key. There is no web server and no outbound
  connections apart from NTP.
- **Designed to command 0 A** on faults, communication loss, shutdown and crashes.
- **One static binary**, with a hardened systemd unit.

## Quick start

1. Prepare a Raspberry Pi OS Lite (32-bit) SD card — either manually via Raspberry Pi Imager
   ([docs/install.md](docs/install.md)) or by building a ready-to-flash image with EV-Zero pre-installed on
   Linux or WSL2 ([tools/image-builder/README.md](tools/image-builder/README.md)) — and have it fitted by a
   qualified electrician.
2. If installing onto a stock Raspberry Pi OS card, build and deploy from a Linux machine with Go installed:
   ```sh
   make test
   make deploy HOST=<user>@ev-zero.local
   ```
3. In Home Assistant, add the discovered **EO Mini Pro 2** ESPHome device and paste the encryption key
   (printed at install time or saved to `tools/image-builder/out/*.noise.key`).

## Documentation

- [Installation](docs/install.md)
- [Home Assistant dashboard](docs/dashboard.md): one card with the status, mode buttons, timers and graphs
- [SD Card Image Builder](tools/image-builder/README.md)
- [Specification](docs/SPEC.md)
- [Smart mode](docs/smart-mode.md): following planned charging slots, Boost, and the Home Assistant automations
- [Charging cost](docs/charging-cost.md): rates, how a half-hour is priced, limits, charts
- [Limitations](docs/limitations.md)
- [Reference material](docs/reference/): the pinned ESPHome API definition and the test vectors
- [Security policy](SECURITY.md)

## Credits

- [OpenEO](https://github.com/minceheid/openeo), the source of EV-Zero's knowledge of the charger's protocol,
  and the inspiration for its Wi-Fi watchdog and SD card image builder.
- [ESPHome](https://esphome.io), whose native API is the Home Assistant interface. EV-Zero uses a subset of
  its protocol definition.

Licences and notices for both, and for the Go modules EV-Zero uses, are in [NOTICE](NOTICE).

## Licence

[MIT](LICENSE). This repository, including its documentation, is licensed under the MIT licence.
