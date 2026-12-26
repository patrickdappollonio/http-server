import argparse
import http.client
import os
import random
import socket
import subprocess
import tempfile
import time
from contextlib import contextmanager
from pathlib import Path

from parity import (
    NETWORK_TIMEOUT, PROCESS_TIMEOUT, environment, free_port, send_request, stop_server,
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
            if response.read(PREFIX_SIZE) != body[:PREFIX_SIZE]:
                raise RuntimeError("large download did not start with the expected bytes")
            yield client, response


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
    with paused_download(port, body) as (client, response):
        deadline = time.monotonic() + PROCESS_TIMEOUT
        process.terminate()
        wait_for_listener_close(port, deadline)
        if process.poll() is not None:
            raise RuntimeError(f"server exited with status {process.returncode} while the download was paused")

        process.terminate()
        offset = PREFIX_SIZE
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
                if os.name != "nt":
                    check_sigterm_drain(process, port, body)
            finally:
                stop_server(process)
        except (OSError, RuntimeError, http.client.HTTPException, subprocess.TimeoutExpired) as error:
            log.seek(0)
            raise SystemExit(f"lifecycle checks failed: {error}\n{log.read().decode(errors='replace')}") from error


def main():
    parser = argparse.ArgumentParser(description="Check concurrent clients and graceful shutdown over HTTP.")
    parser.add_argument("binary", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="http-server-lifecycle-") as root:
        run(args.binary.resolve(), Path(root))
    print("Lifecycle checks passed")


if __name__ == "__main__":
    main()
