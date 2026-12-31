# MeshCore TDOA receiver

Firmware that listens to MeshCore packets and stamps each one with GPS time. It never transmits on LoRa.
Five boards are supported: the four below, and the Heltec V3 with a GPS module wired by hand
([below](#heltec-v3-adding-the-gps)).

| | Heltec WiFi LoRa 32 V4 + L76K module | Seeed Wio Tracker L1 (any model: Lite, standard, Pro, E-Ink) | Seeed XIAO ESP32-S3 + Wio-SX1262 kit + a GPS module | B&Q Station G2 + a Grove GPS module |
|---|---|---|---|---|
| source | `src/main_v4.cpp`, env `heltec_v4` | `src/main_l1.cpp`, env `wio_l1` | `src/main_v4.cpp`, env `xiao_s3` (same program as the V4, other pins) | `src/main_v4.cpp`, env `station_g2` (same program, other pins, boosted gain off) |
| GPS pulse | GPIO41 via the GNSS connector, no mod | **one wire: TP14 -> J6 P0.29** (see below) | **GPS module wired by hand**: PPS -> D0 (see below) | GPS on the Grove socket **plus one PPS wire** -> GPIO16 (see below) |
| timer | 80 MHz (12.5 ns a tick) | 16 MHz (62.5 ns a tick) | 80 MHz (12.5 ns a tick) | 80 MHz (12.5 ns a tick) |
| output | USB, and Wi-Fi/MQTT | USB only: run `tools/forward.py` on a Pi at the site | USB, and Wi-Fi/MQTT | USB, and Wi-Fi/MQTT |
| flash file | `tdoa-receiver-0.1.5-v4-full.bin` | `tdoa-receiver-0.1.5-l1.uf2` | `tdoa-receiver-0.1.5-xiao-s3-full.bin` | `tdoa-receiver-0.1.5-station-g2-full.bin` |

**All boards share one version number (`src/version.h`), now 0.1.5.**

**Status: the L1 version (0.1.1; 0.1.3 to 0.1.5 are the same L1 code) has run on a real board (an L1 Lite, 20 Dec 2026): GPS lock, timing pulse
accepted every second, every packet stamped at both header and end; three L1s now run. The V4 ran on a real board on 23 Dec 2026
(0.1.3 + the 0.1.4 hotspot fix): flashing, setup hotspot, broker login, GPS lock and timing pulse on GPIO41, packets stamped. The XIAO,
Station G2 and V3 versions have not run on a board yet; all build.**

## Build and flash
    ~/.platformio/penv/bin/pio run -e heltec_v4 -t upload --upload-port /dev/ttyACM0
    ~/.platformio/penv/bin/pio run -e wio_l1   -t upload --upload-port /dev/ttyACM0
    ~/.platformio/penv/bin/pio run -e xiao_s3  -t upload --upload-port /dev/ttyACM0
    ~/.platformio/penv/bin/pio run -e station_g2 -t upload --upload-port /dev/ttyACM0
    ~/.platformio/penv/bin/pio run -e heltec_v3 -t upload --upload-port /dev/ttyUSB0
XIAO: or write `tdoa-receiver-0.1.5-xiao-s3-full.bin` at address 0x0 the same way. If it will not take a flash,
hold BOOT while plugging in USB.
G2: or write `tdoa-receiver-0.1.5-station-g2-full.bin` at address 0x0 the same way (hold the program button while
plugging in if it will not connect).
V3: or write `tdoa-receiver-0.1.5-v3-full.bin` at address 0x0 the same way. Its USB goes through a
USB-serial chip (CP2102), so it appears as `/dev/ttyUSB0` (Windows: a COM port; may need the CP210x driver).
V4: or write `tdoa-receiver-0.1.5-v4-full.bin` at address 0x0 with any ESP32-S3 flasher (this erases saved settings).
After a web flash (esptool-js), press RST once: the ESP32-S3 boards do not always restart by themselves after
"Hard resetting via RTS pin". The firmware uses no screen or LED on the V4, so the setup hotspot is the sign it runs.
L1: or double-tap reset so a USB drive appears and copy `tdoa-receiver-0.1.5-l1.uf2` onto it. This replaces
MeshCore; copy a MeshCore .uf2 back the same way to undo.
Attach the LoRa antenna before powering up.

## XIAO ESP32-S3: adding the GPS
The kit has no GPS. Add any small module whose **PPS** (timing pulse) pin is brought out at 3.3 V logic, for
example an L76K or ATGM336H board (check PPS is a real pin, not just an LED). Wire it to the XIAO:

| GPS module | XIAO | |
|---|---|---|
| PPS | D0 (GPIO1) | captured in hardware, like the V4 |
| TX | D7 (GPIO44) | NMEA at 9600 baud |
| RX | D6 (GPIO43) | optional |
| VCC / GND | 3V3 / GND | check the module takes 3.3 V |

The radio pins come from MeshCore's `xiao_s3_wio` board definition (NSS 41, DIO1 39, RESET 42, BUSY 40, SCK 7,
MISO 8, MOSI 9, RX enable 38, DIO2 drives the RF switch, TCXO 1.8 V). There is no status LED: GPIO21 is shared
with the kit's button. Settings, Wi-Fi/MQTT and output are exactly as on the V4; `hw` in the status reads
`XIAO ESP32-S3 + Wio-SX1262`.

## Station G2: adding the GPS
The G2 has a Grove socket for an optional GPS, but the socket has no timing-pulse line, so the PPS needs one
extra wire. Use a GPS module that takes 3.3 V and brings PPS out as a real pin.

| GPS module | Station G2 | |
|---|---|---|
| TX | Grove socket, GPIO7 | NMEA at 9600 baud |
| RX | Grove socket, GPIO15 | optional |
| VCC / GND | Grove socket | check the module takes the socket's voltage |
| PPS | **GPIO16**, by hand | or any of 1 2 8 9 10 17 18 39 40 41 42: `set pps.pin N`, then `reboot` |

Check against the G2's schematic which of those pads you can reach before soldering. GPIO35-37 belong to the
PSRAM; the radio, OLED (5, 6) and button (38) pins are taken. Radio pins from MeshCore's `station_g2` (they match
Meshtastic's): NSS 11, DIO1 48, RESET 21, BUSY 47, SCK 12, MISO 14, MOSI 13, DIO2 drives the RF switch,
TCXO 1.8 V. The SX1262's boosted receive gain is **off** in this build (the G2 has its own receive amplifier and
MeshCore says it must be off on this board); `radio.lna` does nothing here. `hw` in the status reads `Station G2`.

## Heltec V3: adding the GPS
Same program as the V4, with the V3's pins: the radio wiring is the same as the V4's (from MeshCore's
`heltec_v3`: NSS 8, SCK 9, MOSI 10, MISO 11, RESET 12, BUSY 13, DIO1 14, DIO2 drives the RF switch, TCXO
1.8 V), without the V4's front-end chip. The V3 has no GNSS connector, so wire a GPS module by hand. Use one
that takes 3.3 V and brings PPS out as a real pin (an L76K or ATGM336H board, for example).

| GPS module | Heltec V3 | |
|---|---|---|
| TX | GPIO47 | NMEA at 9600 baud (the pin MeshCore uses for a V3 GPS) |
| RX | GPIO48 | optional |
| VCC / GND | **Ve** (switched 3.3 V, turned on by the firmware) or 3V3, and GND | |
| PPS | **GPIO33** | or any of 2 4 5 6 7 26 33 34 38 39 40 41 42: `set pps.pin N`, then `reboot` |

47, 48, 33 and 26 sit together on the same header. Not offered for PPS: strapping pins (0 3 45 46), USB (19 20),
the USB-serial UART (43 44), the OLED (17 18 21), LED 35, Vext 36 and the battery divider (1 37).
`hw` in the status reads `Heltec V3`. The setup hotspot works as on the V4 (BOOT is the PRG button).

## L1: the one-wire mod
The L76KB's timing pulse (1PPS) only goes to test pad **TP14**. Solder a short thin wire from TP14 to the
**P0.29** pin of the 8-pin "User Interface" header **J6** (or to P0.02 and `set pps.pin 2`). Check the pin with a
meter against the schematic before soldering the first board. Nothing else changes. Without the wire the board
still receives, but `pulses` stays 0 and no packets are reported. The GPS antenna must be attached.
All L1 models carry the same L76K GPS. A brand-new GPS has no stored satellite data: give it a view of the sky
for its first fix. The timing pulse only starts once it has a fix.
Settings are the same as the V4 except there is no Wi-Fi/MQTT, and there is an extra `pps.pin` (29 or 2).
Troubleshooting commands: `probe` (activity on the PPS pin and both GPS data lines for 3 s), `gps` (5 s of raw
GPS output), `gpscmd <body>` (send a command to the GPS; checksum added), `gpsreset`, `wake0`/`wake1`.
Status also shows `gpsbytes`, `nmea`, `nmeabad` and `lastper` (ticks in the last second).
`per` is about 16,000,000 on the L1. Status adds `hfxo` (crystal clock running, must be true) and `hfxofix`
(times the crystal had to be restarted, normally only after USB was unplugged).

## Site computer (L1, or a V4 without Wi-Fi)
On the computer the receiver is plugged into (a Raspberry Pi is enough), from a copy of this repository:

    firmware/tools/install-forwarder.sh --id rx1 --broker wss://host:443/mqtt

It asks for the password (never put on the command line), finds the L1 on USB, sets the board's id to
match the login, installs pyserial and paho-mqtt in `~/tdoa-forwarder/venv`, stores the password in
`~/tdoa-forwarder/rx1.pass` (mode 600), and runs `forward.py` as the systemd user service
`tdoa-forward-rx1` that starts at boot. It finishes by checking that the broker accepted the login.
Run it again to change the password or broker. It refuses if something else already has the board
open. Its log is `~/tdoa-forwarder/forward.log`. Other boards or ports: `--port`; testing:
`--no-service`; `--help` for the rest. If `loginctl enable-linger` needs root, it prints the command.

By hand instead:

    pip install pyserial paho-mqtt
    tools/forward.py --port /dev/ttyACM0 --broker wss://host:443/mqtt --user rx1 --pass-file rx1.pass --log rx1.jsonl

Same topics as the V4. `--log` keeps a local copy of everything so nothing is lost while the network is
down. It reports `broker: connected`, `broker: login refused` or `broker: cannot reach` on stderr.

## Set up from a phone: the setup hotspot (Wi-Fi boards, firmware 0.1.3 and later)
A board with no Wi-Fi saved opens an **open** Wi-Fi hotspot named `TDOA-<id>` for 10 minutes. Join it from a
phone: some phones open the setup page by themselves; otherwise browse to `http://192.168.4.1`. No hotspot after
flashing: press RST once. It lists the networks it can hear
and takes the Wi-Fi password, the receiver id, the broker address (filled in) and the broker password from the
console, then restarts and joins the network. The hotspot also opens when **BOOT is held for 3 s** while the
board runs (holding it while powering up starts the flasher instead), on the USB command `setup`, and once per
boot when the saved Wi-Fi cannot be reached: about 1 minute after power-up if it has not joined yet (a new site), or
10 minutes after losing a network it had joined. It always closes after 10 minutes.
- Passwords are write-only: the page never shows them; a blank field keeps the saved one.
- The page shows health only (Wi-Fi, broker, GPS lock, satellites, pulses, packets), never the position.
- Someone nearby could join the open hotspot in those 10 minutes, but without a broker login from the console
  they cannot send data to it. It is Wi-Fi only; nothing transmits on LoRa.
- While the saved Wi-Fi is missing the page says why (not found, password refused).
- Run on a V4 with a phone (31 Dec 2026); not yet on the V3, XIAO or Station G2.

Status on the Wi-Fi boards (0.1.5 and later) also shows `gpsbytes`, `nmea`, `nmeabad` (0 bytes = GPS has no power or is
wired wrong; bytes but no fix = no sky), `reset` (why it last started: power on, restart, brownout, crash, watchdog,
reset pin, other), `boots` (starts since the settings were erased) and, on the V4 and V3, `batt` (battery volts; without
a battery it reads the charger's output, so ignore it).

## Set up over USB (115200 baud)
    set id rx1
    set wifi.ssid MyNetwork        optional: USB alone is enough for the bench test
    set wifi.pass ...
    set mqtt.uri mqtts://host:8883 also mqtt://, ws://, wss://
    set mqtt.user ... / set mqtt.pass ...
    reboot
The broker address, username and password come from the console: an admin adds the receiver
(Receivers → Add receiver…) and gets its login, shown once, with these exact commands filled in.
The username is the receiver's id, so `set id` must match it. Status messages are never retained
on the broker (they carry the GPS position).
`show` lists settings (passwords hidden), `status` prints health, `setup` opens the hotspot. Radio defaults: 909.0 MHz, BW 62.5, SF7, CR5.
The LED blinks once a second when GPS time is locked; packets are only reported while it is.

## Output: one JSON line per packet on USB, and on MQTT topic `tdoa/<id>/packets`
| field | meaning |
|---|---|
| sec, ns | UTC time the packet ended |
| hsec, hns | UTC time its header was decoded (missing if not caught) |
| per | clock ticks in that GPS second; 80,000,000 (V4) or 16,000,000 (L1) = perfect clock |
| fe | frequency error reported by the radio, Hz |
| snr, rssi, tc | signal, and processor chip temperature (C) |
| raw | packet bytes, hex |

Status goes to `tdoa/<id>/status` every 30 s and **includes the receiver's GPS position**, so keep that topic private.
Useful counters: `badpps` (irregular pulses), `badsec` (GPS time jumped), `noedge`, `untimed`, `dropped`.

## Bench test
1. Put 2-3 units side by side (a mix of V4 and L1 is fine, and measures the difference between them) near a window, each with its own antennas. Wait for the LED to blink.
2. `tools/collect.py bench.jsonl /dev/ttyACM0 /dev/ttyACM1 /dev/ttyACM2` (needs pyserial) for several hours.
3. Warm ONE unit gently for 15 minutes, then let it cool.
4. `tools/compare.py bench.jsonl`. Every offset should be near 0.
   "follows fe" near 33 ns/Hz means frequency error is leaking into time. A second hump in the histogram means
   the radio itself causes the double peak seen in the earlier field tests.

## Tests
    g++ -std=c++17 -o /tmp/tt test/test_timebase.cpp && /tmp/tt
    python3 test/test_compare.py
    python3 test/test_forward.py
