import argparse
import http.client
import os
import re
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import time
from contextlib import ExitStack, closing, contextmanager, nullcontext
from pathlib import Path

from lifecycle import DOWNLOAD_SIZE, PREFIX_SIZE, SMALL_BODY, check_next_request, paused_download
from parity import NETWORK_TIMEOUT, PROCESS_TIMEOUT, environment, free_port, send_request, stop_server, wait_for_server

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
from tools import build


@contextmanager
def server(binary, root, *flags, output=None, errors=None, child_setup=None):
    port = free_port()
    with tempfile.TemporaryFile(dir=root) as log:
        process = subprocess.Popen(
            [binary, "-d", "site", "-p", str(port), *flags], cwd=root, env=environment(root),
            stdin=subprocess.DEVNULL, stdout=log if output is None else output, stderr=log if errors is None else errors,
            start_new_session=True, preexec_fn=child_setup,
        )
        try:
            wait_for_server(process, port)
            yield process, port, log
        finally:
            if process.stdout:
                process.stdout.close()
            stop_server(process)


def check_framing(binary, root):
    first = b"GET /_/health HTTP/1.1\r\nHost: test\r\n"
    last = b"GET /small.txt HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n"

    def connect():
        return socket.create_connection(("127.0.0.1", port), timeout=NETWORK_TIMEOUT)

    with server(binary, root) as (_, port, _):
        for header, body in [
            (b"Content-Length: 4", b"body"),
            (b"Transfer-Encoding: chunked", b'2;x="abc"\r\nbo\r\n2\r\ndy\r\n0\r\nX-Test: ok\r\n\r\n'),
        ]:
            for expect in (False, True):
                with connect() as client, client.makefile("rb") as stream:
                    client.sendall(first + header + (b"\r\nExpect: 100-continue" if expect else b"") + b"\r\n\r\n")
                    if expect:
                        assert stream.readline() == b"HTTP/1.1 100 Continue\r\n" and stream.readline() == b"\r\n"
                        client.sendall(body[:2])
                        body_tail = body[2:]
                    else:
                        body_tail = body
                    client.sendall(body_tail + last)
                    data = stream.read()
                    assert data.startswith(b"HTTP/1.1 200 ") and b"\r\n\r\nOKHTTP/1.1 200 " in data, data
                    assert data.endswith(SMALL_BODY), data
        for target in (b"/%00", b"/%ZZ", b"*"):
            with connect() as client, client.makefile("rb") as stream:
                client.sendall(b"HEAD " + target + b" HTTP/1.0\r\nHost: test\r\n\r\n")
                data = stream.read()
                assert data.startswith(b"HTTP/1.0 400 ") and data.partition(b"\r\n\r\n")[1:] == (b"\r\n\r\n", b""), data
        with connect() as client, client.makefile("rb") as stream:
            client.sendall(b"INVALID / HTTP/1.0\r\nHost: test\r\n\r\n")
            data = stream.read()
            assert data.startswith(b"HTTP/1.0 405 ") and b"\r\nAllow: GET, HEAD\r\n" in data, data
        with connect() as client, client.makefile("rb") as stream:
            client.sendall(b"?\r\nHEAD / HTTP/1.0\r\n\r\n")
            data = stream.read()
            assert data.startswith(b"HTTP/1.1 400 ") and data.partition(b"\r\n\r\n")[2], data
        with connect() as client, client.makefile("rb") as stream:
            client.sendall(first + b"Transfer-Encoding: chunked\r\n\r\ninvalid\r\n" + last)
            data = stream.read()
            assert data.startswith(b"HTTP/1.1 400 ") and data.count(b"HTTP/") == 1, data
        for framing in (b"Content-Length: 262145\r\n\r\n", b"Transfer-Encoding: chunked\r\n\r\n40001\r\n"):
            with connect() as client, client.makefile("rb") as stream:
                client.sendall(first + framing + last)
                data = stream.read()
                assert b"Connection: close\r\n" in data and data.count(b"HTTP/") == 1, data
        with connect() as client:
            client.sendall(first + b"Content-Length: 4\r\n\r\nab")
            client.shutdown(socket.SHUT_WR)
            assert client.recv(1) == b""
        check_next_request(port, "after incomplete body")


def check_burst(binary, root):
    with server(binary, root) as (_, port, _), ExitStack() as stack:
        connections = []
        for _ in range(384):
            connection = stack.enter_context(closing(http.client.HTTPConnection("127.0.0.1", port, timeout=NETWORK_TIMEOUT)))
            connection.request("GET", "/_/health")
            assert connection.getresponse().read() == b"OK"
            connections.append(connection)
        for connection in connections:
            connection.request("GET", "/small.txt")
        for connection in connections:
            response = connection.getresponse()
            assert response.status == 200 and response.read() == SMALL_BODY, response.status
    body = bytes(DOWNLOAD_SIZE)
    with server(binary, root) as (_, port, _), ExitStack() as stack:
        for _ in range(128):
            stack.enter_context(paused_download(port, body))
        check_next_request(port, "with paused downloads")
        with paused_download(port, body) as (_, response, _):
            assert response.read() == body[PREFIX_SIZE:]


def check_logs(binary, root):
    with server(binary, root) as (process, port, log):
        assert send_request(port, "HEAD", "/_/health", {})[0] == 200
        for _ in range(3):
            assert send_request(port, "INVALID", "/sensitive?token=hidden", {})[0] == 405
        with paused_download(port, bytes(DOWNLOAD_SIZE)) as (_, response, _):
            (root / "site/large.bin").write_bytes(b"")
            try:
                response.read()
            except http.client.IncompleteRead:
                pass
            else:
                raise RuntimeError("truncated a file during a transfer but the entire response arrived")
        check_next_request(port, "after file read failure")
        stop_server(process)
        log.seek(0)
        lines = log.read()
        assert re.search(rb'HEAD "/_/health".*; 0 bytes\)', lines), lines
        assert re.search(rb'read file.*Unexpected end of file.*[1-9][0-9]* bytes', lines), lines
        assert lines.count(b"rejected request") == 1 and b"405" in lines, lines
        assert b"sensitive" not in lines and b"hidden" not in lines, lines


def check_log_pressure(binary, root):
    with server(binary, root, output=subprocess.PIPE) as (process, port, log):
        with closing(http.client.HTTPConnection("127.0.0.1", port, timeout=NETWORK_TIMEOUT)) as connection:
            for _ in range(600):
                connection.request("GET", "/_/health?q=" + "a" * 1024)
                with connection.getresponse() as response:
                    assert response.read() == b"OK"
        check_next_request(port, "while log output was blocked")
        process.terminate()
        process.communicate(timeout=PROCESS_TIMEOUT)
        assert process.returncode == 0
        log.seek(0)
        assert b"dropped" in log.read()
    if Path("/dev/full").exists():
        with open("/dev/full", "wb") as full, server(binary, root, output=full) as (process, port, log):
            check_next_request(port, "when stdout failed")
            stop_server(process)
            log.seek(0)
            assert b"write stdout" in log.read()
        with open("/dev/full", "wb") as full, server(binary, root, "--gzip", errors=full) as (process, port, log):
            check_next_request(port, "when stderr failed")
            stop_server(process)
            log.seek(0)
            assert b"dropped 1 log entries due to write stderr" in log.read()


def check_backoff(binary, root):
    if not Path("/proc/self/fd").is_dir():
        return
    import resource

    def limit_files():
        resource.setrlimit(resource.RLIMIT_NOFILE, (48, 48))

    with server(binary, root, child_setup=limit_files) as (process, port, log):
        with closing(http.client.HTTPConnection("127.0.0.1", port, timeout=NETWORK_TIMEOUT)) as connection:
            connection.request("GET", "/_/health")
            assert connection.getresponse().read() == b"OK"
            with ExitStack() as stack:
                for _ in range(64):
                    stack.enter_context(socket.create_connection(("127.0.0.1", port), timeout=NETWORK_TIMEOUT))
                deadline = time.monotonic() + NETWORK_TIMEOUT
                while time.monotonic() < deadline:
                    if b"accept client" in os.pread(log.fileno(), 65536, 0):
                        break
                    time.sleep(0.01)
                else:
                    raise TimeoutError("server never reached the test descriptor limit")
                connection.request("GET", "/_/health")
                assert connection.getresponse().read() == b"OK"
            check_next_request(port, "after the descriptor limit cleared")
        stop_server(process)
        log.seek(0)
        out = log.read()
        assert out.count(b"accept client: Too many open files") == 1, out


def check_deadline(binary, root):
    with server(binary, root) as (process, port, log):
        with paused_download(port, bytes(DOWNLOAD_SIZE)):
            process.terminate()
            assert process.wait(timeout=PROCESS_TIMEOUT) == 0
        log.seek(0)
        out = log.read()
        assert b"1 unfinished transfers" in out and b"Server closed" not in out, out
    for paused in (False, True):
        with server(binary, root, output=subprocess.PIPE) as (process, port, log):
            with closing(http.client.HTTPConnection("127.0.0.1", port, timeout=NETWORK_TIMEOUT)) as connection:
                for _ in range(128):
                    connection.request("GET", "/_/health?q=" + "a" * 1024)
                    assert connection.getresponse().read() == b"OK"
            with paused_download(port, bytes(DOWNLOAD_SIZE)) if paused else nullcontext():
                process.terminate()
                assert process.wait(timeout=PROCESS_TIMEOUT) == 1
            if paused:
                log.seek(0)
                assert b"1 unfinished transfers" in log.read()


def wait_until_open(process, path):
    deadline = time.monotonic() + NETWORK_TIMEOUT
    while time.monotonic() < deadline:
        if any(fd.resolve() == path for fd in Path(f"/proc/{process.pid}/fd").iterdir()):
            return
        time.sleep(0.001)
    raise TimeoutError("compression did not start")


def check_compression(binary, root):
    if not Path("/proc/self/fd").is_dir():
        return
    path = root / "site/zero.txt"
    with path.open("wb") as file:
        file.truncate(128 * 1024 * 1024)
    request = b"GET /zero.txt HTTP/1.1\r\nHost: fixture.test\r\nAccept-Encoding: gzip\r\n\r\n"
    with server(binary, root, "--gzip") as (process, port, log):
        with socket.create_connection(("127.0.0.1", port), timeout=NETWORK_TIMEOUT) as client:
            client.sendall(request)
            wait_until_open(process, path)
            assert send_request(port, "GET", "/_/health", {})[2] == b"OK"
            check_next_request(port, "during compression")
            client.setblocking(False)
            try:
                client.recv(1, socket.MSG_PEEK)
            except BlockingIOError:
                pass
            else:
                raise RuntimeError("the short responses waited for compression to finish")
            client.settimeout(NETWORK_TIMEOUT)
            with http.client.HTTPResponse(client) as response:
                response.begin()
                assert response.getheader("Etag") and response.getheader("Content-Encoding") == "gzip"
                assert response.read()
        with socket.create_connection(("127.0.0.1", port), timeout=NETWORK_TIMEOUT) as client:
            client.sendall(request)
            wait_until_open(process, path)
            client.sendall(b"GET /small.txt HTTP/1.1\r\nHost: fixture.test\r\n\r\n")
            check_next_request(port, "with a pipelined request")
            client.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
        deadline = time.monotonic() + 0.15
        while any(fd.resolve() == path for fd in Path(f"/proc/{process.pid}/fd").iterdir()):
            if time.monotonic() >= deadline:
                raise TimeoutError("compression continued after a pipelined client reset")
            time.sleep(0.001)
        with socket.create_connection(("127.0.0.1", port), timeout=NETWORK_TIMEOUT) as client:
            client.sendall(request)
            wait_until_open(process, path)
            check_next_request(port, "before an incomplete read")
            path.write_bytes(b"")
            with http.client.HTTPResponse(client) as response:
                response.begin()
                assert response.status == 500
                assert str(root).encode() not in response.read()
        check_next_request(port, "after an incomplete read")
        stop_server(process)
        log.seek(0)
        out = log.read()
        assert b"prepare response: HTTP 500" in out
        assert re.search(rb"pending transfer: .*reset.* after 0 bytes", out, re.I), out


def build_short_drain(work):
    work.mkdir()
    for path in [*ROOT.glob("*.blood"), ROOT / "package.lock"]:
        shutil.copyfile(path, work / path.name)
    transport = work / "transport.blood"
    code = transport.read_text(encoding="utf-8")
    deadline = "priv const DRAIN_NS: u64 = 300_000_000_000"
    if code.count(deadline) != 1:
        raise RuntimeError("expected a single five-minute drain deadline in transport.blood")
    transport.write_text(code.replace(deadline, "priv const DRAIN_NS: u64 = 350_000_000"), encoding="utf-8")
    env = {**os.environ, "BLOOD_PKG_OFFICIAL_REPO": build.official_repo()}
    subprocess.run(["blood", "build", "-o", "http-server"], cwd=work, env=env, check=True)
    return work / "http-server"


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("binary", type=Path)
    drain = parser.add_mutually_exclusive_group()
    drain.add_argument("--build-short-drain", action="store_true", help="build a temporary server for deadline checks")
    drain.add_argument("--short-drain-binary", type=Path, help="build with DRAIN_NS set to 350000000")
    args = parser.parse_args()
    failures = []
    with tempfile.TemporaryDirectory(prefix="http-server-transport-") as folder:
        root = Path(folder)
        (root / "site").mkdir()
        (root / "site/small.txt").write_bytes(SMALL_BODY)
        (root / "site/large.bin").write_bytes(bytes(DOWNLOAD_SIZE))
        if args.build_short_drain:
            check_deadline(build_short_drain(root / "build"), root)
        elif args.short_drain_binary:
            check_deadline(args.short_drain_binary.resolve(), root)
        for check in (check_framing, check_burst, check_logs, check_log_pressure, check_compression, check_backoff):
            try:
                check(args.binary.resolve(), root)
            except (AssertionError, RuntimeError, OSError, http.client.HTTPException) as error:
                failures.append(f"{check.__name__} failed {error}")
    if failures:
        raise SystemExit("\n".join(failures))
    print("Transport checks passed")


if __name__ == "__main__":
    main()
