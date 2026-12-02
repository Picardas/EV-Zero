# Home Assistant dashboard

One card for the charger, made only of Home Assistant's built-in cards:

- **Status:** what the charger is doing, for example `Charging` or `Plugged in · charges from 22:00`
  ([SPEC §9.6.1](SPEC.md#961-status)).
- **Charge mode:** Off, On and Timer as three buttons.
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
