# Notes for coding agents (and people)

Read this before changing anything. It is the shared rulebook for everyone working on this repo,
human or agent. If something here is wrong or missing, fix it in the same pull request.

## What this is
MeshCore TDOA: finding MeshCore nodes that have no GPS from the arrival times of their packets at
several GPS-timed receivers.

- `firmware/`: receiver firmware (PlatformIO). **Receive only: nothing may ever transmit on LoRa.**
- `console/`: `tdoad`, one Go binary that is the collector (MQTT in), the solver, the private
  admin console (`/app/`, password + TOTP) and the server for the public project page (`console/site/`).
- Public page: https://tdoa.ve7kod.ca. The live console and site run on the maintainer's machine,
  not from GitHub.

`console/README.md` and `firmware/README.md` hold the details; this file holds the rules.

## Rules that are not negotiable

**Privacy and data**
- The console holds positions of other people's radios. That data is **admin-only**. Never add
  a public endpoint, bulk export, share link, or anything that shows node positions or traffic
  without a full signed-in session.
- **Never commit data**: no databases (`*.db`), database copies, exports, logs, captures,
  screenshots of the console with real nodes, or real receiver or node positions. Use the
  simulator (`internal/sim`, `sim` rows) for examples and tests.
- **Never commit secrets**: no passwords, `*.pass`, `*.key`, broker logins, tokens,
  `tdoad.json`, `one-time-password-*`. Don't print secrets in logs, commit messages or PRs.
- Heavy analysis runs on a **copy** of a database, never on the live one.
- Don't name individuals in code, docs, commits or the site unless they asked to be named. That
  includes the person whose earlier experiments started this project: credit "earlier work"
  without a name.
- Keep this project separate from Ridgeline (the mesh analyser): its own database, its own
  service. Reading Ridgeline's public API is fine; writing TDOA data into Ridgeline is not.

**Security of the console** (see "Security, in one screen" in `console/README.md`)
- Every private route needs a full session (password **and** TOTP); keep it that way.
- Strict CSP: **no inline `<script>`, no inline `style=` attributes**, no third-party origins.
  Set styles from JS with `el.style.x = …` or classes.
- State-changing requests: JSON, same-origin `Origin`, the session's CSRF header.
- Text from the radio (node names etc.) is inserted as text, never as HTML. The front end
  builds DOM with its `h()` / `s()` helpers; don't use `innerHTML` with data.
- Map tiles are fetched by the server, never directly by the browser.
- Admin actions are written to the audit log.

**Firmware**
- Receive only. Don't add any transmit path, beacon or advert (the setup hotspot is Wi-Fi only).
- On the nRF52 (L1) never mask interrupts for long: USB dies and the board needs a
  double-tap reset.
- Timestamps come from hardware capture (ESP32-S3 MCPWM at 80 MHz, nRF52 PPI to TIMER3 at
  16 MHz), never from software time in an interrupt.
- The Station G2 must keep the SX1262's boosted receive gain **off**; the V4 has it on.
- Be honest about status: say "builds, not run on a board" until someone has run it on real
  hardware. The L1 is proven (0.1.1; 0.1.3 and 0.1.4 are the same L1 code); the V4 has run on a board
  (23 Dec 2026: setup hotspot, broker, GPS lock, packets stamped) but its timing is not yet compared with an L1.
- One version for every board: `firmware/src/version.h`. Bump it there, for all boards at once.

## Working together
- Don't push to `main`. Work on a branch, open a pull request, and have the other person (or
  their agent) review it before merging. Nothing on GitHub enforces this here, so it is up to us.
- `git pull` before you start, keep PRs small, and say in the PR what you tested and how.
- Deploying (rebuilding the live console, changing the public site) is done by the maintainer on
  the server after merge. A merge does not deploy anything.
- Licence: AGPL-3.0 (see `LICENSE`). Only add code you have the right to add. Keep third-party
  files' own licences with them, and note them in `README.md`.

## Roadmap
Where the project is going, so changes pull the same way. Update this list in the PR that moves an
item. Order is rough priority.

1. **The console runs its own broker** (Mosquitto + mosquitto-go-auth in `console/deploy/broker/`,
   reached by receivers as `wss://` through the Cloudflare tunnel). Every login and topic is checked
   by tdoad on a loopback-only port (`internal/broker`). Only receivers an admin added in the console
   can connect; each may publish only `tdoa/<id>/packets` and `tdoa/<id>/status`, never read; the
   console's collector only reads. Revoking a login stops publishing within 30 s. *Status: live since
   21 Dec 2026 (`wss://mqtt6.ve7kod.ca/mqtt`); both L1 receivers use it. Ridgeline's broker
   (publisher accounts, Ridgeline v0.30.0) stays as a fallback.*
2. **Admin approval for new receivers.** With item 1 a receiver the console doesn't know cannot
   connect at all, so adding it in the console *is* the approval. New receivers also start switched
   off (stored, not used for locations) until an admin turns them on. Still to do: a "pending" state for
   receivers people add themselves (item 3), kept out of solves until an admin approves them.
3. **Self-service receiver logins, in the console.** A signed-in owner adds their receiver and gets
   its login (shown once), as admins can now; it waits as pending until an admin approves it. Needs
   an owner account type in the console. *Status: admin-only version built (item 1).*
4. **Friendlier firmware setup.** Today the Wi-Fi boards (V4, V3, XIAO, Station G2) are set over USB
   with `set wifi.ssid …`, `set mqtt.uri …`, `set mqtt.user …`, `set mqtt.pass …`. Add a setup mode:
   the receiver starts its own Wi-Fi hotspot with a small form for Wi-Fi and broker details.
   Secrets stay write-only (never shown back). The L1 has no Wi-Fi and keeps using `forward.py`
   on a small computer such as a Pi Zero 2 W, set up with one command
   (`firmware/tools/install-forwarder.sh`). *Status: L1 installer built; setup hotspot built for the Wi-Fi boards (open, 10 minutes, BOOT held 3 s to
   reopen; `firmware/src/portal.h`). It ran on the first V4 on 23 Dec 2026 after the network scan moved to
   before the hotspot starts (0.1.4; the likely cause of the phone's requests not arriving, not proven).*
5. **Bench test with two receivers side by side.** *Status: first run done 21 Dec 2026 (two L1s
   13 m apart, 4.7 h, 1,964 shared packets; summary on `console/site/notes.html#bench-two-l1`).*
   They agree to −0.2 µs on average, about 2 µs (robust) per packet, never more than 11 µs; no
   25–40 µs lump. The error is set per packet by the radio (header and end stamps share it;
   neighbouring packets don't), so it averages away. No ~40 µs steps between header and end:
   instead, in 4–5% of packets one receiver's header-to-end interval jumps by ±9.0 µs (header
   ~4.5 µs one way, end ~4.5 µs the other), independently in each receiver. Stamping the midpoint
   of the two should cancel that, but only trims the overall spread (SD 3.5 → 3.3 µs). Still open: an
   overnight run for temperature (the outdoor unit hints at ~0.5 µs drift over 10 °C).
6. **Run the untested builds on real boards:** XIAO ESP32-S3, Station G2, Heltec V3. The V4 ran on 23 Dec 2026;
   next for it is a side-by-side timing comparison with an L1.
7. **More reference nodes.** Ten real references are marked; each needs at least two receivers
   that hear it before it calibrates anything.

Ideas, not planned: a Station G3 ESP32 pin-map build; a timing hook for the Linux Station G3.

## Build and test

Console (Go 1.26; modules are pinned in `go.sum`):

    cd console
    go vet ./... && go test ./...
    go build -o tdoad ./cmd/tdoad

End-to-end test against a **scratch** instance (never the live one): make an empty temp
directory, write a config with `"listen": ["127.0.0.1:18150"]`, `"insecureLocal": true`, and
`db`, `keyFile` and `tileCache` paths inside that directory, then:

    export TDOA_CONFIG=/tmp/x/cfg.json    # chmod 600: tdoad refuses a config others can write
    ./tdoad user add tester admin         # one-time password goes to a file next to keyFile
    ./tdoad serve -config $TDOA_CONFIG &
    python3 test/e2e.py /tmp/x            # expects PASS on every line

`test/browser-walkthrough.js` (needs `playwright-core`) clicks through the console the same way.

Firmware (PlatformIO):

    cd firmware
    pio run                               # all boards: heltec_v4, wio_l1, xiao_s3, station_g2, heltec_v3
    pio run -e station_g2                 # one board
    python3 test/test_compare.py && python3 test/test_forward.py
    g++ -std=c++17 -O2 -Isrc -o /tmp/tb test/test_timebase.cpp && /tmp/tb
    g++ -std=c++17 -O2 -Isrc -o /tmp/tp test/test_portal.cpp && /tmp/tp

Release files (`*.bin`, `*.uf2`, `*.zip`) are not committed: they go on GitHub releases and the
site's downloads list (`console/update-downloads.py` rewrites that table with sizes and SHA-256).

## Conventions
- Go: `gofmt`, standard library first, no new dependencies without a reason in the PR. SQLite is
  modernc (pure Go); schema changes go in the store's migration functions and must work on an
  existing database.
- Front end: plain JS, no framework, no build step, no CDN.
- Heat maps are painted in map (Web Mercator) space, sampling the solver's local grid: don't
  draw a local-plane grid as a lat/lon rectangle (it lands about a kilometre off).
- Calibration only trusts nodes an admin marked as references. Advertised positions are
  suggestions, never used on their own.
- Questions and answers for the public go on `console/site/notes.html`: one
  `<details class="q" id="…">` per question, newest first, with a table-of-contents entry.
- Writing for the site and docs: plain, short sentences; units with numbers; no hype.
