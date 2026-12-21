# MeshCore TDOA

Locating MeshCore nodes that have no GPS from the arrival times of their packets at
several GPS-disciplined receivers.

| Folder | What |
|---|---|
| [`firmware/`](firmware/) | Receiver firmware (Heltec V4, Wio Tracker L1, XIAO ESP32-S3 + Wio-SX1262), the USB/serial forwarder and comparison tools |
| [`console/`](console/) | `tdoad`: the collector, solver and private console, plus the public project page (`console/site/`) |

Project page: https://tdoa.ve7kod.ca

The console holds position data about other people's nodes and is for signed-in admins only;
no data, database or configuration is kept in this repository.
