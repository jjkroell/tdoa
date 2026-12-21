import json, sys, time, hmac, hashlib, struct, base64, urllib.request, http.cookiejar, math
B = "http://127.0.0.1:18150"
T = sys.argv[1]
def totp(secret, step=None):
    key = base64.b32decode(secret + "=" * (-len(secret) % 8))
    step = step if step is not None else int(time.time() // 30)
    hm = hmac.new(key, struct.pack(">Q", step), hashlib.sha1).digest()
    o = hm[-1] & 15
    return "%06d" % ((struct.unpack(">I", hm[o:o+4])[0] & 0x7fffffff) % 1000000)

class C:
    n = 0
    def __init__(s):
        C.n += 1; s.ip = "203.0.113.%d" % C.n
        s.cj = http.cookiejar.CookieJar(); s.op = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(s.cj)); s.csrf = ""
    def req(s, m, p, body=None, csrf=True, origin=B, raw=False):
        d = json.dumps(body).encode() if body is not None else None
        r = urllib.request.Request(B + p, data=d, method=m)
        if d is not None: r.add_header("Content-Type", "application/json")
        r.add_header("CF-Connecting-IP", s.ip)
        if origin and m != "GET": r.add_header("Origin", origin)
        if csrf and s.csrf and m != "GET": r.add_header("X-CSRF", s.csrf)
        try:
            with s.op.open(r, timeout=60) as resp:
                b = resp.read(); return resp.status, (b if raw else json.loads(b or b"null")), resp.headers
        except urllib.error.HTTPError as e:
            b = e.read()
            try: return e.code, json.loads(b), e.headers
            except Exception: return e.code, b, e.headers

def check(name, cond, extra=""):
    print(("PASS " if cond else "FAIL ") + name + (" " + str(extra) if extra else "")); 
    if not cond: check.fails += 1
check.fails = 0

pw = open(T + "/one-time-password-tester.txt").read().strip()
c = C()
st, j, _ = c.req("POST", "/api/auth/login", {"username": "tester", "password": "wrong-password-123"})
check("wrong password refused", st == 401 and j["error"] == "wrong username or password")
st, j, _ = c.req("POST", "/api/auth/login", {"username": "nobody", "password": "x"})
check("unknown user gets same message", st == 401 and j["error"] == "wrong username or password")
st, j, _ = c.req("POST", "/api/auth/login", {"username": "tester", "password": pw})
check("password ok -> enroll", st == 200 and j["next"] == "enroll", j)
c.csrf = j["csrf"]
st, j, _ = c.req("GET", "/api/nodes")
check("password-stage session cannot read data", st == 401)
st, en, _ = c.req("GET", "/api/auth/enroll")
check("enroll returns secret", st == 200 and len(en["secret"]) == 32 and en["uri"].startswith("otpauth://totp/TDOA:tester"))
st, j, _ = c.req("POST", "/api/auth/totp", {"code": totp(en["secret"])}, csrf=False)
check("totp without CSRF refused", st == 403)
st, j, _ = c.req("POST", "/api/auth/totp", {"code": "000000"})
check("wrong totp refused", st == 401)
code = totp(en["secret"])
st, j, _ = c.req("POST", "/api/auth/totp", {"code": code})
check("totp ok -> full, must change", st == 200 and j["mustChange"] is True, j)
st, me, _ = c.req("GET", "/api/auth/me"); c.csrf = me["csrf"]
check("me full", me["stage"] == "full" and me["role"] == "admin")
st, j, _ = c.req("GET", "/api/nodes")
check("must-change blocks data", st == 403)
st, j, _ = c.req("POST", "/api/account/password", {"current": pw, "new": "short"})
check("weak new password refused", st == 400)
NEWPW = "Tdoa-e2e-" + base64.b32encode(hashlib.sha256(pw.encode()).digest()).decode()[:16]
st, j, _ = c.req("POST", "/api/account/password", {"current": pw, "new": NEWPW})
check("password changed", st == 200, j)
st, j, _ = c.req("GET", "/app/", raw=True)
check("app shell served to full session", st == 200 and b"TDOA Console" in j)

# replay: a second client tries the same code
c2 = C()
st, j, _ = c2.req("POST", "/api/auth/login", {"username": "tester", "password": NEWPW}); c2.csrf = j.get("csrf", "")
check("second login reaches totp step", st == 200 and j["next"] == "totp", j)
st, j, _ = c2.req("POST", "/api/auth/totp", {"code": code})
check("replayed totp refused", st == 401, j)

# CSRF / origin on a data write
st, j, _ = c.req("POST", "/api/sim/start", {}, csrf=False)
check("admin POST without CSRF refused", st == 403)
st, j, _ = c.req("POST", "/api/sim/start", {}, origin="https://evil.example")
check("admin POST cross-origin refused", st == 403)
st, j, _ = c.req("POST", "/api/sim/start", {})
check("sim started", st == 200, j)

# viewer account
st, nv, _ = c.req("POST", "/api/users", {"username": "viewer1", "role": "viewer"})
check("viewer created with one-time password", st == 200 and len(nv["password"]) >= 20)
v = C()
st, j, _ = v.req("POST", "/api/auth/login", {"username": "viewer1", "password": nv["password"]}); v.csrf = j["csrf"]
st, ven, _ = v.req("GET", "/api/auth/enroll")
st, j, _ = v.req("POST", "/api/auth/totp", {"code": totp(ven["secret"])})
st, vme, _ = v.req("GET", "/api/auth/me"); v.csrf = vme["csrf"]
st, j, _ = v.req("POST", "/api/account/password", {"current": nv["password"], "new": "Viewer-e2e-" + NEWPW[-12:]})
st, j, _ = v.req("GET", "/api/nodes?sim=1")
check("viewer can read", st == 200)
st, j, _ = v.req("POST", "/api/sim/stop", {})
check("viewer cannot act as admin", st == 403)
st, j, _ = v.req("GET", "/api/users")
check("viewer cannot list users", st == 403)

print("waiting 150 s for simulated traffic…", flush=True)
time.sleep(150)
st, sm, _ = c.req("GET", "/api/summary?sim=1")
print("summary", json.dumps(sm["summary"]))
st, cal, _ = c.req("GET", "/api/calibration?sim=1")
print("calibration", json.dumps(cal)[:600])
if cal.get("result", {}).get("receivers"):
    st, j, _ = c.req("POST", "/api/calibration/apply", {"offsets": {r["rx"]: r["offsetNs"] for r in cal["result"]["receivers"]}})
    check("calibration applied", st == 200)
print("waiting 45 s for re-estimates…", flush=True)
time.sleep(45)
st, truth, _ = c.req("GET", "/api/sim?truth=1")
st, nodes, _ = c.req("GET", "/api/nodes?sim=1")
tmap = {t["key"]: t for t in truth["truth"]}
def dist(a, b, c_, d):
    r = math.pi / 180; x = math.sin((c_ - a) * r / 2) ** 2 + math.cos(a * r) * math.cos(c_ * r) * math.sin((d - b) * r / 2) ** 2
    return 2 * 6371008.8 * math.asin(min(1, math.sqrt(x)))
errs = []
for n in nodes:
    t = tmap.get(n["key"])
    if t and n.get("estLat") is not None:
        e = dist(n["estLat"], n["estLon"], t["lat"], t["lon"])
        errs.append((e, n["estRadiusM"], n["estEvents"], n["estRx"], t["name"]))
errs.sort()
for e in errs: print("  %-14s error %6.0f m  claimed ±%6.0f m  events %3d rx %d" % (e[4], e[0], e[1], e[2], e[3]))
check("some nodes located", len(errs) >= 5, len(errs))
if errs:
    med = errs[len(errs)//2][0]
    check("median error under 1 km", med < 1000, "%.0f m" % med)
    within = sum(1 for e in errs if e[0] <= 2.5 * max(e[1], 100))
    check("errors mostly within 2.5x claimed radius", within >= 0.8 * len(errs), f"{within}/{len(errs)}")
st, png, h = c.req("GET", "/api/heat?sim=1", raw=True)
check("global heat png", st == 200 and png[:4] == b"\x89PNG" and h.get("X-Bounds"), h.get("X-Bounds"))
k = errs and [n for n in nodes if n.get("estLat") is not None][0]["key"]
st, png, h = c.req("GET", "/api/nodes/" + k + "/heat", raw=True)
check("node heat png", st == 200 and png[:4] == b"\x89PNG")
st, evs, _ = c.req("GET", "/api/events?sim=1&min=3&limit=5")
check("3-rx events listed", st == 200 and len(evs) > 0)
st, g, _ = c.req("GET", "/api/events/%d/geometry" % evs[0]["id"])
check("geometry has curves", st == 200 and len(g["curves"]) >= 3 and g.get("fix"), {k_: (len(v_) if isinstance(v_, list) else v_) for k_, v_ in g.items() if k_ != "residualNs"})
st, j, _ = c.req("GET", "/api/nodes/pk:../../etc")
check("bad node key refused", st in (400, 404))
st, j, _ = c.req("GET", "/api/audit")
acts = [a["action"] for a in j]
check("audit has logins + fails", "login.ok+enrolled" in acts and "login.fail" in acts and "login.totp_fail" in acts, sorted(set(acts)))
# lockout
c3 = C()
for i in range(5): c3.req("POST", "/api/auth/login", {"username": "viewer1", "password": "bad-password-%d" % i})
st, j, _ = c3.req("POST", "/api/auth/login", {"username": "viewer1", "password": "x"})
check("login rate/lockout engages", st in (401, 429), st)
st, us, _ = c.req("GET", "/api/users")
check("viewer locked after 5 failures", [u for u in us if u["username"] == "viewer1"][0]["lockedUntil"] > time.time())
st, j, _ = c.req("POST", "/api/auth/logout", {})
st, j, _ = c.req("GET", "/api/nodes?sim=1")
check("logout kills session", st == 401)
print("FAILS", check.fails)
