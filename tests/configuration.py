import argparse
import base64
import subprocess
import tempfile
from pathlib import Path

from parity import PROCESS_TIMEOUT, environment, free_port, send_request, stop_server, wait_for_server


def check_rejections(binary, root, config):
    cases = [
        ("username: reader\npassword: !!null private", 'setting "password"'),
        ("ensure-unexpired-jwt: !!int 1", 'setting "ensure-unexpired-jwt"'),
        ("force-download-extensions: [private, null]", 'setting "force-download-extensions"'),
        ("title: private\nTitle: private", "duplicate setting at mapping entry 2"),
        ("title: private\n---\nprivate: [", "line 3, column "),
    ]
    for contents, expected in cases:
        config.write_text(contents)
        result = subprocess.run(
            [binary, "--port=0"], cwd=root, env=environment(root),
            capture_output=True, text=True, timeout=PROCESS_TIMEOUT,
        )
        output = result.stdout + result.stderr
        if result.returncode != 1 or config.name not in output or expected not in output or "private" in output:
            raise RuntimeError(f"expected redacted startup error containing {expected!r}, got {output!r}")


def check_overrides(binary, root, config):
    config.write_text("username: !!null private\npassword: !!bool private\ngzip: !!int 1\n"
                      "pathprefix: /first/\n---\npathprefix: /second/\n")
    (root / "sample.txt").write_bytes(b"authenticated")
    port = free_port()
    process = subprocess.Popen(
        [binary, f"--port={port}", "--password=provided", "--gzip=false"],
        cwd=root, env=environment(root, {"HTTP_USER": "reader"}),
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
    )
    try:
        wait_for_server(process, port)
        target = "/first/sample.txt"
        if send_request(port, "GET", target, {})[0] != 401:
            raise RuntimeError("missing Basic authentication challenge")
        token = base64.b64encode(b"reader:provided").decode()
        status, _, body = send_request(port, "GET", target, {"Authorization": f"Basic {token}"})
        if status != 200 or body != b"authenticated":
            raise RuntimeError("effective credentials or first-document prefix ignored")
    finally:
        stop_server(process)
        output = process.stdout.read()
        process.stdout.close()
    if b"private" in output or b"provided" in output:
        raise RuntimeError("startup log disclosed a password")


def main():
    parser = argparse.ArgumentParser(description="Check configuration errors and overrides at startup.")
    parser.add_argument("binary", type=Path)
    binary = parser.parse_args().binary.resolve()
    with tempfile.TemporaryDirectory(prefix="http-server-config-") as folder:
        root = Path(folder)
        config = root / ".http-server.yaml"
        check_rejections(binary, root, config)
        check_overrides(binary, root, config)
    print("Configuration checks passed")


if __name__ == "__main__":
    main()
