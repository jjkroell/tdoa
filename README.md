# MeshCore TDOA

Locating MeshCore nodes that have no GPS from the arrival times of their packets at
several GPS-disciplined receivers.

| Folder | What |
|---|---|
| [`firmware/`](firmware/) | Receiver firmware (Heltec V4, Wio Tracker L1, XIAO ESP32-S3 + Wio-SX1262), the USB/serial forwarder and comparison tools |
| [`console/`](console/) | `tdoad`: the collector, solver and private console, plus the public project page (`console/site/`) |

Working on this repo (people or coding agents): read [AGENTS.md](AGENTS.md) first.

Project page: https://tdoa.ve7kod.ca

The console holds position data about other people's nodes and is for signed-in admins only;
no data, database or configuration is kept in this repository.

## Licence
Copyright (C) 2026 the MeshCore TDOA contributors. Licensed under the GNU Affero General Public License v3.0 (`AGPL-3.0-only`), see
[LICENSE](LICENSE). Anyone may use, change and share this, but if they share a changed version, or run one as a
network service (like the console), they must make their source available under the same licence. Bundled third-party files keep their own licences: Leaflet
(`console/internal/web/app/vendor/leaflet/`, BSD-2-Clause, its LICENSE is alongside), the QR code generator by
Kazuhiko Arase (`qrcode.js`, MIT), Microsoft's `uf2conv` (`firmware/tools/uf2conv/`, MIT), and the board and
variant files under `firmware/boards/` and `firmware/variants/`, adapted from the board makers' and MeshCore's
definitions.
