import json, os, random, subprocess, sys, tempfile
here = os.path.dirname(os.path.abspath(__file__)); sys.path.insert(0, here + "/../tools"); import compare
random.seed(1); P = tempfile.mktemp()
with open(P, "w") as f:
    for i in range(4000):
        t = (1797800000 + i) * 10**9 + random.choice([random.randrange(10**9), 10**9 - 2000])   # some straddle a second
        raw = os.urandom(20).hex() if i % 50 else "AA" * 20                                     # some repeat their bytes
        for n, off, ppm in (("a", 0, 0), ("b", 2.5, 0.1)):
            fe = random.gauss(0, 20) + ppm * 909; lump = 32 if n == "b" and random.random() < .2 else 0
            v = t + round((off + random.uniform(-8, 8) + fe * .0328 + lump) * 1000)
            f.write(json.dumps(dict(t="pkt", id=n, sec=v // 10**9, ns=v % 10**9, hsec=v // 10**9, hns=v % 10**9, fe=fe, snr=5, rssi=-90, tc=30, raw=raw)) + "\n")
    f.write("{broken\n")
r = compare.pairs(compare.load(P), 500)["a", "b"]; assert len(r) == 4000, len(r)
main = [q for q in r if q["done"] > -25]
assert .17 < 1 - len(main) / len(r) < .23
s, c = compare.slope([q["fe"] for q in main], [q["done"] for q in main]); assert abs(s * 1e3 - 32.8) < 5, s
assert abs(compare.spread([q["done"] - .0328 * q["fe"] for q in main])[0] + 2.5) < .5
o = subprocess.run([sys.executable, here + "/../tools/compare.py", P], capture_output=True, text=True); assert o.returncode == 0, o.stderr
print(o.stdout); print("compare tests passed"); os.remove(P)
