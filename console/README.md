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
| docker `tdoa-mosquitto` | local stand-in broker, **127.0.0.1:18839 only**, logins required, ACL file |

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

## Broker: Ridgeline's mqtt2 (since 21 Dec 2026, Ridgeline v0.30.0)
The console subscribes as `tdoa-collector` (a subscriber limited to `tdoa/#`) at
`wss://mqtt2.ve7kod.ca:443/mqtt`. Each receiver is a write-only *publisher* that may only publish
under `tdoa/<its id>/#`: it cannot read, cannot write as another receiver, and cannot write into
`meshcore/` (all three tested on the live broker). Ridgeline never stores `tdoa/` topics.

Accounts live in `mqttAuth.subscribers` / `mqttAuth.publishers` of Ridgeline's `deploy/config.json`
on the VM (passwords generated there, never printed), then `docker compose restart ridgelined`.
Here each password is one line in `~/.config/tdoa/vm-<name>.pass` (0600). The old local stand-in
broker (`tdoa-mosquitto`, 127.0.0.1:18839) is no longer used; its configs are kept as `*.bak-local-broker`.
