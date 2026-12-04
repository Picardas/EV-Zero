# EV-Zero: Specification

| | |
|---|---|
| Version | 0.8 |
| Status | Describes the implementation in this repository. Behaviour changes update this document in the same commit. |
| Date | 2026-12-04 |

EV-Zero is a single, statically linked **Go** daemon for the **EO Mini Pro 2** EV charger (Raspberry Pi Zero W).
It drives the charger's controller board over the on-board RS-485 link. It exposes control **only** through the
ESPHome native API, Noise-encrypted with a pre-shared key, to Home Assistant. There is no web UI, no password
UI and no cloud.

EV-Zero is an independent implementation. Its knowledge of the controller board's protocol, register sequences
and field names comes from [OpenEO](https://github.com/minceheid/openeo); no OpenEO code is copied (§15.2).

The primary goal is **public source that anyone can rebuild and change for years**.

Naming: **EV-Zero** in prose. **`ev-zero`** for every machine identifier: binary, unit, user, paths, ESPHome
node name, mDNS instance and Go module. The name deliberately contains no "EO". EO's names are used only to
identify the hardware, as in "for the EO Mini Pro 2" (§15.4). EV-Zero is unofficial and not affiliated with
EO Charging.

---

## 0. Design decisions

### 0.1 Decisions

| # | Decision | Outcome |
|---|---|---|
| D1 | Identity | Project **EV-Zero**. HA display (friendly) name **`EO Mini Pro 2`**, node name `ev-zero`, HA manufacturer **EV-Zero**, model **EO Mini Pro 2** (§9.7). |
| D2 | Crypto | `golang.org/x/crypto` primitives plus `github.com/flynn/noise`. No crypto of our own. |
| D3 | Stop-charge safety | **Send 0 A on every shutdown.** Also `ExecStopPost` stop-charge, a 15 s start-up hold-off and a systemd start limit (§8.7, §12.1). The MCU watchdog is a backstop only; its timeout is measured in commissioning (§13.5). |
| D4 | Charge current | Fixed at the board's hardware maximum (32 A on the reference unit). No user current setting. |
| D5 | Repository | **Public.** Concise README, details in `docs/`, concise standard code comments, OpenEO credited, no personal data or keys (§15). |
| D6 | Licence | **MIT.** OpenEO's MIT notice is reproduced in `NOTICE` (§15.2). |
| D7 | Language | **Go**: memory-safe network parsers, a fully static ARMv6 cross-build with no C toolchain, and maintained Noise and protobuf libraries. |
| D8 | Randomised start delay | Added as good practice, not as a legal requirement: 0–600 s on timer-driven starts, **on by default**, with an HA switch to turn it off (§8.2). |
| D9 | Install docs | The "fit the card in the charger" section is **addressed to a qualified electrician**: "this step must be carried out by a qualified electrician". It describes only the job to ask for ("replace the microSD card in the internal Pi Zero W; no other changes; return the original card"). There is no method and no DIY instructions (§15.1). |
| D10 | Wording and conduct | Prominent disclaimer and non-affiliation statements, no claims such as "safe" or "compliant", and a non-commercial project (§15.4). |
| D11 | Clock trust | Timer mode follows its windows while the clock is **trusted**: an NTP sync was observed on the current boot within the last 7 days, by `CLOCK_BOOTTIME`, and the record survives daemon restarts but not reboots. With an untrusted clock, Timer mode **fails open** after a 5 min boot grace and charges at the board maximum, without the randomised start delay. The Clock Synced entity reports trust (§8.1.1). |
| D12 | Reboot from HA | A **Restart** button (key 0x1060, as ESPHome's restart button) reboots the Pi, so neither SSH nor the breaker is needed. The daemon stays unprivileged: it creates a request file, and a path-activated helper unit with `SuccessAction=reboot` has systemd reboot cleanly (§8.8). No polkit, no sudo, no setuid. The charge stops first. No "restart service only" button. |
| D13 | Smart mode and Boost | A fourth mode, **Smart**, supplies power inside dispatch windows that Home Assistant passes on through an ESPHome action: at most 16, saved in the state file, each used once. With no current or future window it is Timer mode; with an untrusted clock it follows D11. A **Boost** switch supplies power now in Timer and Smart; it is never saved and ends by itself (§8.9). |
| D14 | Charging cost | Energy is also recorded in UTC half-hour blocks. Each block is off-peak or peak (the standard window, the dispatch windows held, an optional six-hour rule) and priced with two rates held on the charger. Totals are kept in the state file and one line per block in a log kept for 6 months (§8.10). Cost never affects charging: the six-hour rule only prices energy. An estimate, not a bill. |
| D15 | History backfill | EV-Zero maintains an oldest-first queue of unconfirmed `halfhour.log` blocks paired with cumulative lifetime totals (`OffPeakKWh`, `PeakKWh`, `OffPeakCost`, `PeakCost`), exposed over the existing ESPHome API via **Unconfirmed Blocks** (`0x2027`) and **Next Backfill Block** (`0x2028`), and confirmed back via action `confirm_blocks` (`0x5002`) only after Home Assistant persists them via its built-in `recorder` WebSocket API into dedicated external statistics (`ev_zero:*`) using `tools/ev_zero_backfill.py` (stdlib Python 3 only; no custom integration). Confirmed log entries expire 3 calendar months after confirmation; unconfirmed entries still expire at 6 calendar months from block start. Passive accounting never affects charging. |

### 0.2 Scope

- **CT clamp: not supported.** The reference unit has no clamp fitted; OpenEO's readings of CT1 and CT3 sit flat
  at the ~0.497 A open-input floor. The ADE chip and its pins stay untouched (§6.1).
- **Out of scope:** solar/PV diversion, load balancing, OCPP, RFID, IPv6, user-adjustable current, and
  compliance with the Electric Vehicles (Smart Charge Points) Regulations 2021. EV-Zero does not make a charger
  compliant; the docs say so.

---

## 1. Goals and non-goals

**Goals**

1. Reproducible build from this repo with one command on Linux (x86_64 or arm64). The output is a static ARMv6 binary for
   the Pi Zero W, installed on a **clean Raspberry Pi OS Lite (32-bit) image** (Debian 13 trixie base, `armv6l`).
2. Core functions:
   - Off / On / Timer / Smart modes and a Boost switch;
   - two daily timers that can cross midnight;
   - an estimate of charging cost, off-peak and peak (§8.10);
   - live measurements and diagnostics in HA.
3. Safety first:
   - validate every board reply;
   - fail to 0 A on fault, comms loss, shutdown and crash;
   - in Timer and Smart mode, follow the windows and the dispatch list only while the clock is trusted (§8.1.1). With an untrusted clock, fail
     open and charge after a 5 min boot grace, so a lost clock never leaves the car uncharged.
4. A small, idiomatic, well-tested codebase. Pure logic is separated from I/O and tested on the host. The
   network-facing parsers are memory-safe and fuzzed.
5. A full mock mode, so development and CI need no charger.
6. **Autonomy:** modes, timers and the dispatch list run locally on the charger. Charging continues on schedule while Home
   Assistant or the network is down.

**Non-goals:**
- web UI, MQTT, cloud;
- multi-phase;
- adjustable current (D4);
- CT features (§0.2).

---

## 2. Target platform and build

### 2.1 Target

| Item | Value |
|---|---|
| Hardware | EO Mini Pro 2: a Pi Zero W (BCM2835, ARM1176JZF-S: ARMv6 with VFPv2, no NEON) |
| OS | **Raspberry Pi OS Lite (32-bit)**, Debian 13 trixie base, kernel `rpi-v6`, freshly flashed. The reference unit runs Raspbian 13 trixie. |
| SPI | `config.txt` has `dtparam=spi=on`. There is no SC16IS7xx overlay; the bridge is driven from userspace. |
| Wi-Fi | 2.4 GHz only. By default the installer turns Wi-Fi power saving and brcmfmac firmware roaming off, disables Bluetooth (`dtoverlay=disable-bt`, with `enable_uart=0` so the UART stays off GPIO14/15, §6.1) and adds the local-gateway Wi-Fi watchdog (§12.3, §12.5). |

### 2.2 Toolchain (pinned)

- **Go:** `go.mod` declares `go 1.27` and `toolchain go1.27.4`. At every toolchain bump, check that the release notes still list
  `GOARM=6`.
  - Any Go ≥ 1.21 on the build machine fetches the pinned toolchain automatically (`GOTOOLCHAIN=auto`). Downloads
    are verified against the Go checksum database.
- **Build command:**
  ```
  CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 \
  go build -trimpath -ldflags "-s -w -buildid= \
    -X github.com/Picardas/ev-zero/internal/version.Version=$(VERSION) \
    -X github.com/Picardas/ev-zero/internal/version.BuildTime=$(BUILD_TIME)" -o build/pi/ev-zero ./cmd/ev-zero
  ```
  - `GOARM=6` uses VFP hardware float. It is the correct setting for the ARM1176.
  - With `CGO_ENABLED=0` the output is a fully static binary. No cross C compiler, sysroot or libc is involved.
- **Reproducibility:**
  - `VERSION` comes from `git describe --tags --dirty`.
  - `SOURCE_DATE_EPOCH` defaults to the last commit time; `BUILD_TIME` is that time in UTC, RFC 3339.
  - `-trimpath` and an empty build id are set.
  - Two builds of the same commit must be byte-identical (`make repro-check`).

### 2.3 Dependencies (runtime)

Pinned in `go.sum`. No others are added without changing this spec.

| Module | Use |
|---|---|
| `golang.org/x/crypto` | `curve25519` and `chacha20poly1305`, via flynn/noise |
| `github.com/flynn/noise` | Noise_NNpsk0_25519_ChaChaPoly_SHA256 handshake and CipherStates |
| `golang.org/x/sys/unix` | `ioctl` (spidev, GPIO v2), `Flock`, `Adjtimex`, `ClockGettime` (`CLOCK_BOOTTIME`), `Getrandom` |
| `google.golang.org/protobuf` | Runtime for the messages generated from the pinned proto subset (§9.4) |

Development tools: `protoc` and `protoc-gen-go`, only for `make proto` (`scripts/gen-proto.sh`; the generated
code is committed), plus `staticcheck` and `govulncheck`, which CI installs.

### 2.4 Size and memory budget

| Item | Budget |
|---|---|
| Binary | ≤ 10 MB |
| Steady-state RSS on the Pi | ≤ 16 MB |
| systemd `MemoryMax` | 32M. **Enforced only where the kernel's memory cgroup is enabled.** Raspberry Pi OS boots with `cgroup_disable=memory`, so there it is a no-op, and `GOMEMLIMIT` plus EV-Zero's bounded buffers are the effective limit. |
| Go soft limit | `GOMEMLIMIT=12MiB` |

They are measured under qemu and on the charger; typical RSS is about 7 MB. If the budget is ever exceeded,
replace the generated protobuf runtime with hand-written `protowire` codecs. That change stays inside
`internal/esphome/apipb`.

### 2.5 Make targets

| Target | Does |
|---|---|
| `make` / `make pi` | Cross-builds `build/pi/ev-zero` |
| `make host` | Native build for local runs (`--mock`) |
| `make test` | `go vet`, `staticcheck`, `go test -race ./...`, including the mock integration tests |
| `make test-arm` | `GOARCH=arm GOARM=6 go test -exec "qemu-arm -cpu arm1176" ./...` |
| `make fuzz` | Runs every fuzz target for `FUZZTIME` (default 60 s each) |
| `make interop` | Mock daemon against the independent Python client (`tools/esphome_client.py`) |
| `make proto` | Regenerates `internal/esphome/apipb` from `proto/` |
| `make check-arch` | `qemu-arm -cpu arm1176 build/pi/ev-zero version` must succeed; `file` must report static ARM EABI5 |
| `make repro-check` | Builds twice and compares hashes |
| `make check-private` | Runs `scripts/check-private.sh` (§15.3) |
| `make test-scripts` | The shell harnesses (§13.3): `scripts/test-wifi-watchdog.sh`, `scripts/test-install.sh`, `scripts/test-image-builder.sh`, then `shellcheck -x` on `deploy/`, `scripts/` and `tools/image-builder/` |
| `make device-check HOST=user@charger` | Runs the read-only `scripts/device-check.sh` on the Pi over SSH (§13.4) |
| `make deploy HOST=user@charger` | Copies the binary and `deploy/` to `~/ev-zero-deploy` on the Pi and runs `install.sh --live` there as a transient systemd unit (`deploy/install-detached.sh`), so a dropped SSH session cannot stop it halfway. Prints the root-only log `/root/ev-zero-install.log`, then deletes it. If SPI was just enabled, the Pi reboots 30 s after success. |
| `make clean` | Removes build output |

---

## 3. Architecture

### 3.1 Process model

One process, with communication between goroutines over channels:

```
 HA <-TCP 6053 (Noise)-> esphome.Server -- one goroutine per session (net deadlines for timeouts)
                               |  ^
                    Command ch |  | Snapshot (latest-value fan-out via hub)
                               v  |
 CLI <-unix ctrl.sock-> ctrl.Server --Command--> controller.Runner (one goroutine; sole owner of:
                                                    core state, backend, state file, sysinfo sampling)
                                                    | 2 s ticker | poll(duty) / reset
                                                    v
                                           backend: hw (spidev+gpio+SC16IS7xx) | mock
 signal.NotifyContext -> ctx cancel -> Runner shutdown sequence (§8.7) -> servers close -> exit
```

- **Single owner.** `controller.Runner` is the only goroutine that touches the hardware or the controller
  state. Everything else sends `Command`s and receives immutable `Snapshot` values. There is no shared mutable
  state, and `go test -race` enforces that.
- **The API never stalls.** A blocking RS-485 transaction (≤ about 3.1 s) blocks only the Runner; API sessions stay
  responsive.
- **Timeouts** use per-connection read deadlines, so a silent client cannot hold a session open.
- **RS-485 timing.** During a transaction the Runner calls `runtime.LockOSThread`, and the 1 ms RXLVL polling
  uses `time.Sleep`. A goroutine descheduled for more than about 5 ms can overrun the 64-byte FIFO. That shows
  up as an overrun error and a retry, which is harmless because the poll is idempotent. The rate is tracked in
  `rs485_errors`.

### 3.2 Repository layout

```
ev-zero/
  README.md  LICENSE  NOTICE  SECURITY.md  go.mod  go.sum  Makefile  .gitignore
  cmd/ev-zero/            CLI parsing and dispatch, daemon wiring
  internal/
    version/              Version and BuildTime (set by ldflags)
    config/               defaults, paths, limits (one place for every constant in this spec)
    logx/                 levelled stderr logger plus ring buffer (SubscribeLogs)
    model/                shared types: modes, settings, commands, Snapshot
    eoproto/              PURE: MCU frames, reply validation, record parse, conversions, state names
    controller/           core.go and cost.go are PURE (modes, timers, Smart mode, Boost, hold-off, safety, energy, half-hour blocks and cost); runner.go is the goroutine
    state/                state file, identity file and half-hour log (§8.6, §8.6.1, §8.10.4) load/save
    backend/              Backend interface
    backend/hw/           spidev, GPIO chardev v2, SC16IS7xx
    backend/mock/         simulated board with scenarios, and a simulated clock (§13.3)
    sysinfo/              clock sync (adjtimex), CLOCK_BOOTTIME, boot_id, CPU temp, RSSI, MAC (wlan0's
                          permanent address via ETHTOOL_GPERMADDR, "permaddr", §9.7)
    reboot/               reboot request file for ev-zero-reboot.path (§8.8)
    sdnotify/             READY/WATCHDOG/STOPPING via $NOTIFY_SOCKET
    ctrl/                 control socket server and client
    esphome/noise/        ESPHome Noise framing on flynn/noise (responder)
    esphome/apipb/        generated code (do not edit)
    esphome/entities/     entity table and Snapshot-to-state mapping
    esphome/server/       listener, sessions, dispatch, keepalive, backoff, log forwarding
  proto/                  api_subset.proto and api_options.proto (subset of ESPHome 2025.7.5, field numbers unchanged)
  deploy/                 systemd units, sysusers, udev, avahi template, install.sh, install-detached.sh,
                          ev-zero-timesyncd-dispatcher.sh (§12.3), ev-zero-wifi-watchdog.{sh,service,timer} (§12.5)
  scripts/                check-private.sh, gen-proto.sh, test-wifi-watchdog.sh, test-timesyncd-hook.sh,
                          test-install.sh, test-image-builder.sh, device-check.sh (§13.3, §13.4)
  tools/                  esphome_client.py (independent interop client)
  tools/image-builder/    build-image.sh, chroot-setup.sh, verify-image.sh: ready-to-flash SD card image
                          (README inside)
  docs/                   SPEC.md, install.md, limitations.md, dashboard.md, smart-mode.md, charging-cost.md
  docs/reference/         pinned ESPHome api.proto; test vectors and their generators (read directly by tests)
  .github/workflows/ci.yml
```

### 3.3 Code rules

- `eoproto`, `controller/core.go` and `controller/cost.go` do **no I/O**. Time and inputs are passed in. They are table-tested.
- Formatting is `gofmt`. `go vet` and `staticcheck` must be clean. Errors are wrapped with `%w`. Library code
  never panics; `main` alone decides exit codes.
- **Comments** follow the Go doc-comment conventions (go.dev/doc/comment):
  - every package has a package comment;
  - every exported identifier has a one-line doc comment starting with its name;
  - inline comments explain *why*, not *what*, and are kept short;
  - protocol constants cite the spec section, e.g. `// See SPEC §6.2.`
- Every source file begins with `// SPDX-License-Identifier: MIT`.
- Bounded buffers on every external input: frame, line and record limits come from `config`.

---

## 4. CLI

```
ev-zero <command> [options]

  daemon   [--mock [--mock-fresh-boot]] [--port N] [--key PATH] [--state PATH] [--sock PATH]
           [--spi DEV] [--gpio CHIP] [--pin N] [-v]
  status | off | on | timer | smart | reset    [--sock PATH]
  t1|t2 on|off [HH:MM HH:MM]                   [--sock PATH]
  delay on|off                                 [--sock PATH]
  boost on|off                                 [--sock PATH]
  dispatch clear | START/END [START/END ...]   [--sock PATH]   # RFC 3339 times (§10)
  mock <scenario>                              [--sock PATH]   # daemon run with --mock (§10)
  probe        [--mock] [--count N] [-v] [--spi DEV] [--gpio CHIP] [--pin N]
               # discover + one duty-0 poll, print record; --count N adds N-1 polls at the tick
               # rate and prints an RS-485 link-quality report (commissioning diagnostic)
  stop-charge  [--spi DEV] [--gpio CHIP] [--pin N]            # discover + duty-0 poll; exit 0 if confirmed
  keygen                                                      # print a new 32-byte Base64 PSK
  version
```

| Option | Default |
|---|---|
| `--port` | 6053 |
| `--key` | `/etc/ev-zero/noise.key`. `$CREDENTIALS_DIRECTORY/noise_key` takes priority. |
| `--state` | `/var/lib/ev-zero/state` |
| `--sock` | `/run/ev-zero/ctrl.sock`. An empty value disables the socket. |
| `--spi` | `/dev/spidev0.0` |
| `--gpio` | `/dev/gpiochip0` |
| `--pin` | 16 |
| `-v` | Debug logging |

`--mock-fresh-boot` (only with `--mock`) starts the simulated clock as after a boot: unsynced, with a new
boot id and uptime 0 (§13.3).

Exit codes:
- 0: OK.
- 1: runtime failure, including an `ERR` reply from the daemon.
- 2: usage error.

`probe` and `stop-charge` take the spidev `flock`, so they refuse to run while the daemon is running.

---

## 5. Files, users, permissions

| Path | Owner / mode | Content |
|---|---|---|
| `/usr/local/bin/ev-zero` | root 0755 | The binary |
| `/etc/ev-zero/noise.key` | root:root 0600, directory 0700 | Base64 32-byte PSK plus newline. Delivered via `LoadCredential`. |
| `/var/lib/ev-zero/state` | ev-zero 0600 (StateDirectory 0700) | State file (§8.6) |
| `/var/lib/ev-zero/identity` | ev-zero 0600 (StateDirectory 0700) | wlan0's permanent MAC (§8.6.1). Written only by the daemon on the charger, never in a built image. |
| `/var/lib/ev-zero/halfhour.log` | ev-zero 0600 (StateDirectory 0700) | Half-hour log of charging (§8.10.4). Kept by an uninstall, removed with --purge. |
| `/run/ev-zero/ctrl.sock` | ev-zero, socket 0660 in directory 0750 | Control socket |
| `/run/ev-zero/reboot-request` | ev-zero 0600, empty | Reboot request, removed by `ev-zero-reboot.service` (§8.8) |
| `/etc/systemd/system/ev-zero-reboot.{path,service}` | root 0644 | Reboot helper units (§8.8, §12.2) |
| `/usr/local/share/ev-zero/ev-zero-wifi-watchdog.sh` | root 0755 | Wi-Fi watchdog (§12.5) |
| `/etc/systemd/system/ev-zero-wifi-watchdog.{service,timer}` and `ev-zero-wifi-watchdog.service.d/10-ev-zero.conf` | root 0644 | Watchdog units and their settings drop-in (§12.5) |
| `/run/ev-zero-wifi-watchdog/{lock,failures,passes,latch-reported,driver-resets,driver-resets-reported,target-warned,threshold-warned}` | root, directory 0700 | Watchdog lock, counters and once-per-boot log flags; gone on reboot |
| `/run/ev-zero-wifi-watchdog/{radio-off,rebind-pending}` | root, directory 0700 | Repair markers: set while level 2 has the radio off or level 2.5 has the SDIO functions unbound; the next run or the exit trap restores them (§12.5) |
| `/var/lib/ev-zero-wifi-watchdog/rebooted` | root, directory 0700 | Reboot latch (§12.5) |
| `/usr/local/share/ev-zero/options` | root 0644 | Install choices kept across upgrades (§12.3) |
| `/usr/local/share/ev-zero/cmdline-serial-console` | root 0644 | Serial `console=` tokens removed from `cmdline.txt` while Bluetooth is disabled, so `--keep-bt` or `enable_uart=1` can restore them (§12.3) |
| `/etc/NetworkManager/conf.d/99-ev-zero-wifi.conf`, `/etc/modprobe.d/zz-ev-zero-brcmfmac.conf`, `/etc/modprobe.d/zz-ev-zero-rfkill.conf` | root 0644 | Wi-Fi defaults (`zz-` sorts after OS defaults; §12.3) |
| `/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd` | root 0755 | Nudges `systemd-timesyncd` on interface `up` / `dhcp4-change` while clock is unsynced (§12.3, §8.1.1) |
| `/etc/systemd/system/hciuart.service.d/10-ev-zero.conf` | root 0644 | `[Unit]` `ConditionPathExists=!/`: keeps `hciuart.service` from starting (and failing) while Bluetooth is disabled (§12.3) |
| `/etc/systemd/system.conf.d/90-ev-zero-device-timeout.conf` | root 0644 | Images only: `DefaultDeviceTimeoutSec=5min` so slow Pi Zero W first boots do not time out `boot-firmware.mount` (§12.1, §12.5) |
| `/etc/systemd/system/regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf` | root 0644 | Images only (when stock unit exists): `After=sysinit.target`, `Nice=19` (§12.5) |
| `/etc/systemd/system/{systemd-machine-id-commit,systemd-sysusers}.service.d/50-ev-zero-first-boot-timeout.conf` | root 0644 | Images only (when the unit exists): `TimeoutStartSec=5min` so slow first boots do not kill the machine-id commit or system account setup (§12.5) |
| `/etc/ev-zero-image-release` | root 0644 | Images only: build facts for `verify-image.sh` and `device-check.sh`, no secrets (§13.6) |
| user `ev-zero` | groups `spi`, `gpio` | System user, nologin |

Key handling:
- Read at most 127 bytes, trim whitespace, Base64-decode.
- The key must be **exactly 32 bytes and not all-zero**, else exit 1.
- Warn when the file is group-writable or has any other-bits.
- Overwrite the key bytes after the Noise config is built. Go cannot guarantee secure erasure, so this is best
  effort.
- Never log the key.

---

## 6. Hardware interface (`backend/hw`)

### 6.1 SPI and GPIO bring-up

1. Open the SPI device with `O_RDWR|O_CLOEXEC`, then `flock(LOCK_EX|LOCK_NB)`. On failure, retry every 25 ms
   for up to 2 s, then fail with "another ev-zero process holds <dev>".
2. Configure spidev: mode 0, 8 bits, **1 000 000 Hz**. Transfers use `SPI_IOC_MESSAGE(1)` full-duplex, retried
   on EINTR.
3. The register address byte is `R(0x80) | reg<<3 | ch<<1`, using channel A (ch = 0).
4. Request GPIO line `--pin` (16) through the chardev v2 uAPI (`GPIO_V2_GET_LINE_IOCTL`):
   - output, initial value **low**, consumer `ev-zero`;
   - keep the fd open.
5. **Bridge reset** (GPIO16 is the SC16IS7xx active-low RESET):
   - drive low;
   - wait 1 ms;
   - drive high;
   - wait 5 ms.
6. **Never touch** BCM 17/20/22 or `/dev/spidev0.1`. They belong to the ADE78xx CT front end (§0.2).
7. **GPIO14/15 (UART0 TXD/RXD) stay idle.** EV-Zero does not use them, but what the charger board wires to them
   is unverified (R16). On the Pi Zero W the PL011 UART normally drives Bluetooth; `dtoverlay=disable-bt` moves
   it to GPIO14/15, and the firmware then enables it, with a serial console from `console=serial0` in
   `cmdline.txt`, unless `enable_uart=0`. Whenever Bluetooth is disabled (and the user has not explicitly set
   `enable_uart=1`), the installer writes `enable_uart=0`, installs the `hciuart.service` drop-in, and strips
   serial `console=` tokens (`serial*`, `ttyAMA*`, `ttyS*`) from `cmdline.txt` as a belts-and-braces guard
   (§12.3 step 4), saving them in `/usr/local/share/ev-zero/cmdline-serial-console` so `--keep-bt` or a user
   `enable_uart=1` can restore them. Nothing is transmitted on those pins and no `serial-getty@*` starts.

### 6.2 SC16IS7xx init (exact)

| # | SPI bytes | Meaning |
|---|---|---|
| 1 | `18 80` | LCR = 0x80, divisor latch enable |
| 2 | `00 01` | DLL = 1 |
| 3 | `08 00` | DLH = 0. **Divisor 1**, so baud = crystal ÷ 16. Assumed 1.8432 MHz giving 115200 (unconfirmed, R6). Copy the divisor verbatim. |
| 4 | `18 BF` | LCR = 0xBF, enhanced register access |
| 5 | `10 00` | EFR = 0 |
| 6 | `18 03` | LCR = 0x03, 8N1 |
| 7 | `38 55` then read `B8 00`, which must return 0x55. Then `38 AA` and read, which must return 0xAA. | Scratchpad liveness check. On failure: "SPI bridge chip not responding (SPR=0x%02X)" |
| 8 | `10 07` | FCR: FIFO enable, reset RX and TX |
| 9 | read `A8 00` | Clear LSR |
| 10 | `78 30` | EFCR = 0x30: automatic RS-485 direction via RTS, inverted |

### 6.3 Transaction (one request, one reply)

Up to **3 attempts**, with **50 ms** between attempts. Each attempt:

1. Check `len(frame)+1 ≤ 64`.
2. Write `10 07` (flush FIFOs), then read LSR.
3. Write `00 <frame bytes> 0D` (THR burst).
4. Set the deadline to now + **1000 ms**. The board's reply latency is well above the ~7 ms the reply takes to
   transmit; 250 ms timed out every discover on the reference unit.
5. Loop until the deadline:
   - read RXLVL (`C8 00`);
   - if RXLVL is 0: sleep 1 ms while waiting for the reply to start, but once bytes are arriving,
     **busy-poll** without sleeping until 15 ms after the last byte (bounded spin count). On the single-core
     Pi Zero a 1 ms sleep can overshoot past the ~5.5 ms the 64-byte FIFO takes to fill;
   - if RXLVL is more than 64, fail the attempt;
   - otherwise burst-read n bytes (`80` + n × `00`), then read LSR. If `LSR & 0x02` (overrun), fail the
     attempt;
   - collect the bytes: skip a leading CR, end the reply at the next CR, and fail if it exceeds 127 chars.
6. Validate the reply (§7.3). A validation failure is a bad reply.

Error handling:
- Each failed attempt increments `rs485_errors` (uint64) and is logged at DBG with its cause.
- The worst case for one transaction is about 3.1 s. Only the Runner goroutine blocks; the API stays
  responsive (§3.1).
- A successful discover logs how long the board took to answer, at INF ("RS-485 discover answered in N ms
  (attempt k)"), or at WRN with "close to the 1000 ms reply timeout" from 750 ms (`DiscoverSlowWarn`).
  Discovery runs only on (re)connect, so this is rare. The original EO software waited up to 3.6 s for a
  discover reply; if this warning ever appears, the per-attempt timeout for discover needs raising.
- The final log line names the last error:
  - `RS-485 <discover|poll> failed: reply timeout after N attempts (LSR=0x..)`
  - `… FIFO overrun (LSR=0x..)`
  - `… bus/buffer error (code, LSR=0x..)`
  - `… bad/checksum reply (len=N): <escaped>`
- In escaped output, bytes 0x20–0x7E print as-is and all others print as `\xHH`.

---

## 7. Controller-board (MCU) protocol (`eoproto`, pure)

### 7.1 Requests

- **Frame:** `'+' payload CK '\r'`, where CK = (sum of the bytes from `+` through the payload) & 0xFF, written
  as **2 uppercase hex digits**.
- **Discover:** `+1` gives `+15C\r`.
- **Poll / set-limit:** `+0 <board_addr> <duty %03X>`, where duty is 0..0x3E8 per-mille PWM.
  - Examples for the placeholder address `0000ABCD` are in `docs/reference/test-vectors/mcu-frames.json`.
  - The format is that of the live frames, e.g. `+0<addr>215<CK>\r` for 32 A.
- **Conversions:**
  - `amps_to_duty(A)`: 0 if A < 6, otherwise `round(min(A,32)/0.06)`. So 6 A is 0x064 and 32 A is 0x215.
  - `duty_to_amps(d) = d × 0.06`.

### 7.2 Target duty

- `target_duty = max_current_raw` when `0x064 ≤ max_current_raw ≤ 0x215`; otherwise 0x215.
- Before the first full record arrives, use 0x215. The board caps it in any case.
- On the reference unit (`max_current_raw` 0x215, switch 0xF), the result is always 0x215, which keeps D4.

### 7.3 Reply validation

1. Find the start byte: `!` (status) or `?` (discover reply). Resync past any leading garbage.
2. The frame is `start payload CK(2 hex)`, with the CR stripped. CK = sum(start..payload) & 0xFF, compared as
   uppercase, so a lowercase checksum is rejected.
3. **Discover reply:** payload of 1–16 `isalnum` characters. The payload is the board address.
4. **Poll reply:** payload of 31–127 printable characters (0x21–0x7E). Every parsed field must be valid hex.
   Log the payload length once per (re)connect; the live board sends **76**.

### 7.4 Poll record layout

Offsets are into the payload, after the start byte. All fields are uppercase hex. A `*` marks an OpenEO field
name that EV-Zero does not use.

| Off:W | Field | Use |
|---|---|---|
| 0:2 | firmware_version | Text sensor `0x%02X` |
| 2:1 | current_switch_setting | Status and probe only |
| 3:3 | control_pilot_voltage* | — |
| 6:3 | charge_duty | Actual pilot PWM in per-mille. 1000 is static +12 V (no PWM). Shown as %, never as amps. |
| 9:3 | plug_present_voltage* | — |
| 12:3 | live_voltage_raw | V = raw × 0.35355339 × corr/100 |
| 15:3 | neutral_voltage* | — |
| 18:3 | daylight_detection* | — (not current) |
| 21:3 | mains_frequency | Hz |
| 24:2 | charger_state | §7.5 |
| 26:1 | relay_state | Display only; semantics unknown (reads 1 at idle) |
| 27:1 | plug_state | Display only |
| 28:3 | hub_duty_limit | Duty echo (§8.3) |
| 31:4, 35:4, 39:4 | charge_duty_timer*, station_uptime*, charge_time* | — |
| 43:2, 45:1, 46:1, 47:2 | state_of_mains*, cp_line_state*, station_ID*, random_value* | — |
| 49:3 (if len ≥ 66) | max_current_raw | × 0.06 A = hardware maximum |
| 52:8 (if len ≥ 66) | persistent_id | uint32 |
| 60:3 (if len ≥ 66) | watchdog_current | Raw |
| 63:3 (if len ≥ 66) | watchdog_time | Raw; units unknown (R1) |
| 66:3, 69:3, 72:3 (if len ≥ 76) | p1, p2, p3 | ÷ 10 = A. **p1 is the charging current.** |
| 75:1 (if len ≥ 76) | eco_7_switch | Raw nibble |

Fields beyond a shorter record's length are *missing*, not 0.

### 7.5 charger_state

| Code | Name | Code | Name |
|---|---|---|---|
| 0 | start | 10 | car-connected |
| 1 | settle-time | 11 | charging-start |
| 2 | test-incoming-mains | 12 | charging |
| 3 | mains-fault-start | 13 | charge-complete-start |
| 4 | mains-fault | 14 | charge-complete |
| 5 | idle-start | 15 | charge-suspended-start |
| 6 | idle | 16 | charge-suspended |
| 7 | plug-present-start | 17 | unknown |
| 8 | plug-present | 18 | charge-paused |
| 9 | car-connected-start | | |

Codes above 18 map to `unknown` and never cause an abort.

| Predicate | States |
|---|---|
| cable_connected | 7–16 and 18 |
| vehicle_connected | 9–16 and 18 |
| charging_active | 11–12 |
| mains_fault | 3–4 |

---

## 8. Controller logic (`controller`)

### 8.1 Tick

A tick runs every **2000 ms**, and immediately after any accepted command. Each tick:

1. **Inputs from the Runner:**
   - `clock_synced` (raw): `unix.Adjtimex` with modes 0 reports synced iff `ret != TIME_ERROR` and `STA_UNSYNC`
     is clear. It feeds clock trust (§8.1.1), which gives `clock_trusted` and `fail_open`.
   - local minute-of-day from `time.Now().In(time.Local)` (`/etc/localtime` or `$TZ`).
   - the wall-clock time of the tick, used only while the clock is trusted: for dispatch windows (§8.9) and half-hour blocks (§8.10).
   - every 10 s: CPU temperature (`/sys/class/thermal/thermal_zone0/temp` ÷ 1000) and Wi-Fi RSSI (the
     `wlan0` level in `/proc/net/wireless`). Unreadable values become missing.
2. **Desired state:**
   - Off → 0;
   - On → 1;
   - Timer → `clock_trusted ? (T1 active || T2 active) : fail_open` (§8.1.1);
   - Smart → the table in §8.9.2;
   - Boost on (§8.9.3) → 1 in Timer and Smart.
3. **Applied state** (`applied`) starts from `desired`:
   - **Timer hold-off:** in Timer and Smart mode, a change of `applied` waits until 15 s after the
     previous change. In Smart mode this covers dispatch starts and ends, and Boost.
   - **Start-up hold-off:** no non-zero duty until 15 s after process start, in any mode. This prevents
     contactor cycling in a crash loop.
   - **Randomised start delay** (§8.2.1): a timer-driven start (0 → 1) in Timer mode or in Smart mode's
     fallback (§8.9.2) also waits for that window's random delay.
   - **Immediate overrides to 0** with no hold-off: mode Off, mains fault (3/4), comms lost, shutdown, and the
     reboot hold (§8.8).
   - Mode changes take effect on the next tick.
4. **Duty:** `duty = applied ? target_duty : 0`. Then poll (§8.3).
5. Update measurements and energy (§8.5), and publish a Snapshot.
6. `sd_notify WATCHDOG=1` on every tick, even when the poll failed. It proves the loop is alive.

Charging cost (§8.10) is not an input to these steps: the six-hour rule and the price band never change `desired` or `applied`.

#### 8.1.1 Clock trust (D11)

The timer windows need the wall clock, and the Pi has no RTC. EV-Zero therefore decides on each tick whether
the clock is **trusted**. The logic is the pure `controller.ClockTrust`, owned by the Runner.

- **Why adjtimex alone is not enough.** The kernel sets `STA_UNSYNC` 32,001 s (8 h 53 min) after the last
  accepted NTP sample: maxerror grows by 500 µs/s from 16 s, and timesyncd zeroes it on each update. A Wi-Fi
  outage with the power on would otherwise stop timer charging after about 9 h.
- **Boot facts (Raspberry Pi OS).**
  - adjtimex is never synced at boot before NTP. Every `settimeofday` from fake-hwclock or from timesyncd's
    clock file calls `ntp_clear`.
  - There is no `/etc/adjtime` with `LOCAL` (no RTC), so there is no local-time clock warp at boot either. The
    raw adjtimex test above is kept as it is.
  - After a power cut the restored clock is late by about the outage plus up to 60 s. It is never ahead.
- **Sync record.** Each tick that sees adjtimex synced records `CLOCK_BOOTTIME`, the time since boot, which a
  wall-clock step does not move. The record is `{boot_id, boottime}`, where boot_id is
  `/proc/sys/kernel/random/boot_id`.
- **Trusted** iff a sync was observed on the current boot less than 7 days ago by `CLOCK_BOOTTIME`
  (`config.ClockTrustWindow`; 7 days minus 1 ns is trusted, 7 days is not).
- **Restarts and reboots.** The record is persisted in the state file (§8.6), so a daemon restart or update
  keeps trust. A record with another boot_id, or with a boottime ahead of the current one, is ignored. After
  any reboot or power cut the clock is therefore untrusted until adjtimex reports synced again, whatever the
  file says. A reboot therefore discards trust, which is why the Wi-Fi watchdog does not reboot in Timer or Smart mode
  with a trusted clock and a vehicle connected (§12.5).
- **Untrusted clock in Timer mode:**
  Smart mode follows the same rule (§8.9.2): where this section says Timer mode, it applies to Smart mode too.
  - **Boot grace.** No charge while `CLOCK_BOOTTIME < 5 min` (`config.ClockUntrustedGrace`). A whole-house
    power cut also reboots the router, which takes 2–3 min. To prevent `systemd-timesyncd` from sitting in
    exponential retry backoff after Wi-Fi comes up (which can otherwise delay the first sync past the 5 min
    grace), the NetworkManager dispatcher hook `/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd`
    (§12.3 step 4) triggers an immediate `try-restart` of `systemd-timesyncd` on interface `up` / `dhcp4-change`
    whenever the clock is still unsynced (rate-limited with a 60 s cooldown). NTP therefore normally arrives
    within seconds of Wi-Fi connecting, well inside the grace, and the windows are followed.
  - **Fail open** after the grace. EV-Zero charges at the fixed board maximum regardless of the windows, so the
    car is charged rather than missed. It is a fallback, not a scheduled start, so the randomised start delay
    (§8.2.1) does not apply; both hold-offs do. A delay already pending when trust is lost is cancelled.
  - The 7-day expiry needs no extra grace, because boottime is far past 5 min by then.
  - **Trust regained.** The windows apply again on the same tick. Outside a window, a pending delay is
    cancelled and a running charge stops, subject to the timer hold-off (the existing on → off behaviour).
    Inside a window, charging continues and no new delay is drawn.
  - Modes On and Off are unchanged. Off never charges.
- **No `CLOCK_BOOTTIME`** (non-Linux builds, or a syscall error): trust is the raw adjtimex state, and Timer
  mode never fails open. This is the old behaviour. One WRN is logged. Development and mock builds on macOS
  therefore never charge in Timer or Smart mode, unless `mock sync` is used (§13.3).
- **No boot_id** (unreadable or malformed): WRN at start-up. Trust is still tracked in memory, but no record
  is read or written, so it does not survive a daemon restart.
- **Persistence and SD-card wear.** While synced the record changes on every tick, but it is written only:
  - on the first sync seen on a boot;
  - once it is at least 1 h newer than the record last written (`config.ClockPersistEvery`);
  - with every other save (config change, energy, shutdown).

  A failed write is marked as done, so it is not retried every tick. Nothing is written while unsynced. The
  file can only hold an older record than the truth, never a newer one. The worst case, after a crash, is a
  record 1 h stale: trust after the restart ends up to 1 h early, and the next synced tick refreshes it.
- **Logs.** Each transition is logged once, with the wall time and the boottime:
  - INF "clock trusted: last NTP sync … ago (wall …, boottime …); timer windows apply";
  - INF "clock not trusted: no NTP sync on this boot yet (…); Timer mode waits until 5 min of uptime";
  - WRN "clock not trusted: no NTP sync seen on this boot after 5 min of uptime (…)" or "… trust expired, no
    NTP sync for 7 days (…)", each ending "Timer mode charges regardless of its windows".

  Trust cannot flap: an adjtimex flap inside the window does not lose it.
- **Wall-clock steps.** When NTP steps the clock, often hours forward after a power cut, only the minute of day
  changes. Every interval uses Go's monotonic clock reading (`time.Now`), so none of them jumps: hold-offs,
  the start delay, energy `dt`, the save timers and Snapshot ordering. Session reset is edge-based and does not
  depend on time.
- **Shown as** the **Clock Synced** binary sensor (§9.6) and the `clock_synced` and `clock_last_sync` status
  lines (§10). The entity keeps its name, key and object_id, so HA keeps the entity; its meaning is now
  "trusted".

### 8.2 Timers

Two timers, each `{enabled, start_min, end_min}` with minutes 0..1439. A timer is active iff it is enabled and
the current minute m falls in its window:

| Window | Active when |
|---|---|
| start < end | `start ≤ m < end` |
| start > end (crosses midnight) | `m ≥ start` or `m < end` |
| start == end | never |

- Timers are levels, not edges; they are re-evaluated every tick.
- UK DST: a 00:30–05:30 window contains the change points, so spring-forward shortens it by 1 h and
  fall-back lengthens it by 1 h. This is accepted.
- Defaults: T1 00:30–04:30 disabled, T2 00:00–00:00 disabled, mode Off, voltage correction 77.8 %, randomised
  start delay **on**.

#### 8.2.1 Randomised start delay (D8)

This is good practice, mirroring the intent of reg 11 of the Smart Charge Points Regulations. It is not a legal
requirement for EV-Zero, and it does not make the charger compliant. The aim is that many households whose timers
start on round times do not all switch on at the same moment.

- **When it applies.** When `desired` goes 0 → 1 **because of a timer** in Timer mode or in Smart mode's fallback
  (§8.9.2). That covers a window opening, switching to Timer mode while inside a window, or Smart mode entering
  its fallback inside one, both with a trusted clock (§8.1.1).
- **The delay.** Draw a uniform random value in [0, 600] s, fresh for each such start. Use `math/rand/v2`
  seeded from `crypto/rand`; an injected source is used in tests. `applied` stays 0 until the delay has
  elapsed, and the 15 s hold-offs still apply on top.
- **When it does not apply:**
  - Mode **On**. That is the user's immediate override.
  - **Fail-open starts** with an untrusted clock (§8.1.1). They are a fallback, not a scheduled start.
  - **Stops.** A window ending, Off, faults and shutdown are never delayed.
  - **Resuming within the same window**, e.g. after comms loss or a restart. The delay is drawn once per window
    start and is not persisted, so a restart inside a window draws a fresh delay.
  - **Dispatch starts** in Smart mode (§8.9.2): the supplier schedules the start.
  - **Boost** (§8.9.3), which also cancels a pending delay.
- **Cancelling.** If the window ends or the mode changes during the delay, the delay is cancelled and nothing
  starts. It is also cancelled if the clock stops being trusted.
- **Control.** The **Randomised Start Delay** switch (§9.6) turns it on or off. It is persisted as
  `random_start_delay` and defaults to on. Turning it off during a pending delay starts charging on the next
  tick.
- **Visibility.** The **Start Delay Remaining** sensor shows the seconds left, or 0. `status` prints
  `start_delay: on (pending 312 s)`.

### 8.3 Duty application and echo check

1. If there is no cached address, discover first.
2. Poll with `duty`.
3. Check the echoed `hub_duty_limit`:
   - equal to `duty`: OK;
   - non-zero but below `duty`: accept, and log "board capped duty to 0x%03X (~%.1f A) < requested 0x%03X" once
     per change;
   - anything else: re-poll once after 50 ms. If it still differs, log "duty NOT confirmed: board reports 0x%03X,
     sent 0x%03X" and count the tick as failed.

### 8.4 Comms loss and faults

- **Second consecutive failed tick:**
  - log ERR "lost communication with EO board (N consecutive errors)";
  - set `controller_connected = 0`;
  - mark measurements missing;
  - force `applied = 0`.
- **Every 5th consecutive failure:**
  - log WRN "attempting SC16IS7xx bridge reset after N errors";
  - reset the bridge, run the init again, clear the address and re-discover.
- **Reconnect:** log INF "connected to EO board <addr> (fw=0x%02X, len=%u, wd_cur=0x%03X, wd_time=0x%03X)".
- **Mains fault while applied:** log ERR "EO reported mains fault (state=%u); halting charge" and set
  `applied = 0` immediately.
- **Manual reset** comes from the Reset RS485 Bridge button or the ctrl `reset` command, debounced to once per 5 s.

### 8.5 Measurements and energy

- **Voltage** = `raw × 0.35355339 × corr/100`. The correction ranges 50–150 in steps of 0.1; a change smaller
  than 0.01 is ignored.
- **Current** = p1 ÷ 10, missing if the record is shorter than 76.
- **Power** = V × I.
- **Energy:** if `charging_active && 0 < dt ≤ 30 s && power > 0`, add `power/1000 × dt_h` to both the session
  and the total counters.
- **Half-hour blocks:** every amount added to the total is also booked to a half-hour block or held as untimed energy
  (§8.10.2).
- **Session energy** resets on the rising edge of `vehicle_connected`.
- **Persistence of the total:** every 15 min while it has changed, on the falling edge of `charging_active`, when a half-hour block closes (§8.10.4), and
  on shutdown.

### 8.6 State file

A plain-text `key=value` file, one key per line:

```
version=1
mode=Off|On|Timer|Smart
t1_enabled=0|1
t1_start=<0..1439>
t1_end=<0..1439>
t2_enabled=0|1
t2_start=<0..1439>
t2_end=<0..1439>
voltage_correction=%.2f        (50..150)
energy_total_kwh=%.6f          (0..1e9)
random_start_delay=0|1         (default 1 when absent)
dispatch=<start>/<end>         (one line per held window, none when the list is empty; times as
                                2026-12-02T23:30:00Z; §8.9.1)
peak_rate=%.4f                 (0..10; written only once set; §8.10.1)
off_peak_rate=%.4f             (0..10; written only once set)
rates_set_unix=<int>           (written only if known)
off_peak_start=<0..1439>       (written only if not 1410, the default)
off_peak_end=<0..1439>         (written only if not 330, the default)
currency=<code>                (written only if not GBP, the default)
six_hour_rule=1                (written only if on; 0 is also read)
cost_off_peak_kwh=%.6f         (0..1e9; each of the five cost_* keys below is written
cost_peak_kwh=%.6f              only if greater than 0)
cost_off_peak=%.4f
cost_peak=%.4f
cost_untimed_kwh=%.6f
cost_last_block=<unix>         (written only if not 0)
cap_day=<yyyymmdd>             (written only if not 0)
cap_seconds=%.0f               (0..172800; written only with cap_day)
block_start=<unix>             (the open block; the five block_* keys are written together,
block_kwh=%.6f                  only while a block is open; block_start must be a multiple
block_charge_s=%.0f             of 1800, block_charge_s and block_cap_s 0..172800)
block_cap_s=%.0f
block_flags=<flags>            (d, u, du or -)
unlogged=<log line>            (one line per closed block not yet in the half-hour log, at most 8,
                                oldest first; the line format of §8.10.4)
clock_sync_boot_id=<uuid>      (optional, §8.1.1; lower-case UUID as in /proc/sys/kernel/random/boot_id)
clock_sync_boottime_s=<uint>   (optional; CLOCK_BOOTTIME of that sync in whole seconds, floored)
```

- **Clock record.** The two `clock_sync_*` keys are written together, and only when there is a record. A file
  without them, such as one from an earlier EV-Zero, loads with no record and no warning.
  The record is used only if both keys are present and valid. An invalid value logs the usual warning; a lone
  key logs "incomplete clock sync record (ignored)". Flooring to seconds can only make the record look older.
  `version` stays `1`: the keys are additive, and earlier EV-Zero versions ignore them as unknown keys.
- **Dispatch list.** One `dispatch` line per held window (§8.9.1), written only when the list is not
  empty. If any line is invalid, or there are more than 16, the whole list is ignored with one warning. A
  file without the key, such as one from an earlier EV-Zero, loads with an empty list and no warning. An
  earlier EV-Zero ignores the key, and reads `mode=Smart` as invalid: it starts in Off with a warning.
- **Cost settings** (§8.10.1). A key at its default is not written, so with the cost settings unused the file
  is what an earlier EV-Zero writes. An invalid value of any of these keys keeps the default and logs the
  usual warning. `Format(Parse(x))` is a fixed point, so each rate is rounded to 4 decimals when it is read
  and `-0` becomes `0`.
- **Cost state.** The `cost_*`, `cap_*` and `block_*` keys hold the totals, the six-hour counter and the open block
  (§8.10). `cap_day` and `cap_seconds` are used only together, and the five `block_*` keys only as a complete group.
  Each number is rounded, when read, to the precision it is written with.

- Unknown keys are ignored.
- An invalid value keeps the default and logs a warning.
- A missing file is silent.
- **Power-loss safety:** a persisted `On` loads as `Off`, with WRN "power-loss safety: downgraded persisted mode
  On -> Off on startup". `Timer` and `Smart` persist.
- **Atomic save:** write `<path>.tmp.<pid>` with mode 0600, fsync it, rename it over the old file, then fsync the
  directory. Save immediately on any config change.
- **Background writes.** While the Runner is running, saves are handed to a single writer goroutine, so neither a
  tick nor a command reply waits for the SD card. A poor card can take several seconds per fsync, and the
  ESPHome API gives up on a command after 10 s (`APICommandWait`): Home Assistant then shows the switch snap
  back although the change was applied. Writes happen one at a time, in order; a state still waiting to be
  written is replaced by a newer one. A failed write marks the state dirty again, so it is retried with the
  next periodic save and at shutdown. A reboot from HA (§8.8) and shutdown (§8.7) wait for the writes to
  finish. The same goroutine appends to the half-hour log and runs its retention sweep (§8.10.4).

#### 8.6.1 Identity file

`identity`, next to the state file (`/var/lib/ev-zero/identity`, ev-zero 0600), records the MAC address Home
Assistant knows the charger by (§9.7):

```
version=1
wlan_mac=<wlan0's permanent MAC, lower-case colon form>
```

- It is separate from the state file, so the frequent energy saves never rewrite it, and a state reset, a
  `--rollback` or `--uninstall` without `--purge` keeps it.
- The daemon writes it, with the same atomic save (`identity.tmp.<pid>`), only when it has read wlan0's
  **permanent** address and the file does not already hold it. It never saves a current, randomised or eth0
  address.
- If the permanent address differs from the saved one (new Wi-Fi hardware), the daemon logs a WRN ("Home
  Assistant will see a new device") and saves the new one.
- Lines are `key=value`; CRLF, blank lines and unknown keys are ignored, and another `version` is read anyway
  with a WRN. A `wlan_mac` that is not a 48-bit unicast address, or is all zeros, is ignored with a WRN.
- `--mock` neither reads nor writes it.
- It is never baked into an image (`verify-image.sh` V6, §13.6) and never committed (`.gitignore`,
  `scripts/check-private.sh`).

### 8.7 Shutdown and fatal exit (D3)

This sequence runs on SIGTERM or SIGINT (via context cancel), or on any fatal error after the hardware is open:

1. Log "shutting down cleanly" and send `STOPPING=1`.
2. If an address is known, send one transaction with **duty 0** (3 attempts, at most about 3.1 s). Log the
   outcome: "charge stopped (board confirmed duty 0)" or "WARNING: could not confirm duty 0 on shutdown".
3. Wait for background writes (§8.6) to finish, then save state if it is dirty (including after a failed
   background write) or the clock record is newer than the one saved (§8.1.1). Then close the API
   sessions, unlink the ctrl socket and close the hardware.
4. `main` recovers a panic in the Runner, runs steps 1–3, and then exits 1.

Then `ExecStopPost=-/usr/local/bin/ev-zero stop-charge` repeats the duty-0 command from a fresh process. This
covers SIGKILL, the watchdog kill and crashes.

### 8.8 Reboot from Home Assistant (D12)

The **Restart** button (§9.6) reboots the Raspberry Pi, so neither SSH nor the circuit breaker is needed.

**Privilege.** The daemon stays unprivileged and its unit is unchanged. It only creates the empty file
`/run/ev-zero/reboot-request` (mode 0600) in its RuntimeDirectory. `ev-zero-reboot.path` (`PathExists=`) then
starts `ev-zero-reboot.service`. That unit runs `rm -f` on the file as user ev-zero, and has
`SuccessAction=reboot`, so systemd itself reboots cleanly, as `systemctl reboot` does. No process runs as root
and nothing is setuid. `SuccessAction=` needs systemd 236; Bookworm has 252 and Trixie 257.

**Who can trigger it.** `/run/ev-zero` is 0750 and owned by ev-zero, so only uid ev-zero and root can create the
file; members of the group, who can reach `ctrl.sock`, cannot. Inside the daemon only the ESPHome API builds the
command, and only after the Noise handshake. The control socket has no reboot command. A compromised daemon could
reboot the Pi; it could already stop charging.

**Rejected alternatives:**
- a polkit rule letting ev-zero call logind's Reboot over D-Bus: polkit's presence on Raspberry Pi OS Lite is
  unverified and the installer does not run apt; it adds a resident daemon and a D-Bus client or an exec of
  `systemctl`, for the same uid boundary;
- `SuccessAction=`/`FailureAction=` on ev-zero.service tied to an exit code: a clean `systemctl stop` would
  reboot, or a deliberate reboot would be confused with a crash loop and the start limit;
- `ExecStopPost=+` (root) checking the exit status, which leaves the charger without a daemon if it fails;
- sudo, which is setuid and needs `NoNewPrivileges=no`.

**Sequence.**
1. HA sends ButtonCommandRequest for key 0x1060. The server turns it into a Reboot command naming the client,
   `Home Assistant <ip>`.
2. The Runner checks it:
   - with a request already pending: INF "reboot already requested; ignoring repeat press from …", accepted;
   - while `CLOCK_BOOTTIME` < 5 min (`config.RebootMinUptime`): INF "reboot refused: system booted … ago
     (minimum 5m0s)", rejected. This stops an automation from causing a reboot loop. With no boottime, there is
     no check;
   - otherwise WRN "reboot requested by Home Assistant <ip> (mode=…, charging=…): stopping the charge and
     rebooting", and the **reboot hold** is set. It is an immediate override to duty 0 (§8.1). A pending start
     delay keeps running, so a lifted hold does not skip it.
3. The command's own tick sends duty 0 and runs the echo check (§8.3). INF "charge stopped for reboot (board
   confirmed duty 0)", or WRN "could not confirm duty 0 before reboot; rebooting anyway (shutdown and stop-charge
   repeat it)".
4. The state is saved, and the Runner waits until the write is on the card (§8.6).
5. The request file is created; an existing file counts. INF "reboot requested from the system; waiting for
   shutdown". These lines reach log-subscribed HA sessions live. A button press has no reply message.
6. systemd starts the reboot and stops ev-zero.service with SIGTERM. §8.7 runs: duty 0 again, save, and
   DisconnectRequest to HA, which treats the disconnect as expected. ExecStopPost stop-charge sends duty 0 a third
   time.

If shutdown has already begun at step 5, the request is dropped, so a `systemctl stop` is never turned into a
reboot.

**Failure.**
- The file cannot be created: ERR "reboot request failed: …", the hold is lifted at once and the command is
  rejected. A retry is allowed.
- No shutdown within 60 s (`config.RebootTimeout`), for example with the path unit missing or disabled: ERR
  "reboot did not happen within 1m0s; is ev-zero-reboot.path enabled? (see docs/install.md)". The file is
  removed; a file already gone is fine. The hold is lifted, and charging resumes under the usual rules. The
  daemon does not exit, so the start limit is never involved.
- **Once shutdown has begun, the timeout never runs**, so a clean but slow reboot cannot resume charging.

**After the reboot**, nothing is special:
- the boot_id changes, so the clock is untrusted until NTP syncs (§8.1.1). In Timer or Smart mode there is no charge for
  the first 5 min of uptime, then it fails open if NTP is still missing;
- a timer start inside a window draws a new randomised delay;
- **a persisted mode On loads as Off** (§8.6), so a reboot during a charge in mode On does not resume it. Set On
  again in HA;
- the 15 s start-up hold-off applies; session energy restarts at 0 and the total is kept;
- HA shows the entities as unavailable until the Pi is back, and the ESPHome integration reconnects by itself.

The same applies to a reboot by the Wi-Fi watchdog (§12.5), which is limited to once per outage and never
happens while charging or in mode On.

There is deliberately no "restart service only" button. A full reboot covers what it would. Repeated presses
could hit the start limit (§12.1) and leave the charger without a daemon. The RS-485 case is already covered by
"Reset RS485 Bridge".

### 8.9 Smart mode and Boost

Smart mode supplies power inside **dispatch windows**: charging slots planned by the energy supplier, which
Home Assistant passes on (§9.6.2). The charger never fetches them itself.

#### 8.9.1 Dispatch list

- A window is `{start, end}` in Unix seconds UTC with `end > start`, at most 24 h long. The list holds at
  most **16** windows, sorted by start, then end. Windows may overlap and are not merged.
- A list arrives through the `set_dispatches` action (§9.6.2) or the control socket (§10). A valid list
  replaces the held one in one step, between ticks; an empty list clears it. An invalid list is rejected
  whole, logged at WRN, and the held list is kept.
- **One-shot.** On every tick with a trusted clock (§8.1.1), windows with `end ≤ now` are dropped. A
  received list is pruned the same way before it replaces the held one.
- **Saved only on change.** The state file (§8.6) is written when a received list, after pruning, differs
  from the held one. Pruning alone does not write: the file may hold ended windows, which are dropped
  again after a restart. While the clock is not trusted nothing is pruned and the list is not used.
- The list decides charging **only in Smart mode**. It also marks half-hour blocks for the price band, in every mode (§8.10.3).
- **Dispatches Last Received** is the time a valid list last arrived, changed or not. It is not saved.

#### 8.9.2 Desired state

| Clock | Held list after pruning | `desired` |
|---|---|---|
| not trusted | any | `fail_open` (§8.1.1): 0 during the 5 min boot grace, then 1 |
| trusted | empty | **Fallback:** `T1 active \|\| T2 active`, exactly as Timer mode |
| trusted | not empty | 1 iff some window has `start ≤ now < end` |

- In fallback, and with an untrusted clock, Smart mode is Timer mode: the same code decides `desired` and
  the randomised start delay (§8.2.1). A start because a dispatch window opens is never delayed and cancels
  a pending delay.
- Entering or leaving fallback takes effect on the next tick. If power is applied and `desired` stays 1,
  there is no gap and no delay.
- The Timer hold-off (§8.1) applies in Smart mode to every change of `applied` that is not an immediate
  override.
- Each change between "following the list" and "fallback" logs one INF line.

#### 8.9.3 Boost

**Boost** supplies power now, on top of Timer or Smart: while it is on, `desired` is 1.

- **Switching on** is accepted in Timer and Smart, with or without a vehicle, whatever the clock state. In
  Off and On it is refused and the switch reads off. Switching on while on changes nothing.
- **No start delay.** Boost draws no randomised delay and cancels a pending one. The 15 s hold-offs and the
  immediate overrides to 0 apply as always.
- **Boost ends** when:
  1. it is switched off;
  2. `vehicle_connected` falls from 1 to 0 while Boost is on;
  3. the vehicle has taken power during this Boost and then takes none for **5 minutes**. It takes power
     on a tick when `charging_active` and, if the record has phase currents, the current is at least
     1.0 A. The 5 minutes count only ticks where power is applied and the board answers; any other tick
     restarts them;
  4. **12 hours** have passed since the first tick after it was switched on;
  5. the mode changes;
  6. the daemon stops. Boost is never saved, so it does not resume after a restart or a power cut.
- When Boost ends, the mode's rules apply from the next tick, subject to the hold-off. Inside a dispatch
  or timer window power continues with no gap.
- Each start and end logs one INF line naming the reason.

### 8.10 Charging cost

The charger estimates what its charging cost. It is an estimate from the board's voltage and current
readings, not a bill.

#### 8.10.1 Price data

Held in the state file (§8.6): a **peak rate** and an **off-peak rate** (per kWh including VAT, 0 to 10,
4 decimals, each unset until first set), the **standard off-peak window** (start and end as minutes of
the local day, default 23:30–05:30, with the timer rules of §8.2), the **currency** (one of `GBP`, `EUR`,
`USD`, `AUD`, `CAD`, `CHF`, `DKK`, `NOK`, `NZD`, `PLN`, `SEK`; default `GBP`), the **six-hour rule** switch
(default off) and the dispatch list (§8.9.1).

- **Rates Last Set** moves on every accepted rate command, to the current time, or to unknown if the
  clock is not trusted. The charger makes no judgement about how old the rates are.
- Changing the currency relabels the totals; it does not convert or reset them. Because units are sent
  when the entities are listed, the API sessions are closed so that Home Assistant lists them again.

#### 8.10.2 Half-hour blocks

- Energy (§8.5) is also recorded in **half-hour blocks**. A block is a UTC half-hour, identified by its
  start; in a zone whose offset is a multiple of 30 minutes that is :00 and :30 local time.
- A block is **opened** when energy first accrues in its half-hour, so a block without charging does not
  exist. It is **closed** at the first tick at or after its end, also after a restart.
- Blocks are opened only while the clock is trusted (§8.1.1), and only with a start later than the last
  closed block's. If the clock steps back, energy keeps going into the open block.
- **Untimed energy.** Energy that accrues while no block can be opened (the clock is not trusted, or it
  has stepped back so that the current half-hour is not later than the last closed block) is held as
  untimed. At the first tick on which a block can be opened it is added to that block, which is flagged
  and priced at peak, with a WRN log.
- **A block start in the future.** If the last closed block, the open block or a block waiting for the
  log (§8.10.4) starts more than a day ahead of a trusted clock, the clock was wrong when it was recorded.
  One WRN is logged, the open block's energy becomes untimed, and blocks are opened again from the current
  half-hour. Blocks waiting for the log that start at or after the current half-hour are dropped from the
  waiting list, and the log is swept at once with the same limit (§8.10.4), so that the log restarts from
  the same point. The totals keep the energy of those blocks.
- **Totals** (off-peak and peak energy, off-peak and peak cost) are sums over closed blocks and are never
  reset. In every saved state, off-peak energy + peak energy + the open block + untimed energy equals the
  rise in the total energy since cost recording began, to the precision of the file.

#### 8.10.3 Band and price

When a block closes, with the settings held at that moment:

1. **Standard:** any of the block's 30 minutes is inside the standard off-peak window (local time).
2. **Dispatch:** on some tick in that half-hour, or when a list was accepted in it, a held dispatch window
   had `start ≤ now` and `end >` the half-hour's start. The mark is kept even if the window is dropped
   before the block closes, and is set whether or not energy has accrued yet. Every mode.
3. **Over the cap:** the six-hour rule is on, 1 or 2 holds, and the counter (below) was at least 6 h less
   60 s when the block opened.
4. The block is **off-peak** if 1 or 2 holds, it is not over the cap, and it holds no untimed energy.
   Otherwise it is **peak**.
5. If both rates are set, cost = energy × the band's rate, rounded to 4 decimals. Otherwise the block has
   no cost, now or later.

**Six-hour counter.** The counting day runs from 12:00 to 12:00 local time. When a block closes and 1 or
2 holds, the seconds of ticks in which energy accrued in it, at most 1800, are added to the counter. When
a block opens in a new counting day the counter restarts at 0. Charging in peak half-hours is not
counted. Two consequences: timer charging inside the standard window counts, but that window alone (six
hours by default) can never exceed the cap; and the block in which six hours is reached stays off-peak,
so the cap can take effect one block late when the first half-hour was not charged throughout.

**The six-hour rule prices energy only.** Neither the rule, its counter nor the price band is an input
to charge control (§8.1). The rule never stops, shortens or delays charging: a timer window longer than
six hours (§8.2), a dispatch list and Boost (§8.9) supply power to their end whether the rule is on or
off. Only the band, and so the cost, of the later half-hours changes.

**Price Band** is the band a block of the current half-hour would get now; unknown while the clock is not
trusted.

#### 8.10.4 Half-hour log and persistence

The log is `halfhour.log` in the directory of the state file, mode 0600, owner as the state file. It is text, one line per closed block, fields separated by one space:

```
# ev-zero half-hour log v1: start kwh band rate cost flags confirmed
2026-12-02T23:30:00Z 3.712345 off-peak 0.0700 0.2599 s 2026-12-02T23:35:00Z
2026-12-03T00:00:00Z 3.700000 off-peak 0.0700 0.2590 sd -
2026-12-03T14:00:00Z 1.200000 peak 0.3000 0.3600 - -
2026-12-03T14:30:00Z 0.500000 peak - - - -
```

| Field | Format | Meaning |
|---|---|---|
| start | `2006-01-02T15:04:05Z`, a multiple of 30 minutes | Block start, UTC. The entry's identity. Strictly increasing down the file. |
| kwh | `%.6f`, 0..1e6 | Energy in the block |
| band | `off-peak` or `peak` | |
| rate | `%.4f` (0..10), or `-` | Rate applied, per kWh; `-` if the block closed before both rates were set |
| cost | `%.4f` (0..1e7), or `-` | kwh × rate rounded to 4 decimals; `-` exactly when rate is `-` |
| flags | letters from `s`, `d`, `c`, `u` in that order, or `-` | `s` in the standard window, `d` touched by a dispatch window, `c` over the six-hour cap, `u` holds untimed energy |
| confirmed | `2006-01-02T15:04:05Z` UTC or `-` | Time Home Assistant confirmed storing the block (`1..MaxTime`, clamped to `>= start`); `-` while unconfirmed |

Reading rules: lines starting with `#` and blank lines are ignored. A line needs at least 7 fields; further
fields are ignored. A line longer than 128 bytes, one that does not parse, or one whose start is not later
than the previous entry's is skipped and counted. The longest valid line is 92 bytes (still within the 128-byte
limit). `AppendBlockLog` stops accepting new writes at 4 MiB, whereas `ReadBlockLog`, `ScanBlockLog`,
`ConfirmBlockLog` and `SweepBlockLog` read up to 8 MiB (`2 * BlockLogMaxBytes`) so a file grown slightly past
4 MiB by a final append or confirmation timestamp expansion stays readable until the next sweep.

- **Order on a block close.** The closed block joins a list of at most 8 "unlogged" blocks and the state
  is saved at once: the totals, the counter, the open block and the unlogged blocks go into the state
  file in one atomic write. Then the writer goroutine (§8.6) appends the unlogged blocks whose start is
  later than the log's last entry, in one `write` followed by `fsync`. Blocks that reached the log are
  left out of the next state save.
- **After a power cut** the state file is whole (§8.6). An unlogged block in it is appended after the next
  start unless the log already has it. At most the energy since the last save is lost: 15 minutes (§8.5).
- **If the append fails** (full card, wrong permissions) an ERR is logged, rate-limited, and the blocks
  stay in the unlogged list. They are tried again with the next save that happens for another reason; a
  failed append does not by itself cause a save.
- A log that does not end in a newline gets one before the next append, so a torn line cannot swallow a
  good one.
- **Coalesced confirmation persistence (`ConfirmBlockLog`).** Accepted `ConfirmBlocks` requests immediately
  advance the in-memory backfill queue (§8.10.6) and coalesce `halfhour.log` confirmation rewrites on the
  writer goroutine: flushed after `ConfirmFlushDelay` (5 s) of quiet, or `ConfirmFlushMaxWait` (30 s) since
  the first pending confirmation, or `ConfirmFlushBatch` (16) pending confirmations; also flushed immediately
  before any retention sweep, before a requested reboot (`waitWritten`), and at most once on clean shutdown
  (`saver.close`). Rewriting uses bounded streaming (chunk-copying lines longer than 128 bytes verbatim in
  O(128 B) RAM), keeps existing confirmation timestamps unchanged (idempotent), writes atomically (0600 temp
  file + `fsync` + `rename` + `syncDir`), and skips rewriting when no entry changed. On write error, pending
  confirmations are retained and retried after a fresh 5 s cooldown without spinning on sweeps or shutdown.
- **Retention.** At the first tick with a trusted clock after start, then every 24 h, and when a block
  start in the future was found (§8.10.2), entries whose `start` is more than **6 calendar months** before
  now (`now.AddDate(0, -6, 0)` — hard cap even if unconfirmed or confirmed late) **or** confirmed entries
  whose `confirmed` timestamp is more than **3 calendar months** before now (`now.AddDate(0, -3, 0)`) are
  removed (once any kept unconfirmed entry is encountered in the log, subsequent out-of-order confirmed
  entries are retained past the 3-month cutoff until that earlier unconfirmed entry is confirmed or hits
  the 6-month cap, preserving startup cumulative totals): the kept lines are copied unchanged to a temp file, which is fsynced and renamed over the log.
  Unreadable lines, repeated starts and entries dated more than a day in the future are dropped at that point;
  in the sweep that follows a block start in the future (§8.10.2), every entry that starts at or after the
  current half-hour is dropped. If nothing is to be removed, nothing is written. The totals are not changed.
  The sweep reads up to 8 MiB; a file larger than 8 MiB is not the daemon's and is left alone, with a
  warning. Any pending confirmation flush runs before the sweep (skipping the sweep on confirm flush error);
  after a successful sweep, the in-memory backfill queue is filtered in place (`start >= cutoff && start <= future`).
  A state save or reboot requested during a sweep waits only for pending state writes and pending confirmations,
  not the sweep itself. A sweep still waiting when the daemon stops is not run.
- Writes to the SD card while charging: one append and one extra state save per half-hour, plus at most one
  coalesced atomic confirmation rewrite (`ConfirmBlockLog`, batched at 5 s quiet / 30 s max wait / 16 blocks
  during catch-up) while Home Assistant is online and confirming blocks.

#### 8.10.5 Reporting

- **Off-Peak Energy, Peak Energy:** the totals over closed blocks. They trail Total Energy by the open
  block and catch up when it closes.
- **Off-Peak Cost, Peak Cost:** the totals over closed, priced blocks. Missing until both rates are set.
- **Session Cost:** for the energy since Session Energy last reset: closed blocks at their rate plus the
  open block's part at the current band's rate (the peak rate if the band is unknown). Missing until both
  rates are set, and for the rest of a session in which a block closed without a cost. Not saved.
- Recording does not depend on Home Assistant or the network.

#### 8.10.6 History backfill

After a Home Assistant outage or restart, missed half-hour blocks are delivered one by one without adding a
custom Home Assistant integration or touching `proto/api_subset.proto`:

- **Queue initialization & updates.** At start-up, `New` calls `ReadBlockLog` once (up to 8 MiB) and
  computes the cumulative lifetime totals immediately after every unconfirmed block by walking backwards from
  `CostState` minus any `Unlogged` blocks newer than `halfhour.log`. The parsed `LogEntry` slice is released
  immediately after building the in-memory queue (`s.queue`), keeping daemon heap footprint flat within the
  Pi Zero W memory budget (§2.4). Whenever `saver.writeAll` appends newly closed blocks, `appendBackfillBlocks`
  appends them to `s.queue` using the exact lifetime totals at close. When `TakeSweep` handles future-dated
  entries (§8.10.2), `dropAfter` truncates future blocks synchronously from `s.queue`, and `saver.loop` filters
  `s.queue` in place on sweep completion so deleted future entries never shift earlier cumulative sums; if the
  daemon later restarts after a `dropFutureBlocks` reset while earlier unconfirmed blocks remain in `halfhour.log`,
  startup reconstruction walks back from `CostState` (which preserves dropped future energy/cost, just like
  `CostUnloggedMax` drops), so reconstructed sums include those dropped amounts.
- **Wire payload (`0x2027`, `0x2028`).** **Unconfirmed Blocks** (`0x2027`) always reports the integer length
  of the queue (`0` when empty). **Next Backfill Block** (`0x2028`) renders the oldest unconfirmed block as a
  single space-separated line (max 146 bytes, well within Home Assistant's 255-byte text state limit):
  `v1 <start> <kwh> <band> <rate> <cost> <flags> <sum_op_kwh> <sum_pk_kwh> <sum_op_cost> <sum_pk_cost> <currency>`
  (empty currency defaults to `GBP`). While the queue is empty **or** the clock is not trusted (§8.1.1),
  **Next Backfill Block** reports `missing_state`.
- **Confirmation gating & idempotency.** A confirmation arrives via ESPHome action `confirm_blocks` (`0x5002`,
  §9.6.2) or control socket `confirm` (§10). While the clock is not trusted, `Runner.handle` refuses
  confirmation (`ErrClockUntrusted`, WRN `"backfill confirmation deferred: clock not trusted"`) so fake
  timestamps never corrupt the 3-month retention clock. Accepted confirmations record `confirmed = max(wall, block.Start)`
  in `pendingConfirms` (idempotent on duplicate or out-of-order starts) and immediately push the next oldest
  block (or `missing_state`) on the post-command tick.
- **Home Assistant import (`tools/ev_zero_backfill.py`).** Uses Python 3 standard library only (zero third-party
  packages). Reads the Home Assistant Long-Lived Access Token from `EV_ZERO_HA_TOKEN` or `--token-file`
  (default `/config/secrets.yaml`, key `ev_zero_ha_token`, refusing missing keys in YAML files without raw
  fallback). Connects to `/api/websocket` (`ws://` or `wss://`), queries `recorder/statistics_during_period`
  using a 3-day-overlap window (`hour_start.replace(day=1, hour=0) - 3 days`, then `period="month"` if empty)
  to insert an initial `hour_start - 1h` baseline point only when no prior statistics exist, and writes the
  block cumulative sums into dedicated external statistics via `recorder/import_statistics` with HA Core
  2026.11 metadata (`has_sum: true`, `mean_type: 0`, `unit_class: "energy"` for kWh or `null` for currency):
  - `<source>:off_peak_energy` / `<source>:peak_energy` (`source` default `ev_zero`, validated `^[a-z0-9_]+$` and `!= "recorder"`),
  - `<source>:off_peak_cost` / `<source>:peak_cost` (written only for priced blocks).
  Two half-hours inside the same UTC hour (`HH:00` and `HH:30`) import to the same `HH:00:00Z` row (`:30`
  overwriting `:00` with the cumulative total after `:30`), merging cleanly without double counting. Only
  after `recorder/statistics_during_period` confirms the async `ImportStatisticsTask` persisted every target
  statistic within rounding tolerance does the script print `<start>` and exit `0`, triggering
  `esphome.ev_zero_confirm_blocks` in the automation. Dashboard cost charts (`docs/dashboard.md`)
  read `ev_zero:*` rather than the live `sensor.eo_mini_pro_2_*` totals so reconnect spikes and double
  counting cannot occur.

---

## 9. ESPHome native API (`esphome/*`)

Pinned reference: `docs/reference/esphome-2025.7.5/api.proto`, the last API 1.10 release. It is verified against
HA core 2026.11.3 and aioesphomeapi 46.25.0.

**Licence note.** ESPHome's `LICENSE` (2025.7.5) puts only C/C++ runtime files (`.c .cpp .h .hpp .tcc .ino`)
under GPLv3 and "all other parts of this codebase" under **MIT**, `Copyright (c) 2019 ESPHome`. `api.proto` and
`api_options.proto` carry no file header, so they fall under MIT. EV-Zero takes its `proto/` subset straight
from ESPHome at tag 2025.7.5. The generated Go code derives from those MIT files. The ESPHome copyright and MIT
notice are reproduced in `NOTICE`. Nothing is copied from the esphome.io documentation; it is only linked.

### 9.1 Transport

- TCP 6053, IPv4, all interfaces.
- **Frame:** `0x01 | len BE16 | payload`, with the payload at most **2048** bytes. Anything larger is closed with
  WRN "rejecting invalid client frame (preamble=0x%02X len=%d)".
- **Plaintext probe:** if the first byte on a new connection is `0x00`, send exactly
  `01 00 14 01 "Encryption required"`, log INF "plaintext probe received; signaling encryption required", and
  close.
- Any other preamble: close silently.

### 9.2 Sessions and limits

| Item | Value |
|---|---|
| Maximum sessions | 3. More are refused with WRN "rejecting connection: max 3 clients reached". |
| Concurrent handshakes | At most 2 |
| Handshake deadline | 10 s after accept |
| Keepalive | Send PingRequest (7) after 60 s with nothing received. Close with INF "closing idle Home Assistant client" after 150 s with nothing received. HA skips its own pings while the device keeps sending, so the device must ping. |
| Backoff | After 3 `Handshake MAC failure`s from one IPv4 address within 60 s, refuse that address for 60 s. The table holds at most 8 entries. |
| Send queue | Bounded per session. A session whose queue overflows is closed. |

### 9.3 Noise_NNpsk0_25519_ChaChaPoly_SHA256 (responder; `flynn/noise`, `noise.HandshakeNN`, PSK at placement 0)

- **Prologue:** `"NoiseAPIInit\x00\x00"`.
- **Client hello:** the client first sends an empty frame (`01 00 00`). The server replies at once with the
  server hello: `01 | len | 01 "ev-zero" 00 <mac: 12 lowercase hex> 00`.
- **Message 1 (client → server):**
  - The frame payload must be exactly 49 bytes: `00 | e(32) | tag(16)`.
  - If the tag fails to verify, send `01 "Handshake MAC failure"`, log WRN "Noise handshake MAC failure", and
    close. **The text must be exact**, because HA uses it to start re-authentication.
  - A wrong length or a non-zero first byte gets `01 "Invalid handshake frame"`, then close.
- **Message 2 (server → client):** `00 | e(32) | tag(16)`.
- **Transport:**
  - ChaCha20-Poly1305 IETF, nonce `0⁴ ‖ LE64(n)`, empty AD (flynn/noise CipherStates).
  - The plaintext is `type BE16 | len BE16 | protobuf`.
  - A decrypt failure or a length mismatch logs WRN "Noise frame decrypt/length failure" and closes.
- On success, log INF "Home Assistant Noise session established".
- Ephemeral keys come from `crypto/rand`.
- **Verification:**
  - `noise-handshake-deterministic.json` must reproduce byte for byte using an injected RNG.
  - The reject bytes must match `esphome-raw-rejects.txt`.

### 9.4 Messages

`proto/api_subset.proto` holds the messages below, copied from the pinned api.proto with field numbers and the
`(id)` options unchanged. Message IDs are read from the `(id)` option via protoreflect at init. There is no
hand-maintained ID table.

| Dir | ID | Message | Behaviour |
|---|---|---|---|
| C→S | 1 | HelloRequest | Reply 2 `{major=1, minor=10, server_info="EV-Zero <ver>", name="ev-zero"}`. Repeated Hellos are answered too. |
| C→S | 3 | ConnectRequest | Reply 4, empty |
| C→S | 5 | DisconnectRequest | Reply 6, then close |
| C→S / S→C | 7 / 8 | Ping | Answer 7 with 8. Send 7 on keepalive (§9.2). Any 8 counts as traffic. |
| C→S | 9 | DeviceInfoRequest | Reply 10 (§9.7) |
| C→S | 11 | ListEntitiesRequest | Send 12/16/17/18/49/52/61/103 per §9.6, then 41 (§9.6.2), then 19 |
| C→S | 20 | SubscribeStatesRequest | Full snapshot, then on-change pushes (§9.5) |
| C→S | 28 | SubscribeLogsRequest | Forward log lines at or below the requested level as 29 `{1: level, 3: message}` (there is no field 2), to that session only. On subscribe, first replay the **missed-line buffer** (§11.1), then stream live. |
| C→S | 33 | SwitchCommandRequest | Timer enable switches, Randomised Start Delay, Boost (§8.9.3), Six-Hour Rule |
| S→C | 41 | ListEntitiesServicesResponse | Sent once in ListEntities, after the entities: the set_dispatches action (§9.6.2) |
| C→S | 42 | ExecuteServiceRequest | The set_dispatches action (§9.6.2). No reply. An unknown key is ignored with a DBG log. |
| C→S | 51 | NumberCommandRequest | Voltage correction (finite, 50..150) and the two rates (finite, 0..10, rounded to 4 decimals); else ignored |
| C→S | 54 | SelectCommandRequest | Charge Mode: exactly `Off`/`On`/`Timer`/`Smart`. Currency: exactly one of its options. Else ignored |
| C→S | 62 | ButtonCommandRequest | 0x1040: bridge reset, debounced to 5 s. 0x1060: reboot (§8.8). No reply; buttons have no state. |
| C→S | 105 | TimeCommandRequest | hour < 24, minute < 60; seconds stored as 0. Timers and the off-peak window |
| C→S | other | including 34, 36, 38; **never implement 124/125** | DBG "ignoring unknown ESPHome msg type %d", no reply |

- Unmarshalling is **permissive about unknown fields**, which protobuf-go does by default. HA 2026 sends newer
  Hello fields.
- A malformed message is ignored, with a DBG log.
- After every command, including a rejected one, push the affected entity's state to all subscribers.

### 9.5 State push policy

- **On subscribe:** send the state of every stateful entity, or `missing_state` where that message has the
  field. The buttons have no state. SwitchState (26) has no `missing_state`, and switches always have a value.
- **After that, push on change only:**
  - Sensors: on a change at their published precision (accuracy_decimals), at most once per second.
    `cpu_temperature` and `wifi_signal` at most every 30 s.
  - Booleans, texts, the selects, switches, times and numbers: immediately.
  - Transitions into or out of `missing_state`: always.
- **Missing while `controller_connected == 0`:**
  - charger_state, charging_current, mains_voltage, charging_power, mains_frequency;
  - the four board-derived binary sensors;
  - eo_firmware_version, pilot_current_limit, hardware_max_current, watchdog_timeout, watchdog_current.
- **Missing because the record is too short:**
  - watchdog_* and hardware_max_current when it is shorter than 66;
  - charging_current and charging_power when it is shorter than 76.
- **Never missing:** the energy totals, off-peak_energy and peak_energy, unconfirmed_blocks, rs485_errors,
  controller_connected, clock_synced, start_delay_remaining, status and the other config entities, boost
  and dispatch_windows.
- **Missing when there is nothing to show:** next_dispatch_start and next_dispatch_end with no window held;
  dispatches_last_received until a list arrives after a start; peak_rate and off-peak_rate until set;
  rates_last_set while unknown; off-peak_cost and peak_cost until both rates are set; session_cost while it
  is unknown (§8.10.5); price_band while the clock is not trusted; next_backfill_block when the queue is
  empty or while the clock is not trusted (§8.10.6).

### 9.6 Entities

The object_id is `snake_case(name)` and is always sent. No `unique_id` is sent, so HA derives
`<mac>/0/<platform>/<name>`. With friendly name `EO Mini Pro 2`, entity ids become
`<domain>.eo_mini_pro_2_<object_id>`, prefixed by the area if one is set. In the EC column, 1 is config and 2
is diagnostic. `yes` in the Dis column means the entity is sent with `disabled_by_default`: Home
Assistant adds it disabled.

| Key | Platform | Name | object_id | Icon | Unit | device_class | state_class | Dec | EC | Dis | Notes |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 0x1001 | select | Charge Mode | charge_mode | mdi:ev-station | | | | | | | Options `Off`, `On`, `Timer`, `Smart` |
| 0x1010 | switch | Timer 1 Enabled | timer_1_enabled | mdi:clock-outline | | | | | 1 | | |
| 0x1011 | time | Timer 1 Start | timer_1_start | mdi:clock-start | | | | | 1 | | |
| 0x1012 | time | Timer 1 End | timer_1_end | mdi:clock-end | | | | | 1 | | |
| 0x1020 | switch | Timer 2 Enabled | timer_2_enabled | mdi:clock-outline | | | | | 1 | | |
| 0x1021 | time | Timer 2 Start | timer_2_start | mdi:clock-start | | | | | 1 | | |
| 0x1022 | time | Timer 2 End | timer_2_end | mdi:clock-end | | | | | 1 | | |
| 0x1030 | number | Mains Voltage Correction | mains_voltage_correction | mdi:sine-wave | % | | | | 1 | | min 50, max 150, step 0.1, mode BOX |
| 0x1040 | button | Reset RS485 Bridge | reset_rs485_bridge | mdi:restart | | restart | | | 2 | | |
| 0x2001 | text_sensor | Charger State | charger_state | mdi:ev-plug-type2 | | | | | | | §7.5 names |
| 0x2002 | sensor | Charging Current | charging_current | | A | current | measurement | 1 | | | |
| 0x2003 | sensor | Mains Voltage | mains_voltage | | V | voltage | measurement | 1 | | | |
| 0x2004 | sensor | Charging Power | charging_power | | kW | power | measurement | 2 | | | Power (§8.5) in kW |
| 0x2005 | sensor | Mains Frequency | mains_frequency | | Hz | frequency | measurement | 0 | | | |
| 0x2006 | sensor | Session Energy | session_energy | | kWh | energy | total | 3 | | | |
| 0x2007 | sensor | Total Energy | total_energy | | kWh | energy | total_increasing | 3 | | | For the Energy dashboard |
| 0x3001 | binary_sensor | Cable Connected | cable_connected | | | plug | | | | | |
| 0x3002 | binary_sensor | Vehicle Connected | vehicle_connected | mdi:car-electric | | connectivity | | | | | |
| 0x3003 | binary_sensor | Charging Active | charging_active | | | battery_charging | | | | | |
| 0x3004 | binary_sensor | Mains Fault | mains_fault | | | problem | | | | | |
| 0x3005 | binary_sensor | Controller Connected | controller_connected | | | connectivity | | | 2 | | |
| 0x3006 | binary_sensor | Clock Synced | clock_synced | mdi:clock-check | | connectivity | | | 2 | | Clock **trusted** (§8.1.1) |
| 0x4001 | sensor | CPU Temperature | cpu_temperature | | °C | temperature | measurement | 1 | 2 | | |
| 0x4002 | sensor | WiFi Signal | wifi_signal | | dBm | signal_strength | measurement | 0 | 2 | | |
| 0x4003 | sensor | RS485 Errors | rs485_errors | mdi:alert-circle-outline | | | total_increasing | 0 | 2 | | |
| 0x4004 | text_sensor | EO Firmware Version | eo_firmware_version | mdi:chip | | | | | 2 | | `0x%02X` |
| 0x4005 | sensor | Pilot Current Limit | pilot_current_limit | mdi:current-ac | A | current | measurement | 1 | 2 | | `hub_duty_limit × 0.06` |
| 0x4006 | sensor | Watchdog Timeout | watchdog_timeout | mdi:timer-sand | | | | 0 | 2 | | Raw |
| 0x4007 | sensor | Watchdog Current | watchdog_current | mdi:shield-alert | | | | 0 | 2 | | Raw |
| 0x4008 | sensor | Hardware Max Current | hardware_max_current | mdi:current-ac | A | current | | 1 | 2 | | `max_current_raw × 0.06` |
| 0x1050 | switch | Randomised Start Delay | randomised_start_delay | mdi:shuffle-variant | | | | | 1 | | §8.2.1, default on |
| 0x4009 | sensor | Start Delay Remaining | start_delay_remaining | mdi:timer-outline | s | duration | measurement | 0 | 2 | | 0 when no delay is pending |
| 0x1060 | button | Restart | restart | mdi:restart | | restart | | | 1 | | Reboots the Pi (§8.8), as ESPHome's restart button |
| 0x2008 | text_sensor | Status | status | mdi:ev-station | | | | | | | §9.6.1 |
| 0x1070 | switch | Boost | boost | mdi:rocket-launch | | | | | | | §8.9.3. Refused in Off and On, where it reads off |
| 0x2010 | text_sensor | Next Dispatch Start | next_dispatch_start | | | timestamp | | | | yes | Start of the earliest window held, `2026-12-02T23:30:00Z`; missing if none |
| 0x2011 | text_sensor | Next Dispatch End | next_dispatch_end | | | timestamp | | | | yes | End of that window |
| 0x2012 | sensor | Dispatch Windows | dispatch_windows | mdi:calendar-clock | | | measurement | 0 | | yes | Windows held, 0–16 |
| 0x2013 | text_sensor | Dispatches Last Received | dispatches_last_received | | | timestamp | | | 2 | yes | When a valid list last arrived (§8.9.1); missing after a restart |
| 0x1080 | number | Peak Rate | peak_rate | mdi:cash | {cur}/kWh | | | | 1 | yes | min 0, max 10, step 0.0001, mode BOX; missing until set |
| 0x1081 | number | Off-Peak Rate | off-peak_rate | mdi:cash | {cur}/kWh | | | | 1 | yes | As Peak Rate |
| 0x1082 | time | Off-Peak Start | off-peak_start | mdi:clock-start | | | | | 1 | yes | Standard off-peak window, default 23:30 |
| 0x1083 | time | Off-Peak End | off-peak_end | mdi:clock-end | | | | | 1 | yes | Default 05:30 |
| 0x1084 | select | Currency | currency | mdi:cash-multiple | | | | | 1 | yes | Options `GBP`, `EUR`, `USD`, `AUD`, `CAD`, `CHF`, `DKK`, `NOK`, `NZD`, `PLN`, `SEK` |
| 0x1085 | switch | Six-Hour Rule | six-hour_rule | mdi:timer-sand | | | | | 1 | yes | §8.10.3, default off |
| 0x2026 | text_sensor | Rates Last Set | rates_last_set | | | timestamp | | | 2 | yes | Missing if unknown |
| 0x2020 | sensor | Off-Peak Energy | off-peak_energy | | kWh | energy | total_increasing | 3 | | yes | Closed blocks (§8.10.2) |
| 0x2021 | sensor | Peak Energy | peak_energy | | kWh | energy | total_increasing | 3 | | yes | Closed blocks |
| 0x2022 | sensor | Off-Peak Cost | off-peak_cost | | {cur} | monetary | total | 2 | | yes | Missing until both rates are set |
| 0x2023 | sensor | Peak Cost | peak_cost | | {cur} | monetary | total | 2 | | yes | Missing until both rates are set |
| 0x2024 | sensor | Session Cost | session_cost | | {cur} | monetary | | 2 | | yes | §8.10.5 |
| 0x2025 | text_sensor | Price Band | price_band | mdi:tag-outline | | | | | | yes | `off-peak` or `peak`; missing while the clock is not trusted |
| 0x2027 | sensor | Unconfirmed Blocks | unconfirmed_blocks | mdi:database-clock-outline | | | measurement | 0 | 2 | yes | Half-hour blocks awaiting confirmation (§8.10.6) |
| 0x2028 | text_sensor | Next Backfill Block | next_backfill_block | mdi:database-export-outline | | | | | 2 | yes | Oldest unconfirmed `v1` payload (§8.10.6); missing when empty or clock untrusted |

That is 54 entities, held as a data table in `entities`. Adding an entity takes one row plus a Snapshot field.

`{cur}` in the Unit column is the currency code held (§8.10.1), filled in when the entity is listed.

#### 9.6.1 Status

**Status** says in one line what the charger is doing, for a dashboard. It is worked out from the Snapshot
each time a state is pushed, and the first row that applies wins:

| When | Status |
|---|---|
| controller_connected is 0 | `Controller not answering` |
| mains_fault | `Mains fault` |
| charging_active, Boost on | `Charging · Boost` |
| charging_active, Smart fallback, desired | `Charging · no plan, on timer` |
| charging_active | `Charging` |
| vehicle_connected, mode Off | `Plugged in · charging off` |
| vehicle_connected, randomised start delay pending | `Plugged in · starts within N min` (rounded up, at least 1) |
| vehicle_connected, Timer or Smart, not desired, clock not trusted | `Plugged in · waiting for clock` (the boot grace, §8.1.1) |
| vehicle_connected, Smart, not desired, a window held | `Plugged in · next dispatch HH:MM`: the local time of the earliest window's start |
| vehicle_connected, Smart fallback, not desired | `Plugged in · no plan · charges from HH:MM`, chosen as for Timer; `Plugged in · no plan · no timers on` if none |
| vehicle_connected, Timer, not desired | `Plugged in · charges from HH:MM`: the enabled timer that starts soonest from now, across midnight, skipping start == end; `Plugged in · no timers on` if none |
| vehicle_connected, charger_state 13–14 | `Plugged in · charge complete` |
| vehicle_connected, current applied | `Plugged in · waiting for car` |
| vehicle_connected | `Plugged in` |
| cable_connected | `Cable connected` |
| otherwise | `Ready` |

Status is never missing, so it can say the board is lost. The current, power and energy are left to their own
sensors, so Status only changes when the situation does (or each minute of a start delay).

#### 9.6.2 Actions

EV-Zero offers two ESPHome user-defined actions. They are listed in ListEntities (message 41) after the
entities and before ListEntitiesDone, and called with ExecuteServiceRequest (42). API 1.10 has no reply to
an action call.

| Key | Name | Arguments (in order) | Home Assistant action |
|---|---|---|---|
| 0x5001 | `set_dispatches` | `starts`: STRING_ARRAY; `ends`: STRING_ARRAY | `esphome.ev_zero_set_dispatches` |
| 0x5002 | `confirm_blocks` | `starts`: STRING_ARRAY | `esphome.ev_zero_confirm_blocks` |

Unknown keys (`!= 0x5001` and `!= 0x5002`) log DBG `"ignoring ESPHome action with unknown key 0x%X"` and
do nothing else.

- **`set_dispatches` (`0x5001`):** `starts[i]` and `ends[i]` are the start and end of window i, as RFC 3339
  timestamps with a UTC offset (`2026-12-02T23:30:00+00:00` or `…Z`; fractional seconds are accepted and
  dropped). Two empty arrays clear the list. A call is checked in this order and rejected whole at the first failure:
  1. there are exactly two arguments, and neither carries a value of another type (a bool, a number, a
     single string or another kind of array);
  2. `starts` and `ends` have the same length;
  3. at most 16 windows, counted as received;
  4. every timestamp is at most 40 bytes, parses, and is not after `9999-12-31T23:59:59Z`;
  5. every end is after its start;
  6. no window is longer than 24 h.

  A rejected call logs WRN `"dispatch list rejected: <reason> (the list held is kept)"` and changes nothing.
  The reason names the rule and the window number, never the text received. An accepted call is handled as
  in §8.9.1.

- **`confirm_blocks` (`0x5002`):** `starts[i]` is the start timestamp of one closed half-hour block (`:00` or
  `:30` UTC). A call is checked in this order and rejected whole at the first failure:
  1. there is exactly one argument, non-nil, carrying `STRING_ARRAY` only (no other scalar or array field);
  2. `1 <= len(starts) <= 64`, counted as received;
  3. every entry is at most 40 bytes, parses as RFC 3339 in `1..MaxTime`, and lands on an exact half-hour (`% 1800 == 0`).

  Valid starts are deduplicated and sorted ascending. A rejected call logs WRN
  `"backfill confirmation rejected: <reason>"` and changes nothing. When passed to the controller, confirmation
  requires a trusted wall clock (§8.10.6; otherwise INF `"Home Assistant command rejected: clock is not trusted"`).

### 9.7 DeviceInfoResponse

| Field | Value |
|---|---|
| name (2) | `ev-zero` |
| mac_address (3) | Resolved at start-up, in the order below. Never invented, never all zeros. `--mock` uses `02:00:00:00:00:01`. |
| esphome_version (4) | EV-Zero version |
| compilation_time (5) | Taken from BuildTime |
| model (6) | `EO Mini Pro 2` |
| manufacturer (12) | `EV-Zero` |
| friendly_name (13) | `EO Mini Pro 2` |
| api_encryption_supported (19) | true |

project_name and project_version are omitted, so HA shows manufacturer **EV-Zero** and model **EO Mini Pro 2**.
The software is presented as EV-Zero, not as EO's firmware. The model string only identifies the hardware.

**MAC resolution.** HA identifies the device by its MAC, so it must not change between starts. The daemon takes
the first of:
1. wlan0's **permanent** address: `ETHTOOL_GPERMADDR` ("permaddr"), else the sysfs address when
   `addr_assign_type` is 0 (permanent). It is saved in the identity file (§8.6.1);
2. the identity file's `wlan_mac`: wlan0 is not up yet, or shows a randomised address;
3. wlan0's current address (WRN: it may not be the permanent one);
4. eth0's address (WRN);
5. none.

While a fallback (2–4) is in use, a background check every 10 s looks for the permanent address and saves it.
The address in use never changes while the daemon runs; a different permanent address takes effect at the next
start.

**No MAC yet.** Charge control and the control socket start as usual. Port 6053 is bound at once, so a port
clash still fails the start, but each connection is accepted and closed straight away (WRN "ESPHome API waits
for a MAC address"). HA sees a quick refusal and retries instead of waiting 30 s for a Hello. Resolution is
retried every 2 s; once a MAC is found the API serves normally.

### 9.8 mDNS

The installer **generates** `/etc/avahi/services/ev-zero.service`. Its `read_mac` uses the daemon's order (§9.7):
wlan0's permanent address, the identity file, wlan0's current address, eth0. With no MAC at all it warns and
writes no avahi file (HA can still add the charger by IP address); running the installer again once Wi-Fi is up
renders it. An offline install renders it on first boot.

- Service `_esphomelib._tcp`, port 6053, instance `ev-zero`.
- TXT records:
  - `friendly_name=EO Mini Pro 2`
  - `version=<ver>`
  - `mac=<12 lowercase hex>`
  - `platform=LINUX`
  - `board=eo-mini-pro-2`
  - `network=wifi`
  - `api_encryption=Noise_NNpsk0_25519_ChaChaPoly_SHA256`

With the `mac=` record present, HA auto-discovers the device and follows IP changes.

---

## 10. Control socket and CLI client

- `AF_UNIX` stream socket in `/run/ev-zero` (directory 0750); the socket is chmod 0660.
- One request per connection:
  - read at most 255 bytes;
  - strip CR/LF;
  - send one reply, then close;
  - 1 s deadlines.
- Commands match exactly and case-sensitively.

| Request | Reply |
|---|---|
| `status` | Report (below) |
| `off` / `on` / `timer` / `smart` | `OK mode=Off` / `OK mode=On` / `OK mode=Timer` / `OK mode=Smart` |
| `reset` | `OK bridge reset` or `ERR bridge reset failed` |
| `t1\|t2 on\|off` | `OK timer updated` |
| `t1\|t2 on HH:MM HH:MM` | Sets the window and enables: `OK timer updated`. A bad time gives `ERR invalid HH:MM`. |
| Other `t1`/`t2` forms | `ERR usage: t1\|t2 on\|off [HH:MM HH:MM]` |
| `delay on\|off` | `OK start delay on` / `OK start delay off` |
| `boost on\|off` | `OK boost on` / `OK boost off`. In Off or On, `boost on` gives `ERR invalid command: Boost needs mode Timer or Smart`. |
| `dispatch clear` | `OK dispatches cleared` |
| `dispatch START/END [START/END …]` | Replaces the list (§8.9.1): `OK dispatches set (N held)`, N being the windows held afterwards. `START` and `END` are RFC 3339 with an offset. An invalid list gives `ERR invalid dispatch list: <reason>` with the reasons of §9.6.2 and logs the same WRN. A request line may be at most 254 bytes, which holds 5 windows in the `…Z` form; a `dispatch` line that fills the 255-byte buffer gives `ERR dispatch request too long (at most 254 bytes: 5 windows)` and changes nothing. |
| Other `boost` forms | `ERR usage: boost on\|off` |
| Other `dispatch` forms, including a pair that does not parse | `ERR usage: dispatch clear \| dispatch START/END [START/END ...]` |
| `confirm START [START …]` | Marks closed half-hour blocks as confirmed (§8.10.6): `OK confirmed (N unconfirmed remaining)`. Rejects requests >= 255 bytes (`ERR confirm request too long (at most 254 bytes)`), > 64 arguments (`ERR too many blocks (at most 64)`), bad timestamps (`ERR bad half-hour ...`), or untrusted clock (`ERR clock is not trusted`). |
| `confirm` (no arguments) | `ERR usage: confirm START [START ...]` |
| `mock plug\|unplug\|charge\|full\|fault\|clear\|offline\|online` | **Only with `--mock`**: drives the simulated board |
| `mock sync\|unsync\|clock=<RFC 3339>\|clock=real` | **Only with `--mock`**: drives the simulated clock (§13.3) |
| Other `mock` forms | `ERR usage: mock plug\|unplug\|charge\|full\|fault\|clear\|offline\|online\|sync\|unsync\|clock=<time>\|clock=real` |
| Anything else | `ERR unknown command (try: status, off, on, timer, reset, t1, t2)` |

There is deliberately no reboot command: only the authenticated ESPHome API can reboot (§8.8).

`status` (example values from the mock):

```
version:            0.1.0
mode:               Timer
desired_charging:   no
applied_charging:   no
clock_synced:       yes
clock_last_sync:    12 s ago
timer_1:            enabled (00:30 - 05:30)
timer_2:            disabled (00:00 - 00:00)
controller:         connected (addr=0000ABCD, len=76)
charger_state:      6 (idle)
pilot_duty:         100.0 % (0x3E8)
hub_duty_limit:     0x000 (~0.0 A)
hw_max_current:     0x215 (~32.0 A, switch=0xF)
voltage:            241.0 V (correction=77.8%)
current:            0.0 A
power:              0.0 W
frequency:          50 Hz
session_energy:     0.000 kWh
energy_total:       0.000 kWh
rs485_errors:       0
firmware_version:   0x53
watchdog:           cur=0x000 time=0xA60
cpu_temp:           23.4 C
wifi_rssi:          -70 dBm
start_delay:        on (none pending)
api_sessions:       1
boost:              off
smart_plan:         -
dispatches:         0
list_received:      -
peak_rate:          not set
off_peak_rate:      not set
rates_set:          -
off_peak_window:    23:30 - 05:30
six_hour_rule:      off
price_band:         -
block:              none
energy_off_peak:    0.000 kWh
energy_peak:        0.000 kWh
energy_untimed:     0.000 kWh
cost_off_peak:      -
cost_peak:          -
session_cost:       -
halfhour_log:       0 entries, 0 waiting
backfill_pending:   0
```

- `clock_synced` reports clock **trust** (§8.1.1), not the raw adjtimex state.
- `clock_last_sync` is the time since the last sync observed on this boot, by `CLOCK_BOOTTIME`. It is shown
  coarsely (`45 s`, `12 min`, `3 h 05 min`, `6 d 23 h`) followed by `ago`, or as `none this boot`. While NTP
  is healthy it reads `0 s ago`.
- The lines after `api_sessions` are Smart mode's (§8.9): `boost` (`on` or `off`), `smart_plan` (`-`
  outside Smart mode; otherwise `waiting for clock`, `timer fallback` or `dispatch list`), the number of
  windows held, when a valid list last arrived, and one `dispatch_N` line per window as `START/END`.
- The last fifteen lines are the charging cost and backfill status (§8.10): the two rates (`not set` until set)
  and when they were last set, the standard off-peak window, the six-hour rule (`off`, or `on` with the time
  counted and the counting day as yyyymmdd), the price band now, the open half-hour block (`none`, or its
  start and energy), the off-peak, peak and untimed energy, the two cost totals and the session cost
  (`-` while unknown), the half-hour log's entries and closed blocks waiting to be written, and
  `backfill_pending` (`0`, or `N (oldest YYYY-MM-DDThh:mm:ssZ)`).

---

## 11. Logging

- Lines go to stderr as `ev-zero[ERR|WRN|INF|DBG]: message`, and from there into the systemd journal.
  EV-Zero writes **no log files of its own**, so logrotate does not apply.
- **Retention follows the OS's own journald configuration by default in `install.sh`.** On Raspberry Pi OS the
  default is a **volatile journal**, kept in RAM and cleared at each reboot
  (`/usr/lib/systemd/journald.conf.d/40-rpi-volatile-storage.conf`). `deploy/install.sh` leaves journald
  untouched unless `--persistent-logs` is passed (`docs/install.md` recommends it); `tools/image-builder`
  enables persistent logs by default (`PERSISTENT_LOGS="yes"`). logrotate is irrelevant, because EV-Zero
  writes no log files.
- **Event-only logging at INF:** state changes, connections and faults. Nothing per tick. Per-tick detail goes
  to DBG.
- The unit sets `LogRateLimitIntervalSec=30s` and `LogRateLimitBurst=200`, as a backstop against log floods.
- Default level is INF; `-v` turns on DBG.
- Message wording follows §6–§9.
- Identical warnings are rate-limited to one per 10 s per call site, with a "(N suppressed)" suffix.
- Log lines are also streamed to Home Assistant over the ESPHome API (§11.1).

### 11.1 Log forwarding to Home Assistant

- **How to enable it in HA:** in the ESPHome integration's options for the device, turn on **"Subscribe to logs
  from the device"**. Lines then appear in HA's log (**Settings → System → Logs**). They travel over the existing
  encrypted connection on port 6053, so no extra firewall rule is needed.
- **Live stream:** each line at or below the session's requested level is sent as SubscribeLogsResponse (29).
  Only authenticated Noise sessions receive logs.
- **Missed-line buffer:**
  - Lines logged while **no** session is subscribed to logs are kept in RAM, up to **256 lines or 64 KiB**; when
    full, the oldest are dropped.
  - When a session next subscribes, the buffer is replayed oldest first, then cleared. Each replayed line is
    prefixed with its original local time, e.g. `[replayed 00:31:05] lost communication with EO board (2
    consecutive errors)`.
  - If lines were dropped, a summary line is sent first: `[replayed] 37 older lines dropped`.
  - Lines delivered live are never queued, so reconnects don't produce duplicates.
- **What it can't cover:** a crash, reboot or power cut loses the buffer. The persistent journal (§12.3
  `--persistent-logs`) is the record that survives those.
- **Never forwarded:** key material, and the protobuf contents of failed or unauthenticated frames. Only their
  size and type are logged.

---

## 12. Deployment

### 12.1 `deploy/ev-zero.service`

```
[Unit]
Description=EV-Zero EO Mini Pro 2 controller (ESPHome native API)
Wants=dev-spidev0.0.device dev-gpiochip0.device
After=dev-spidev0.0.device dev-gpiochip0.device
StartLimitIntervalSec=120
StartLimitBurst=5

[Service]
Type=notify
ExecStart=/usr/local/bin/ev-zero daemon
ExecStopPost=-/usr/local/bin/ev-zero stop-charge
Environment=GOMEMLIMIT=12MiB
LogRateLimitIntervalSec=30s
LogRateLimitBurst=200
User=ev-zero
Group=ev-zero
SupplementaryGroups=spi gpio
StateDirectory=ev-zero
StateDirectoryMode=0700
RuntimeDirectory=ev-zero
RuntimeDirectoryMode=0750
LoadCredential=noise_key:/etc/ev-zero/noise.key
WatchdogSec=30s
Restart=always
RestartSec=2s
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectHostname=yes
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
SystemCallFilter=@system-service adjtimex clock_adjtime clock_adjtime64
SystemCallArchitectures=native
DevicePolicy=closed
DeviceAllow=/dev/spidev0.0 rw
DeviceAllow=/dev/gpiochip0 rw
MemoryMax=32M
UMask=0077

[Install]
WantedBy=multi-user.target
```

- **Boot ordering.** The unit waits for the two devices it opens, not for the network:
  - There is no `network-online.target` and no `avahi-daemon.service` ordering. Charge control must start
    without Wi-Fi, the API listens on all IPv4 addresses whenever they appear, and the MAC is resolved without
    the network (§9.7). Waiting for `network-online.target` only delayed charge control on a boot without Wi-Fi.
  - `dev-spidev0.0.device` and `dev-gpiochip0.device` exist because `99-ev-zero-hw.rules` tags both devices
    `TAG+="systemd"` (§12.2). This closes the boot race where the daemon opened `/dev/spidev0.0` before udev had
    set its group. A live install runs `udevadm trigger` and `udevadm settle --timeout=10` so the tags apply without a reboot.
  - With SPI off (no `/dev/spidev0.0`), the device job times out after systemd's `DefaultDeviceTimeoutSec` (90 s
    stock, 5 min on EV-Zero images); the unit then
    starts anyway (`Wants=`, not `Requires=`) and fails to open the device, which the journal shows. Enable SPI
    (`install.sh` does) and reboot.
- `ProtectClock` is deliberately left out, because the read-only `adjtimex()` call needs it off. The empty
  capability set still prevents any change to the clock.
- Clock trust (§8.1.1) needs no unit change:
  - `/proc/sys/kernel/random/boot_id` stays readable under `ProtectKernelTunables`, which makes `/proc/sys`
    read-only, not hidden.
  - **`ProcSubset=pid` must not be added**, because it hides `/proc/sys`.
  - `clock_gettime` (`CLOCK_BOOTTIME`) is in `@default`, which `@system-service` includes.
- The `-` prefix on ExecStopPost keeps a failed stop-charge from marking the unit as failed.
- The start limit stops a crash loop: at most 5 starts in 2 min.
- **The Go runtime must stay within `SystemCallFilter`.** To check, run under the unit with the SIGSYS logging
  drop-in `SystemCallLog=~@system-service` and confirm that nothing is logged (commissioning test 3).

### 12.2 Other deploy files

- `sysusers-ev-zero.conf`: user `ev-zero` with no home and nologin, member of `spi` and `gpio`.
- `99-ev-zero-hw.rules`: gpiochip devices in group gpio, mode 0660; spidev0.0 in group spi, mode 0660; both with
  `TAG+="systemd"`, so `ev-zero.service` can order itself after them (§12.1).
- `avahi-ev-zero.service.in`: the template for §9.8.
- `ev-zero-reboot.path` and `ev-zero-reboot.service`: the reboot helper (§8.8). The path unit is
  `WantedBy=multi-user.target`. The service runs as ev-zero with `NoNewPrivileges`, an empty capability set,
  `PrivateNetwork` and `ProtectSystem=strict` (write access to `/run/ev-zero` only), and has
  `StartLimitBurst=3` in 60 s.
- `ev-zero-timesyncd-dispatcher.sh`: installed as `/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd`,
  nudges `systemd-timesyncd` on interface `up` / `dhcp4-change` while the clock is unsynced (§12.3 step 4,
  §8.1.1).
- `ev-zero-wifi-watchdog.sh`, `ev-zero-wifi-watchdog.service` and `ev-zero-wifi-watchdog.timer`: the
  local-gateway Wi-Fi watchdog and its reboot policy (§12.5).

### 12.3 Installation on a clean image (`deploy/install.sh`)

The public installer assumes a **freshly flashed Raspberry Pi OS Lite (32-bit)** card in the charger's Pi
Zero W. It makes no assumptions about earlier software on the card, and migrating from another charger
controller is out of scope. The pre-flight checks refuse to install while another program holds the SPI device.

**Prerequisites:** `docs/install.md` §1 is a step-by-step guide to preparing the card in Raspberry Pi Imager. It
covers:
- device *Raspberry Pi Zero* and OS *Raspberry Pi OS Lite (32-bit)*;
- hostname;
- a user with **SSH public-key authentication only**;
- 2.4 GHz Wi-Fi and the **Wireless LAN country**;
- the **time zone**, which the timers use;
- optional offline install;
- the alternative: a ready-to-flash image from `tools/image-builder/` (Linux or WSL2), which runs the
  `--sd-root` install with the Wi-Fi, user and SSH settings already set. It accepts Bookworm and Trixie bases
  (`VERSION_CODENAME` checked; `ALLOW_UNSUPPORTED_BASE="yes"` overrides), can pin the base with
  `BASE_IMAGE_SHA256`, turns off Trixie's cloud-init, `systemd-firstboot` and `systemd-networkd`, writes
  key-only SSH as `sshd_config.d/00-ev-zero-ssh.conf`, and checks the result with `verify-image.sh` (§13.6);
- fitting the card (qualified electrician only);
- first boot, `apt full-upgrade`, deploy and HA pairing;
- troubleshooting.

**Modes:**
- `--live`: run on the Pi, via `make deploy HOST=user@charger`, which starts it through `deploy/install-detached.sh`
  as the transient unit `ev-zero-install`: it runs to the end even if Wi-Fi or SSH drops, logs to the root-only
  `/root/ev-zero-install.log` (it can contain the new key), and schedules a reboot 30 s after success if SPI was
  just enabled.
- `--sd-root DIR --sd-boot DIR`: an offline install onto a mounted SD card. The steps that need the running
  system (sysusers, udev reload, enable) run as a one-shot unit on first boot. `--bin FILE` names the binary
  explicitly, and `--quiet-key` keeps a new key off stdout (the image builder uses both).
- `--rollback`: swap back to the previous binary (`/usr/local/bin/ev-zero.prev`, kept by every install that
  replaces a binary), then restart the service.
- `--uninstall`: stop and disable the reboot path unit and the Wi-Fi watchdog timer first, then the service,
  and remove EV-Zero's files: both reboot units and any leftover request file, the watchdog units, drop-in and
  `/var/lib/ev-zero-wifi-watchdog`, the NetworkManager timesyncd dispatcher hook (and `/run/ev-zero-timesyncd-kick`
  on `--live`), the saved options, and the NetworkManager and brcmfmac drop-ins. Lines it
  added to `config.txt` (including `enable_uart=0`), the `hciuart.service.d/10-ev-zero.conf` drop-in, and
  `cmdline.txt` stay as they are, and the summary lists them (including any serial `console=` tokens EV-Zero
  previously removed from `cmdline.txt`, with instructions to add them back at the start of the single line if
  re-enabling the serial console): removing `enable_uart=0` while `disable-bt` remains would put the UART back on
  GPIO14/15. The key, the state file, the identity file and the half-hour log are kept unless `--purge` is also given.

**Pre-flight checks.** The installer refuses to continue, with a clear message, if:
- the machine is not `armv6l`/`armv7l` running systemd;
- `avahi-daemon` is missing (it is present on Raspberry Pi OS Lite by default);
- `/dev/spidev0.0` is already open by another process (checked with `fuser`).

**Steps:**
1. Install the binary, the unit, the reboot helper units (§8.8), sysusers, udev rules and the avahi service
   generated from the MAC (§9.8; skipped with a warning when no MAC is known yet). Create `/etc/ev-zero` with mode 0700. Copy the installer to `/usr/local/share/ev-zero/install.sh`, so
   `--uninstall` is available on the device.
2. Ensure `dtparam=spi=on` in `/boot/firmware/config.txt`. If this changed, print that **a reboot is required**
   and enable the service without starting it.
3. **Key:** keep an existing `/etc/ev-zero/noise.key`; otherwise run `ev-zero keygen`. `--rotate-key` forces a
   new key. The key is printed only when newly generated, for pairing in HA.
4. **Wi-Fi defaults.** Write the NetworkManager drop-in `/etc/NetworkManager/conf.d/99-ev-zero-wifi.conf`:
   `[main] autoconnect-retries-default=0`, so NetworkManager never gives up reconnecting, and (unless
   `--keep-wifi-powersave`) `[connection-ev-zero-wifi]` with `match-device=type:wifi` and `wifi.powersave=2`.
   The Pi Zero W's Wi-Fi drops connections with power saving on. On `--live`, reload NetworkManager's
   configuration and run `iw dev wlan0 set power_save off`, neither of which drops the connection.
   - **Roaming off** (opt out with `--keep-wifi-roaming`): `/etc/modprobe.d/zz-ev-zero-brcmfmac.conf` with
     `options brcmfmac roamoff=1` (named `zz-` so `kmod` reads it after `/usr/lib/modprobe.d/rpi-brcmfmac.conf`,
     and removing any legacy `99-ev-zero-brcmfmac.conf`), from the next boot. With `--keep-wifi-roaming`, if
     `/usr/lib/modprobe.d/rpi-brcmfmac.conf` sets `roamoff=1` it writes `options brcmfmac roamoff=0` there instead.
   - **rfkill unblock override:** when any modprobe.d config sets `options rfkill ... default_state=0` and
     `cmdline.txt` carries `cfg80211.ieee80211_regdom=<CC>`, write `/etc/modprobe.d/zz-ev-zero-rfkill.conf`
     (`options rfkill default_state=1`), sorting after `/etc/modprobe.d/rfkill_default.conf`.
   - **NTP sync on Wi-Fi up** (unconditional, applies on upgrades and regardless of `--ntp`): install
     `/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd` (0755) from `deploy/ev-zero-timesyncd-dispatcher.sh`.
     On non-loopback interface `up` or `dhcp4-change`, when `systemd-timesyncd.service` is active, the system is
     not stopping, and `timedatectl show -p NTPSynchronized --value` is not `yes`, it runs
     `systemctl --no-block try-restart systemd-timesyncd.service` with a 60 s monotonic-uptime cooldown stored in
     `/run/ev-zero-timesyncd-kick` (outside `/run/ev-zero`) and always exits 0 (§8.1.1). When NetworkManager is
     installed in the target root and `NetworkManager-dispatcher.service` is not enabled (the
     `dbus-org.freedesktop.nm-dispatcher.service` alias on `--sd-root`), the installer prints a warning without
     enabling services unasked; `tools/image-builder` enables and presets `NetworkManager-dispatcher.service`.
   - **Bluetooth off** (opt out with `--keep-bt`): append `[all]` and `dtoverlay=disable-bt`, under an EV-Zero
     comment, to `config.txt`, from the next boot. `--keep-bt` removes exactly that block again; a line
     someone else wrote is left alone, with a warning.
   - **UART off GPIO14/15** (§6.1, R16). Whenever any active line disables Bluetooth and nobody else set
     `enable_uart`, append the block `# Added by EV-Zero: keep the PL011 UART off GPIO14/15 (disable-bt would
     turn it on)`, `[all]`, `enable_uart=0`. A user's own `enable_uart=1` is kept, with a warning. Also write
     `/etc/systemd/system/hciuart.service.d/10-ev-zero.conf` (`[Unit]`, `ConditionPathExists=!/`), so
     `hciuart.service`, which would wait for the Bluetooth UART and fail, is skipped and `systemctl --failed`
     stays empty; `--live` also runs `systemctl reset-failed hciuart.service`. As a belts-and-braces guard,
     whenever Bluetooth is disabled and the user's last active `enable_uart=` is unset or `0`, also strip serial
     `console=` tokens (`console=(serial|ttyAMA|ttyS)[0-9]+(,.*)?`) from a single-line `cmdline.txt` (saving
     them first in `/usr/local/share/ev-zero/cmdline-serial-console` mode 0644, leaving `console=tty1` and all
     other tokens in order; multi-line `cmdline.txt` is left unchanged with a warning). When Bluetooth or a user
     `enable_uart=1` is re-enabled, the UART block and `hciuart` drop-in are removed (if no other line still
     disables Bluetooth) and any saved serial `console=` tokens are prepended back ahead of `console=tty1`
     (unless a serial console is already present), removing `cmdline-serial-console`.
   - **Wi-Fi watchdog** (opt out with `--no-wifi-watchdog`): install the script and units, enable the timer,
     and write `ev-zero-wifi-watchdog.service.d/10-ev-zero.conf` with `WATCHDOG_ALLOW_REBOOT`
     (`--wifi-watchdog-reboot`, the default, or `--no-wifi-watchdog-reboot`) and, when given,
     `WATCHDOG_TARGET` (`--wifi-watchdog-target ADDR`; `auto` returns to the default gateway). An older
     `10-target.conf` is migrated and removed. The policy is in §12.5.
   - **The target is IPv4 only.** `--wifi-watchdog-target` accepts a unicast dotted-quad IPv4 address
     (`valid_ipv4`, the same block in `install.sh`, the watchdog and `build-image.sh`); a hostname or anything
     else is refused. On upgrade, a hostname saved by an older version is dropped with a warning and the watchdog
     falls back to the default gateway, so `make deploy` keeps working; set an address with
     `--wifi-watchdog-target`. The image builder applies the same rule to `WIFI_WATCHDOG_TARGET`.
   - **Kept across runs.** These choices are saved in `/usr/local/share/ev-zero/options` (`KEEP_WIFI_POWERSAVE`,
     `KEEP_WIFI_ROAMING`, `KEEP_BT`, `NO_WIFI_WATCHDOG`, `WIFI_WATCHDOG_TARGET`, `WIFI_WATCHDOG_REBOOT`) and
     reapplied by a later run without the flags, such as `make deploy`. Opposite flags change them:
     `--wifi-powersave-off`, `--no-wifi-roaming`, `--disable-bt`, `--wifi-watchdog`. Unknown keys and invalid
     values are ignored, and a missing `WIFI_WATCHDOG_REBOOT` means `yes`. The summary prints the saved choices.
5. **Optional `--hw-watchdog` / `--no-hw-watchdog`** (opt-in in `install.sh`, on by default in `tools/image-builder`): write
   `/etc/systemd/system.conf.d/99-ev-zero-watchdog.conf` with `RuntimeWatchdogSec=1m` and
   `RebootWatchdogSec=2m`. Because `bcm2835_wdt` uses the watchdog core's 15 s hardware heartbeat
   (`max_hw_heartbeat_ms`), a kernel hang still resets within ~16 s while giving PID 1 60–75 s on slow
   single-core boots (and 2 min for shutdown), matching stock Raspberry Pi OS Trixie instead of leaving the last
   duty in force until the MCU watchdog acts (R1). On kernels/DTBs where `dtparam=watchdog=on` does not mean
   the firmware `early-watchdog` boot timer (such as Bookworm), it also ensures `dtparam=watchdog=on` in
   `config.txt` (`pi0w_active_config`, section-aware); on Trixie (`early-watchdog` in `bcm2708-rpi-zero-w.dtb`)
   it does not add `dtparam=watchdog=on` and removes EV-Zero's block if upgrading. A plain upgrade rewrites an
   existing short (14 s / 15 s) drop-in to `1m` / `2m`. Passing `--no-hw-watchdog` writes
   `RuntimeWatchdogSec=0` / `RebootWatchdogSec=0` (and keeps it across plain upgrades). It is opt-in in
   `install.sh` because `install.sh` may run on an existing Pi and avoids changing system-wide behaviour
   unasked (`docs/install.md` recommends it); `tools/image-builder` passes `--hw-watchdog` by default
   (`ENABLE_HW_WATCHDOG="yes"`) or `--no-hw-watchdog` when disabled. `--uninstall` removes
   `99-ev-zero-watchdog.conf`; to turn it off explicitly run with `--no-hw-watchdog` (removing
   `99-ev-zero-watchdog.conf` and running `sudo systemctl daemon-reexec` returns to the OS default: `1m` on
   Raspberry Pi OS Trixie, disarmed on Bookworm). `dtparam=watchdog=on` (when present on Bookworm) may stay:
   the hardware watchdog is armed only while something opens it.
6. **Optional `--ntp SERVER`:** write `/etc/systemd/timesyncd.conf.d/99-ev-zero.conf` with `NTP=SERVER`, for
   chargers firewalled from the internet (see `docs/install.md` §4). Timer mode follows its windows, and Smart mode its
   dispatch list, only with a trusted clock, which needs an NTP sync on each boot (§8.1.1).
7. **Optional `--persistent-logs`:** write `/etc/systemd/journald.conf.d/90-ev-zero-logs.conf` with
   `Storage=persistent`, `SystemMaxUse=32M` and `SystemMaxFileSize=4M`, then restart journald.
   - Logs then survive reboots and power cuts, capped at 32 MB, with the oldest deleted automatically.
   - At EV-Zero's event-only rate (a few KB a day), SD-card wear is negligible.
   - Opt-in in `install.sh`, because `install.sh` avoids changing system-wide settings unasked (`docs/install.md` recommends it); `tools/image-builder` enables it by default (`PERSISTENT_LOGS="yes"`) for dedicated charger images.
   - `--uninstall` removes the file.
8. `--live` only:
   - `systemd-sysusers`, then reload udev and run `udevadm trigger` and `udevadm settle --timeout=10` on the spidev and gpio devices;
   - reload NetworkManager's configuration if the drop-in changed, and turn wlan0 power saving off now;
   - restart avahi;
   - enable and restart `ev-zero-reboot.path` on every run, so an upgrade gets it too, and likewise
     `ev-zero-wifi-watchdog.timer` unless it is turned off;
   - `systemctl enable --now ev-zero`, unless a reboot is pending;
   - print `sudo -u ev-zero ev-zero status`.

Apart from the opt-in flags and the Wi-Fi, UART/serial-console and NTP dispatcher defaults in step 4 (which also
apply when an existing install is upgraded, unless opted out), the installer does not touch journald, does not
run apt, and changes nothing else.
It is idempotent and runs with `set -euo pipefail`.

### 12.4 Adding EV-Zero to Home Assistant

1. HA discovers **EO Mini Pro 2** (ESPHome) through mDNS. Accept it and paste the printed key (for a card from
   the image builder, the key saved as `out/<image>.noise.key`). If it is not discovered, add it manually under
   ESPHome with the charger's IP address and port 6053.
2. Use the entities in dashboards, automations and the Energy dashboard, e.g. `sensor.eo_mini_pro_2_total_energy`.
   Smart mode's set-up, with its automations, is in `docs/smart-mode.md`; the entities it adds are disabled by default (§9.6, Dis column).
   Charging cost is described for the user in `docs/charging-cost.md`; its entities are disabled by default too.

### 12.5 Wi-Fi watchdog and reboot policy

`deploy/ev-zero-wifi-watchdog.sh` is run as root by `ev-zero-wifi-watchdog.timer` (`OnBootSec=3min`,
`OnUnitInactiveSec=2min`: the next check starts 2 min after the previous run *ends*, so a long recovery never
causes back-to-back runs), as the oneshot `ev-zero-wifi-watchdog.service`:
- `After=NetworkManager.service dbus.service`, not `network-online.target`: it must also run while the network
  is down;
- `TimeoutStartSec=180s`, `TimeoutStopSec=45s`, `SuccessExitStatus=143`;
- `ProtectSystem=strict`, `ProtectKernelModules=yes`, RuntimeDirectory and StateDirectory
  `ev-zero-wifi-watchdog`. **`ProtectKernelTunables=yes` must not be added**: it makes `/sys` read-only, and
  level 2.5 writes to `/sys/bus/sdio/drivers/brcmfmac/{unbind,bind}`.

It is the only component that alters network state (the NetworkManager dispatcher hook in §12.3 step 4 only
nudges `systemd-timesyncd` when an interface comes up). The daemon stays unprivileged and only supplies state through
`ev-zero status` (§10). Settings come from the drop-in `ev-zero-wifi-watchdog.service.d/10-ev-zero.conf`, written
by the installer (§12.3 step 4): `WATCHDOG_ALLOW_REBOOT=yes|no` (always written) and `WATCHDOG_TARGET=<ipv4>`
(only when set). A target that is not a usable IPv4 address (`valid_ipv4`) is logged once per boot and ignored.
The watchdog never contacts the internet.

**Check.** The target is `WATCHDOG_TARGET`, else the IPv4 default gateway on wlan0, else any default gateway.
A check **passes** if any of these holds:
- the target answers one of 3 pings (`-W 2`);
- `api_sessions` ≥ 1: Home Assistant is connected;
- the neighbour (ARP) entry of the target's **next hop** on wlan0 (`ip -4 route get`: the target itself, or the
  gateway for a target on another subnet or VLAN) is `REACHABLE` after the pings, allowing up to 3 s for an
  entry in `DELAY`/`PROBE`/`INCOMPLETE` to settle: the host is there but drops ICMP echo.

A pass removes the failure counter and the stuck-radio attempt counter. No default gateway counts as a
failure. On a failed check the radio is first turned on if NetworkManager reports it disabled (that run does
nothing else for up to 2 consecutive attempts, after which escalation continues); an rfkill soft block is
logged and left alone. During level 2.5, if no `wlan` switch was soft-blocked before unbinding brcmfmac, any
`wlan` switch that returns with `soft=1` after rebind is unblocked by writing `0` directly to sysfs (`soft`).

**Escalation** on consecutive failures (the counter is in `/run`, so it restarts at 0 on each boot; with the
defaults one check every 2 min plus the run time):
- 3, 12, 21, …: **level 1.** Wi-Fi power saving off, then `nmcli device disconnect`, `autoconnect yes` and
  `nmcli --wait 30 connection up uuid <UUID> ifname wlan0`, where `<UUID>` is the most recently used
  autoconnect `802-11-wireless` profile (`nmcli -t -f UUID,TYPE,AUTOCONNECT,TIMESTAMP connection show`).
  `nmcli device connect` is used only when there is no such profile: it picks only a profile whose network is
  in the current scan results, and with none it tries to create a profile and fails at once ("A 'wireless'
  setting is required if no AP path was given"), which made level 1 a no-op when the network had dropped out
  of the scan. A non-zero exit is logged ("level 1: nmcli … failed (rc=N)").
- 6, 15, 24, …: **level 2.** `nmcli radio wifi off`, 5 s, `on`, then wait up to 30 s for wlan0 to be
  `connected`. If it isn't, and `iw` does not report it associated with an access point either, the chip is
  probably wedged (on a charger on 2 December 2026 a scan failed after a beacon loss, the network stayed "not
  found" through levels 1 and 2 and a NetworkManager restart, and only the driver reset brought it back), so
  **level 2.5 runs at once** in the same run when it is available (enabled, a brcmfmac SDIO chip, fewer than
  `WATCHDOG_DRIVER_RESET_MAX` resets this outage, at least 30 s of run budget left), logging "level 2: wlan0
  did not reconnect within Ns and is not associated with an access point; resetting the Wi-Fi driver now".
  Otherwise, `systemctl --no-block restart NetworkManager.service`. Level 2.5 reached this way never falls back
  to level 2.
- 9, 18, 27, …: **level 2.5, Wi-Fi driver reset.** Unbind the brcmfmac SDIO functions of the Wi-Fi chip, highest
  first (`mmcN:xxxx:2`, then `:1`), wait 2 s, bind them again lowest first, wait up to 20 s for wlan0, turn
  power saving off, set `autoconnect yes` and reconnect. It **always runs when due**: even while `iw` reports
  wlan0 associated (a wedged chip can stay associated while frames stop flowing), while a reboot is inhibited
  (charging, mode On, Boost, trusted Timer or Smart), and with `WATCHDOG_ALLOW_REBOOT=no`. At most
  `WATCHDOG_DRIVER_RESET_MAX=3` resets per outage. Each function is validated before it is touched:
  `device/subsystem` must be `bus/sdio`, `device/driver` must be `drivers/brcmfmac`, and the name must match
  `^mmc[0-9]+:[0-9a-f]{4}:[0-9]$`, so the MMC host controller is never unbound. Without a brcmfmac SDIO chip (a
  USB adapter), with `WATCHDOG_DRIVER_RESET=no`, or past the maximum, level 2 runs instead.
- ≥ 12 (`WATCHDOG_REBOOT_THRESHOLD`, default 4 × `WATCHDOG_BOUNCE_THRESHOLD`; a value ≤ 3 × the bounce threshold
  logs a warning, because it would reboot before the driver reset): **level 3**, a reboot (`systemctl reboot`),
  first considered at about 28–29 min of outage, if and only if **all** of these hold:
  1. `WATCHDOG_ALLOW_REBOOT=yes`;
  2. uptime ≥ 600 s (a floor for tuned or manual runs);
  3. there is no reboot latch (below);
  4. wlan0 is **neither** NetworkManager-`connected` with an IPv4 address (`link_up`) **nor associated** with an
     access point (`wifi_associated`: `iw dev wlan0 link` shows `Connected to <bssid>` and `signal: <n> dBm`,
     sampled up to 4 times, 2 s apart). If either holds, the radio works and the fault is upstream (router or
     ISP), so a reboot cannot fix it. This guard only gates the reboot; it never skips level 2.5;
  5. `ev-zero status` reports none of: `applied_charging: yes`; `mode: On`; `boost: on`; `mode: Timer` or
     `mode: Smart` with `clock_synced: yes` and `charger_state` 9–16 or 18 (vehicle connected). `charger_state: -` means the board
     is not connected and the vehicle is unknown, so it gives no vehicle inhibitor. If `ev-zero status` times
     out (5 s), or succeeds but `mode` can't be parsed, the reboot is inhibited. If it fails while
     `ev-zero.service` is `active`, `activating`, `deactivating`, `reloading` or `refreshing` (a restart window),
     it is retried once after 3 s (more than `RestartSec=2s`), and the reboot is inhibited if it fails again.
     If it fails with the unit down, nothing is inhibited.

  Otherwise the reason is logged ("no reboot: …") and levels 1, 2 and 2.5 continue on their schedule.

The status lines are matched with anchored patterns (`^mode:[[:space:]]+(Off|On|Timer|Smart)$`,
`^applied_charging:[[:space:]]+(yes|no)$`, `^clock_synced:[[:space:]]+(yes|no)$`,
`^api_sessions:[[:space:]]+([0-9]{1,6})$`, `^charger_state:[[:space:]]+([0-9]{1,3})[[:space:]]`,
`^boost:[[:space:]]+(on|off)$`), and
`internal/ctrl/status_test.go` pins them against the real status output. A status without a `boost` line
reads as off.

**The radio and the driver are never left off.**
- Every run takes `/run/ev-zero-wifi-watchdog/lock` (`flock -n`); a second run exits at once.
- Before level 2 turns the radio off it writes the marker `radio-off`, and before level 2.5 unbinds it writes
  `rebind-pending`, both atomically; each is removed once the radio is on or the functions are bound again.
- An exit trap (starting with `set +e`, and clearing itself) restores whatever a marker says on any exit,
  including SIGTERM, SIGHUP and SIGINT, and then exits 143, 129 or 130. Its steps are bounded well inside
  `TimeoutStopSec=45s`.
- At the start of every run, `restore_pending` repairs what an interrupted earlier run left behind.
- A **power cut** while the radio was off leaves no marker (they are in `/run`), and NetworkManager may come back
  with Wi-Fi disabled. The first failed check, about 3 min after boot, finds the radio off and turns it on.

**Bounded runs.** Every external call has a timeout: `nmcli` 10 s (`WATCHDOG_NMCLI_TIMEOUT_SEC`; 40 s for
`--wait 30 connection up` or `device connect`), `iw` 3 s, `systemctl` and `wpa_cli` 5–10 s, `ev-zero status` 5 s, the reboot
call 30 s. Once `nmcli` has timed out in a run (`nm_hung`), no
further optional `nmcli` call is made; NetworkManager is restarted with `systemctl --no-block restart` instead.
Optional steps stop when the run has used `WATCHDOG_RUN_BUDGET_SEC` (100 s, measured on the monotonic clock);
the restores above ignore the budget. `WATCHDOG_DRY_RUN=yes` logs what would be done without touching the
network, sysfs or the latch.

**Reboot latch.** Before rebooting, the watchdog writes `/var/lib/ev-zero-wifi-watchdog/rebooted` (`time=`,
`failures=`) and syncs it. While it exists, no watchdog reboot happens. It is removed only after 15 consecutive
passing checks (`WATCHDOG_LATCH_CLEAR_PASSES`, about 30 min), counted in `/run`, so a flapping network cannot
cause a reboot per flap. The first run after a boot with the latch present logs that the watchdog rebooted
during the current outage. `--no-wifi-watchdog` and `--uninstall` remove the directory.

**Why not reboot more readily.** A reboot stops the charge (§8.7), turns a persisted mode On into Off (§8.6),
and discards clock trust (§8.1.1). During an outage NTP is usually unreachable too, so the rebooted Pi stays
untrusted and Timer and Smart mode fail open after 5 min, while a Pi left running stays trusted for up to 7 days. The
driver reset recovers the known brcmfmac wedge without any of that, so it comes first. There is deliberately no
clock- or NTP-triggered reboot.

**All reboot and restart paths:**

| Path | Trigger | Effect on charging |
|---|---|---|
| Wi-Fi watchdog | Level 3 above | stop-charge on shutdown; On → Off; trust lost |
| Wi-Fi driver reset (level 2.5) | Checks 9, 18, 27 of an outage, and checks 6, 15, 24 when level 2 leaves wlan0 neither connected nor associated; at most 3 per outage | None; Wi-Fi and HA sessions drop for up to about 30 s |
| HA Restart button (§8.8) | Button press; refused under 5 min of uptime; withdrawn after 60 s | Duty 0 first; then as above |
| Hardware watchdog (`--hw-watchdog`; opt-in in `install.sh`, on by default in `tools/image-builder`) | Kernel hang not serviced for ~16 s (`max_hw_heartbeat_ms`), PID 1 hang for 60–75 s (`RuntimeWatchdogSec=1m`), or shutdown hang for 2 min (`RebootWatchdogSec=2m`) | Hard reset, no stop-charge (the MCU watchdog covers it, R1); On → Off; trust lost |
| `install-detached.sh` | 30 s after an install that just enabled SPI | Daemon not yet running; none |
| `ev-zero.service` `Restart=always`, `WatchdogSec=30s` | Daemon crash or hang (not a reboot); 5 starts in 120 s stops it | stop-charge; On → Off; trust kept (same boot); new start delay inside a window |
| Raspberry Pi OS first boot | Root filesystem resize | None (before multi-user) |
| NetworkManager restart or Wi-Fi bounce | Levels 1 and 2 | None; HA sessions drop and reconnect |
| NetworkManager dispatcher hook (`90-ev-zero-timesyncd`) | Non-loopback interface `up` or `dhcp4-change` while clock unsynced (60 s cooldown) | None; nudges `systemd-timesyncd` only |

**First-boot timeout and SSH keygen ordering (images only).** On a single-core Pi Zero W, first-boot rootfs
growth, swap setup and stock `regenerate_ssh_host_keys.service` can hold `systemd-udevd` past systemd's stock
90 s `DefaultDeviceTimeoutSec`, causing `boot-firmware.mount` to fail into `emergency.target`. Images built by
`tools/image-builder/` write `/etc/systemd/system.conf.d/90-ev-zero-device-timeout.conf`
(`DefaultDeviceTimeoutSec=5min`, separate from `99-ev-zero-watchdog.conf`) and, when
`regenerate_ssh_host_keys.service` is present,
`/etc/systemd/system/regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf` (`After=sysinit.target`,
`Nice=19`).

The same slow first boot made `systemd-machine-id-commit.service` and `systemd-sysusers.service` hit their stock
90 s start timeout on a real charger. systemd killed the machine-id commit, leaving the new ID on a tmpfs over
`/etc/machine-id` with `uninitialized` still on the card, so the next boot would be a first boot again with a new
machine-id (and a new journal directory). Images therefore also write
`/etc/systemd/system/<unit>.d/50-ev-zero-first-boot-timeout.conf` (`[Service]` `TimeoutStartSec=5min`) for both
units when they are installed. `make device-check` FAILs while `/etc/machine-id` is still a mount; on an
existing charger, `sudo systemctl start systemd-machine-id-commit.service` saves it.

---

## 13. Verification

### 13.1 Unit tests (`go test -race`; also `make test-arm` under qemu arm1176)

Tests read their vectors directly from `docs/reference/test-vectors/`.

| Package | Must cover |
|---|---|
| eoproto | Checksums. Every frame in `mcu-frames.json`, including the discover reply. Lowercase-hex rejection, garbage resync, records of length below 66, 66 and 76, non-hex fields, unknown states, amps↔duty for 0..40 A. |
| controller | Timer truth tables: normal, crossing midnight, start == end, disabled. Clock trust (§8.1.1): window boundary (7 d − 1 ns / 7 d), boot grace boundary, boot_id mismatch and future record ignored, restart within the window keeps trust, no boottime (raw adjtimex, never fail-open, one WRN), no boot_id, untrusted Timer charges after the grace without a delay, losing trust cancels a pending delay, trust regained outside a window stops after the hold-off and inside one keeps charging, Off never charges, On unchanged, persistence throttling, one log line per transition. Timer hold-off and start-up hold-off. Immediate overrides. On→Off at load. target_duty selection. Echo check and cap. 2-tick loss and 5-failure reset cadence. Energy integration and the dt cap. Session reset edge. Shutdown duty 0. Background saves: a stuck write delays no command, only the newest pending state is written, a failed write is retried at shutdown. Randomised start delay with an injected RNG: applies only to trusted timer starts; not to On or fail-open starts; not to stops; cancelled by window end or mode change; switch off mid-delay starts on the next tick; bounds 0–600 s. Smart mode (§8.9): window truth table, fallback equal to Timer tick for tick, no delay on dispatch starts, hold-off, untrusted clock, one-shot windows, list saved only on change, list ignored outside Smart. Boost: each end condition, refusal in Off and On, not saved. Charging cost (§8.10): split at the half-hour, 46 and 50 block days, the band table, the dispatch mark, the six-hour rule (with uneven ticks), the same result in every mode, no rates, untimed energy, clock steps, a block start in the future, the sum of §8.10.2 on every tick, Session Cost, and the six-hour rule leaving the duty unchanged tick for tick. Half-hour log: one append per block, none when idle; state first, then the log; a failed append causes no save; an entry missed by a power cut is written once after the restart; the sweep, which does not delay a reboot's state write beyond one rewrite and is not run at shutdown; a block start in the future clears the waiting list and the log from the same half-hour. |
| state | Round-trip. Loading `state-file-example.txt`. Invalid fields, truncation, CRLF. Clock record: absent, valid, partial, invalid, floored to seconds, not written without a valid record. Tariff keys. Cost keys: round trip, rounding when read, invalid and partial groups. |
| state (half-hour log, §8.10.4) | Line format round trip (including confirmed column) and every invalid form; scan and read of missing, torn, long and out-of-order lines up to 8 MiB; append creating the file, after a torn line, at the size limit; `ConfirmBlockLog` monotonic/idempotent updates and streaming of oversized lines; retention at 3-month confirmed and 6-month hard bounds with kept lines unchanged and no write when nothing is due; future-dated and repeated lines removed. |
| state (identity, §8.6.1) | Format and parse round-trip; CRLF, blank lines and unknown keys ignored; another `version` read with a warning; invalid, multicast and all-zero `wlan_mac` dropped with a warning; atomic 0600 save; a missing file is silent. |
| sysinfo (MAC) | wlan0's permanent address from `ETHTOOL_GPERMADDR`, else sysfs with `addr_assign_type` 0; a current, randomised address is not reported as permanent; missing interfaces. |
| cmd/ev-zero (MAC, §9.7) | Resolution order permanent → saved → current → eth0 → none; only a permanent address is saved; a changed permanent address logs the WRN and is saved; with no MAC, port 6053 accepts and closes connections until one is found, then serves; the address in use never changes mid-run; `--mock` leaves the identity file alone. |
| esphome/noise | Deterministic vector byte for byte (injected RNG). Interop with a flynn/noise initiator. Reject bytes. |
| esphome/server | Each message type. Unknown-field tolerance. Oversize frames. Session and handshake limits. Backoff. Keepalive ping and close, using a fake clock. Log forwarding: level filtering, missed-line buffer (fills only while no subscriber is connected; replay order; timestamp prefix; drop summary; no duplicates across reconnects; byte and line caps). |
| esphome/entities | 54 entities, unique keys, object_id equals snake_case(name), attributes match §9.6. Restart decodes to Reboot. Every Status line of §9.6.1. The Dis column. Both actions (`set_dispatches` and `confirm_blocks`): listing, decoding, every invalid form of §9.6.2. Cost entities: units, classes, missing until both rates are set. Backfill entities: `0x2027`, `0x2028`, `FormatBackfillPayload`. |
| esphome/server (reboot) | A Restart press from a Noise client reaches the controller as Reboot naming the client IP, and pushes nothing |
| controller (reboot, §8.8) | With an injected Rebooter, never a real one: strict order (duty-0 tick sent and logged, then save, then request); repeat presses ignored while pending; request error lifts the hold; 60 s timeout withdraws the request and lifts the hold; never after shutdown has begun; uptime guard; no Rebooter; board offline. The hold forces 0 at once and keeps a pending start delay. |
| reboot | Request creates a 0600 file, accepts an existing one, does not follow a symlink; Cancel tolerates a missing file |
| ctrl | Every request and reply in `ctrl-socket-transcript.txt`. CLI exit codes. `reboot` is an unknown command. Smart, Boost, dispatch and `confirm` requests; `status` prints the list, cost lines and `backfill_pending`. |

### 13.2 Fuzzing (`make fuzz`, run in CI for a short time)

Fuzz targets:
- `FuzzReply`: eoproto reply validation and record parsing;
- `FuzzFrame`: ESPHome frame and Noise layer, before and after the handshake;
- `FuzzMessage`: dispatch of decrypted protobuf;
- `FuzzDecodeAction`: `set_dispatches` and `confirm_blocks` arguments (§9.6.2);
- `FuzzStateFile`;
- `FuzzIdentityFile`: the identity file parser (§8.6.1);
- `FuzzBlockLogLine`: the half-hour log line parser (§8.10.4);
- `FuzzCtrlLine`.

None of them may panic, and none may allocate without bound.

### 13.3 Mock integration

The tests start the daemon in-process with the mock backend on `127.0.0.1:0`. A Go test client (a flynn/noise
initiator) runs:
- handshake, Hello, DeviceInfo, ListEntities (all 54 entities and both actions checked), subscribe;
- every command, asserting the state pushes and the persisted state;
- the plaintext probe, a wrong key, an oversize frame, a 4th session;
- log streaming: subscribe, receive live lines; disconnect, trigger events, reconnect, receive them replayed once;
- the timeouts: 10 s handshake; 60 s ping then 150 s close; staying open when the client answers;
- the mock scenarios:
  - plug, then charge, with energy accruing;
  - fault, giving an immediate 0;
  - offline, giving loss after 2 ticks and a reset after 5;
  - SIGTERM while charging, giving a final duty-0 poll;
- the mock clock: `mock sync` and `mock unsync` set what the simulated adjtimex reports; `mock
  clock=<RFC 3339>` moves the wall clock (intervals are unaffected) and `mock clock=real` moves it back;
  `daemon --mock --mock-fresh-boot` starts unsynced with a new boot id and uptime 0, so the boot grace and
  fail-open of §8.1.1 can be exercised. Without these the mock uses the host's clock unchanged. With them:
  Smart mode following a window, falling back to the timers when it ends, and Boost.
- a mock daemon charging across a half-hour boundary writes the block to the half-hour log (§8.10.4),
  exposes backfill entities (§8.10.6), accepts `confirm`, and flushes confirmations before stop;

`make interop` runs the same flow with the **independent** Python client in `tools/esphome_client.py` (checking
all 54 entities, both actions, `set_dispatches`, `confirm_blocks`, Boost and cost entities; never pressing a
button because it may be pointed at a real charger), followed by `tools/test_ev_zero_backfill.py` against a
compiled mock daemon and a strict mock Home Assistant 2026.11 WebSocket recorder server (unit tests, RFC 6455
framing, overnight outage merge, crash-before-confirm idempotent retry, second outage with zero replay, failed
import non-confirmation, and 3m/6m retention). An optional extra run uses `aioesphomeapi==46.25.0`, in a venv.

**Shell harnesses** (`make test-scripts`; addresses are RFC 5737 documentation addresses and MACs are
`02:00:00:00:00:0x` placeholders):
- `scripts/test-wifi-watchdog.sh` runs the watchdog against stubbed `ping`, `ip`, `nmcli`, `iw`, `systemctl`,
  `timeout`, `ev-zero` and a fake `/sys`: the 3/6/9/12 schedule, the level 1 profile choice and its
  `device connect` fallback, the level 2 escalation to the driver reset (and when it must not happen), the
  level 2.5 SDIO validation and
  unbind/bind order and its per-outage cap, the association guard, each reboot inhibitor (including Smart and Boost) and the restart-window
  retry, the latch, the markers, exit traps and `restore_pending`, `nm_hung`, the run budget, the lock and the
  IPv4-only target. `--dropin FILE` also runs a rendered `10-ev-zero.conf` through the hard-outage scenario
  (the image builder uses it).
- `scripts/test-timesyncd-hook.sh` runs `deploy/ev-zero-timesyncd-dispatcher.sh` against stubbed `systemctl`,
  `timedatectl` and `logger` with temporary stamp and uptime files: action and interface filtering (`down`,
  `pre-down`, `lo`, empty), inactive `systemd-timesyncd`, synced vs unsynced clock, `dhcp4-change`, 60 s
  cooldown, `timedatectl` failure, `stopping` system state, corrupt stamps (`abc`, `0123`, `08`), missing or
  corrupt uptime files, and guaranteed exit 0 even when `try-restart` fails.
- `scripts/test-install.sh` runs `install.sh --sd-root` against a fixture root under `fakeroot` (CI installs it)
  or `sudo`: the Bluetooth and `enable_uart=0` blocks and the `hciuart` drop-in, `--keep-bt` and `--disable-bt`
  round trips, `90-ev-zero-timesyncd` installation/removal and the `NetworkManager-dispatcher.service` alias
  warning, serial `console=` stripping/saving/restoring in `cmdline.txt` (including multi-token, `enable_uart=1`,
  multi-line, CRLF, manual re-add and `--uninstall`), saved options, the watchdog drop-in and its IPv4 target
  (and a saved hostname on upgrade), `read_mac`'s order, and that a second run changes nothing.
- `scripts/test-image-builder.sh` needs no root and runs in a few seconds: `build-image.sh -n` on good and bad
  configs (the SSH lockout, `UK`, `gb` → `GB`, `auto` and hostname watchdog targets, a bad `BASE_IMAGE_SHA256`,
  config permissions, the unedited example); the `valid_ipv4` block is identical in `build-image.sh`,
  `deploy/install.sh` and `deploy/ev-zero-wifi-watchdog.sh` (between `# BEGIN valid_ipv4` and
  `# END valid_ipv4`) and accepts and rejects the expected addresses; `verify-image.sh` passes a synthetic image
  root and catches each mutation of it across V1–V10 (§13.6).

### 13.4 Static and supply-chain checks (CI)

- `gofmt -l` must print nothing.
- `go vet` and `staticcheck` must be clean.
- `govulncheck` must report nothing.
- `go mod verify` must pass.
- `make check-private`, `make check-arch` and `make repro-check` must pass.
- `make test-scripts` must pass: the four shell harnesses (§13.3) and `shellcheck -x` on the shell scripts.
  `internal/ctrl/status_test.go` pins the `ev-zero status` lines the watchdog parses.

**On-device check.** `make device-check HOST=user@charger` pipes `scripts/device-check.sh` to `sudo bash -s` on the
Pi. It is read-only: it writes no file and starts, stops or restarts nothing, and prints no MAC, key or
password. It reads its expectations from `/etc/ev-zero-image-release` (images) and
`/usr/local/share/ev-zero/options`, prints PASS/WARN/FAIL lines and exits 1 on any FAIL:
- units: `ev-zero.service` and `ev-zero-reboot.path` active, first-boot setup finished, `systemctl --failed`
  empty, cloud-init off, `systemd-networkd` not running, `getty@tty1.service` enabled, `userconfig.service` not
  enabled, `DefaultDeviceTimeoutUSec` (`5min` when `90-ev-zero-device-timeout.conf` is present), and
  `/etc/machine-id` saved to the card (not a mount left by a failed `systemd-machine-id-commit.service`);
- Wi-Fi: not rfkill-blocked, `cfg80211.ieee80211_regdom` on the live command line and in `iw reg get`,
  `/sys/module/rfkill/parameters/default_state=1`, power saving off, `roamoff=1`, `WirelessEnabled=true`, radio
  enabled in NetworkManager;
- UART (with Bluetooth disabled): `vcgencmd get_config enable_uart` is 0, no serial `console=` (`serial*`,
  `ttyAMA*`, `ttyS*`) on `/proc/cmdline` or in `cmdline.txt`, no active `serial-getty@*` unit,
  `pinctrl get 14-15` (or `raspi-gpio get 14-15`) shows no UART function, `hciuart` not running and its drop-in
  present;
- access: `ssh.service` enabled, `sshd -T` for the admin user accepts keys and, when key-only, refuses password
  and keyboard-interactive login with `00-ev-zero-ssh.conf` present; `sudo -n true` when sudo is passwordless;
- clock and daemon: `/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd` installed (regular root-owned
  executable, not group/other writable), `NetworkManager-dispatcher.service` enabled when NetworkManager is
  present, `systemd-timesyncd.service` active (WARN if not, e.g. chrony), `timedatectl` NTP state, first NTP sync
  monotonic boot time (WARN if > 300 s) and dispatcher restart count this boot, `ev-zero status` answers,
  `clock_synced`, `api_sessions`; the identity file is ev-zero 0600 and matches wlan0's permanent MAC;
- watchdogs: live `RuntimeWatchdogUSec` matches configuration (armed non-zero and `/dev/watchdog0`, or disabled when `--no-hw-watchdog` / `ENABLE_HW_WATCHDOG=no`); the Wi-Fi watchdog timer is
  active and its last run succeeded.

### 13.5 Commissioning on the charger

Someone must be at the charger. Tests 4–8, 10, 16, 17 and 19 need a car. Run `make device-check` (§13.4) first;
it must report OK. Tests 12–17 cut the charger's network, so SSH and HA drop during them: enable
`--persistent-logs` first and read the results afterwards with `journalctl -b` (or `-b -1` after a reboot).
Before each such test, start a **safety net**, a transient unit that undoes the fault even if SSH never comes
back, for example:

```
sudo systemd-run --unit=ev-zero-safety-net --on-active=40min /bin/sh -c \
  'rm -rf /etc/systemd/system/ev-zero-wifi-watchdog.service.d/90-test.conf \
          /etc/systemd/system/ev-zero-wifi-watchdog.timer.d/90-test.conf; systemctl daemon-reload;
   for f in /sys/bus/sdio/devices/mmc*:*:[12]; do [ -e "$f/driver" ] ||
     echo "${f##*/}" > /sys/bus/sdio/drivers/brcmfmac/bind; done; nmcli radio wifi on'
```

The tests speed the watchdog up with a timer drop-in `90-test.conf` (`[Timer]`, `OnUnitInactiveSec=`, then
`OnUnitInactiveSec=60s`) and remove it afterwards. A power cycle restores every fault below.

| # | Test | Pass if |
|---|---|---|
| 1 | `ev-zero probe`, with nothing else using the board | Full 76-char record decoded; values plausible. Pilot duty shows 100 % at idle. |
| 2 | Install on a clean image, then add to HA | Discovered automatically (or added by IP), 54 entities, defaults as in §8.2, RSS within the §2.4 budget |
| 3 | `ev-zero status` while idle for 10 min | `rs485_errors` stable, no reconnects, no SIGSYS in the journal |
| 4 | Set mode On with the car plugged in | State 12; `charge_duty` 0x215; about 32 A; power and energy accrue. Switching Off brings the current below 1 A within 10 s. |
| 5 | `systemctl stop ev-zero` mid-charge | Current below 1 A within 10 s; journal shows "board confirmed duty 0" |
| 6 | **MCU watchdog measurement:** run the daemon in the foreground (not under systemd) and charge in mode On. Record `wd_time` over about 10 polls. Then `kill -9`. **Nothing may touch the bus afterwards, not even `probe`.** Time the stop using the car app or a clamp meter. If it hasn't stopped after 10 min, abort with `ev-zero stop-charge`. | The time to stop is recorded; it bounds the MCU watchdog (R1) |
| 7 | Timer: set T2 to open 2 min from now, with a 15-min window. Run it twice: Randomised Start Delay off, then on. | Off: starts at the window start (≤ +15 s). On: starts within 600 s + 15 s of the window start, with Start Delay Remaining counting down. Both stop at the window end. |
| 8 | Reboot with the router off, mode Timer, outside the window, car plugged in, Randomised Start Delay on. Once charging has started (about 5 min after boot), turn the router back on. | Clock Synced off and `clock_last_sync: none this boot`. No charge during the 5 min boot grace; then charging starts within about 15 s, with no start delay (Start Delay Remaining stays 0). After NTP returns, Clock Synced turns on and charging stops within about 15 s, so the windows are followed. |
| 9 | Mode Timer. Block NTP (or the charger's internet access) at the router for over 9 h. Then `systemctl restart ev-zero`. Then `reboot` with NTP still blocked. | Clock Synced stays on throughout the outage and the timer is followed. adjtimex reports unsynced after about 8 h 53 min; only then does `clock_last_sync` start to grow. Still on after the restart. Off after the reboot, as in test 8. |
| 10 | Restart from HA (§8.8): mode On, car charging, HA subscribed to logs. Press **Restart**. Then, after 5 min of uptime, disable `ev-zero-reboot.path`, set mode On, press again, and re-enable it. | The current falls below 1 A within 10 s; HA shows the WRN line and "board confirmed duty 0"; the Pi reboots (new boot_id) and HA reconnects; mode is Off and Clock Synced is off until NTP syncs. A press within 5 min of boot is refused. With the path unit disabled: ERR after 60 s and charging resumes. |
| 11 | **UART and Bluetooth (§6.1, R16).** With the default install, reboot and run `vcgencmd get_config enable_uart`, `cat /proc/cmdline`, `cat /boot/firmware/cmdline.txt`, `pinctrl get 14-15` (or `raspi-gpio get 14-15`), `systemctl list-units --state=active 'serial-getty@*'`, `systemctl status hciuart` and `systemctl --failed`. Then `make deploy ARGS=--keep-bt`, reboot, repeat; then `make deploy ARGS=--disable-bt`, reboot, repeat. | Bluetooth disabled: `enable_uart=0`; no serial `console=` (`serial*`, `ttyAMA*`, `ttyS*`) on `/proc/cmdline` or in `cmdline.txt`; no active `serial-getty@*` unit; GPIO14/15 show no TXD0/RXD0 function; `hciuart` skipped by its condition; no failed units. `--keep-bt`: EV-Zero's Bluetooth and UART blocks and the drop-in are gone, the saved serial `console=` token is restored ahead of `console=tty1` in `cmdline.txt`, and Bluetooth works. `--disable-bt` restores the first state. `config.txt` differs from stock only in EV-Zero's marked blocks and `dtparam` lines. If GPIO14/15 still show ALT0, add `dtparam=uart0=off` and record it (R16). |
| 12 | **No wlan0 at start-up (§9.7).** Note the MAC HA shows. Start the safety net, then `sudo systemd-run --unit=ev-zero-t12 /bin/sh -c 'modprobe -r brcmfmac; systemctl restart ev-zero; sleep 60; modprobe brcmfmac'`. Repeat with `/var/lib/ev-zero/identity` moved aside (move it back afterwards). | Charge control runs throughout (`ev-zero status` in the journal shows no restart loop). With the identity file: "using the saved …" and HA keeps the same device. Without it: "ESPHome API waits for a MAC address", connections are refused quickly, and within about 2 s of wlan0 returning the API serves; HA reconnects to the **same** device, with no second device; the identity file is rewritten, ev-zero 0600. |
| 13 | **ICMP blocked, ARP fallback (35 min).** Disable the HA integration (so `api_sessions` is 0) and block ICMP echo from the charger at the router (or set `--wifi-watchdog-target` to a LAN host that drops pings; also try one on another VLAN). Wait 35 min. | Every check passes on the REACHABLE neighbour of the next hop; no level 1, 2, 2.5 or 3 in the journal; boot_id unchanged. |
| 14 | **Gateway-only outage (35 min).** HA integration disabled. Keep the access point up but make the gateway unreachable (unplug the router's LAN uplink from the AP, or block the charger at the router) for 35 min. | Level 1 at check 3, level 2 at 6, the driver reset at 9 (although associated), then the cycle repeats; from check 12 "no reboot: … associated" (or "connected"); boot_id unchanged. After the gateway returns, the next check passes and the counter clears. |
| 15 | **The radio is never left off.** HA disabled; test drop-ins `Environment=WATCHDOG_TARGET=<an unused address on the charger's own subnet>` (on-link, so neither ping nor ARP answers; an off-subnet address would pass on the gateway's ARP entry) and `OnUnitInactiveSec=60s`. At level 2 (check 6), during its 5 s radio-off window, run `sudo systemctl stop ev-zero-wifi-watchdog.service`. Repeat, and this time cut the Pi's power during the window; power it up. | Stop: the radio is back on within seconds, the `radio-off` marker is gone, the unit is not failed (exit 143 counts as success). Power cut: Wi-Fi is back at the latest at the first failed check after boot (about 3–4 min), via the radio-on repair; no marker survives the reboot. |
| 16 | **Wedged brcmfmac SDIO self-restart (§12.5 level 2.5, R17).** Safety net running; test drop-ins as in 15. Let it reach check 9, in mode Off, then again in mode On with the car charging. | The journal shows the unbind of `mmcN:xxxx:2` then `:1`, the bind of `:1` then `:2`, wlan0 back within 20 s and reconnected; HA reconnects. In mode On the charge continues (`applied_charging: yes`, current unchanged) and nothing reboots. No `Oops`, `WARNING` or `brcmf_` errors in `dmesg`. At most 3 resets in the outage; no reboot before check 12. |
| 17 | **Guarded reboot (level 3), latch and inhibitors.** Timer drop-in `OnUnitInactiveSec=60s`. Turn the access point's SSID off (wlan0 not associated) for 20 min in mode Off, car unplugged. Then repeat with each inhibitor: `--no-wifi-watchdog-reboot`; `WATCHDOG_MIN_UPTIME_SEC=86400` in a test drop-in; the latch still present; mode On; a charge in progress; Timer with a trusted clock and the car plugged in; Smart with a trusted clock and the car plugged in; Boost on. | Without inhibitors: one reboot at check 12, logged with the latch; after it, no second reboot while the SSID is still off; with the SSID back, the latch clears after 15 passing checks. With each inhibitor: "no reboot: <reason>", boot_id unchanged, levels 1, 2 and 2.5 continue. |
| 18 | **Whole-house power cut, local NTP.** With `--ntp` pointing at the router and mode Timer, cut the power to the charger and the router together; restore both. Time each step. | `ev-zero.service` starts without waiting for the network; Wi-Fi connects with no watchdog action (or one radio-on repair); the identity keeps the same HA device; HA reconnects; `90-ev-zero-timesyncd` nudges `systemd-timesyncd` and Clock Synced turns on within about 15 s of Wi-Fi connecting (once the router's NTP answers); Timer follows its windows from then on. Record the times; if NTP takes over 5 min, note the fail-open start (R12). |
| 19 | **`--hw-watchdog` paths.** (a) Mode On, car charging: press HA **Restart**. (b) Idle in mode Off: `echo 1 \| sudo tee /proc/sys/kernel/sysrq; echo c \| sudo tee /proc/sysrq-trigger`. (c) Start `make deploy`, then drop the SSH session (kill the client, or turn the workstation's Wi-Fi off) mid-install. | (a) duty 0 first, then a clean reboot, no hardware reset. (b) The Pi resets within ~16 s (`max_hw_heartbeat_ms`) and boots normally. (c) The install finishes (`ev-zero-install` unit, `/root/ev-zero-install.log`), `ev-zero` is active and nothing was reset. |
| 20 | Smart mode: send a list from Home Assistant, then clear it. | With the list, power starts within 20 s of a window's start and stops within 20 s of its end; with the list cleared the charger follows its timers. |
| 21 | Boost: switch it on in Smart outside a window; then stop the car taking power, and separately unplug it. | Power within 20 s; Boost turns itself off about 5 min after the car stops taking power, and on unplug. |
| 22 | Power cut in Smart mode with the car plugged in and Wi-Fi off. | No power for 5 min, then power; with Wi-Fi back, the list or the timers decide again. |
| 23 | Charging cost: charge across a half-hour boundary with both rates set. | The half-hour log gains one line per block, Off-Peak or Peak Energy rises by the block's energy when it closes, and the cost is energy × rate to the precision shown. |

After the tests, a **24-hour soak** in normal use: `make device-check` OK, `systemctl --failed` empty, no watchdog
level in the journal, RSS within §2.4, `rs485_errors` stable.

### 13.6 Image release checklist

An image holds your Wi-Fi password and Noise key, so "release" means flashing it to your charger, never
publishing it.

1. On the commit: `make test-scripts` and `make check-private` pass.
2. `./build-image.sh -n` passes with the config to be used.
3. For a repeatable build, set `BASE_IMAGE_URL` to one dated release and `BASE_IMAGE_SHA256` to its checksum.
4. `sudo ./build-image.sh`. The build stops unless the base is `bookworm` or `trixie` and every check below passes.
   Record `BASE_IMAGE`, `BASE_RELEASE` and `BASE_IMAGE_SHA256` from `/etc/ev-zero-image-release`.
5. Flash with Raspberry Pi Imager, skipping OS customisation. After first boot (3–5 min), `make device-check`
   reports OK.
6. When key-only: `ssh -o PubkeyAuthentication=no <user>@ev-zero.local` is refused with
   `Permission denied (publickey)`.
7. Commissioning tests 2, 3 and 11 on the new image; for a new base release also 12, 15, 16 and 18.

`verify-image.sh` (sourced by `build-image.sh`; also run by `scripts/test-image-builder.sh` on fixtures) checks the
mounted image against `/etc/ev-zero-image-release`, which is parsed, never sourced. Image symlinks are resolved
inside the image root, never on the build host.

| # | Checks |
|---|---|
| V1 | `ev-zero` is a 0755 32-bit ARM ELF; units, first-boot flag, saved options and NetworkManager drop-in present and enabled; `/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd` root 0755 starting with `#!/bin/bash` (and `build-image.sh` byte-compares it with `deploy/ev-zero-timesyncd-dispatcher.sh`) and `dbus-org.freedesktop.nm-dispatcher.service` alias resolving to an unmasked `NetworkManager-dispatcher.service`; `noise.key` root 0600 in a 0700 directory and a valid 32-byte key; `ping`; SPI, power saving, effective `brcmfmac roamoff` (no legacy `99-ev-zero-brcmfmac.conf`), and hardware-watchdog settings (`99-ev-zero-watchdog.conf` winning `1m`/`2m` or `0`/`0`, `dtparam=watchdog=on` absent on early-watchdog DTB/kernel and present when armed elsewhere) as configured; no leftover temporary initramfs override; essential boot files and matching `kernel.img`/`initramfs`/`brcmfmac.ko*` |
| V2 | `cmdline.txt` is one line with a `root=` parameter and exactly `cfg80211.ieee80211_regdom=<WIFI_COUNTRY>` and `rfkill.default_state=1` |
| V3 | No file literally named `*:wlan`; `/var/lib/systemd/rfkill/*:wlan` and `/var/lib/systemd/rfkill/wlan` hold `0`; the `RFKILL_SEED` entry exists; effective modprobe `rfkill default_state` is not `0`; `NetworkManager.state` has `WirelessEnabled=true` and not `NetworkingEnabled=false` |
| V4 | No pre-baked `/etc/ssh/ssh_host_*_key` files; when `ENABLE_SSH=yes`: `ssh.service` and `ev-zero-ssh-hostkeys.service` enabled and not masked, `/boot/firmware/ssh` present (and absent when `no`); `ssh.socket` not enabled |
| V5 | No `99-ev-zero-ssh.conf` or `rename_user.conf`. When key-only: `00-ev-zero-ssh.conf` (0644) sets both settings to `no`, no drop-in sorting before it sets them, and `sshd_config` includes the drop-ins before any active password setting |
| V6 | The admin user exists with a valid interactive login shell listed in `/etc/shells`; no `pi` user (or `pi:` entry in `/etc/subuid`/`/etc/subgid`) unless `ADMIN_USER=pi`; `getty@tty1.service` enabled; `authorized_keys` 0600, owned by the user, with the expected key count; with passwordless sudo, `010_ev-zero-admin` root 0440 and a locked (`*`) password; no `/var/lib/ev-zero/identity*` |
| V7 | `/etc/machine-id` empty or `uninitialized`; `userconfig.service` not enabled; `cloud-init.disabled` when `/etc/cloud` exists; `systemd-firstboot` masked if installed; no `systemd-networkd*` enablement; no netplan file with `wifis:`; `/etc/systemd/system-preset/00-ev-zero.preset` pins unit states (including `enable NetworkManager-dispatcher.service`); winning `DefaultDeviceTimeoutSec` is `90-ev-zero-device-timeout.conf=5min`; when `regenerate_ssh_host_keys.service` is installed and unmasked, `regenerate_ssh_host_keys.service.d/50-ev-zero-after-sysinit.conf` sets `After=sysinit.target` and `Nice=19`; for `systemd-machine-id-commit.service` and `systemd-sysusers.service` when installed and unmasked, the winning `[Service]` `TimeoutStartSec=`/`TimeoutSec=` across the unit file and its drop-ins is `50-ev-zero-first-boot-timeout.conf=5min` |
| V8 | When `WIFI_PROFILE=yes`: `custom-wifi.nmconnection` root 0600 with `[connection]`, `type=wifi`, `[wifi]`, `ssid=`, `band=bg` (`WIFI_BAND=2.4`), and `[wifi-security]`/`psk=` (`WIFI_PSK_SET=yes`), plus `wpa_supplicant`, `regulatory.db`, and `brcmfmac43430-sdio` firmware/NVRAM files; absent when no SSID |
| V9 | With Bluetooth disabled: section-aware `dtoverlay=disable-bt`; the last active `enable_uart=` in `config.txt` is `0`; `cmdline.txt` contains no serial `console=` (`serial*`, `ttyAMA*`, `ttyS*`); an enabled, unmasked `hciuart.service` has the `ConditionPathExists=!/` drop-in |
| V10 | With the Wi-Fi watchdog: script 0755, units, timer enabled, and `10-ev-zero.conf` sets exactly `WATCHDOG_ALLOW_REBOOT` and, if configured, `WATCHDOG_TARGET`. Without it: none installed. `build-image.sh` also compares the script with `deploy/` and runs `scripts/test-wifi-watchdog.sh --dropin` on the drop-in |

---

## 14. Known unknowns and risks

| # | Item | Mitigation |
|---|---|---|
| R1 | MCU watchdog units and behaviour (`wd_time` 0xA60: about 4.4 min if the unit is 0.1 s, about 44 min if it is 1 s; possibly a counter). The board firmware is proprietary and out of scope. Field observation: from about February to October 2026 the original software rebooted the Pi about every 2 h (its cloud watchdog), leaving the board unpolled for about 2 min each time, and the owner saw charging continue throughout; so the board most likely holds its last limit through at least 2 min of silence | Duty 0 on every exit path; `ExecStopPost` stop-charge; the hardware watchdog resets a frozen Pi; commissioning test 6 can measure it |
| R2 | Meaning of `relay_state` and `eco_7_switch` | Display only; never used in logic |
| R3 | `?` versus `!` prefixes: only `?` on discover and `!` on status have been seen | Accept both |
| R4 | A future Go release drops ARMv6 (`GOARM=6`) | Pin the toolchain; check the release notes at every Go bump. The core is small and language-neutral (this spec). |
| R5 | Goroutine descheduling longer than about 5 ms overruns the 64-byte RX FIFO | `LockOSThread` during transactions; busy-poll once a reply is arriving; idempotent retry; watch `rs485_errors` in commissioning test 3 |
| R6 | SC16IS7xx crystal frequency unconfirmed (only divisor 1 is proven) | Copy the divisor; the live board answers |
| R7 | Supply chain (4 runtime modules) | Pinned `go.sum`, `govulncheck`, `go mod verify` in CI; review each version bump |
| R8 | Go runtime syscalls vs `SystemCallFilter` | Checked in commissioning test 3 (§12.1) |
| R9 | A future HA release raises the minimum ESPHome API version above 1.10 | Messages are generated from the proto subset, so moving to a newer pinned `api.proto` is a regeneration plus tests. Watch the HA release notes. |
| R10 | Trade-mark objection to EO references | The name has no "EO"; EO is referred to only to identify the hardware; non-affiliation statements are prominent; the project is non-commercial. If a rights holder objects, rename (the identifiers are mechanical to change). |
| R11 | A manual wall-clock change (`date -s`) while the clock is trusted is not detected | Timer follows the wrong time until the next NTP sync corrects it, or for up to 7 days without NTP. Do not set the clock by hand. |
| R12 | Fail-open charges regardless of the windows, possibly at a peak tariff | Only with an untrusted clock: no NTP within 5 min of boot, or none for 7 days. `/etc/NetworkManager/dispatcher.d/90-ev-zero-timesyncd` nudges `systemd-timesyncd` as soon as Wi-Fi comes up so backoff cannot push the first sync past the 5 min grace. Clock Synced and the WRN log make untrusted state visible. |
| R13 | An accidental Restart press, or a compromised HA, reboots the Pi: the charge stops, the charger is offline until the Pi is back, and mode On comes back as Off | The button is a config entity, so it is not on auto-generated dashboards. A 5 min uptime guard stops reboot loops. The WRN log names the client. |
| R14 | The Wi-Fi watchdog misjudges connectivity (ICMP filtered, ARP behaviour unverified on the Pi) and bounces Wi-Fi or reboots needlessly; a reboot stops a charge, turns On into Off and discards clock trust | Passes on ping, HA session or a REACHABLE next-hop neighbour (also across VLANs); restarts the Wi-Fi driver at check 9 before any reboot; reboots only from check 12 (about 28 min), with wlan0 neither connected nor associated, at most once per outage (latch cleared after 15 passes), never while charging, in On, or in Timer with a trusted clock and a vehicle; `--no-wifi-watchdog-reboot` and `--no-wifi-watchdog`; commissioning tests 13–17 |
| R15 | Image builder on a newer base image: its first-boot tooling (user wizard, `userconf.txt`, cloud-init, `systemd-firstboot`, netplan, SSH socket activation and drop-ins, SSH host-key regeneration, `rfkill` defaults, login shell defaults, `early-watchdog` DTB overrides) changes between Raspberry Pi OS releases, and `_latest` moves without notice | The builder sets up the admin user in the image with `/bin/bash` (renaming `pi` and `/etc/subuid`/`/etc/subgid`), enables `getty@tty1.service`, writes passwordless `sudo` when there is no password, disables the user wizard and its SSH banner, disables cloud-init, masks `systemd-firstboot`, disables `systemd-networkd`, enables `NetworkManager-dispatcher.service`, refuses a netplan `wifis:`, pins first-boot presets in `/etc/systemd/system-preset/00-ev-zero.preset`, raises `DefaultDeviceTimeoutSec=5min`, orders `regenerate_ssh_host_keys.service` after `sysinit.target` (`Nice=19`), raises the `systemd-machine-id-commit.service` and `systemd-sysusers.service` start timeouts to 5 min, adds `rfkill.default_state=1` + `zz-ev-zero-rfkill.conf`, enables `ssh.service` (not the socket), writes `00-ev-zero-ssh.conf` and checks it with `sshd -T`, and installs `ev-zero-ssh-hostkeys.service`. It accepts only `bookworm`/`trixie` unless overridden, can pin `BASE_IMAGE_SHA256`, and `verify-image.sh` checks V1–V10. Run `make device-check` and the §13.6 checklist on each new base release. |
| R16 | What the charger board connects to GPIO14/15 (UART0 TXD/RXD) is unverified; with `disable-bt` the firmware would enable the PL011 UART and a serial console there, transmitting boot and login output into an unknown circuit | Belts-and-braces: `enable_uart=0` whenever Bluetooth is disabled, serial `console=` tokens stripped from `cmdline.txt` (saved in `/usr/local/share/ev-zero/cmdline-serial-console`), `hciuart` drop-in, `--keep-bt` restores the stock state; `device-check.sh` reads the pin functions, `/proc/cmdline`, `cmdline.txt` and active `serial-getty@*` units; commissioning test 11; fall back to `dtparam=uart0=off` if the pins still show ALT0 |
| R17 | Unbinding and rebinding the brcmfmac SDIO functions (level 2.5) hits a kernel or driver fault (oops, hang, chip not returning) on some kernel | Only after 9 failed checks, or after 6 when level 2 leaves wlan0 neither connected nor associated (§12.5), at most 3 per outage; strict validation of the SDIO functions (never the MMC host); descending unbind, ascending bind; `rebind-pending` marker, exit trap and `restore_pending` rebind; the guarded reboot at check 12 remains the fallback, and `--hw-watchdog` catches a kernel hang; `WATCHDOG_DRIVER_RESET=no` in a drop-in turns it off; commissioning test 16 |
| R18 | Smart mode relies on Home Assistant and the supplier's integration to deliver the plan; an integration change, a wrong automation or a long outage leaves the charger with a stale or empty list | With no window held Smart is Timer mode (§8.9.2), so a set timer still charges the car; the documented notification reports "no plan"; the list, its count and when it last arrived are entities and `status` lines; an invalid list never replaces a good one |
| R19 | The cost rules (band of a half-hour, the six-hour rule, rounding) are a reading of the supplier's tariff and have not been checked against bills; the board's readings differ from the meter's | It is presented everywhere as an estimate; the six-hour rule is a switch, off by default; each block's band, rate and flags are in the half-hour log, so a bill can be compared block by block |

---

## 15. Public repository

### 15.1 Documentation

- **`README.md`** is short:
  - the tagline, matching the GitHub description: "Unofficial, local-only controller for the EO Mini Pro 2 EV
    charger…";
  - the OpenEO credit, near the top;
  - the §15.4 **"Safety, status and disclaimer"** block;
  - features, a quick build and install, links into `docs/`, credits and the licence.
- **GitHub "About":** *Unofficial, local-only controller for the EO Mini Pro 2 EV charger. A small Go daemon
  for its built-in Raspberry Pi Zero W, controlled from Home Assistant over the encrypted ESPHome API. No cloud,
  no web portal. Not affiliated with EO Charging.*
  Topics: `home-assistant`, `esphome`, `ev-charging`, `evse`, `raspberry-pi-zero`, `golang`, `local-control`,
  `eo-mini-pro-2`.
- **`SECURITY.md`:** report vulnerabilities privately via GitHub private vulnerability reporting, and say which
  versions are supported (the latest release).
- **Versions** are git tags and follow **SemVer**: a breaking change to entities, the state file or the CLI bumps
  the major version (minor while the major version is 0). Release notes go with the GitHub release; there is no
  separate changelog file.
- **`docs/`** holds:
  - `SPEC.md`, this document;
  - `install.md`:
    - flashing Raspberry Pi OS Lite;
    - fitting the card: **must be carried out by a qualified electrician**. The section states only the job
      (replace the microSD card in the internal Pi Zero W, no other changes, return the original card), with no
      method and no DIY steps;
    - deploy, SD-card install, keeping it secure, Home Assistant pairing, logs, troubleshooting, rollback,
      uninstall; the Wi-Fi defaults and the watchdog, including the ICMP echo it sends to the gateway;
  - `limitations.md`:
    - the controller board's watchdog and limits are EO's and are not verified by EV-Zero;
    - tested on one unit; hardware variants may differ;
    - not compliant with the Smart Charge Points Regulations;
  - `dashboard.md`: the dashboard card and example charts;
  - `smart-mode.md`: Smart mode and Boost for the user, with the Home Assistant automations (placeholders only, no real ids);
  - `charging-cost.md`: charging cost for the user: set-up, how a half-hour is priced, limits, the half-hour log;
  - `reference/`: the pinned ESPHome proto files with their provenance, and the test vectors with the
    generators that produce them.
- **`tools/image-builder/README.md`:** host setup (Linux, WSL2, qemu-user-static), the validate-only `-n` run,
  configuration reference, base image releases (Bookworm, Trixie, pinning), flashing with Raspberry Pi Imager
  (custom image, no OS customisation), first boot and secret handling.

### 15.2 Licence and credits

- `LICENSE`: MIT, `Copyright (c) 2026 Picardas`. The README states: "This repository, including its
  documentation, is licensed under the MIT licence."
- `NOTICE`:
  - States that EV-Zero is an independent reimplementation, and that its protocol knowledge, register
    sequences and field names were learned from OpenEO. Its Wi-Fi watchdog and SD card image builder are
    independent designs inspired by OpenEO's Wi-Fi health monitoring and its ready-to-flash SD card images.
  - Reproduces OpenEO's MIT licence and copyright notice **verbatim**, as it appears in OpenEO's
    `LICENSE.txt`.
  - Contains the non-affiliation and trade-mark sentence (§15.4).
  - Lists the runtime dependencies and their licences: x/crypto and x/sys (BSD-3-Clause), flynn/noise
    (BSD-3-Clause), protobuf-go (BSD-3-Clause), and the ESPHome `api.proto` subset (MIT, `Copyright (c) 2019 ESPHome`; see §9).
- The README credits OpenEO (<https://github.com/minceheid/openeo>) near the top, for the protocol and as the
  inspiration for the Wi-Fi watchdog and image builder, and links ESPHome.
- **`LICENSE` and `NOTICE` ship inside every release archive** alongside the binary and its SHA-256. BSD-3
  clause 2 requires the notices in binary distributions.
- No OpenEO code is copied; the notice is kept anyway, as good practice. This is not legal advice.

### 15.3 Keeping personal data out

Nothing that identifies a particular charger, network or person is committed: no real MAC addresses, board
addresses, hostnames, Home Assistant device or config-entry IDs, area names, usernames, home-directory paths,
Wi-Fi details or keys. Examples and test vectors use placeholders: MAC `02:00:00:00:00:01` (the mock;
`02:00:00:00:00:02` as a second host in tests), board `0000ABCD`, host `<charger>` or `ev-zero.local`. The MCU
and Noise vectors are produced by the generators in `docs/reference/test-vectors/generators/`, because
checksums and the server hello depend on these values.

**Never committed** (`.gitignore`): private working directories, `*.key` and `noise.key`, any `state` file,
`build/`, Python bytecode, the image builder's `*.conf`, `out/`, `cache/` and `work/`, disk images
(`*.img`, `*.img.xz`) and NetworkManager connection files (`*.nmconnection`).

**`scripts/check-private.sh`** (`make check-private`) runs in CI and works as a pre-commit hook. Over every
tracked or staged file it rejects:
- MAC-like strings other than the allowed placeholders and the examples in the pinned `api.proto`;
- PEM private-key blocks and OpenSSH private keys;
- 44-character Base64 keys in key-like files;
- `/Users/<name>/` and `/home/<name>/` paths, other than documentation placeholders;
- private (RFC 1918) IPv4 addresses outside `docs/reference/`;
- image-builder configs and outputs (`tools/image-builder/*.conf`, `out/`, `cache/`, `work/`), disk images
  (`*.img`, `*.img.xz`), `*.nmconnection`, `userconf.txt` and `authorized_keys` files, even if force-added;
- a filled-in `WIFI_PSK`, `USER_PASSWORD` or `NOISE_KEY` assignment in image-builder syntax (other than
  the example's placeholder), and SHA-512 crypt hashes (`$6$…`);
- anything listed in an optional local deny-list at `$(git rev-parse --git-common-dir)/info/private-patterns`,
  which is never committed and holds the real MAC, board address and hostname.

The test vectors' Noise PSK is the documented test key (bytes 0..31). It is marked test-only.

### 15.4 Disclaimer, wording and conduct

The README's **"Safety, status and disclaimer"** block reads:

> **Unofficial.** EV-Zero is an independent hobby project. It is not made, endorsed, supported or approved by
> EO Charging or anyone connected with it. "EO", "EO Charging" and "EO Mini Pro 2" are used only to identify the
> charger this software works with. They belong to their respective owners.
>
> **Mains voltage.** Installing EV-Zero means opening a fixed mains-powered charger to swap an SD card. Done
> wrongly, this can kill or cause a fire. **It must be carried out by a qualified electrician.** See
> [docs/install.md](docs/install.md).
>
> **What it does and doesn't do.** EV-Zero replaces the software on the charger's Raspberry Pi. It does not
> change the firmware on EO's controller board, which still enforces its own limits and protections, and it
> cannot raise the current above the limit set when the charger was installed. It does **not** make the charger
> compliant with the Electric Vehicles (Smart Charge Points) Regulations 2021, and it does not restore
> manufacturer support or warranty. Don't sell, give, lend or let a charger running EV-Zero in the course of a
> business.
>
> **Your decision.** Installing it may affect any warranty, repair support or insurance cover. Check before you
> start, and keep the original SD card so you can go back.
>
> **No warranty.** EV-Zero is provided "as is", without warranty of any kind, under the MIT licence (see
> [LICENSE](LICENSE)). To the extent the law allows, the authors accept no liability for any loss or damage
> arising from its use. Nothing in this notice excludes or limits any liability that cannot be excluded or
> limited by law.

**Wording rules for all docs and code comments:**
- Never describe EV-Zero as "safe", "certified", "compliant", "approved" or "guaranteed". Describe behaviour
  instead, e.g. "designed to command 0 A on fault, comms loss and shutdown".
- Refer to EO only to identify the hardware ("for the EO Mini Pro 2", "EO's controller board"). Use plain text:
  no EO logos, styling, colours, photos or manual images.
- Keep statements about EO factual and sourced.
- Don't publish, or use, any credentials or keys found on EO's original card.

**Conduct:** the project stays **non-commercial**. That means:
- no donation or sponsor links;
- no paid support;
- no selling pre-flashed cards or kits;
- no paid installs.

If that ever changes, take legal advice first.
