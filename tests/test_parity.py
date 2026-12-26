import gzip
import hashlib
import unittest
from tempfile import TemporaryDirectory
from pathlib import Path

from parity import normalize_response


class GzipParity(unittest.TestCase):
    def test_rejects_digest_of_decoded_payload(self):
        body = b"compressed fixture"
        headers = {
            "content-encoding": ["gzip"],
            "etag": ['"' + hashlib.sha1(body).hexdigest() + '"'],
        }
        with TemporaryDirectory() as work:
            root = Path(work)
            (root / "site").mkdir()
            with self.assertRaises(ValueError):
                normalize_response(gzip.compress(body), headers, root, 200, "test")
