#!/usr/bin/env python3
"""Checks tools/forward.py without a radio or a broker."""
import io, os, sys
sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "tools"))
from forward import route, run

pkt = '{"t":"pkt","id":"rx1","sec":1797790530,"ns":12345,"per":16000003,"fe":-120.0,"raw":"11AA"}'
st = '{"t":"status","id":"rx1","locked":true,"lat":49.2}'
assert route(pkt, "tdoa") == ("tdoa/rx1/packets", pkt, False)
assert route(st + "\r\n", "tdoa") == ("tdoa/rx1/status", st, False)
for junk in ("# MeshCore TDOA receiver 0.1.0", "", "{broken", '{"t":"pkt"}', '{"t":"pkt","id":"a/b"}',
             '{"t":"pkt","id":"#"}', '{"t":"other","id":"rx1"}', '{"t":"pkt","id":5}', "[1,2]"):
    assert route(junk, "tdoa") is None, junk

sent, log = [], io.StringIO()
stats = run([pkt + "\n", "# hello\n", st + "\n", "{bad\n"], lambda *r: sent.append(r), log, {"pkt": 0, "status": 0, "other": 0, "prefix": "x"})
assert sent == [("x/rx1/packets", pkt, False), ("x/rx1/status", st, False)], sent
assert stats["pkt"] == 1 and stats["status"] == 1 and stats["other"] == 2
assert log.getvalue().count("\n") == 4          # the local log keeps everything, junk included
print("forward tests passed")
