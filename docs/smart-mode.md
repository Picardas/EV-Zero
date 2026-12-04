# Smart mode

Smart mode charges the car inside the charging slots your energy supplier plans, for example the slots of Intelligent Octopus Go. Home Assistant passes the slots to the charger as a list of start and end times. The charger switches power on at a slot's start and off at its end, and uses each slot once.

The mode is supplier-neutral: the charger only knows start and end times. This page shows the set-up for Intelligent Octopus Go with the BottlecapDave Octopus Energy integration.

The charger holds the list itself and follows it when Home Assistant or Wi-Fi is down. With no slot held it follows its timers, as in Timer mode.

Smart is only the name of the mode. It does not make the charger a smart charge point under the Regulations; see [limitations](limitations.md).

## What you need

- Home Assistant 2024.10 or later with the charger added ([install.md](install.md#5-add-it-to-home-assistant)).
- The Octopus Energy integration, with the intelligent device set up.
- These entities, enabled on the charger's device page (they are disabled by default): **Dispatch Windows**, **Next Dispatch Start**, **Next Dispatch End** and **Dispatches Last Received**.

## Placeholders

The automations below contain placeholders. Replace each one throughout, before you save the automation.

| In the YAML | Replace with | Where to find it |
|---|---|---|
| `DEVICEID` | the id of your Octopus intelligent device | the middle of `binary_sensor.octopus_energy_<this part>_intelligent_dispatching`, under **Developer tools → States** |
| `SERIAL_MPAN` | your meter serial and MPAN, as the integration writes them | the middle of `sensor.octopus_energy_electricity_<this part>_current_rate` |
| `eo_mini_pro_2_` | the start of your charger's entity ids | unchanged unless the charger is in an area (see [dashboard.md](dashboard.md)) |
| `esphome.ev_zero_set_dispatches` | the charger's action | always this name; listed under **Developer tools → Actions** once the charger is added |
| `notify.mobile_app_YOUR_PHONE` | your notification action | **Developer tools → Actions**, type `notify.` |

## Octopus integration settings

These notes are for the Octopus Energy integration by BottlecapDave. Option names are the
integration's at the time of writing; if yours differ, see its documentation.

- Set up the **intelligent device** in the integration, so that
  `binary_sensor.octopus_energy_DEVICEID_intelligent_dispatching` exists. With the car plugged in and a
  charge planned, its `planned_dispatches` attribute lists the slots (**Developer tools → States**).
- Leave **manual refresh of intelligent dispatches** off. With it on, the plan reaches Home Assistant, and
  so the charger, only when you refresh it yourself.
- **Intelligent rates mode** changes only the integration's own rate sensors. It does not change what is
  sent to the charger.
- Smart charging must be on at Octopus (`switch.octopus_energy_DEVICEID_intelligent_smart_charge`), and
  the car, not the charger, stays the device Octopus controls. EV-Zero only allows or blocks power.
- In Smart mode leave the charger's timers set to your off-peak window if you want the car to charge
  overnight when no plan arrives.

## Send the plan to the charger

Replace `DEVICEID` and `eo_mini_pro_2_` as in the table above. Add it under **Settings → Automations & scenes → Create automation → ⋮ → Edit in YAML**, after replacing the placeholders. Keep the `alias` as it is.

```yaml
alias: EV charger send dispatch plan
description: Sends Octopus's planned dispatches to the charger for Smart mode.
mode: queued
max: 5
triggers:
  # The plan changed.
  - trigger: state
    entity_id: binary_sensor.octopus_energy_DEVICEID_intelligent_dispatching
    attribute: planned_dispatches
  # The charger came back.
  - trigger: state
    entity_id: sensor.eo_mini_pro_2_status
    from: unavailable
  # Slow repeat.
  - trigger: time_pattern
    minutes: "/15"
  - trigger: homeassistant
    event: start
variables:
  # The same two ids as in the triggers above (a trigger cannot read a variable).
  dispatching: binary_sensor.octopus_energy_DEVICEID_intelligent_dispatching
  charger_status: sensor.eo_mini_pro_2_status
  # How the integration may mark a bump charge, in upper case.
  bump_marks: ["BOOST", "BUMP-CHARGE", "BUMP_CHARGE"]
  utc: "%Y-%m-%dT%H:%M:%SZ"
  # The 16 soonest slots that have not ended, without bump charges, as [start, end] pairs in UTC.
  # A slot whose times cannot be read is left out.
  windows: >-
    {% set ns = namespace(w=[]) %}
    {% for d in state_attr(dispatching, 'planned_dispatches') or [] %}
      {% set s = d.get('start') | string | as_datetime(none) %}
      {% set e = d.get('end') | string | as_datetime(none) %}
      {% set bump = (d.get('source') | string | upper) in bump_marks
                    or (d.get('type') | string | upper) in bump_marks %}
      {% if s and e and not bump and as_timestamp(e | as_local) > as_timestamp(now()) %}
        {% set ns.w = ns.w + [[as_timestamp(s | as_local) | timestamp_custom(utc, false),
                               as_timestamp(e | as_local) | timestamp_custom(utc, false)]] %}
      {% endif %}
    {% endfor %}
    {{ (ns.w | sort)[:16] }}
conditions:
  # Never send an empty list just because Octopus or the charger is unreachable, or because the plan
  # is not loaded yet (Home Assistant starting, the integration reloading).
  - condition: template
    value_template: >-
      {{ states(dispatching) in ['on', 'off']
         and state_attr(dispatching, 'planned_dispatches') is not none
         and states(charger_status) not in ['unavailable', 'unknown'] }}
actions:
  - action: esphome.ev_zero_set_dispatches
    data:
      starts: "{{ windows | map('first') | list }}"
      ends: "{{ windows | map('last') | list }}"
```

Check the automation's trace after its first run.

The charger accepts at most 16 slots; the automation sends the 16 soonest. A refused list is reported only in the charger's log, so watch **Dispatch Windows**.

- The charger replaces its list with what it is sent; sending the same list again changes nothing and writes nothing to its SD card.
- The charger gives Home Assistant no answer. To see that a list arrived, watch **Dispatch Windows** and **Dispatches Last Received**.
- Bump-charge slots are not sent: the charger's Boost switch covers them (next section). A slot whose times cannot be read is left out; if none can be read the charger is sent an empty list and follows its timers.
- Nothing is sent while the Octopus sensor has no `planned_dispatches` attribute, as can happen while Home Assistant starts or the integration reloads. The charger keeps the plan it holds.
- For a test without Octopus, run the action by hand under **Developer tools → Actions**:

```yaml
action: esphome.ev_zero_set_dispatches
data:
  starts:
    - "2030-01-01T23:30:00+00:00"
  ends:
    - "2030-01-02T05:30:00+00:00"
```

and clear the list with two empty lists (`starts: []`, `ends: []`).

## Link bump charge and Boost

Replace `DEVICEID` and `eo_mini_pro_2_` as in the table above. Add it under **Settings → Automations & scenes → Create automation → ⋮ → Edit in YAML**, after replacing the placeholders. Keep the `alias` as it is.

```yaml
alias: EV charger link bump charge and Boost
description: In Smart mode, keeps Octopus's bump charge and the charger's Boost switch in step.
mode: queued
max: 4
triggers:
  # Only a real change between on and off. A change to or from unavailable or unknown (the charger or
  # Octopus reconnecting) never switches the other side.
  - trigger: state
    entity_id:
      - switch.octopus_energy_DEVICEID_intelligent_bump_charge
      - switch.eo_mini_pro_2_boost
    from:
      - "on"
      - "off"
    to:
      - "on"
      - "off"
variables:
  # The same two ids as in the trigger above (a trigger cannot read a variable).
  bump: switch.octopus_energy_DEVICEID_intelligent_bump_charge
  boost: switch.eo_mini_pro_2_boost
  charge_mode: select.eo_mini_pro_2_charge_mode
  other: "{{ boost if trigger.entity_id == bump else bump }}"
conditions:
  # Linked in Smart mode only, in both directions.
  - condition: template
    value_template: "{{ is_state(charge_mode, 'Smart') }}"
  # Act only on a real change, and only if the other switch is known and differs, so the two cannot
  # chase each other.
  - condition: template
    value_template: >-
      {{ trigger.from_state.state != trigger.to_state.state
         and states(other) in ['on', 'off'] and states(other) != trigger.to_state.state }}
actions:
  - action: "switch.turn_{{ trigger.to_state.state }}"
    target:
      entity_id: "{{ other }}"
```

Check the automation's trace after its first run.

- The two switches are linked only while the charge mode is Smart. In Timer, On and Off nothing is switched in either direction.
- A switch that becomes unavailable and comes back (the charger or Home Assistant restarting, Wi-Fi dropping) changes nothing on the other side. After a charger restart Boost is off while a bump charge may still be on at Octopus: switch either one to bring them back in step.
- Leaving Smart mode ends Boost on the charger. The bump charge is not linked outside Smart mode, so it may stay on at Octopus: check it in the Octopus app.
- Switching to Smart while a bump charge is already on does not turn Boost on; switch either one.
- If Octopus refuses the bump charge (for example because it does not see the car as plugged in), its switch goes back to off and this automation then switches Boost off too. Use Boost without this automation if you want it regardless of Octopus.
- A bump charge is billed at the normal rate for the time of day.

## Tell me when there is no plan

Replace `eo_mini_pro_2_` and `YOUR_PHONE` as in the table above. Add it under **Settings → Automations & scenes → Create automation → ⋮ → Edit in YAML**, after replacing the placeholders. Keep the `alias` as it is.

```yaml
alias: EV charger no plan
description: Smart mode, car plugged in, and the charger has held no dispatch plan for 30 minutes.
mode: single
triggers:
  - trigger: template
    value_template: >-
      {{ is_state('select.eo_mini_pro_2_charge_mode', 'Smart')
         and is_state('binary_sensor.eo_mini_pro_2_vehicle_connected', 'on')
         and states('sensor.eo_mini_pro_2_dispatch_windows') | int(-1) == 0 }}
    for:
      minutes: 30
actions:
  - action: notify.mobile_app_YOUR_PHONE
    data:
      title: EV charger
      message: >-
        Smart mode has had no charging plan for 30 minutes. The charger is following its timers
        (status: {{ states('sensor.eo_mini_pro_2_status') }}).
```

Check the automation's trace after its first run.

Change `minutes: 30` to taste. It needs **Dispatch Windows** enabled. It does not fire while the charger is unreachable.

A full car that Octopus plans nothing for also gives one notification.

## Charge cap

Replace `DEVICEID` as in the table above.

Octopus can cap how long it smart-charges in a day. The integration shows the cap as
`sensor.octopus_energy_DEVICEID_intelligent_charge_cap_hours` and turns it on or off with this action,
run from **Developer tools → Actions**:

```yaml
action: octopus_energy.set_charging_duration_capped
target:
  entity_id: switch.octopus_energy_DEVICEID_intelligent_smart_charge
data:
  is_enabled: true
```

`is_enabled: false` turns the cap off. EV-Zero does not read or use the cap.

If you price your charging on the charger, see the six-hour rule in [Charging cost](charging-cost.md).

## What happens when

| Situation | What the charger does |
|---|---|
| No plan held | With a trusted clock and no slot held, Smart mode is Timer mode: it follows the timers. |
| Home Assistant or Wi-Fi down | It keeps following the list it holds; a slot planned or cancelled meanwhile is not seen until they are back. |
| Power cut | With the clock not yet right it waits 5 minutes, then supplies power regardless until the clock is trusted again. |
| Boost | It supplies power now, in Timer and Smart mode; it ends on unplug, 5 minutes after the car stops taking power, after 12 hours, on a mode change, or when switched off, and is never saved. |
| A slot is cancelled | Home Assistant sends the new list, which replaces the old one; power follows the new list from the next check. |
| More than 16 slots | The charger refuses a list of more than 16 slots and keeps the list it holds; the automation sends the 16 soonest. |
| The mode is changed | Boost ends; the held list is kept and used again in Smart mode, and it decides nothing in other modes. |

## Checking it

`ev-zero status` (run on the charger) ends with these lines in Smart mode:

```
boost:              off
smart_plan:         dispatch list
dispatches:         1
list_received:      2030-01-01T18:00:00Z
dispatch_1:         2030-01-01T23:30:00Z/2030-01-02T05:30:00Z
```

`smart_plan` is `-` outside Smart mode, and otherwise `waiting for clock`, `timer fallback` or `dispatch list`.

To test without Home Assistant, send a list by hand on the charger, then clear it:

```
ev-zero dispatch 2030-01-01T23:30:00Z/2030-01-02T05:30:00Z
ev-zero dispatch clear
```
