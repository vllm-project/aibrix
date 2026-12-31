from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import math
import os
import re
from urllib.request import urlopen

HEAD_METRICS = os.environ["HEAD_METRICS"]
RAW_NAME = "vllm:num_requests_waiting"
EXPORT_NAME = "omni_poc_talker_waiting"
SAMPLE = re.compile(r"^vllm:num_requests_waiting\{([^}]*)\}\s+(\S+)(?:\s+\S+)?$")
LABEL = re.compile(r'(\w+)="((?:\\.|[^"\\])*)"')

def talker_queue(text):
    replicas = {}
    for line in text.splitlines():
        match = SAMPLE.fullmatch(line)
        if not match:
            continue
        labels = dict(LABEL.findall(match[1]))
        if labels.get("stage") != "1":
            continue
        replica = labels.get("replica")
        value = float(match[2])
        if replica is None or replica in replicas or not math.isfinite(value) or value < 0:
            raise ValueError(f"invalid Talker queue sample: {line}")
        replicas[replica] = value
    if not replicas:
        raise ValueError(f"{RAW_NAME} has no samples for stage 1")
    return replicas

class MetricsHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/metrics":
            self.send_error(404)
            return
        try:
            with urlopen(HEAD_METRICS, timeout=4) as response:
                replicas = talker_queue(response.read().decode())
        except (OSError, ValueError) as error:
            print(f"scrape failed: {error}", flush=True)
            self.send_error(503, "Talker queue unavailable")
            return
        print(f"stage=1 replicas={replicas} sum={sum(replicas.values()):g}", flush=True)
        payload = f"# TYPE {EXPORT_NAME} gauge\n{EXPORT_NAME} {sum(replicas.values()):g}\n"
        self.send_response(200)
        self.send_header("Content-Type", "text/plain; version=0.0.4")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload.encode())

    def log_message(self, format, *args):
        pass

if __name__ == "__main__":
    ThreadingHTTPServer(("0.0.0.0", 9090), MetricsHandler).serve_forever()
