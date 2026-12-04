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
- **After an outage** the energy recorded meanwhile appears in Home Assistant's charts at the moment it reconnects. The totals and the split are still right.
- **No clock, no half-hour.** Energy recorded while the charger's clock is not trusted (after a power cut, until NTP answers) is priced at peak once the clock is right.

## The half-hour log

The charger writes one line per closed half-hour to `/var/lib/ev-zero/halfhour.log`:

```
# ev-zero half-hour log v1: start kwh band rate cost flags confirmed
2026-12-02T23:30:00Z 3.712345 off-peak 0.0700 0.2599 s -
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
| confirmed | `-` | Reserved for a later version |

Read it over SSH: `sudo cat /var/lib/ev-zero/halfhour.log`. Entries older than 6 months are removed; the totals are not affected.

`ev-zero status` shows the cost settings and totals:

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
```

- `peak_rate`, `off_peak_rate` and `rates_set` are the two rates (`not set` until set) and when they were last set.
- `off_peak_window`, `six_hour_rule` and `price_band` are the standard window, the rule (`off`, or `on` with the time counted and the counting day) and the band a half-hour starting now would get (`-` while the clock is not trusted).
- `block` is the half-hour being recorded: its start and the energy so far, or `none`.
- `energy_off_peak`, `energy_peak` and `energy_untimed` are the totals over closed half-hours. Untimed energy was recorded while the clock was not trusted.
- `cost_off_peak`, `cost_peak` and `session_cost` are the cost totals and the cost of the current session, `-` while unknown.
- `halfhour_log` is the number of entries in the log and the closed half-hours still waiting to be written to it.

## Charts

See [Charging cost charts](dashboard.md#charging-cost-charts).
