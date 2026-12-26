import argparse
import http.client
import os
import random
import socket
import subprocess
import tempfile
import time
import zlib
from contextlib import contextmanager
from pathlib import Path

from parity import (
    NETWORK_TIMEOUT, PROCESS_TIMEOUT, environment, etag, free_port, send_request, stop_server,
    wait_for_server,
)

DOWNLOAD_SIZE = 16 * 1024 * 1024
PREFIX_SIZE = 4096
SMALL_BODY = b"another client\n"


@contextmanager
def paused_download(port, body):
    with socket.socket() as client:
        # A small receive window keeps the large response in flight while reads pause.
        client.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 64 * 1024)
        client.settimeout(NETWORK_TIMEOUT)
        client.connect(("127.0.0.1", port))
        client.sendall(b"GET /large.bin HTTP/1.1\r\nHost: fixture.test\r\n\r\n")
        with http.client.HTTPResponse(client) as response:
            response.begin()
            if response.status != 200 or response.getheader("Content-Length") != str(len(body)):
                raise RuntimeError("large download did not start with the expected status and length")
            prefix = response.read(PREFIX_SIZE)
            if prefix != body[:PREFIX_SIZE]:
                raise RuntimeError("large download did not start with the expected bytes")
            yield client, response, prefix


def check_next_request(port, phase):
    status, _, body = send_request(port, "GET", "/small.txt", {})
    if status != 200 or body != SMALL_BODY:
        raise RuntimeError(f"second request {phase} returned HTTP {status} and {body!r}")


def check_other_clients(port, body):
    with socket.create_connection(("127.0.0.1", port), timeout=NETWORK_TIMEOUT) as idle:
        idle.sendall(b"GET /small.txt HTTP/1.1\r\nHost: fixture.test\r\n")
        with paused_download(port, body):
            check_next_request(port, "while the first clients were idle or slow")
        check_next_request(port, "after the downloading client disconnected")


def check_resumed_download(port, body):
    with paused_download(port, body) as (_, _, prefix):
        offset = len(prefix)

    status, headers, remainder = send_request(port, "GET", "/large.bin", {"Range": f"bytes={offset}-"})
    if status != 206:
        raise RuntimeError(f"resuming at byte {offset} returned HTTP {status}")
    if headers.get("content-range") != [f"bytes {offset}-{len(body) - 1}/{len(body)}"]:
        raise RuntimeError(f"unexpected Content-Range on resume: {headers.get('content-range')}")
    if headers.get("content-length") != [str(len(body) - offset)]:
        raise RuntimeError(f"unexpected Content-Length on resume: {headers.get('content-length')}")
    if prefix + remainder != body:
        raise RuntimeError("resumed download did not match the original file")


def seconds_left(deadline):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError("SIGTERM drain exceeded the process timeout")
    return remaining


def wait_for_listener_close(port, deadline):
    while True:
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=min(0.2, seconds_left(deadline))):
                pass
        except ConnectionRefusedError:
            return
        except ConnectionResetError:
            pass
        time.sleep(0.025)


def check_sigterm_drain(process, port, body):
    with paused_download(port, body) as (client, response, prefix):
        deadline = time.monotonic() + PROCESS_TIMEOUT
        process.terminate()
        wait_for_listener_close(port, deadline)
        if process.poll() is not None:
            raise RuntimeError(f"server exited with status {process.returncode} while the download was paused")

        process.terminate()
        offset = len(prefix)
        while offset < len(body):
            client.settimeout(seconds_left(deadline))
            chunk = response.read1(64 * 1024)
            if not chunk:
                raise RuntimeError(f"SIGTERM truncated the download at {offset} of {len(body)} bytes")
            end = offset + len(chunk)
            if chunk != body[offset:end]:
                raise RuntimeError(f"SIGTERM drain returned incorrect bytes in the chunk at offset {offset}")
            offset = end

        status = process.wait(timeout=seconds_left(deadline))
        if status != 0:
            raise RuntimeError(f"server exited with status {status} after SIGTERM")


def run(binary, root):
    body = random.Random(0).randbytes(DOWNLOAD_SIZE)
    site = root / "site"
    site.mkdir()
    (site / "large.bin").write_bytes(body)
    (site / "small.txt").write_bytes(SMALL_BODY)
    port = free_port()
    with tempfile.TemporaryFile(dir=root) as log:
        process = subprocess.Popen(
            [binary, "-d", "site", "-p", str(port)], cwd=root, env=environment(root),
            stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT, start_new_session=True,
        )
        try:
            try:
                wait_for_server(process, port)
                if socket.has_ipv6:
                    with socket.socket(socket.AF_INET6) as probe:
                        try:
                            probe.bind(("::1", 0))
                        except OSError:
                            pass
                        else:
                            connection = http.client.HTTPConnection("::1", port, timeout=NETWORK_TIMEOUT)
                            try:
                                connection.request("GET", "/_/health")
                                assert connection.getresponse().read() == b"OK"
                            finally:
                                connection.close()
                check_other_clients(port, body)
                check_resumed_download(port, body)
                if os.name != "nt":
                    check_sigterm_drain(process, port, body)
            finally:
                stop_server(process)
        except (OSError, RuntimeError, http.client.HTTPException, subprocess.TimeoutExpired) as error:
            log.seek(0)
            raise SystemExit(f"lifecycle checks failed: {error}\n{log.read().decode(errors='replace')}") from error


def gzip_payload(port, path, status, tagged, fields):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=NETWORK_TIMEOUT)
    try:
        connection.request("GET", path, headers={"Accept-Encoding": "gzip", **fields})
        with connection.getresponse() as response:
            assert response.status == status, (fields, response.status)
            assert response.getheader("Content-Encoding") == "gzip"
            assert response.chunked
            encoded = response.read()
            assert response.getheader("ETag") == (etag(encoded) if tagged else None)
            decoder = zlib.decompressobj(31)
            decoded = decoder.decompress(encoded)
            assert decoder.eof and not decoder.unused_data, (path, status, len(decoded))
            return decoded, response.headers.get_boundary(), encoded
    finally:
        connection.close()


def check_gzip(binary, root):
    source = b"abcdefgh" * 16384 + random.Random(7).randbytes(6 * 1024 * 1024) + b"z" * 131089
    (root / "page.txt").write_bytes(source)
    first = None
    for code, options, tagged in [
        (404, ["--disable-etag"], False),
        (200, ["--etag-max-size", "8M"], True),
        (200, ["--etag-max-size", "4K"], False),
    ]:
        port = free_port()
        process = subprocess.Popen(
            [binary, "-p", str(port), "--gzip", "--custom-404", "page.txt", "--custom-404-code", str(code), *options],
            cwd=root, env=environment(root), stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
            start_new_session=True,
        )
        try:
            wait_for_server(process, port)
            decoded, _, encoded = gzip_payload(port, "/page.txt", 200, tagged, {})
            assert decoded == source
            if first is None:
                first = encoded
            assert encoded == first

            fields = {"Range": "bytes=100-900,140000-300000"}
            conditions = [{}]
            if tagged:
                identity = etag(source)
                status, headers, body = send_request(port, "GET", "/page.txt", {
                    "Accept-Encoding": "gzip", **fields, "If-Range": identity, "If-Match": identity,
                })
                assert status == 206 and headers.get("etag") == [identity]
                assert "content-encoding" not in headers and source[140000:300001] in body
                status, headers, body = send_request(port, "GET", "/missing", {
                    "Accept-Encoding": "gzip", **fields, "If-Range": "W/" + identity,
                })
                assert status == 200 and headers.get("etag") == [identity] and body == source
                conditions.extend([
                    {"If-None-Match": identity},
                    {"If-None-Match": etag(encoded)},
                    {"If-Match": "*", "If-Range": identity},
                ])
                for condition, expected_status in [
                    ({"If-None-Match": "*"}, 304),
                    ({"If-Match": identity}, 412),
                ]:
                    status, _, body = send_request(port, "GET", "/missing", {
                        "Accept-Encoding": "gzip", **fields, **condition,
                    })
                    assert status == expected_status and not body, (condition, status)

            for condition in conditions:
                decoded, boundary, _ = gzip_payload(port, "/missing", code, tagged, fields | condition)
                marker = b"--" + boundary.encode()
                expected = b"".join(
                    marker + f"\r\nContent-Range: bytes {lo}-{hi}/{len(source)}\r\n".encode()
                    + b"Content-Type: text/plain; charset=utf-8\r\n\r\n" + source[lo:hi + 1] + b"\r\n"
                    for lo, hi in [(100, 900), (140000, 300000)]
                ) + marker + b"--\r\n"
                assert decoded == expected
        finally:
            stop_server(process)


def main():
    parser = argparse.ArgumentParser(description="Check concurrent clients and graceful shutdown over HTTP.")
    parser.add_argument("binary", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="http-server-lifecycle-") as root:
        run(args.binary.resolve(), Path(root))
        check_gzip(args.binary.resolve(), Path(root))
    print("Lifecycle checks passed")


if __name__ == "__main__":
    main()
