# Charging cost

EV-Zero estimates what its charging costs. It records the energy it measures in half-hour blocks, marks each block off-peak or peak, and prices it with two rates you set. **It is an estimate from the charger's own readings, not a bill**: your supplier's meter and rules decide what you pay.

## Turn it on

1. On the charger's device page in Home Assistant, enable the entities you want (all are disabled by default): **Peak Rate**, **Off-Peak Rate**, **Off-Peak Start**, **Off-Peak End**, **Currency**, **Six-Hour Rule**, **Rates Last Set**, **Off-Peak Energy**, **Peak Energy**, **Off-Peak Cost**, **Peak Cost**, **Session Cost**, **Price Band**.
2. Set the two rates, per kWh including VAT, in your currency's main unit (0.07, not 7).
3. Check the off-peak window (default 23:30 to 05:30, local time).
4. On Intelligent Octopus Go, turn **Six-Hour Rule** on.

Until both rates are set, energy is still recorded but the cost entities show *unknown*. Half-hours that closed before then keep their energy and never get a cost.

## How a half-hour is priced

- Blocks are clock half-hours (on the hour and at half past).
- A half-hour is off-peak if any part of it is in the off-peak window, or in a planned slot the charger held (Smart mode's list, in every charge mode). Otherwise it is peak.
- The six-hour rule, if you turn it on, can make a half-hour peak (see below).
- A half-hour is priced with the rates the charger holds when it ends.
- Off-Peak and Peak Energy rise when a half-hour ends, so they trail Total Energy by up to half an hour of charging.

**Six-Hour Rule** (off unless you turn it on). The charger counts, from noon to noon, the time it spent charging in off-peak half-hours. A half-hour that starts once six hours have been counted is priced at peak, even inside the off-peak window or a planned slot. Overnight timer charging inside the off-peak window counts towards the six hours, but a night on the timer alone can never exceed them, because the window is six hours long. The half-hour in which six hours is reached stays off-peak, so the cap can take effect one half-hour late. **The rule only changes the price.** It never stops, shortens or delays charging: a timer set for longer than six hours, a planned slot and Boost all supply power to their end, with the rule on or off.

## Keeping the rates up to date

Set them by hand, or let Home Assistant copy them from the Octopus Energy integration:

```yaml
alias: EV charger update rates
description: Copies today's lowest and highest Octopus unit rate to the charger's Off-Peak Rate and Peak Rate.
mode: queued
max: 3
triggers:
  # Any change of the rate sensor or its attributes.
  - trigger: state
    entity_id: sensor.octopus_energy_electricity_SERIAL_MPAN_current_rate
  - trigger: state
    entity_id: sensor.eo_mini_pro_2_status
    from: unavailable
  - trigger: homeassistant
    event: start
variables:
  # The same two ids as in the triggers above (a trigger cannot read a variable).
  rate: sensor.octopus_energy_electricity_SERIAL_MPAN_current_rate
  charger_status: sensor.eo_mini_pro_2_status
  off_peak_rate: number.eo_mini_pro_2_off_peak_rate
  peak_rate: number.eo_mini_pro_2_peak_rate
  low: "{{ state_attr(rate, 'current_day_min_rate') | float(-1) | round(4) }}"
  high: "{{ state_attr(rate, 'current_day_max_rate') | float(-1) | round(4) }}"
conditions:
  - condition: template
    value_template: >-
      {{ state_attr(rate, 'current_day_min_rate') is number
         and state_attr(rate, 'current_day_max_rate') is number
         and states(charger_status) not in ['unavailable', 'unknown'] }}
  # Only a day with two different rates is copied.
  - condition: template
    value_template: "{{ low >= 0 and high <= 10 and high > low }}"
actions:
  # Only a rate that differs from the one held is written.
  - if:
      - condition: template
        value_template: "{{ states(off_peak_rate) | float(-1) | round(4) != low }}"
    then:
      - action: number.set_value
        target:
          entity_id: "{{ off_peak_rate }}"
        data:
          value: "{{ low }}"
  - if:
      - condition: template
        value_template: "{{ states(peak_rate) | float(-1) | round(4) != high }}"
    then:
      - action: number.set_value
        target:
          entity_id: "{{ peak_rate }}"
        data:
          value: "{{ high }}"
```

It needs **Peak Rate** and **Off-Peak Rate** enabled. The integration reports rates in pounds per kWh including VAT, which is what the charger expects with the currency GBP. On a tariff with more than two rates a day, set the rates by hand instead.

The charger prices a half-hour with the rates it holds when the half-hour ends. The charger shows when the rates were last set (**Rates Last Set**) and does not judge whether they are out of date.

## Limits

- **An estimate.** Energy comes from the board's voltage and current readings (see Voltage Correction). Expect a few per cent of difference from your bill.
- **Slots the charger never heard about are peak.** If your supplier plans a slot while Home Assistant or Wi-Fi is down, the charger prices that charging at the peak rate unless it falls in the off-peak window.
- **Bump charges are peak.** The documented automation does not pass bump-charge slots to the charger.
- **The six-hour rule is an approximation** of Intelligent Octopus Go's limit: charging time in off-peak half-hours is counted from noon to noon, and half-hours that start after six hours are peak. Charging in peak half-hours is not counted, a night on the timer alone can never exceed the six hours, and the cap can take effect one half-hour late. It has not been checked against bills.
- **Changing the currency** relabels the totals; it does not convert them. Home Assistant reconnects to pick up the new unit and may raise a repair notice about the changed unit of the cost statistics; follow it once.
- **After an outage** without history backfill (and for the live `sensor.eo_mini_pro_2_*` entities), the energy recorded meanwhile appears in Home Assistant's charts at the moment it reconnects. Setting up [History backfill](#history-backfill) below places missed half-hours on the hours when charging actually occurred, using built-in Home Assistant external statistics with no reconnect spikes and no double counting.
- **No clock, no half-hour.** Energy recorded while the charger's clock is not trusted (after a power cut, until NTP answers) is priced at peak once the clock is right.

## The half-hour log

The charger writes one line per closed half-hour to `/var/lib/ev-zero/halfhour.log`:

```
# ev-zero half-hour log v1: start kwh band rate cost flags confirmed
2026-12-02T23:30:00Z 3.712345 off-peak 0.0700 0.2599 s 2026-12-02T23:35:00Z
2026-12-03T00:00:00Z 3.700000 off-peak 0.0700 0.2590 sd -
2026-12-03T14:00:00Z 1.200000 peak 0.3000 0.3600 - -
2026-12-03T14:30:00Z 0.500000 peak - - - -
```

| Field | Format | Meaning |
|---|---|---|
| start | `YYYY-MM-DDThh:mm:ssZ`, on the hour or half past | Block start, UTC. The entry's identity. Strictly increasing down the file. |
| kwh | `%.6f`, 0..1e6 | Energy in the block |
| band | `off-peak` or `peak` | |
| rate | `%.4f` (0..10), or `-` | Rate applied, per kWh; `-` if the block closed before both rates were set |
| cost | `%.4f` (0..1e7), or `-` | kwh × rate rounded to 4 decimals; `-` exactly when rate is `-` |
| flags | letters from `s`, `d`, `c`, `u` in that order, or `-` | `s` in the standard window, `d` touched by a dispatch window, `c` over the six-hour cap, `u` holds untimed energy |
| confirmed | `YYYY-MM-DDThh:mm:ssZ` UTC or `-` | When Home Assistant confirmed storing the block (`-` until confirmed) |

Read it over SSH: `sudo cat /var/lib/ev-zero/halfhour.log`. Confirmed entries are removed **3 calendar months** after confirmation (once no earlier kept unconfirmed entry precedes them), and unconfirmed (or late-confirmed) entries are removed **6 calendar months** after the block started; the running totals in `state` are never affected.

`ev-zero status` shows the cost settings, totals, and backfill queue:

```
peak_rate:          0.3000 GBP/kWh
off_peak_rate:      0.0700 GBP/kWh
rates_set:          2026-12-01T09:00:00Z
off_peak_window:    23:30 - 05:30
six_hour_rule:      on (3 h 12 min counted, day 20261202)
price_band:         off-peak
block:              2026-12-02T23:30:00Z 1.234 kWh
energy_off_peak:    123.456 kWh
energy_peak:        12.345 kWh
energy_untimed:     0.000 kWh
cost_off_peak:      8.64 GBP
cost_peak:          3.70 GBP
session_cost:       0.26 GBP
halfhour_log:       1234 entries, 1 waiting
backfill_pending:   0
```

- `peak_rate`, `off_peak_rate` and `rates_set` are the two rates (`not set` until set) and when they were last set.
- `off_peak_window`, `six_hour_rule` and `price_band` are the standard window, the rule (`off`, or `on` with the time counted and the counting day) and the band a half-hour starting now would get (`-` while the clock is not trusted).
- `block` is the half-hour being recorded: its start and the energy so far, or `none`.
- `energy_off_peak`, `energy_peak` and `energy_untimed` are the totals over closed half-hours. Untimed energy was recorded while the clock was not trusted.
- `cost_off_peak`, `cost_peak` and `session_cost` are the cost totals and the cost of the current session, `-` while unknown.
- `halfhour_log` is the number of entries in the log and the closed half-hours still waiting to be written to it.
- `backfill_pending` is the number of unconfirmed log entries queued for Home Assistant (`0`, or `N (oldest YYYY-MM-DDThh:mm:ssZ)`).

## History backfill

When Home Assistant is back online after a Wi-Fi outage or restart, EV-Zero can pass every missed half-hour from `halfhour.log` so your energy and cost charts show what was charged at the right hours. Home Assistant merges the two half-hours inside each hour (`:00` and `:30`) automatically and nothing is counted twice even if Home Assistant restarts mid-transfer or another outage follows.

This uses **only Home Assistant's built-in `shell_command`, automations, and recorder WebSocket API** — no HACS or custom integration is needed. Requires **Home Assistant Core 2025.11 or newer** (tested on **2026.11.3**).

1. **Enable the backfill entities.** On the charger's device page in Home Assistant, enable **Next Backfill Block** (and optionally **Unconfirmed Blocks**). Note that Home Assistant puts ESPHome text sensors in the `sensor.` domain, so **Next Backfill Block** becomes `sensor.eo_mini_pro_2_next_backfill_block` (with your area prefix if the device is in an area).
2. **Copy `tools/ev_zero_backfill.py` into Home Assistant's `/config/` directory** (it uses only Python 3's standard library; no `pip install` is needed).
3. **Create a Long-Lived Access Token** in Home Assistant (**Profile → Security → Long-lived access tokens → Create token**) and add it to `/config/secrets.yaml`:
   ```yaml
   ev_zero_ha_token: "paste-your-long-lived-access-token-here"
   ```
   (Keeping the token in `/config/secrets.yaml` keeps it out of `configuration.yaml`, process listings, and automation traces.)
4. **Register the `shell_command` in `/config/configuration.yaml`** and restart Home Assistant:
   ```yaml
   shell_command:
     ev_zero_backfill: python3 /config/ev_zero_backfill.py --block "{{ block }}"
   ```
   If your local Home Assistant serves HTTPS instead of HTTP on `127.0.0.1:8123`, pass `--url wss://127.0.0.1:8123/api/websocket` (plus `--insecure` if using a self-signed certificate).
5. **Add the backfill automation** (**Settings → Automations & scenes → Create automation → ⋮ → Edit in YAML**; replace `eo_mini_pro_2_` if your device has an area prefix):

```yaml
alias: EV charger backfill history
description: Imports unconfirmed half-hour charging blocks into Home Assistant external statistics and confirms them back to EV-Zero.
mode: single
max_exceeded: silent
triggers:
  - trigger: state
    entity_id: sensor.eo_mini_pro_2_next_backfill_block
  - trigger: homeassistant
    event: start
  - trigger: time_pattern
    minutes: "/5"
variables:
  pending: sensor.eo_mini_pro_2_next_backfill_block
  payload_re: '^v1 [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:(00|30):00Z [0-9]+\.[0-9]{6} (off-peak|peak) (-|[0-9]+\.[0-9]{4}) (-|[0-9]+\.[0-9]{4}) (-|[sdcu]+) [0-9]+\.[0-9]{6} [0-9]+\.[0-9]{6} [0-9]+\.[0-9]{4} [0-9]+\.[0-9]{4} [A-Z]{3}$'
conditions:
  - condition: template
    value_template: "{{ states(pending) is match(payload_re) }}"
actions:
  - repeat:
      while:
        - condition: template
          value_template: "{{ states(pending) is match(payload_re) }}"
      sequence:
        - variables:
            current: "{{ states(pending) }}"
        - action: shell_command.ev_zero_backfill
          data:
            block: "{{ current }}"
          response_variable: import_result
        - condition: template
          value_template: "{{ import_result.returncode == 0 and (import_result.stdout | trim) | length > 0 }}"
        - action: esphome.ev_zero_confirm_blocks
          data:
            starts:
              - "{{ import_result.stdout | trim }}"
        - wait_template: "{{ states(pending) != current }}"
          timeout: "00:00:20"
          continue_on_timeout: false
```

The script writes the external statistics `ev_zero:off_peak_energy`, `ev_zero:peak_energy`, `ev_zero:off_peak_cost`, and `ev_zero:peak_cost` (skipping cost on unpriced blocks), polls Home Assistant until the recorder commits the row, and only then confirms the timestamp back via `esphome.ev_zero_confirm_blocks`.

> **Upgrading an existing charger:** When a charger already holds prior cumulative totals (`Off-Peak Energy` > 0 or swept history > 6 months old) before the very first backfill import, the helper records one baseline point at `hour_start - 1h` holding those prior cumulative totals so `statistics-graph` calculates exact `change` values from that hour onward. That baseline hour shows a single initial historical jump; every hour imported afterwards shows only the charging in that hour.

## Charts

See [Charging cost charts](dashboard.md#charging-cost-charts).
