"""Exercise a packaged Velox binary against a local range server."""

import json
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


DATA = bytes(range(251)) * 8192


class Fixture(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path == "/expired":
            self.send_error(410)
            return
        span = self.headers.get("Range")
        if not span:
            self.send_error(400)
            return
        first, last = map(int, span.removeprefix("bytes=").split("-"))
        self.send_response(206)
        self.send_header("Content-Range", f"bytes {first}-{last}/{len(DATA)}")
        self.send_header("Content-Length", str(last - first + 1))
        self.send_header("ETag", '"edition-one"')
        self.end_headers()
        try:
            self.wfile.write(DATA[first:last + 1])
        except ConnectionError:
            pass  # Pause cancels active requests.


def wait_for(check):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        result = check()
        if result:
            return result
        time.sleep(0.05)
    raise TimeoutError("Velox did not reach the expected state")


def exercise(binary, folder, source):
    config = folder / "config"
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    base = f"http://127.0.0.1:{port}/api/downloads"
    app = subprocess.Popen([binary, "--config", config, "--dir", folder, "--port", str(port)])
    try:
        key = config / "api.token"
        wait_for(lambda: key.exists() and len(key.read_text().strip()) == 64)
        auth = {"Authorization": "Bearer " + key.read_text().strip(), "Content-Type": "application/json"}

        def request(path="", method="GET", **params):
            body = json.dumps(params).encode() if params else None
            req = urllib.request.Request(base + path, body, auth, method=method)
            with urllib.request.urlopen(req, timeout=5) as response:
                return json.load(response)

        def ready():
            if app.poll() is not None:
                raise RuntimeError("Daemon exited during startup")
            try:
                return request()
            except urllib.error.URLError:
                return False

        wait_for(ready)
        task = request("", "POST", url=source + "/expired", filename="sample.bin",
                       connections=2, speedLimitKbps=256)["task"]
        route = "/" + task["id"]

        def state():
            return request()["downloads"][0]

        wait_for(lambda: state()["status"] == "link_expired")
        request(route + "/refresh-url", "PUT", url=source + "/fresh")
        wait_for(lambda: state()["downloaded"] > 0)
        time.sleep(0.6)
        request(route + "/action", "POST", action="pause")
        wait_for(lambda: state()["status"] == "paused")
        offset = state()["downloaded"]
        assert 0 < offset < len(DATA) // 2, offset
        time.sleep(0.25)
        assert state()["downloaded"] == offset
        request(route + "/speed-limit", "PUT", speedLimitKbps=0)
        request(route + "/action", "POST", action="resume")
        wait_for(lambda: state()["status"] == "completed")
        assert (folder / "sample.bin").read_bytes() == DATA
        print("Passed link recovery, throttling, pause, resume and byte comparison")
    finally:
        app.terminate()
        app.wait(timeout=10)


if __name__ == "__main__":
    executable = Path(sys.argv[1]).resolve()
    with tempfile.TemporaryDirectory() as tmp, ThreadingHTTPServer(("127.0.0.1", 0), Fixture) as server:
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            exercise(executable, Path(tmp), f"http://127.0.0.1:{server.server_port}")
        finally:
            server.shutdown()
