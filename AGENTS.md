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
- Receive only. Don't add any transmit path, beacon or advert.
- On the nRF52 (L1) never mask interrupts for long: USB dies and the board needs a
  double-tap reset.
- Timestamps come from hardware capture (ESP32-S3 MCPWM at 80 MHz, nRF52 PPI to TIMER3 at
  16 MHz), never from software time in an interrupt.
- The Station G2 must keep the SX1262's boosted receive gain **off**; the V4 has it on.
- Be honest about status: say "builds, not run on a board" until someone has run it on real
  hardware. Only the L1 (0.1.1) has been proven so far.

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

1. **Receivers publish through Ridgeline's broker** (mqtt2.ve7kod.ca, `wss://`), not the stand-in
   broker on the console's machine. Ridgeline gets a *publisher* account type: write-only, its own
   `tdoa/<id>/…` topic only, no reading of mesh traffic. The console gets a read-only
   `tdoa-collector` login limited to `tdoa/#`. TDOA data only passes through: Ridgeline does not
   store it. *Status: DONE 21 Dec 2026 (Ridgeline v0.30.0). The console reads as `tdoa-collector` and the
   first L1 publishes as `rx-C68C95` through `wss://mqtt2.ve7kod.ca:443/mqtt`; the ACL limits were
   tested live. Accounts are added by hand in Ridgeline's config for now (item 3 changes that).*
2. **New receivers need admin approval.** A receiver seen for the first time arrives disabled and
   is left out of every solve and calibration until an admin approves it in the console. One bad or
   misconfigured receiver can drag every position off, so this must be in place before item 3.
   *Status: not built (today new receivers are enabled straight away).*
3. **Self-service receiver logins.** A signed-in Ridgeline user can add a TDOA receiver from their
   account page and gets a receiver id and password, shown once; they can reset or remove it.
   Logins are publisher accounts as in item 1. *Status: not built.*
4. **Friendlier firmware setup.** Today the Wi-Fi boards (V4, XIAO, Station G2) are set over USB
   with `set wifi.ssid …`, `set mqtt.uri …`, `set mqtt.user …`, `set mqtt.pass …`. Add a setup mode:
   the receiver starts its own Wi-Fi hotspot with a small form for Wi-Fi and broker details.
   Secrets stay write-only (never shown back). The L1 has no Wi-Fi and keeps using `forward.py`
   on a small computer such as a Pi Zero 2 W; that needs a one-command installer. *Status: not built.*
5. **Bench test with two receivers side by side** (a second L1 is flashed). Settles which SX1262
   edge carries the ~40 µs steps seen between the header and end stamps, and how well two
   receivers agree. *Status: hardware ready, test not run.*
6. **Run the untested builds on real boards:** Heltec V4, XIAO ESP32-S3, Station G2.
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
    pio run                               # all boards: heltec_v4, wio_l1, xiao_s3, station_g2
    pio run -e station_g2                 # one board
    python3 test/test_compare.py && python3 test/test_forward.py
    g++ -std=c++17 -O2 -Isrc -o /tmp/tb test/test_timebase.cpp && /tmp/tb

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
