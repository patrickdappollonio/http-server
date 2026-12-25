import argparse
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile
import zipfile


TARGETS = {
    "linux_x86_64": "x86_64-unknown-linux-musl",
    "linux_arm64": "aarch64-unknown-linux-musl",
    "darwin_x86_64": "macos-x64",
    "darwin_arm64": "macos-arm64",
    "windows_x86_64": "windows-x64",
    "windows_arm64": "windows-arm64",
}


def prepare():
    if not os.getenv("BLOOD_PKG_OFFICIAL_REPO"):
        cache = Path(os.getenv("XDG_CACHE_HOME", Path.home() / ".cache"))
        mirror = cache.resolve() / "http-server" / "blood-0.0.23.git"
        if not mirror.exists():
            mirror.parent.mkdir(parents=True, exist_ok=True)
            subprocess.run(["gh", "repo", "clone", "anomalyco/blood", mirror, "--",
                            "--bare", "--depth=1", "--branch=v0.0.23"], check=True)
        os.environ["BLOOD_PKG_OFFICIAL_REPO"] = str(mirror)
    subprocess.run(["blood", "pkg", "fetch"], check=True)
    subprocess.run(["blood", "run", "tools/embed-assets/main.blood", "--",
                    "internal/server/assets", "assets_generated.blood"], check=True)


def archive(target, version):
    dist = Path("dist")
    dist.mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(dir=dist) as tmp:
        work = Path(tmp)
        for source in [*Path.cwd().glob("*.blood"), Path("package.lock")]:
            shutil.copyfile(source, work / source.name)
        options = work / "options.blood"
        source = options.read_text(encoding="utf-8")
        stamp = 'pub const VERSION: str = "development"'
        if source.count(stamp) != 1:
            raise SystemExit("Missing or ambiguous VERSION declaration in options.blood")
        options.write_text(source.replace(stamp, f'pub const VERSION: str = "{version}"'),
                           encoding="utf-8")
        windows = target.startswith("windows_")
        binary = work / ("http-server.exe" if windows else "http-server")
        env = {**os.environ, "BLOOD_CPU": "generic"}
        if target.startswith("darwin_"):
            env["MACOSX_DEPLOYMENT_TARGET"] = "14.4"
        # Mach-O x86_64 rejects Blood's trap offsets across separate object files.
        lto = ["--lto", "full"] if target == "darwin_x86_64" else []
        subprocess.run(["blood", "build", "--target", TARGETS[target], *lto, "-o", binary.name],
                       cwd=work, env=env, check=True)
        files = [Path("LICENSE"), Path("README.md"), binary]
        notices = Path("THIRD_PARTY_NOTICES.md")
        if notices.is_file():
            files.append(notices)
        if windows:
            with zipfile.ZipFile(dist / f"http-server_{target}.zip", "w", zipfile.ZIP_DEFLATED) as out:
                for file in files:
                    out.write(file, file.name)
        else:
            with tarfile.open(dist / f"http-server_{target}.tar.gz", "w:gz") as out:
                for file in files:
                    out.add(file, file.name)


def main():
    parser = argparse.ArgumentParser()
    commands = parser.add_subparsers(dest="command", required=True)
    for name in ("prepare", "build", "test", "check", "lint", "ci"):
        commands.add_parser(name)
    package = commands.add_parser("archive")
    package.add_argument("target", choices=TARGETS)
    package.add_argument("version")
    args = parser.parse_args()
    if args.command == "archive" and not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+(?:[-+][\w.+-]+)?", args.version):
        parser.error("expected a release version without the v prefix")

    prepare()
    if args.command == "archive":
        archive(args.target, args.version)
    for step in ("test", "check", "lint"):
        if args.command in (step, "ci"):
            subprocess.run(["blood", step], check=True)
    if args.command in ("build", "ci"):
        subprocess.run(["blood", "build", "-o", "http-server"], check=True)


if __name__ == "__main__":
    main()
