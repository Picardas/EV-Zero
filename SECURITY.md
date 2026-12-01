# Security policy

## Reporting a vulnerability

Please **don't open a public issue** for security problems. Use GitHub's private vulnerability reporting
instead: **Security → Report a vulnerability** on this repository.

Include what you found, how to reproduce it, and the version (`ev-zero version`). You should get an
acknowledgement within 14 days. EV-Zero is a hobby project, so fixes are best effort.

## Supported versions

Only the latest release is supported.

## Scope

In scope:
- the EV-Zero daemon and CLI;
- its ESPHome API (Noise) implementation;
- the control socket;
- the installer and systemd units, including the reboot helper that the Home Assistant Restart button uses.

Out of scope:
- EO's controller board and its firmware;
- Raspberry Pi OS;
- Home Assistant itself.
