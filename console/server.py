#!/usr/bin/env python3
"""Static server for the MeshCore TDOA project page (https://tdoa.ve7kod.ca via the Cloudflare tunnel).

Serves ./site only, no folder listings, strict headers. Files under /files/ download instead of
opening in the browser. Binds to the loopback addresses only (127.0.0.1 and ::1); the tunnel is the
way in. PORT / BIND (comma-separated) env vars override.
"""
import http.server
import os
import socket
import socketserver
import threading
from pathlib import Path

ROOT = Path(__file__).resolve().parent / "site"
PORT = int(os.environ.get("PORT", "8150"))
# Both loopbacks: on this box `localhost` resolves to ::1 first, so the tunnel may connect either way.
BINDS = [b.strip() for b in os.environ.get("BIND", "127.0.0.1,::1").split(",") if b.strip()]

HEADERS = {
    "Content-Security-Policy": (
        "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; "
        "connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'"
    ),
    "Permissions-Policy": "camera=(), microphone=(), geolocation=()",
    "X-Content-Type-Options": "nosniff",
    "Referrer-Policy": "no-referrer",
    "Cross-Origin-Opener-Policy": "same-origin",
    "X-Robots-Tag": "noindex",          # untested work in progress: keep it out of search engines for now
}


class Handler(http.server.SimpleHTTPRequestHandler):
    extensions_map = {
        **http.server.SimpleHTTPRequestHandler.extensions_map,
        ".svg": "image/svg+xml",
        ".uf2": "application/octet-stream",
        ".bin": "application/octet-stream",
        ".py": "text/plain; charset=utf-8",
        ".md": "text/plain; charset=utf-8",
    }

    def __init__(self, *args, **kwargs):
        super().__init__(*args, directory=str(ROOT), **kwargs)

    def list_directory(self, path):  # never expose folder listings
        self.send_error(404)
        return None

    def send_response(self, code, message=None):
        self._status = code
        super().send_response(code, message)

    def end_headers(self):
        for k, v in HEADERS.items():
            self.send_header(k, v)
        path = self.path.split("?")[0]
        if getattr(self, "_status", 200) < 400 and path.startswith("/files/") and path.count("/") == 2:
            self.send_header("Content-Disposition", f'attachment; filename="{path.rsplit("/", 1)[1]}"')
        # Errors are never cached (Cloudflare once kept a 404 for a file added minutes later on the OTA
        # site); everything else revalidates, so a new build shows up at once.
        self.send_header("Cache-Control", "no-store" if getattr(self, "_status", 200) >= 400 else "no-cache")
        super().end_headers()

    def log_message(self, fmt, *args):  # journald: method/path/status only, no client IPs
        print(f"{self.command} {self.path.split('?')[0]} {args[1] if len(args) > 1 else ''}", flush=True)


class Server(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True


class Server6(Server):
    address_family = socket.AF_INET6

    def server_bind(self):
        self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
        super().server_bind()


if __name__ == "__main__":
    servers = [(Server6 if ":" in b else Server)((b, PORT), Handler) for b in BINDS]
    for srv in servers[1:]:
        threading.Thread(target=srv.serve_forever, daemon=True).start()
    print(f"serving {ROOT} on port {PORT} ({', '.join(BINDS)})", flush=True)
    servers[0].serve_forever()
