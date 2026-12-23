#!/usr/bin/env python3
"""Pass a receiver's USB output on to MQTT. Runs on the small computer at each site
(a Pi Zero 2 W is plenty) next to a Wio Tracker L1, or a Heltec V4 without Wi-Fi.

  forward.py --port /dev/ttyACM0 --broker mqtts://broker.example:8883 --user tdoa-rx1
  password: environment variable TDOA_MQTT_PASS, or --pass-file (one line, chmod 600)

Packets go to <prefix>/<id>/packets, status to <prefix>/<id>/status. Nothing is retained:
a retained status would sit on the broker, GPS position and all, for anyone who can later subscribe.
Status carries the receiver's GPS position: give each receiver a broker login that can only
publish under its own topic, and keep the topic private.
With --log, every line is also appended to a local file, so nothing is lost while the
network is down. Needs: pip install pyserial paho-mqtt
"""
import argparse, json, os, sys, time
from urllib.parse import urlparse

MAX_QUEUE = 20000          # packets held in memory while the broker is unreachable (~8 MB)


def route(line, prefix):
    """One USB line -> (topic, payload, retain), or None for console chatter and junk."""
    line = line.strip()
    if not line.startswith("{"):
        return None
    try:
        d = json.loads(line)
    except ValueError:
        return None
    rid, kind = d.get("id"), d.get("t")
    if not isinstance(rid, str) or not rid or any(c in rid for c in "/#+") or kind not in ("pkt", "status"):
        return None
    return (f"{prefix}/{rid}/packets", line, False) if kind == "pkt" else (f"{prefix}/{rid}/status", line, False)


def make_client(url, user, password, client_id):
    import paho.mqtt.client as mqtt
    u = urlparse(url)
    if u.scheme not in ("mqtt", "mqtts", "ws", "wss"):
        sys.exit("--broker must start with mqtt://, mqtts://, ws:// or wss://")
    transport = "websockets" if u.scheme in ("ws", "wss") else "tcp"
    kw = {"client_id": client_id, "transport": transport}
    if hasattr(mqtt, "CallbackAPIVersion"):                    # paho-mqtt 2.x
        kw["callback_api_version"] = mqtt.CallbackAPIVersion.VERSION2
    c = mqtt.Client(**kw)
    if transport == "websockets":
        c.ws_set_options(path=u.path or "/mqtt")
    if u.scheme in ("mqtts", "wss"):
        c.tls_set()                                            # system root certificates
    if user:
        c.username_pw_set(user, password)
    def on_connect(client, userdata, flags, rc, *props):       # paho 1.x: rc is an int; 2.x: a ReasonCode
        code = getattr(rc, "value", rc)
        if code == 0:
            print(f"broker: connected to {u.hostname} as {user}", file=sys.stderr)
        else:
            print(f"broker: login refused ({rc}): check the username and password", file=sys.stderr)
    def on_connect_fail(client, userdata):
        print(f"broker: cannot reach {u.hostname}:{port}; retrying", file=sys.stderr)
    c.on_connect, c.on_connect_fail = on_connect, on_connect_fail
    c.max_queued_messages_set(MAX_QUEUE)
    c.reconnect_delay_set(1, 60)
    port = u.port or {"mqtt": 1883, "mqtts": 8883, "ws": 80, "wss": 443}[u.scheme]
    c.connect_async(u.hostname, port, keepalive=45)
    c.loop_start()
    return c


def run(lines, publish, log=None, stats=None):
    """Feed USB lines to publish(topic, payload, retain). Returns when lines runs out."""
    stats = stats if stats is not None else {"pkt": 0, "status": 0, "other": 0}
    for line in lines:
        if log:
            log.write(line.rstrip("\n") + "\n")
            log.flush()
        r = route(line, stats.get("prefix", "tdoa"))
        if r is None:
            stats["other"] += 1
            continue
        publish(*r)
        stats["pkt" if r[0].endswith("/packets") else "status"] += 1
    return stats


def serial_lines(port):
    import serial
    while True:
        try:
            with serial.Serial(port, 115200, timeout=5) as s:     # opening the port raises DTR: the receiver starts talking
                print(f"{port}: open", file=sys.stderr)
                while True:
                    b = s.readline()
                    if b:
                        yield b.decode("utf-8", "replace")
        except (serial.SerialException, OSError) as e:
            print(f"{port}: {e}; retrying in 3 s", file=sys.stderr)
            time.sleep(3)


def main():
    a = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    a.add_argument("--port", required=True)
    a.add_argument("--broker", help="mqtts://host:8883 etc. Leave out to only log to a file.")
    a.add_argument("--user")
    a.add_argument("--pass-file")
    a.add_argument("--prefix", default="tdoa")
    a.add_argument("--log", help="also append every line to this file")
    o = a.parse_args()
    if not o.broker and not o.log:
        sys.exit("give --broker, --log, or both")
    password = os.environ.get("TDOA_MQTT_PASS")
    if o.pass_file:
        with open(o.pass_file) as f:
            password = f.readline().strip()

    publish = lambda *r: None
    if o.broker:
        client = make_client(o.broker, o.user, password, f"tdoa-fwd-{os.uname().nodename}-{os.getpid()}")
        def publish(topic, payload, retain):
            client.publish(topic, payload, qos=1, retain=retain)   # qos 1: held and resent across reconnects
    log = open(o.log, "a") if o.log else None
    stats = {"pkt": 0, "status": 0, "other": 0, "prefix": o.prefix}
    last = time.time()

    def lines():
        nonlocal last
        for l in serial_lines(o.port):
            yield l
            if time.time() - last > 300:
                last = time.time()
                print(time.strftime("%H:%M:%S"), {k: v for k, v in stats.items() if k != "prefix"}, file=sys.stderr)
    try:
        run(lines(), publish, log, stats)
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
