# tdoa-web — collector + private console for tdoa.ve7kod.ca

One Go binary, `tdoad`, does everything:

* serves the **public** project page (`site/`, unchanged narrative + downloads) and the login page;
* subscribes to receiver traffic on MQTT (`tdoa/<receiver>/packets|status`), groups the same RF
  transmission heard at several receivers into one event, and stores it in **its own SQLite
  database** (never Ridgeline's);
* locates transmitters (robust TDOA solver, probability surfaces, per-event hyperbolas,
  calibration from reference nodes — automatic every 10 min, only from nodes an admin marked
  as references; advertised positions are offered as suggestions, never trusted on their own;
  uncalibrated receivers widen the uncertainty instead of faking confidence);
* serves the **private console** (`/app/`) — map with heat maps, nodes, receivers, live timing,
  calibration, admin — only to people signed in with a password **and** an authenticator code.

## Layout

| Path | What |
|---|---|
| `cmd/tdoad/` | entry point: `serve`, `user add/reset/list`, `sim on/off` |
| `internal/meshcore/` | packet header/path/advert parsing (who transmitted this copy) |
| `internal/ingest/` | line validation, cross-receiver grouping, late arrivals, MQTT client |
| `internal/solve/`, `internal/geo/` | solver (Student-t pairwise TDOA), grid surfaces, Nelder-Mead fix, calibration; WGS84 ↔ local plane |
| `internal/engine/` | runs the solver over stored data, caches surfaces, renders heat PNGs, hyperbolas |
| `internal/sim/` | simulator: 6 receivers on public summits + 16 invented nodes, flagged `sim` |
| `internal/store/` | SQLite schema + queries, users, sessions, audit |
| `internal/web/` | HTTP: security middleware, login, API, SSE live feed, tile proxy; `app/` + `auth/` are embedded |
| `site/` | public page + downloads (served from disk) |
| `test/e2e.py` | end-to-end security + solver test against a running instance |
| `test/browser-walkthrough.js` | headless-Chrome walkthrough with screenshots (needs `playwright-core`) |
| `server.py` | the old static server — no longer used |

## Running (this machine)

| Unit (`systemctl --user …`) | What |
|---|---|
| `tdoa-web` | `tdoad serve`, 127.0.0.1:8150 + [::1]:8150, sandboxed (ProtectSystem=strict, …) |
| `tdoa-forward-l1` | `forward.py`: the USB Wio Tracker L1 → local broker as `rx-C68C95` |
| docker `tdoa-broker` | the console's broker (`deploy/broker/`), loopback only, logins checked by tdoad |

Private files (all 0600 in 0700 dirs):

* `~/.config/tdoa/tdoad.json` — config · `secret.key` — seals TOTP secrets · `*.pass` — broker passwords
* `~/.config/tdoa/broker/` — local broker conf, password hashes, ACL
* `~/.local/share/tdoa/tdoa.db` — the database · `~/.cache/tdoa/tiles/` — map tile cache

Build: `cd ~/tdoa-web && GOFLAGS=-mod=mod GOPROXY=off ~/.local/go/bin/go build -o tdoad ./cmd/tdoad && systemctl --user restart tdoa-web`
(GOPROXY=off works because every module is already in the local cache, shared with Ridgeline.)

## People

* `./tdoad user add NAME [admin|viewer]` — one-time password goes to
  `~/.config/tdoa/one-time-password-NAME.txt` (never printed). First sign-in: scan the QR with an
  authenticator app, then choose a new password. Delete the file afterwards.
* `./tdoad user reset NAME` — new one-time password and clears the authenticator.
* `./tdoad reference add PUBKEY LAT LON [NAME] [NOTE]` / `list` / `remove PUBKEY` — mark a
  live node as a reference by full public key, even before any receiver has heard it
  (audited as `(shell)`). Packets already timed under a 2–3 byte prefix of the key are folded in.
* Admins can also add people, reset passwords/2FA, unlock, disable, promote/demote in Admin.

## Security, in one screen

* Everything private — console HTML/JS, API, live feed, **map tiles** — needs a full session.
  Unauthenticated requests get 401/redirect; the console's code is not even served.
* Password (argon2id) **and** TOTP, mandatory for every account. TOTP codes can't be replayed.
  TOTP seeds are AES-GCM sealed with `secret.key`, so a copy of the DB alone is not enough.
* Cookie `__Host-tdoa_s`: Secure, HttpOnly, SameSite=Strict; server stores only its SHA-256.
  Idle 2 h, absolute 24 h; new token after the second factor; password change signs out others.
* Writes need the session's CSRF token + same-origin `Origin` + JSON. Strict CSP (no inline
  script, no third-party origins), frame-ancestors none, nosniff, no-referrer, noindex.
* Tiles are fetched and cached **by the server**: browsers never tell a tile provider which
  areas (where private nodes are) are being looked at.
* Rate limits per IP (`CF-Connecting-IP` only, from the loopback tunnel) and per account;
  lockout with back-off; one generic login error; audit log of sign-ins and admin actions.
* Node names come off the radio: the UI only ever inserts them as text, never HTML.
* Ingest checks every line: receiver id must match the MQTT topic, sane times, bounded sizes;
  `sim-` ids are reserved. The broker ACL lets each receiver write only its own topic.
* No bulk-export endpoint exists.
* The optional `/metrics` page (below) is loopback-only and carries health only, never positions.

## The broker (the console's own)
`deploy/broker/` is Mosquitto with the mosquitto-go-auth plugin, the same build as Ridgeline's
observer broker, run with `docker compose up -d --build` there (container `tdoa-broker`, host
networking, every listener on 127.0.0.1):

| Port | What |
|---|---|
| 127.0.0.1:18842 | plain MQTT for tdoad itself (the collector) |
| 127.0.0.1:18843 | websockets for the Cloudflare tunnel: receivers use `wss://<public host>:443/mqtt` |
| 127.0.0.1:18151 | tdoad answering the plugin (`broker.authListen`): may this login / topic pass? |

* Only receivers an admin added can log in. Each may publish only `tdoa/<id>/packets` and
  `tdoa/<id>/status` and never read; the collector (`mqtt.username` with `mqtt.passFile`) only reads
  `tdoa/…`. No superusers, no anonymous access, $SYS refused.
* Receiver passwords are long random strings made by tdoad, shown once, stored as SHA-256.
  20 failed logins in 10 minutes for one name and it is refused without checking.
* Revoking stops publishing within 30 s (ACL cache) and logging in within 15 s (login cache).
* Console: Receivers → **Add receiver…** / **Broker login…** / **Edit… → Remove…** (admins). Shell:
  `./tdoad receiver list | add ID [NAME] | login ID | revoke ID | remove ID [--delete-data] | places ID | place ID WHEN …`
  (passwords to a 0600 file).
* New live receivers (added in the console or first heard) start **switched off**: their data is
  stored and their health shown, but they are not used for locations until an admin ticks
  "Count this receiver's timing" in Edit…. Turning one on also counts its earlier data.
  Simulated receivers start on.
* **Receivers may move.** The console keeps where each receiver was and from when (`rx_places`), and
  solves and calibrates every packet with the place it was heard at. A GPS position more than 200 m
  from where the receiver settled starts a new place by itself; packets from between two reports are
  put at the new place from the moment the receiver was switched on there. Editing a pinned position
  corrects the current place only. For a move the console did not see:
  `./tdoad receiver places ID`, then `./tdoad receiver place ID "2026-01-31 16:20" LAT LON [ALT]` (from
  then until its next place; `start` for the first one) or `… place ID WHEN remove`. That restarts the
  automatic offsets. When a receiver has moved, a node's estimate uses an equal share of its packets
  from each place, not just the newest.
* **Places count, not receivers.** Receivers within 500 m of each other are one place. A node is
  only a proper estimate (not *rough*), and a packet only gets a single fix, when heard from three
  separate places; for a node that may be one receiver at different times.
* Removing a receiver revokes its login and hides it. By default its row stays (marked `removed`)
  so its past arrivals keep counting with its position and offset; adding the same id again brings
  it back. With its data deleted, its arrivals and history go, transmissions only it heard are
  deleted, the others lose its time and their fixes, and the nodes involved are recounted and
  re-estimated. Both are audited.
* Config: `"broker": {"authListen": "127.0.0.1:18151", "publicUrl": "wss://<public host>:443/mqtt"}`;
  `authListen` must be loopback or tdoad refuses to start.
* The Docker bridge on this machine has no outbound access, so the image builds with `network: host`.

Fallback: Ridgeline's mqtt2 broker also accepts the two receivers (publisher accounts, Ridgeline
v0.30.0), with `tdoa-collector` reading `tdoa/#` there.

## Health dashboards (Prometheus + Grafana, optional)

`"metrics": {"listen": "127.0.0.1:18152"}` in `tdoad.json` turns on a Prometheus `/metrics`
page on its own listener (`internal/metrics`). It must be a loopback address or tdoad refuses
to start, and it has no login, so it carries **health only**: per receiver GPS lock, satellites,
HDOP, crystal ppm, chip temperature, status age, calibration offset and spread, packets accepted,
and the firmware's counters (PPS, CRC, untimed, dropped, unsent…); plus collector, broker-login
and solver counters. Receivers are labelled by id only. No nodes, estimates, names, positions or
times from the GPS. Add a field only from an explicit list in `metrics.go`; the test fails if
anything that looks like a position appears.

`deploy/monitoring/` runs Prometheus (127.0.0.1 only, 400 days of history) and Grafana with the
**TDOA receivers** dashboard already loaded:

    cd deploy/monitoring
    cp env.example .env        # set GRAFANA_ADDR to a home-network address, never 0.0.0.0
    mkdir -p "$DATA_DIR"/prometheus "$DATA_DIR"/grafana
    umask 077; openssl rand -base64 24 > "$ADMIN_PASS_FILE"
    docker compose up -d

Grafana: login required (user `admin`, password from the file), no anonymous access, no
sign-up, no snapshots or public dashboards, no update checks or other calls out. It is
given Prometheus only, never the database. The dashboard's **Data** switch shows the simulated
receivers instead of the real ones.

