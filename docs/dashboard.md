# Home Assistant dashboard

One card for the charger, made only of Home Assistant's built-in cards:

- **Status:** what the charger is doing, for example `Charging` or `Plugged in · charges from 22:00`
  ([SPEC §9.6.1](SPEC.md#961-status)).
- **Charge mode:** Off, On, Timer and Smart as four buttons.
- **Boost:** tap to supply power now in Timer or Smart mode. It turns itself off (see [Smart mode](smart-mode.md)).
- **Timers:** tap **Timer 1** or **Timer 2** to turn it on or off, and **From** or **To** to change the time.
- **Session energy**, **charging power** over the last 12 hours, and **energy per day** over the last 14 days.

Diagnostics and settings, such as the randomised start delay, voltage correction and Restart, stay on the device
page.

## Add the card

1. Open a dashboard, select the pencil (**Edit dashboard**), then **Add card → Manual**.
2. Replace the editor's contents with the YAML below, then **Save**.

The entity ids assume the device is called **EO Mini Pro 2** and has no area. If it is in an area, Home
Assistant puts the area's name first: in an area called Driveway, `select.eo_mini_pro_2_charge_mode`
becomes `select.driveway_eo_mini_pro_2_charge_mode`. Check the ids under **Tools → States** (called **Developer tools** in older versions) and
change every `eo_mini_pro_2_` in the YAML to match.

```yaml
type: vertical-stack
cards:
  - type: tile
    entity: sensor.eo_mini_pro_2_status
    name: EV charger
  - type: tile
    entity: select.eo_mini_pro_2_charge_mode
    name: Charge mode
    icon: mdi:tune-variant
    hide_state: true
    features:
      - type: select-options
        style: buttons
        options:
          - "Off"
          - "On"
          - "Timer"
          - "Smart"
  - type: tile
    entity: switch.eo_mini_pro_2_boost
    name: Boost
    tap_action:
      action: toggle
  - type: conditional
    conditions:
      - condition: state
        entity: select.eo_mini_pro_2_charge_mode
        state: Smart
    card:
      type: entities
      title: Dispatch plan
      entities:
        - entity: sensor.eo_mini_pro_2_dispatch_windows
          name: Slots held
        - entity: sensor.eo_mini_pro_2_next_dispatch_start
          name: Next slot starts
        - entity: sensor.eo_mini_pro_2_next_dispatch_end
          name: Next slot ends
  - type: grid
    columns: 3
    square: false
    cards:
      - type: tile
        entity: switch.eo_mini_pro_2_timer_1_enabled
        name: Timer 1
        tap_action:
          action: toggle
      - type: tile
        entity: time.eo_mini_pro_2_timer_1_start
        name: From
      - type: tile
        entity: time.eo_mini_pro_2_timer_1_end
        name: To
      - type: tile
        entity: switch.eo_mini_pro_2_timer_2_enabled
        name: Timer 2
        tap_action:
          action: toggle
      - type: tile
        entity: time.eo_mini_pro_2_timer_2_start
        name: From
      - type: tile
        entity: time.eo_mini_pro_2_timer_2_end
        name: To
  - type: tile
    entity: sensor.eo_mini_pro_2_session_energy
    name: Session energy
  - type: history-graph
    title: Charging power
    hours_to_show: 12
    entities:
      - entity: sensor.eo_mini_pro_2_charging_power
        name: Power
  - type: statistics-graph
    title: Energy per day
    entities:
      - sensor.eo_mini_pro_2_total_energy
    stat_types:
      - change
    period: day
    chart_type: bar
    days_to_show: 14
    hide_legend: true
```

`"Off"` and `"On"` are quoted, because YAML reads them unquoted as false and true.

The **Dispatch plan** block only shows in Smart mode and needs **Dispatch Windows**, **Next Dispatch Start** and **Next Dispatch End** enabled; delete it if you do not use Smart mode.

## Charging cost charts

These charts use the external statistics written by [History backfill](charging-cost.md#history-backfill) (`ev_zero:*`), so charging during a Wi-Fi or Home Assistant outage shows on the right days and hours without reconnect spikes. Do **not** mix `ev_zero:*` with the live `sensor.eo_mini_pro_2_*` off-peak/peak sensors in the same card, so blocks are never counted twice. (`sensor.eo_mini_pro_2_total_energy` in the main card above remains the live lifetime meter.)

Needs the **Session Cost**, **Price Band**, and **Next Backfill Block** entities enabled, plus the backfill automation; see [Charging cost](charging-cost.md).

```yaml
type: vertical-stack
cards:
  - type: grid
    columns: 2
    square: false
    cards:
      - type: tile
        entity: sensor.eo_mini_pro_2_session_cost
        name: Session cost
      - type: tile
        entity: sensor.eo_mini_pro_2_price_band
        name: Price band
  - type: statistics-graph
    title: Charging energy per day
    entities:
      - entity: ev_zero:off_peak_energy
        name: Off-peak
      - entity: ev_zero:peak_energy
        name: Peak
    stat_types:
      - change
    period: day
    chart_type: bar
    days_to_show: 14
  - type: statistics-graph
    title: Charging cost per day
    entities:
      - entity: ev_zero:off_peak_cost
        name: Off-peak
      - entity: ev_zero:peak_cost
        name: Peak
    stat_types:
      - change
    period: day
    chart_type: bar
    days_to_show: 14
```

A total cost per day is the sum of the two bars; add a Home Assistant *Combine the state of several sensors* helper if you want it as one number.

## Different times on different days

EV-Zero's two timers repeat every day. EO's original app had a weekly schedule; to get one, let a Home
Assistant automation change the timer times once a day. The times are stored on the charger, so charging
still follows the last times set if Home Assistant is offline; only the next day's change is missed.

This example charges from 00:30 to 05:30 on weeknights, and from 23:30 to 07:30 on Friday and Saturday
nights. It runs at midday, outside both windows, so it never changes a window that is in progress. Add it
under **Settings → Automations & scenes → Create automation → ⋮ → Edit in YAML**, and change the entity
ids as for the card above.

```yaml
alias: EV charger weekly timer
triggers:
  - trigger: time
    at: "12:00:00"
actions:
  - choose:
      - conditions:
          - condition: time
            weekday: [fri, sat]
        sequence:
          - action: time.set_value
            target:
              entity_id: time.eo_mini_pro_2_timer_1_start
            data:
              time: "23:30:00"
          - action: time.set_value
            target:
              entity_id: time.eo_mini_pro_2_timer_1_end
            data:
              time: "07:30:00"
    default:
      - action: time.set_value
        target:
          entity_id: time.eo_mini_pro_2_timer_1_start
        data:
          time: "00:30:00"
      - action: time.set_value
        target:
          entity_id: time.eo_mini_pro_2_timer_1_end
        data:
          time: "05:30:00"
  - action: switch.turn_on
    target:
      entity_id: switch.eo_mini_pro_2_timer_1_enabled
mode: single
```

The charge mode must be **Timer** for the windows to apply. To skip charging on some days instead, use
`switch.turn_off` on `switch.eo_mini_pro_2_timer_1_enabled` for those days. This syntax (`triggers:`,
`trigger: time`, `action:`) needs Home Assistant 2024.10 or later.
