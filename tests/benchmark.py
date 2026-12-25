import argparse
import http.client
import json
import math
import os
import statistics
import subprocess
import sys
import tempfile
import time
from dataclasses import dataclass
from pathlib import Path

from parity import NETWORK_TIMEOUT, environment, free_port, stop_server, wait_for_server
from parity_cases import FILE_TIME

MIB = 1024 * 1024
REQUEST_HEADERS = {"Host": "fixture.test", "Accept-Encoding": "identity"}


@dataclass(frozen=True)
class Workload:
    name: str
    target: str
    content_type: str
    body: bytes
    requests: int


@dataclass(frozen=True)
class Sample:
    seconds: float
    client_cpu_seconds: float
    latencies_ms: list[float]


def make_workloads(root):
    site = root / "site"
    listing = site / "listing"
    listing.mkdir(parents=True)
    block = bytes(range(256))
    small = block * 4
    large = block * (8 * MIB // len(block))
    (site / "small.bin").write_bytes(small)
    (site / "large.bin").write_bytes(large)

    files = []
    timestamp = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(FILE_TIME))
    for number in range(64):
        name = f"entry-{number:02d}.txt"
        path = listing / name
        body = b"benchmark entry\n"
        path.write_bytes(body)
        os.utime(path, (FILE_TIME, FILE_TIME))
        files.append({
            "name": name, "size": len(body), "is_directory": False,
            "mod_time": timestamp, "path": f"/listing/{name}",
        })
    directory = {"current_path": "/listing/", "parent_path": "/", "files": files}
    directory_body = (json.dumps(directory, separators=(",", ":")) + "\n").encode()
    return (
        Workload("static-small", "/small.bin", "application/octet-stream", small, 2000),
        Workload("static-large", "/large.bin", "application/octet-stream", large, 32),
        Workload("directory-json", "/listing/?output=json", "application/json", directory_body, 600),
    )


def request(connection, workload):
    started = time.perf_counter()
    connection.request("GET", workload.target, headers=REQUEST_HEADERS)
    with connection.getresponse() as response:
        if response.status != 200:
            raise RuntimeError(f"expected HTTP 200, got HTTP {response.status}")
        if response.version != 11 or response.will_close:
            raise RuntimeError("server did not provide persistent HTTP/1.1")
        body = response.read(len(workload.body) + 1)
        latency_ms = (time.perf_counter() - started) * 1000
        content_type = response.getheader("Content-Type")
        if content_type != workload.content_type:
            raise RuntimeError(f"expected Content-Type {workload.content_type}, got {content_type!r}")
        encoding = response.getheader("Content-Encoding")
        if encoding not in (None, "identity"):
            raise RuntimeError(f"expected identity encoding, got {encoding!r}")
        if body != workload.body:
            raise RuntimeError(
                f"body mismatch (expected {len(workload.body)} bytes, got {len(body)} bytes)"
            )
        return latency_ms


def measure(port, workload, warmup, requests):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=NETWORK_TIMEOUT)
    try:
        connection.connect()
        for _ in range(warmup):
            request(connection, workload)

        cpu_started = time.process_time()
        started = time.perf_counter()
        latencies = [request(connection, workload) for _ in range(requests)]
        seconds = time.perf_counter() - started
        return Sample(seconds, time.process_time() - cpu_started, latencies)
    finally:
        connection.close()


def run_sample(binary, root, workloads, warmup, requests):
    port = free_port()
    process = subprocess.Popen(
        [str(binary), "-d", "site", "-p", str(port)], cwd=root, env=environment(root),
        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        start_new_session=True,
    )
    try:
        wait_for_server(process, port)
        results = {}
        for workload in workloads:
            try:
                results[workload.name] = measure(port, workload, warmup, requests or workload.requests)
            except (OSError, RuntimeError, http.client.HTTPException) as error:
                raise RuntimeError(f"{workload.name} ({workload.target}) — {error}") from error
        if process.poll() is not None:
            raise RuntimeError(f"server exited during the sample ({process.returncode})")
        return results
    finally:
        stop_server(process)


def report(binaries, workloads, results, args):
    for label, binary in binaries.items():
        print(f"{label} = {binary}")
    counts = ", ".join(f"{workload.name} {args.requests or workload.requests}" for workload in workloads)
    print(f"{args.samples} samples per server, {args.warmup} warmup requests per workload and sample")
    print(f"Timed requests per sample = {counts}")
    print(f"{'Workload':<16} {'Server':<10} {'Bytes':>9} {'req/s':>10} "
          f"{'req/s range':>19} {'MiB/s':>9} {'p50 ms':>9} {'p95 ms':>9} {'Client CPU':>11}")
    for workload in workloads:
        for label in binaries:
            samples = [result[workload.name] for result in results[label]]
            rates = [len(sample.latencies_ms) / sample.seconds for sample in samples]
            rate = statistics.median(rates)
            latencies = sorted(latency for sample in samples for latency in sample.latencies_ms)
            p95 = latencies[math.ceil(len(latencies) * 0.95) - 1]
            cpu = statistics.median(sample.client_cpu_seconds / sample.seconds for sample in samples)
            print(f"{workload.name:<16} {label:<10} {len(workload.body):>9} {rate:>10.1f} "
                  f"{min(rates):>8.1f}–{max(rates):<10.1f} {rate * len(workload.body) / MIB:>9.1f} "
                  f"{statistics.median(latencies):>9.3f} {p95:>9.3f} {cpu:>10.0%}")


def main():
    parser = argparse.ArgumentParser(description="Compare two http-server executables over loopback")
    parser.add_argument("candidate", type=Path)
    parser.add_argument("reference", type=Path)
    parser.add_argument("--samples", type=int, default=6, help="samples per executable (default 6)")
    parser.add_argument("--warmup", type=int, default=8, help="warmup requests per workload (default 8)")
    parser.add_argument("--requests", type=int, help="override timed requests per workload")
    parser.add_argument("--scratch", type=Path, help="parent directory for the temporary fixture")
    args = parser.parse_args()
    if args.samples < 2 or args.warmup < 1 or (args.requests is not None and args.requests < 1):
        parser.error("use at least two samples, one warmup request and one timed request")
    binaries = {"reference": args.reference.resolve(), "candidate": args.candidate.resolve()}
    results = {label: [] for label in binaries}

    try:
        with tempfile.TemporaryDirectory(prefix="http-server-benchmark-", dir=args.scratch) as work:
            root = Path(work)
            workloads = make_workloads(root)
            for index in range(args.samples):
                order = binaries if index % 2 == 0 else reversed(binaries)
                for label in order:
                    try:
                        result = run_sample(binaries[label], root, workloads, args.warmup, args.requests)
                    except (OSError, RuntimeError) as error:
                        raise RuntimeError(f"{label} sample {index + 1} ({binaries[label]}) — {error}") from error
                    results[label].append(result)
    except (OSError, RuntimeError) as error:
        print(f"Benchmark failed — {error}", file=sys.stderr)
        return 1

    report(binaries, workloads, results, args)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
