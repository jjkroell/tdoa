#!/usr/bin/env python3
"""Compare arrival times between receivers.   compare.py bench.jsonl [max_us]
For receivers side by side every difference should be zero, so what is left is error."""
import collections, itertools, json, statistics as st, sys

def load(path):
    g = collections.defaultdict(list)
    for l in open(path):
        try: d = json.loads(l)
        except ValueError: continue
        if d.get("t") == "pkt": g[d["raw"]].append(d)
    return g

def pairs(groups, max_us):
    """Same bytes, nearly the same instant = same transmission."""
    out = collections.defaultdict(list)
    for recs in groups.values():
        recs.sort(key=lambda r: (r["sec"], r["ns"]))
        for i, a in enumerate(recs):
            for b in recs[i + 1:]:
                d = (b["sec"] - a["sec"]) * 1e6 + (b["ns"] - a["ns"]) / 1e3
                if d > max_us: break
                if a["id"] == b["id"]: continue
                x, y = (a, b) if a["id"] < b["id"] else (b, a)
                row = dict(done=(x["sec"] - y["sec"]) * 1e6 + (x["ns"] - y["ns"]) / 1e3, fe=x["fe"] - y["fe"], tc=x["tc"] - y["tc"], len=len(x["raw"]) // 2)
                if "hns" in x and "hns" in y: row["hdr"] = (x["hsec"] - y["hsec"]) * 1e6 + (x["hns"] - y["hns"]) / 1e3
                out[x["id"], y["id"]].append(row)
    return out

def spread(v):
    m = st.median(v); return m, 1.4826 * st.median(abs(x - m) for x in v)

def slope(x, y):
    mx, my = st.fmean(x), st.fmean(y); sxx = sum((a - mx) ** 2 for a in x); syy = sum((b - my) ** 2 for b in y)
    if not sxx or not syy: return 0., 0.
    sxy = sum((a - mx) * (b - my) for a, b in zip(x, y)); return sxy / sxx, sxy / (sxx * syy) ** .5

def histogram(v, step=4, width=50):
    m = st.median(v); c = collections.Counter(round((x - m) / step) for x in v); top = max(c.values())
    for k in range(max(min(c), -15), min(max(c), 15) + 1): print(f"  {k*step:+5d} us |{'#' * round(width * c[k] / top)} {c[k] or ''}")

def main():
    if len(sys.argv) < 2: sys.exit(__doc__)
    res = pairs(load(sys.argv[1]), float(sys.argv[2]) if len(sys.argv) > 2 else 500)
    if not res: print("no packet was heard by two receivers")
    for (a, b), r in sorted(res.items()):
        print(f"\n== {a} minus {b}: {len(r)} shared packets")
        if len(r) < 10: print("  too few to judge"); continue
        for k, name in (("done", "packet end"), ("hdr", "header")):
            v = [q[k] for q in r if k in q]
            if len(v) < 10: continue
            m, s = spread(v); se = 1.2533 * s / len(v) ** .5
            out = sum(abs(x - m) > 12 for x in v) / len(v)
            print(f"  {name:10}: offset {m:+.3f} us (+-{se:.3f}), spread {s:.2f} us, beyond 12 us: {out:.1%}")
        y = [q["done"] for q in r]
        for k, unit, sc in (("fe", "ns per Hz of frequency error", 1e3), ("tc", "us per degree C", 1), ("len", "ns per byte", 1e3)):
            sl, c = slope([q[k] for q in r], y); print(f"  follows {k:3}: {sl*sc:+.2f} {unit} (correlation {c:+.2f})")
        histogram(y)

if __name__ == "__main__": main()
