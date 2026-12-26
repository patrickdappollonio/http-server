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
import zlib
from copy import deepcopy
from pathlib import Path

from parity_cases import (
    ASSETS, CLI_CASES, CORRECTED_BODIES, EXTRA_CLI, EXTRA_SCENARIOS, HTTP_FILE_TIME,
    GZIP, REDIRECTS, REJECTED_CONFIGS, RELEASE_GZIP_ETAG, SAFETY, SCENARIOS, STREAM_FILE, fixture, safety_fixture,
)

BASELINE = Path(__file__).with_name("parity_baseline.json")
RELEASE_VERSION = "2.10.3"
LINUX_AMD64_RELEASE_SHA256 = "85daedaaef4aa6f72a188e5a454c209db4dfeb39aac497988821e28a528e9403"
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


def run_cli(binary, root, name, flags, version, allow_unprinted_version):
    result = subprocess.run(
        [binary, *flags], cwd=root, env=environment(root), stdin=subprocess.DEVNULL,
        capture_output=True, timeout=PROCESS_TIMEOUT,
    )
    stdout = normalize_log(result.stdout, root)
    observation = {
        "exit": result.returncode,
        "stdout": stdout,
        "stderr": normalize_log(result.stderr, root),
    }
    if name in {"version", "short-version"}:
        expected = f"http-server version {version}\n".encode()
        # The Go logger can exit before forwarding the version line.
        if stdout == expected or (allow_unprinted_version and not stdout):
            observation["stdout"] = b"http-server version {build-version}\n"
        else:
            observation["error"] = f"{flags[-1]} expected {expected!r}, got {stdout!r}"
    return observation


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
        if "etag" in headers and single_header(headers, "etag") != etag(raw_body):
            raise ValueError("gzip ETag does not match the compressed body")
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


def check_gzip_cache(port, target, headers, raw_body):
    current = etag(raw_body)
    if single_header(headers, "etag") != current or single_header(headers, "content-encoding") != "gzip":
        raise ValueError("expected gzip with a wire ETag")
    old = RELEASE_GZIP_ETAG if current != RELEASE_GZIP_ETAG else etag(gzip.decompress(raw_body))
    status, fresh, body = send_request(port, "GET", target, GZIP | {"If-None-Match": old})
    if status != 200 or body != raw_body or single_header(fresh, "etag") != current or single_header(fresh, "content-encoding") != "gzip":
        raise ValueError("different gzip validator did not return a fresh representation")
    status, cached, body = send_request(port, "GET", target, GZIP | {"If-None-Match": current})
    if status != 304 or body or single_header(cached, "etag") != current:
        raise ValueError("current gzip validator did not allow reuse")


def check_gzip_head(port, version):
    status, head, body = send_request(port, "HEAD", "/", GZIP)
    _, identity, page = send_request(port, "GET", "/", {"Accept-Encoding": "identity"})
    if status != 200 or body or head != identity or single_header(head, "etag") != etag(page):
        raise ValueError("generated HEAD metadata differs from the uncompressed page")
    target = ASSETS.replace("{build-version}", version) + "/fonts"
    status, headers, body = send_request(port, "HEAD", target, GZIP)
    if status != 301 or body or "content-length" in headers or single_header(headers, "location") != "fonts/":
        raise ValueError("unexpected embedded directory HEAD redirect")


def request(port, root, probe, version):
    file_etag = etag((root / "site/hello.txt").read_bytes())
    fields = {name: value.replace(STATIC_ETAG, file_etag) for name, value in probe.headers.items()}
    target = probe.target.replace("{build-version}", version)
    status, headers, raw_body = send_request(port, probe.method, target, fields)
    if probe.name == "unsupported-method":
        if send_request(port, "UNKNOWN", target, fields) != (status, headers, raw_body):
            raise ValueError("unsupported methods returned different rejection responses")
    if probe.name == "compress-text":
        check_gzip_cache(port, target, headers, raw_body)
        check_gzip_head(port, version)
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


def stream_checks(port):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=NETWORK_TIMEOUT)
    try:
        connection.connect()
        first_socket = connection.sock
        results = {}
        for name, headers in (("stream", {}), ("stream-gzip", {"Accept-Encoding": "gzip"})):
            connection.request("GET", "/stream.txt", headers=headers)
            with connection.getresponse() as response:
                body = response.read()
                if response.getheader("ETag") is not None:
                    raise ValueError("stream above the configured ETag limit has a validator")
                if response.getheader("Content-Encoding") == "gzip":
                    body = gzip.decompress(body)
                results[name] = {
                    "status": response.status,
                    "encoding": response.getheader("Content-Encoding"),
                    "body": body == STREAM_FILE,
                    "same_socket": connection.sock is first_socket,
                }
        connection.request("GET", "/_/health")
        with connection.getresponse() as response:
            results["after-stream"] = {
                "status": response.status, "body": response.read(),
                "same_socket": connection.sock is first_socket,
            }
        return results
    finally:
        connection.close()


REQUEST_ERRORS = (OSError, ValueError, EOFError, zlib.error, http.client.HTTPException)


def run_scenario(binary, root, scenario, version, reject_config=False):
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
                except REQUEST_ERRORS as error:
                    observations[probe.name] = {"error": str(error)}
            if scenario is SAFETY:
                try:
                    observations.update(stream_checks(port))
                except REQUEST_ERRORS as error:
                    observations["stream"] = {"error": str(error)}
        except RuntimeError as error:
            if reject_config and process.returncode == 1:
                observations = {probe.name: {"listening": False} for probe in scenario.requests}
            else:
                launch_error = str(error)
        except OSError as error:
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
        if scenario is SAFETY:
            observations["log-redaction"] = {
                "secrets": any(secret in output for secret in (b"first-secret", b"next-secret")),
                "request": b'GET "/carry?q=1&token=REDACTED" -- HTTP/1.1 302 Found' in output,
                "redirect": (b'REDIR "/carry?q=1&token=REDACTED" -> "/target?q=1&token=REDACTED" '
                             b'(status: 302)') in output,
            }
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


def observe(binary, root, selected, version, allow_unprinted_version=False, extended=False):
    cases = {}
    scenarios = SCENARIOS.copy()
    cli = CLI_CASES.copy()
    if extended:
        scenarios.update(EXTRA_SCENARIOS)
        if selected & {"safety", "cli"}:
            safety_fixture(root)
        cli.update({name: flags for name, (flags, _) in EXTRA_CLI.items()})
    if "cli" in selected:
        for name, flags in cli.items():
            try:
                result = run_cli(binary, root, name, flags, version, allow_unprinted_version)
                if name in {"version", "short-version"} and "error" not in result:
                    positional = run_cli(binary, root, name, ("ignored", *flags), version, allow_unprinted_version)
                    if positional != result:
                        result["error"] = f"{flags[0]} after a positional argument gave {positional!r}"
                cases[f"cli/{name}"] = result
            except (OSError, subprocess.TimeoutExpired) as error:
                cases[f"cli/{name}"] = {"error": str(error)}
    for name, scenario in scenarios.items():
        if name not in selected:
            continue
        try:
            observations = run_scenario(binary, root, scenario, version,
                                        reject_config=extended and name in REJECTED_CONFIGS)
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


def rejected_config_expectations(scenarios):
    expected = {}
    for name, error in REJECTED_CONFIGS.items():
        if name not in scenarios:
            continue
        expected[f"{name}/startup"] = {
            "exit": 1, "stdout": "", "stderr": f"Error: {error}\n",
        }
        for probe in scenarios[name].requests:
            expected[f"{name}/{probe.name}"] = {"listening": False}
    return expected


def protected_response(response):
    return {**response, "headers": {**response["headers"], "cache-control": ["private, no-store"]}}


def corrected_expectations(release, root):
    corrected = deepcopy(release)
    corrected.update(rejected_config_expectations(SCENARIOS))
    for group in ("jwt", "timed-jwt"):
        for probe in SCENARIOS[group].requests:
            if probe.name != "health":
                name = f"{group}/{probe.name}"
                corrected[name] = protected_response(release[name])
    for name, (length, sha256, tag) in CORRECTED_BODIES.items():
        response = corrected[name]
        response["body"] = {"bytes": length, "sha256": sha256}
        headers = response["headers"]
        if tag:
            headers["etag"] = [f'"{tag}"']
        if name == "presentation/html":
            del headers["content-length"]
        elif "content-length" in headers:
            headers["content-length"] = [str(length)]
    for name in ("default/unsupported-method", "gzip/cors-method-order"):
        corrected[name]["headers"]["allow"] = ["GET, HEAD"]
    corrected["default/if-match"] = corrected["default/file"]
    corrected["default/etag-weak"] = corrected["default/etag-match"]
    corrected["default/etag-match-head"] = corrected["default/etag-match"]
    corrected["default/range-head"] = corrected["default/head"]
    for name in ("closed-range", "open-range", "suffix-range", "mixed-range", "if-range-date"):
        corrected["default/" + name]["headers"]["etag"] = release["default/file"]["headers"]["etag"]
    corrected["default/if-range-etag"] = corrected["default/closed-range"]
    corrected["gzip/range"]["headers"]["etag"] = release["gzip/identity-text"]["headers"]["etag"]
    corrected["default/html-head"]["headers"] = corrected["default/html"]["headers"]
    corrected["default/explicit-html-format"] = corrected["default/html"]
    corrected["default/current-redirect-file"] = release["default/legacy-redirect-filter"]
    plain = corrected["default/plain-list"]
    plain["body"] = plain["body"].replace("\n_redirections\n", "\n")
    plain["headers"]["etag"] = [etag(plain["body"].encode())]
    plain["headers"]["content-length"] = [str(len(plain["body"].encode()))]
    for name in ("default/ordinary-dotfile", "default/sniff", "presentation/forced-case"):
        mime = "text/html" if name == "default/sniff" else "text/plain"
        corrected[name]["headers"]["content-type"] = [mime + "; charset=utf-8"]

    readme = (root / "site/README.md").read_bytes()
    corrected["disable-markdown/readme-direct"] = {
        "status": 200, "body": readme.decode(), "headers": {
            "accept-ranges": ["bytes"], "content-length": [str(len(readme))],
            "content-type": ["text/markdown; charset=utf-8"],
            "etag": [etag(readme)], "last-modified": [HTTP_FILE_TIME],
        },
    }
    corrected["presentation/startup"]["stderr"] = ""
    for name in ("config/cors-and-download-from-config", "flag-precedence/boolean-flag-wins"):
        corrected[name]["headers"]["content-disposition"] = ['attachment; filename="hello.txt"']

    for name in ("cli/help", "cli/short-help"):
        corrected[name]["stdout"] = {
            "bytes": 2749, "sha256": "dddb5c548e30144951d978cb212552eacdec49857773beac93c184bf8f65df84",
        }
    listing = corrected["disable-listing/startup"]
    listing["stdout"] = listing["stdout"].replace("Directory listing disabled (including markdown rendering)",
                                                  "Directory listing disabled")
    timed = corrected["timed-jwt/startup"]
    timed["stdout"] = timed["stdout"].replace('JWT claims "exp" and "nbf" will be validated',
                                              'JWT claims "exp" and "iat" required')

    for name, limit in (("high-port", "65535"), ("invalid-title", "100 characters"),
                        ("invalid-banner", "1000 characters")):
        flag, value = CLI_CASES[name][0].split("=")
        message = (f'Error: unable to validate configuration: parameter "{flag[2:]}" is invalid: '
                   f'value must be at most {limit} (current value: "{value}")\n')
        corrected["cli/" + name]["stderr"] = compact_bytes(message.encode())
    corrected["cli/exclusive-auth"]["stderr"] = (
        'Error: unable to validate configuration: multiple errors occurred:\n'
        '  - Parameter "username" is invalid: cannot be used in conjunction with JWTSigningKey (current value: "reader")\n'
        '  - Parameter "password" is invalid: cannot be used in conjunction with JWTSigningKey\n'
        '  - Parameter "jwt-key" is invalid: cannot be used in conjunction with Username\n'
    )
    return {key: value for key, value in corrected.items() if value != release[key]}


def supplemental_expectations(release):
    expected = {
        "cli/" + name: {"exit": 1, "stdout": "", "stderr": f"Error: {error}\n"}
        for name, (_, error) in EXTRA_CLI.items()
    }
    expected.update(rejected_config_expectations(EXTRA_SCENARIOS))
    for name, value in release.items():
        if name.startswith("timed-jwt/"):
            expected[name.replace("timed-jwt/", "timed-jwt-flag/")] = value

    expected["timed-jwt-flag/health"] = release["jwt/health"]
    for name in ("slash-redirect", "missing", "closed-range"):
        expected[f"timed-jwt-flag/{name}"] = protected_response(release[f"default/{name}"])

    expected["safety/startup"] = {
        "exit": 0, "stderr": "Gzip enabled for all requests\n",
        "stdout": ('SETUP:\n > Configured to use port: <port>\n > Serving path: safe\n'
                   ' > Gzip compression enabled for supported content types\n'
                   ' > ETag headers enabled for files smaller than 37\n'
                   ' > Redirections enabled from "safe/_redirections" (found 2 redirections)\n'
                   'Starting server...\n'),
    }
    hidden = release["default/legacy-redirect-filter"]
    expected["safety/encoded-rules"] = hidden
    expected["safety/rules-head"] = {**hidden, "body": ""}
    expected["safety/malformed-query"] = {
        "status": 400, "body": "400 Bad Request", "headers": {
            "content-type": ["text/plain; charset=utf-8"], "content-length": ["15"],
        },
    }
    for name in ("via-link", "outside", "parent", "no-capture"):
        expected["safety/" + name] = {
            "status": 404, "body": "404 not found", "headers": {
                "content-type": ["text/plain; charset=utf-8"], "content-length": ["13"],
                "vary": ["Accept-Encoding"],
            },
        }
    for name, (_, location) in REDIRECTS.items():
        body = f'<a href="{location.replace("&", "&amp;")}">Found</a>.\n\n'
        expected["safety/" + name] = {
            "status": 302, "body": body, "headers": {
                "content-type": ["text/html; charset=utf-8"], "content-length": [str(len(body))],
                "location": [location], "vary": ["Accept-Encoding"],
            },
        }
    expected["safety/log-redaction"] = {"secrets": False, "request": True, "redirect": True}
    expected["safety/stream"] = {"status": 200, "encoding": None, "body": True, "same_socket": True}
    expected["safety/stream-gzip"] = {**expected["safety/stream"], "encoding": "gzip"}
    expected["safety/after-stream"] = {"status": 200, "body": "OK", "same_socket": True}
    return expected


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


def compare(expected, actual, expected_raw, actual_raw, corrections):
    mismatches = 0
    for name in sorted(expected.keys() | actual.keys()):
        if name not in expected or name not in actual:
            print(f"{name}: {'no expectation' if name not in expected else 'no observation'}")
        elif expected[name] != actual[name]:
            print(name)
            original = {} if name in corrections else expected_raw.get(name, {})
            show_difference(expected[name], actual[name], original, actual_raw[name])
        else:
            if name in corrections:
                print(f"{name}: matched intentional correction")
            continue
        mismatches += 1
    print(f"{len(expected.keys() | actual.keys())} checks, {mismatches} mismatches")
    return int(mismatches > 0)


def is_release(binary, version):
    return (version == RELEASE_VERSION
            and hashlib.sha256(binary.read_bytes()).hexdigest() == LINUX_AMD64_RELEASE_SHA256)


def main():
    parser = argparse.ArgumentParser(description="Check release behavior and intentional fixes.")
    parser.add_argument("candidate", type=Path)
    parser.add_argument("reference", nargs="?", type=Path)
    parser.add_argument("--candidate-version", default=DEVELOPMENT_VERSION)
    parser.add_argument("--reference-version", default=RELEASE_VERSION)
    parser.add_argument("--baseline", type=Path, default=BASELINE)
    parser.add_argument("--record", type=Path, help="write observations for a trusted reference binary")
    parser.add_argument("--scratch", type=Path, help="parent directory for the temporary fixture")
    groups = {"cli", *SCENARIOS}
    parser.add_argument("--strict-release", action="store_true", help="compare only the original Go release checks")
    parser.add_argument("--only", choices=sorted(groups | EXTRA_SCENARIOS.keys()), action="append")
    args = parser.parse_args()
    if args.record and (args.reference or args.only):
        parser.error("--record captures the full suite from one reference binary")
    if args.record and args.record.exists() and args.record.samefile(BASELINE):
        parser.error("the checked-in release snapshot is immutable, choose another --record path")
    if not all(re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+-]*", version)
               for version in (args.candidate_version, args.reference_version)):
        parser.error("version labels must be valid single path components")
    try:
        verified_reference = args.reference is not None and is_release(args.reference, args.reference_version)
        release_check = verified_reference if args.reference else args.strict_release or bool(args.record)
        verified_candidate = release_check and is_release(args.candidate, args.candidate_version)
    except OSError as error:
        parser.error(str(error))
    extended = not (args.strict_release or args.record or verified_candidate)
    if extended:
        groups.update(EXTRA_SCENARIOS)
    selected = set(args.only) if args.only else groups
    if selected - groups:
        parser.error("supplemental checks are unavailable for release comparisons")

    expected_raw = {}
    if args.reference:
        with tempfile.TemporaryDirectory(prefix="http-server-reference-", dir=args.scratch) as work:
            root = Path(work)
            fixture(root)
            expected_raw = observe(args.reference.resolve(), root, selected, args.reference_version,
                                   allow_unprinted_version=verified_reference)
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

    corrections = {}
    with tempfile.TemporaryDirectory(prefix="http-server-parity-", dir=args.scratch) as work:
        root = Path(work)
        fixture(root)
        if extended:
            release = json.loads(BASELINE.read_text())
            corrected = corrected_expectations(release, root)
            for name, result in corrected.items():
                if name.split("/", 1)[0] not in selected:
                    continue
                if expected.get(name) != release[name]:
                    print(f"Reference {name} differs from the release snapshot, cannot apply correction")
                    return 2
                corrections[name] = result
            expected.update(corrections)
            supplemental = supplemental_expectations({**release, **corrected})
            expected.update({name: value for name, value in supplemental.items()
                             if name.split("/", 1)[0] in selected})
        actual_raw = observe(args.candidate.resolve(), root, selected, args.candidate_version,
                             allow_unprinted_version=verified_candidate, extended=extended)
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

        return compare(expected, actual, expected_raw, actual_raw, corrections)


if __name__ == "__main__":
    raise SystemExit(main())
