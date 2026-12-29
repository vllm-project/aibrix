import os
import threading
import unittest
from http.client import HTTPConnection, IncompleteRead
from unittest.mock import patch

with patch.dict(os.environ, HEAD_METRICS="http://encoder/metrics"):
    import exporter


class ExporterTest(unittest.TestCase):
    @patch.object(exporter, "urlopen")
    def test_truncated_scrape_returns_503(self, urlopen):
        response = urlopen.return_value.__enter__.return_value
        response.read.side_effect = IncompleteRead(b"partial", 10)
        self.assert_scrape_status(503)

    @patch.object(exporter, "urlopen")
    def test_malformed_duplicate_returns_503(self, urlopen):
        sample = b'vllm_omni:stage_waiting_requests{stage="1"}'
        response = urlopen.return_value.__enter__.return_value
        response.read.return_value = sample + b" 0\n" + sample + b"\n"
        self.assert_scrape_status(503)

    def test_aggregate_queue(self):
        metrics = (
            'vllm_omni:stage_waiting_requests{stage="0"} 7\n'
            'vllm_omni:stage_waiting_requests{model="wan",stage="1"} 2.0 123\n'
        )
        self.assertEqual(exporter.dit_queue(metrics), 2)

    def test_invalid_queue(self):
        sample = 'vllm_omni:stage_waiting_requests{stage="1"}'
        for value in ("", "NaN", "+Inf", "-1", "0 extra", "0\n" + sample + " 1"):
            with self.subTest(value=value), self.assertRaises(ValueError):
                exporter.dit_queue(f"{sample} {value}")

    def assert_scrape_status(self, status):
        with exporter.ThreadingHTTPServer(("127.0.0.1", 0), exporter.MetricsHandler) as server:
            thread = threading.Thread(target=server.handle_request, daemon=True)
            thread.start()
            client = HTTPConnection(*server.server_address, timeout=3)
            self.addCleanup(client.close)
            client.request("GET", "/metrics")
            self.assertEqual(client.getresponse().status, status)
            thread.join(timeout=3)
