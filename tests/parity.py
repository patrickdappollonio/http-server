import argparse
import base64
import difflib
import gzip
import hashlib
import http.client
import json
import os
import re
import socket
import subprocess
import tempfile
import time
from pathlib import Path

from parity_cases import ASSETS, CLI_CASES, SCENARIOS, fixture

BASELINE = Path(__file__).with_name("parity_baseline.json")
RELEASE_VERSION = "2.10.3"
DEVELOPMENT_VERSION = "development"
NETWORK_TIMEOUT = 6
PROCESS_TIMEOUT = 8
TRANSPORT_HEADERS = {"connection", "date", "keep-alive", "transfer-encoding"}
LOG_TIMESTAMP = re.compile(rb"(?m)^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} ")
STATIC_ETAG = "{static-etag}"


def environment(root, overrides=None):
    return {
        "PATH": os.environ.get("PATH", os.defpath),
        "TZ": "UTC",
        "LC_ALL": "C",
        "XDG_CACHE_HOME": str(root / "cache"),
        **(overrides or {}),
    }


def etag(body):
    return '"' + hashlib.sha1(body).hexdigest() + '"'


def normalize_log(output, root):
    return LOG_TIMESTAMP.sub(b"", output).replace(os.fsencode(root) + b"/", b"<fixture>/")


def run_cli(binary, root, name, version, allow_unprinted_version):
    result = subprocess.run(
        [binary, *CLI_CASES[name]], cwd=root, env=environment(root), stdin=subprocess.DEVNULL,
        capture_output=True, timeout=PROCESS_TIMEOUT,
    )
    stdout = normalize_log(result.stdout, root)
    if name in {"version", "short-version"}:
        expected = f"http-server version {version}\n".encode()
        # The Go logger can exit before forwarding the version line.
        if stdout == expected or (allow_unprinted_version and not stdout):
            stdout = b"http-server version {build-version}\n"
    return {
        "exit": result.returncode,
        "stdout": stdout,
        "stderr": normalize_log(result.stderr, root),
    }


def free_port():
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        return probe.getsockname()[1]


def wait_for_server(process, port):
    deadline = time.monotonic() + NETWORK_TIMEOUT
    while process.poll() is None and time.monotonic() < deadline:
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=0.2):
                return
        except ConnectionRefusedError:
            time.sleep(0.025)
    raise RuntimeError(f"server did not listen on the requested port (exit {process.poll()})")


def stop_server(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=PROCESS_TIMEOUT)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=PROCESS_TIMEOUT)
            raise RuntimeError("server did not exit after SIGTERM")


def single_header(headers, name):
    values = headers.get(name, [])
    return values[0] if len(values) == 1 else None


def normalize_directory_sizes(body, content_type, root):
    # Directory metadata reports different sizes on different filesystems.
    for directory in (root / "site").iterdir():
        if not directory.is_dir():
            continue
        name = re.escape(os.fsencode(directory.name))
        size = str(directory.stat().st_size).encode()
        if content_type == "application/json":
            pattern = rb'("name":"' + name + rb'","size":)' + size + rb'(,"is_directory":true)'
            body = re.sub(pattern, rb"\g<1>0\2", body)
        elif body.startswith(b"Current directory:"):
            pattern = rb"(?m)^(DIR +" + name + rb" +)" + size + rb"( +)(?=\d{4}-\d{2}-\d{2}T)"
            body = re.sub(pattern, lambda match: match[1] + b"0" + b" " * (
                len(size) + len(match[2]) - 1
            ), body)
    return body


def normalize_response(raw_body, headers, root, status, version):
    content_type = single_header(headers, "content-type") or ""
    body = raw_body
    if raw_body and single_header(headers, "content-encoding") == "gzip":
        body = gzip.decompress(raw_body)

    if status == 206 and content_type.startswith("multipart/byteranges; boundary="):
        boundary = content_type.removeprefix("multipart/byteranges; boundary=")
        if re.fullmatch(r"[0-9a-f]{60}", boundary):
            canonical = "0" * len(boundary)
            pattern = rb"(?m)^--" + boundary.encode() + rb"(?=(?:--)?\r$)"
            body = re.sub(pattern, b"--" + canonical.encode(), body)
            headers["content-type"] = [content_type.replace(boundary, canonical)]

    if status == 200:
        body = normalize_directory_sizes(body, content_type, root)

    if content_type.startswith("text/html"):
        asset_prefix = ASSETS.replace("{build-version}", version).encode()
        generator = b'<meta name="generator" content="github.com/patrickdappollonio/http-server '
        body = body.replace(asset_prefix + b"/", ASSETS.encode() + b"/")
        body = body.replace(generator + version.encode() + b'">', generator + b'{build-version}">')

    if body != raw_body:
        if single_header(headers, "content-length") == str(len(raw_body)):
            headers["content-length"] = [str(len(body))]
        if single_header(headers, "etag") == etag(raw_body):
            headers["etag"] = [etag(body)]
    return body


def send_request(port, method, target, fields):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=NETWORK_TIMEOUT)
    try:
        connection.request(method, target, headers={
            "Host": "fixture.test", "Connection": "close", **fields,
        })
        with connection.getresponse() as response:
            headers = {}
            for name, value in response.getheaders():
                name = name.lower()
                if name not in TRANSPORT_HEADERS:
                    headers.setdefault(name, []).append(value)
            body = response.fp.read() if method == "HEAD" else response.read()
            return response.status, headers, body
    finally:
        connection.close()


def request(port, root, probe, version):
    file_etag = etag((root / "site/hello.txt").read_bytes())
    fields = {name: value.replace(STATIC_ETAG, file_etag) for name, value in probe.headers.items()}
    target = probe.target.replace("{build-version}", version)
    status, headers, raw_body = send_request(port, probe.method, target, fields)
    content_type = single_header(headers, "content-type") or ""
    if probe.method == "HEAD" and content_type.startswith("text/html") and not raw_body:
        # HTML metadata on HEAD can describe the version-stamped GET representation.
        get_status, get_headers, get_body = send_request(port, "GET", target, fields)
        encoding = single_header(headers, "content-encoding")
        if get_status == status and encoding == single_header(get_headers, "content-encoding"):
            normalize_response(get_body, headers, root, status, version)
    else:
        raw_body = normalize_response(raw_body, headers, root, status, version)
    return {"status": status, "headers": headers, "body": raw_body}


def run_scenario(binary, root, scenario, version):
    observations = {}
    port = free_port()
    flags = scenario.flags
    env = scenario.env.copy()
    if scenario.port_env:
        env[scenario.port_env] = str(port)
    else:
        flags = (*flags, "-p", str(port))

    with tempfile.TemporaryFile(dir=root) as stdout, tempfile.TemporaryFile(dir=root) as stderr:
        process = subprocess.Popen(
            [binary, *flags], cwd=root / scenario.cwd, env=environment(root, env),
            stdin=subprocess.DEVNULL, stdout=stdout, stderr=stderr, start_new_session=True,
        )
        launch_error = None
        try:
            wait_for_server(process, port)
            for probe in scenario.requests:
                try:
                    observations[probe.name] = request(port, root, probe, version)
                except (OSError, ValueError, http.client.HTTPException) as error:
                    observations[probe.name] = {"error": str(error)}
        except (OSError, RuntimeError) as error:
            launch_error = str(error)
        finally:
            try:
                stop_server(process)
            except RuntimeError as error:
                launch_error = str(error)

        stdout.seek(0)
        stderr.seek(0)
        output = normalize_log(stdout.read(), root)
        start, marker, _ = output.partition(b"Starting server...\n")
        output = start + marker
        output = output.replace(b"Configured to use port: " + str(port).encode() + b"\n",
                                b"Configured to use port: <port>\n")
        startup = {
            "exit": process.returncode,
            "stdout": output,
            "stderr": normalize_log(stderr.read(), root),
        }
        if launch_error:
            startup["error"] = launch_error
        return {"startup": startup, **observations}


def observe(binary, root, selected, version, allow_unprinted_version=False):
    cases = {}
    if "cli" in selected:
        for name in CLI_CASES:
            try:
                cases[f"cli/{name}"] = run_cli(binary, root, name, version, allow_unprinted_version)
            except (OSError, subprocess.TimeoutExpired) as error:
                cases[f"cli/{name}"] = {"error": str(error)}
    for name in SCENARIOS:
        if name not in selected:
            continue
        try:
            observations = run_scenario(binary, root, SCENARIOS[name], version)
        except OSError as error:
            observations = {"startup": {"error": str(error)}}
        cases.update({f"{name}/{probe}": value for probe, value in observations.items()})
    return cases


def compact_bytes(value):
    if len(value) > 640:
        return {"bytes": len(value), "sha256": hashlib.sha256(value).hexdigest()}
    try:
        return value.decode("utf-8")
    except UnicodeDecodeError:
        return {"base64": base64.b64encode(value).decode("ascii")}


def compact(observations):
    return {name: {
        key: compact_bytes(value) if isinstance(value, bytes) else value
        for key, value in observation.items()
    } for name, observation in observations.items()}


def show_difference(expected, actual, expected_raw, actual_raw):
    for key in sorted(expected.keys() | actual.keys()):
        if expected.get(key) == actual.get(key):
            continue
        if key == "headers":
            old = expected.get(key, {})
            new = actual.get(key, {})
            for name in sorted(old.keys() | new.keys()):
                if old.get(name) != new.get(name):
                    print(f"  {name}: expected {old.get(name)}, got {new.get(name)}")
        else:
            print(f"  {key}: expected {expected.get(key)!r}, got {actual.get(key)!r}")
            old = expected_raw.get(key)
            new = actual_raw.get(key)
            if isinstance(old, bytes) and isinstance(new, bytes) and max(len(old), len(new)) > 640:
                diff = difflib.unified_diff(
                    old.decode("utf-8", "replace").splitlines(),
                    new.decode("utf-8", "replace").splitlines(),
                    fromfile="reference", tofile="candidate", lineterm="",
                )
                for _, line in zip(range(24), diff):
                    print("   ", line[:220])


def compare(expected, actual, expected_raw, actual_raw):
    mismatches = 0
    for name in sorted(expected.keys() | actual.keys()):
        if name not in expected or name not in actual:
            print(f"{name}: {'no expectation' if name not in expected else 'no observation'}")
        elif expected[name] != actual[name]:
            print(name)
            show_difference(expected[name], actual[name], expected_raw.get(name, {}), actual_raw[name])
        else:
            continue
        mismatches += 1
    print(f"{len(expected.keys() | actual.keys())} checks, {mismatches} mismatches")
    return int(mismatches > 0)


def main():
    parser = argparse.ArgumentParser(description="Check an http-server executable against Go behavior.")
    parser.add_argument("candidate", type=Path)
    parser.add_argument("reference", nargs="?", type=Path)
    parser.add_argument("--candidate-version", default=DEVELOPMENT_VERSION)
    parser.add_argument("--reference-version", default=RELEASE_VERSION)
    parser.add_argument("--baseline", type=Path, default=BASELINE)
    parser.add_argument("--record", type=Path, help="write observations for a trusted reference binary")
    parser.add_argument("--scratch", type=Path, help="parent directory for the temporary fixture")
    groups = {"cli", *SCENARIOS}
    parser.add_argument("--only", choices=sorted(groups), action="append")
    args = parser.parse_args()
    if args.record and (args.reference or args.only):
        parser.error("--record captures the full suite from one reference binary")
    if not all(re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+-]*", version)
               for version in (args.candidate_version, args.reference_version)):
        parser.error("version labels must be valid single path components")
    selected = set(args.only) if args.only else groups

    with tempfile.TemporaryDirectory(prefix="http-server-parity-", dir=args.scratch) as work:
        root = Path(work)
        fixture(root)
        expected_raw = {}
        if args.reference:
            expected_raw = observe(args.reference.resolve(), root, selected, args.reference_version,
                                   allow_unprinted_version=True)
            failures = [name for name, observation in expected_raw.items() if "error" in observation]
            if failures:
                for name in failures:
                    print(f"Reference {name}: {expected_raw[name]['error']}")
                return 2
            expected = compact(expected_raw)
        elif not args.record:
            expected = {
                name: result for name, result in json.loads(args.baseline.read_text()).items()
                if name.split("/", 1)[0] in selected
            }

        self_comparison = bool(args.reference and args.reference.resolve() == args.candidate.resolve()
                               and args.candidate_version == args.reference_version)
        actual_raw = observe(args.candidate.resolve(), root, selected, args.candidate_version,
                             allow_unprinted_version=bool(args.record) or self_comparison)
        actual = compact(actual_raw)
        if args.record:
            failures = [name for name, observation in actual.items() if "error" in observation]
            if failures:
                for name in failures:
                    print(f"{name}: {actual[name]['error']}")
                return 2
            generator = b'github.com/patrickdappollonio/http-server {build-version}">'
            if actual["default/style"]["status"] != 200 or generator not in actual_raw["default/html"]["body"]:
                print("The reference's asset path or generator metadata uses a different version label")
                return 2
            args.record.write_text(json.dumps(actual, indent=2, ensure_ascii=False) + "\n")
            print(f"Recorded {len(actual)} checks in {args.record}")
            return 0

        return compare(expected, actual, expected_raw, actual_raw)


if __name__ == "__main__":
    raise SystemExit(main())
