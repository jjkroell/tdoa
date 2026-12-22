#!/usr/bin/env python3
"""Rewrite the downloads table in site/index.html from what is in site/files/ (size + SHA-256).
Run after copying new files in. Descriptions for new files go in DESCRIBE."""
import hashlib, html, re
from pathlib import Path

SITE = Path(__file__).resolve().parent / "site"
DESCRIBE = {
    "tdoa-receiver-0.1.2-v4-full.bin": "Heltec V4 firmware, complete image: write at address 0x0",
    "tdoa-receiver-0.1.2-xiao-s3-full.bin": "XIAO ESP32-S3 + Wio-SX1262 firmware (add a GPS module), complete image: write at address 0x0",
    "tdoa-receiver-0.1.2-station-g2-full.bin": "Station G2 firmware (add a GPS module and one PPS wire), complete image: write at address 0x0",
    "tdoa-receiver-0.1.1-l1.uf2": "Wio Tracker L1 firmware (any model): copy onto the board's USB drive",
    "forward.py": "Site computer: passes a receiver's USB output to MQTT, with a local log",
    "collect.py": "Bench test: records several receivers over USB into one file",
    "compare.py": "Bench test: compares the receivers' times and looks for causes",
    "tdoa-receiver-0.1.2-source.zip": "Everything: firmware source for all four boards, tools, tests",
    "README.md": "The project README (setup, output fields, tests)",
}
ORDER = list(DESCRIBE)


def size(n):
    return f"{n / 1048576:.2f} MB" if n >= 1048576 else f"{n / 1024:.1f} KB" if n >= 1024 else f"{n} B"


files = sorted((p for p in (SITE / "files").iterdir() if p.is_file()),
               key=lambda p: (ORDER.index(p.name) if p.name in ORDER else 99, p.name))
rows = []
for p in files:
    data = p.read_bytes()
    name = html.escape(p.name)
    rows.append(f'      <tr><td><a href="files/{name}" download>{name}</a><div class="hash">SHA-256 '
                f'{hashlib.sha256(data).hexdigest()}</div></td><td>{html.escape(DESCRIBE.get(p.name, ""))}</td>'
                f'<td class="n">{size(len(data))}</td></tr>')
page = (SITE / "index.html").read_text()
page, n = re.subn(r"(<tr><th>File</th>.*?</tr>\n).*?(\s*</table>)", lambda m: m.group(1) + "\n".join(rows) + m.group(2),
                  page, count=1, flags=re.S)
assert n == 1, "downloads table not found"
(SITE / "index.html").write_text(page)
print(f"{len(rows)} files listed")
