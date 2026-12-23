#!/usr/bin/env python3
"""Rewrite the downloads table in site/index.html from what is in site/files/ (size + SHA-256).
Run after copying new files in. Descriptions for new files go in DESCRIBE."""
import hashlib, html, re
from pathlib import Path

SITE = Path(__file__).resolve().parent / "site"
DESCRIBE = {   # by file-name ending, so a new version needs no edit here
    "-v4-full.bin": "Heltec V4 firmware, complete image: write at address 0x0",
    "-v3-full.bin": "Heltec V3 firmware (add a GPS module, PPS wired by hand), complete image: write at address 0x0",
    "-xiao-s3-full.bin": "XIAO ESP32-S3 + Wio-SX1262 firmware (add a GPS module), complete image: write at address 0x0",
    "-station-g2-full.bin": "Station G2 firmware (add a GPS module and one PPS wire), complete image: write at address 0x0",
    "-l1.uf2": "Wio Tracker L1 firmware (any model): copy onto the board's USB drive",
}
def describe(name):
    return next((v for k, v in DESCRIBE.items() if name.endswith(k)), "")
def rank(name):
    return next((i for i, k in enumerate(DESCRIBE) if name.endswith(k)), 99)


def size(n):
    return f"{n / 1048576:.2f} MB" if n >= 1048576 else f"{n / 1024:.1f} KB" if n >= 1024 else f"{n} B"


files = sorted((p for p in (SITE / "files").iterdir() if p.is_file()),
               key=lambda p: (rank(p.name), p.name))
rows = []
blocks = []
for p in files:
    data = p.read_bytes()
    name = html.escape(p.name)
    rows.append(f'      <tr><td><a href="files/{name}" download>{name}</a><div class="hash">SHA-256 '
                f'{hashlib.sha256(data).hexdigest()}</div></td><td>{html.escape(describe(p.name))}</td>'
                f'<td class="n">{size(len(data))}</td></tr>')
    blocks.append(f'    <div class="dl"><a href="files/{name}" download>{name}</a> <span class="dl-size">{size(len(data))}</span>\n'
                  f'      <div class="muted small">{html.escape(describe(p.name))}</div>\n'
                  f'      <div class="hash">SHA-256 {hashlib.sha256(data).hexdigest()}</div></div>')
page = (SITE / "index.html").read_text()
# Each board's section has a slot <!-- dl:<board> --> ... <!-- /dl:<board> --> for its files.
BOARD = {"-v4-full.bin": "v4", "-v3-full.bin": "v3", "-xiao-s3-full.bin": "xiao", "-station-g2-full.bin": "g2", "-l1.uf2": "l1"}
slots = {}
for p, row in zip(files, blocks):
    b = next((v for k, v in BOARD.items() if p.name.endswith(k)), None)
    if b:
        slots.setdefault(b, []).append(row)
for b, rs in slots.items():
    block = "\n".join(rs)
    page, n = re.subn(rf"(<!-- dl:{b} -->\n).*?(\s*<!-- /dl:{b} -->)", lambda m: m.group(1) + block + m.group(2),
                      page, count=1, flags=re.S)
    assert n == 1, f"download slot for {b} not found"
(SITE / "index.html").write_text(page)
print(f"{len(rows)} files listed in {len(slots)} board sections")
