#!/usr/bin/env python3
"""Record several receivers over USB into one file.
   collect.py bench.jsonl /dev/ttyACM0 /dev/ttyACM1 /dev/ttyACM2     (Ctrl-C to stop)"""
import json, sys, threading, time, serial

def reader(port, out, lock, counts):
    while True:
        try:
            with serial.Serial(port, 115200, timeout=2) as s:
                while True:
                    l = s.readline().decode("utf-8", "replace").strip()
                    if not l.startswith("{"): continue
                    try: d = json.loads(l)
                    except ValueError: continue
                    with lock:
                        out.write(l + "\n"); out.flush()
                        c = counts.setdefault(d.get("id", port), {"pkt": 0})
                        if d.get("t") == "pkt": c["pkt"] += 1
                        else: c.update({k: d.get(k) for k in ("locked", "sats", "tc")})
        except (serial.SerialException, OSError) as e:
            print(port, e, "- retrying", file=sys.stderr); time.sleep(3)

if __name__ == "__main__":
    if len(sys.argv) < 3: sys.exit(__doc__)
    counts, lock = {}, threading.Lock()
    with open(sys.argv[1], "a") as out:
        for p in sys.argv[2:]: threading.Thread(target=reader, args=(p, out, lock, counts), daemon=True).start()
        try:
            while True: time.sleep(30); print(time.strftime("%H:%M:%S"), counts)
        except KeyboardInterrupt: lock.acquire(); print("stopped", counts)
