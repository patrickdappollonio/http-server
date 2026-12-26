"""Check that settings and rule inputs fail promptly without a FIFO writer."""

import argparse
import os
from pathlib import Path
import subprocess
import tempfile


def check_fifo(binary, scratch, name):
    with tempfile.TemporaryDirectory(dir=scratch) as work:
        os.mkfifo(Path(work) / name)
        result = subprocess.run(
            [binary], cwd=work, stdin=subprocess.DEVNULL,
            capture_output=True, timeout=5, env={"PATH": os.defpath},
        )
        if result.returncode != 1 or name.encode() not in result.stderr:
            raise RuntimeError(f"{name} startup returned {result.returncode}: {result.stderr!r}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--scratch", type=Path)
    args = parser.parse_args()
    if not hasattr(os, "mkfifo"):
        print("Skipping POSIX FIFO checks")
        return
    for name in (".http-server.yaml", "_redirections"):
        check_fifo(args.binary.resolve(), args.scratch, name)
        print(f"{name} rejected without a writer")


if __name__ == "__main__":
    main()
