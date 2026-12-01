# ESPHome native API protocol definition (pinned)

These are unmodified copies of the ESPHome API protocol files:

| File | Source URL | SHA-256 |
|---|---|---|
| `api.proto` | https://raw.githubusercontent.com/esphome/esphome/2025.7.5/esphome/components/api/api.proto | `1d4541f65dc05644775cac967850e3532e120a5c7c0af6a3422538f0b432aeed` |
| `api_options.proto` | https://raw.githubusercontent.com/esphome/esphome/2025.7.5/esphome/components/api/api_options.proto | `88293d8b039818c652ac87cfed996c9fe1d9439bd073731fcb81eab94e118a7b` |

- Tag: `2025.7.5`, commit `68c0aa4d6dfd73acfd2214de08ab9482e7d1c9f8`. Fetched 2026-11-28.
- Licence: **MIT**, `Copyright (c) 2019 ESPHome`. ESPHome's LICENSE puts only `.c .cpp .h .hpp .tcc .ino` files under GPLv3; "all other parts of this codebase", which includes these `.proto` files (no file headers), are MIT. See https://github.com/esphome/esphome/blob/2025.7.5/LICENSE.

## Why this tag

`2025.7.5` is the newest release whose `HelloResponse` reports API **1.10**, the version EV-Zero
reports. The reported version comes from `api_connection.cpp`
(`resp.api_version_minor = ...`). Checked tags:

| ESPHome release | API version |
|---|---|
| 2024.2.0 – 2024.3.0 | 1.9 |
| 2024.4.0 – 2025.7.5 | 1.10 |
| 2025.8.0 – 2025.10.0 | 1.12 |
| 2025.11.0 – 2025.12.0 | 1.13 |
| 2026.1.0 | 1.14 |

Message IDs and field numbers are append-only across versions. Newer releases add fields and
messages but do not renumber them, so this file stays valid for the subset EV-Zero uses. Newer
clients may send fields this file doesn't list (for example new `HelloRequest` fields). EV-Zero's
decoder must skip unknown fields of every wire type.
