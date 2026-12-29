"""Expose the Wan DiT stage's aggregate waiting gauge to PodAutoscaler."""

import math
import os
import re
from http.client import HTTPException
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.request import urlopen

HEAD_METRICS = os.environ["HEAD_METRICS"]
METRIC = "vllm_omni:stage_waiting_requests{"
VALUE = re.compile(r"\s+(\S+)(?:\s+\d+)?$")
DIT_STAGE = re.compile(r'(?:^|,)\s*stage="1"\s*(?:,|$)')
EXPORT_NAME = "wan_dit_waiting"


def dit_queue(text):
    # vLLM-Omni already sums the waiting counts across the stage's replicas.
    values = []
    for line in text.splitlines():
        line = line.strip()
        if not line.startswith(METRIC):
            continue
        labels, _, payload = line[len(METRIC):].partition("}")
        if not DIT_STAGE.search(labels):
            continue
        # A malformed second sample must not make the first look unique.
        match = VALUE.fullmatch(payload)
        if not match:
            raise ValueError("malformed DiT queue sample")
        values.append(float(match[1]))
    if len(values) != 1 or not math.isfinite(values[0]) or values[0] < 0:
        raise ValueError(f"expected one nonnegative DiT queue value, got {values}")
    return values[0]


class MetricsHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/metrics":
            self.send_error(404)
            return
        try:
            with urlopen(HEAD_METRICS, timeout=4) as response:
                waiting = dit_queue(response.read().decode("utf-8"))
        except (HTTPException, OSError, ValueError) as error:
            print(f"scrape failed: {error}", flush=True)
            self.send_error(503, "DiT queue unavailable")
            return

        payload = f"# TYPE {EXPORT_NAME} gauge\n{EXPORT_NAME} {waiting:g}\n".encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain; version=0.0.4")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)


if __name__ == "__main__":
    ThreadingHTTPServer(("0.0.0.0", 9090), MetricsHandler).serve_forever()
