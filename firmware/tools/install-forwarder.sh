#!/usr/bin/env bash
# Set up forward.py on the computer a Wio Tracker L1 is plugged into (a Raspberry Pi is enough),
# so the receiver's packets reach the broker and keep doing so after a reboot.
#
#   firmware/tools/install-forwarder.sh --id rx-yourname --broker wss://host:443/mqtt
#
# Get the id and broker from the console admin (Receivers -> Add receiver). The password is asked
# for and never shown or put on the command line. Run it again with a new password to replace it.
#
# What it does: finds the L1 on USB, sets the board's id to match the login, installs pyserial and
# paho-mqtt in a private Python environment under ~/tdoa-forwarder, stores the password there
# (readable only by you), and runs forward.py as a systemd user service that starts at boot.
set -euo pipefail

usage() {
  sed -n '2,8p' "$0" | sed 's/^# \{0,1\}//'
  echo
  echo "Options: --id ID (required)  --broker URL (required)  --port DEVICE (if not found by itself)"
  echo "         --dir DIR (default ~/tdoa-forwarder)  --keep-id (do not change the board's id)"
  echo "         --no-service (install only, for testing)"
  exit 2
}

ID="" BROKER="" PORT="" DIR="$HOME/tdoa-forwarder" SETID=1 SERVICE=1
while [ $# -gt 0 ]; do
  case "$1" in
    --id) ID="${2:-}"; shift 2 ;;
    --broker) BROKER="${2:-}"; shift 2 ;;
    --port) PORT="${2:-}"; shift 2 ;;
    --dir) DIR="${2:-}"; shift 2 ;;
    --keep-id) SETID=0; shift ;;
    --no-service) SERVICE=0; shift ;;
    -h|--help) usage ;;
    *) echo "unknown option: $1" >&2; usage ;;
  esac
done
[ -n "$ID" ] && [ -n "$BROKER" ] || usage
[[ "$ID" =~ ^[A-Za-z0-9_.-]{1,32}$ ]] || { echo "the id may use letters, digits, _ . - (up to 32)" >&2; exit 1; }
[[ "$ID" != sim-* ]] || { echo "sim- ids belong to the simulator" >&2; exit 1; }
[[ "$BROKER" =~ ^(mqtt|mqtts|ws|wss)://[^[:space:]]+$ ]] || { echo "the broker must start with mqtt://, mqtts://, ws:// or wss://" >&2; exit 1; }

say() { printf '\n== %s\n' "$*"; }
HERE="$(cd "$(dirname "$0")" && pwd)"
[ -f "$HERE/forward.py" ] || { echo "forward.py is not next to this script; run it from the repository" >&2; exit 1; }
command -v python3 >/dev/null || { echo "python3 is missing: sudo apt install python3 python3-venv" >&2; exit 1; }

say "Finding the receiver"
if [ -z "$PORT" ]; then
  mapfile -t found < <(ls /dev/serial/by-id/ 2>/dev/null | grep -i 'Wio_Tracker_L1' || true)
  if [ "${#found[@]}" -eq 1 ]; then
    PORT="/dev/serial/by-id/${found[0]}"
  elif [ "${#found[@]}" -eq 0 ]; then
    echo "No Wio Tracker L1 on USB. Plug it in (a data cable, not charge-only) and run this again," >&2
    echo "or give its device with --port. USB serial devices here:" >&2
    ls /dev/serial/by-id/ 2>/dev/null >&2 || echo "  (none)" >&2
    exit 1
  else
    echo "More than one L1 is plugged in. Pick one with --port:" >&2
    printf '  --port /dev/serial/by-id/%s\n' "${found[@]}" >&2
    exit 1
  fi
fi
[ -e "$PORT" ] || { echo "$PORT does not exist" >&2; exit 1; }
if [ ! -r "$PORT" ] || [ ! -w "$PORT" ]; then
  echo "You cannot open $PORT. Add yourself to its group, log out and in, and run this again:" >&2
  echo "  sudo usermod -aG $(stat -c %G "$(readlink -f "$PORT")") $USER" >&2
  exit 1
fi
echo "$PORT"
UNIT="tdoa-forward-$ID.service"
dev="$(readlink -f "$PORT")"
for fd in /proc/[0-9]*/fd/*; do
  if [ "$(readlink "$fd" 2>/dev/null)" = "$dev" ]; then
    pid="${fd#/proc/}"; pid="${pid%%/*}"
    unit="$(ps -o uunit= -p "$pid" 2>/dev/null | grep -v "^-$" || true)"
    if [ "$unit" != "$UNIT" ]; then
      echo "Something else already has the board open (process $pid${unit:+, $unit})." >&2
      echo "Stop it first: two programs reading one board each get half of its packets." >&2
      exit 1
    fi
  fi
done

say "Password"
if [ -t 0 ]; then
  read -r -s -p "Broker password for $ID (shown once in the console): " PASS || true; echo
else
  read -r PASS || true
fi
[ -n "$PASS" ] || { echo "no password given" >&2; exit 1; }

say "Installing into $DIR"
mkdir -p "$DIR"
chmod 700 "$DIR"
cp "$HERE/forward.py" "$DIR/forward.py"
if [ ! -x "$DIR/venv/bin/python" ]; then
  python3 -m venv "$DIR/venv" || { echo "could not make a Python environment: sudo apt install python3-venv" >&2; exit 1; }
fi
"$DIR/venv/bin/python" -m pip install -q --disable-pip-version-check pyserial paho-mqtt
( umask 077; printf '%s\n' "$PASS" > "$DIR/$ID.pass" )
unset PASS
echo "forward.py, Python libraries, and the password ($DIR/$ID.pass, only you can read it)"

if [ "$SERVICE" = 1 ] && systemctl --user is-active -q "$UNIT" 2>/dev/null; then
  systemctl --user stop "$UNIT"   # free the USB port for the checks below
fi

say "Checking the board"
"$DIR/venv/bin/python" -I - "$PORT" "$ID" "$SETID" <<'PY'
import json, sys, time
import serial
port, want, setid = sys.argv[1], sys.argv[2], sys.argv[3] == "1"

def status(s, wait):
    """Ask for status until a status line comes back; return it, or None."""
    end = time.time() + wait
    s.reset_input_buffer()
    s.write(b"status\r\n")
    nxt = time.time() + 5
    while time.time() < end:
        line = s.readline().decode("utf-8", "replace").strip()
        if line.startswith("{"):
            try:
                d = json.loads(line)
            except ValueError:
                continue
            if d.get("t") == "status":
                return d
        if time.time() > nxt:
            s.write(b"status\r\n"); nxt = time.time() + 5
    return None

with serial.Serial(port, 115200, timeout=1) as s:
    d = status(s, 20)
    if d is None:
        sys.exit("The board did not answer. Is it running the TDOA receiver firmware (not MeshCore)?")
    print(f"{d.get('hw', '?')}, firmware {d.get('fw', '?')}, id {d.get('id')}")
    if d.get("id") != want:
        if not setid:
            sys.exit(f"The board's id is {d.get('id')!r} but the login is {want!r}: they must match (leave out --keep-id).")
        print(f"Setting the board's id to {want} and restarting it")
        s.write(f"set id {want}\r\n".encode()); time.sleep(1)
        s.write(b"reboot\r\n")
if d.get("id") != want:
    time.sleep(8)   # the USB port goes away while the board restarts
    for _ in range(20):
        try:
            with serial.Serial(port, 115200, timeout=1) as s:
                d = status(s, 20)
            break
        except serial.SerialException:
            time.sleep(1)
    if not d or d.get("id") != want:
        sys.exit("The board did not come back with the new id. Check it with: show")
    print(f"The board now reports id {want}")
if d.get("locked"):
    print(f"GPS time locked, {d.get('sats', '?')} satellites")
else:
    print(f"No GPS lock yet ({d.get('sats', 0)} satellites). That is fine: it starts sending once it locks."
          " Put the GPS antenna where it sees the sky.")
PY

if [ "$SERVICE" = 0 ]; then
  say "Done (no service, as asked). To run it by hand:"
  echo "$DIR/venv/bin/python -I $DIR/forward.py --port $PORT --broker $BROKER --user $ID --pass-file $DIR/$ID.pass"
  exit 0
fi

say "Starting the service $UNIT"
mkdir -p "$HOME/.config/systemd/user"
cat > "$HOME/.config/systemd/user/$UNIT" <<EOF
[Unit]
Description=TDOA forwarder: $ID (USB) -> $BROKER
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=$DIR/venv/bin/python -I $DIR/forward.py --port $PORT --broker $BROKER --user $ID --pass-file $DIR/$ID.pass
StandardOutput=append:$DIR/forward.log
StandardError=append:$DIR/forward.log
Restart=always
RestartSec=10
UMask=0077

[Install]
WantedBy=default.target
EOF
: > "$DIR/forward.log"
systemctl --user daemon-reload
systemctl --user enable -q "$UNIT"
systemctl --user restart "$UNIT"
if ! loginctl show-user "$USER" -p Linger 2>/dev/null | grep -q yes; then
  loginctl enable-linger "$USER" 2>/dev/null || {
    echo "To keep it running after you log out and after a reboot, run once:"
    echo "  sudo loginctl enable-linger $USER"
  }
fi

say "Checking the broker"
for _ in $(seq 1 30); do
  sleep 2
  log="$(grep '^broker: ' "$DIR/forward.log" 2>/dev/null | tail -1 || true)"
  case "$log" in
    "broker: connected"*) echo "${log#broker: }"; echo "Done. The receiver should show in the console within a minute."
                          echo "Logs: tail -f $DIR/forward.log"; exit 0 ;;
    "broker: login refused"*) echo "${log#broker: }" >&2
                              echo "Run this again with the right password (a new one can be made in the console)." >&2; exit 1 ;;
  esac
  systemctl --user is-active -q "$UNIT" || break
done
if systemctl --user is-active -q "$UNIT"; then
  echo "It is running but has not reached the broker yet: ${log:-no answer}" >&2
  echo "Check the network and the broker address. It keeps retrying; watch with: tail -f $DIR/forward.log" >&2
else
  echo "The service did not stay up. Its log:" >&2
  tail -n 20 "$DIR/forward.log" >&2 || true
fi
exit 1
