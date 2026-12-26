import argparse
import os
from pathlib import Path
import re
import shutil
import stat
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


BLOOD_TAG = "v0.0.23"
BLOOD_COMMIT = "f3fc22cb0beab5bef698feaf274a7d472deb61af"
NOTICE_FILES = (
    "LICENSE",
    "THIRD_PARTY_NOTICES.md",
    "licenses/blood/LICENSE",
    "licenses/blood/THIRD-PARTY-NOTICES.md",
    "licenses/blood/UNICODE-LICENSE.txt",
)


def clone_mirror(destination):
    subprocess.run(["gh", "repo", "clone", "anomalyco/blood", destination, "--",
                    "--bare", "--depth=1", f"--branch={BLOOD_TAG}"], check=True)


def verify_mirror(mirror):
    commit = subprocess.check_output(
        ["git", "--git-dir", mirror, "rev-parse", "--verify", f"refs/tags/{BLOOD_TAG}^{{commit}}"],
        text=True,
    ).strip()
    if commit != BLOOD_COMMIT:
        raise ValueError(f"{mirror}: {BLOOD_TAG} resolved to {commit}, expected {BLOOD_COMMIT}")


def package_mirror(mirror):
    if not mirror.exists():
        mirror.parent.mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory(prefix=".blood-", dir=mirror.parent) as tmp:
            staging = Path(tmp) / mirror.name
            clone_mirror(staging)
            verify_mirror(staging)
            try:
                # A verified bare repository is nonempty, so rename cannot replace another winner.
                staging.rename(mirror)
            except OSError:
                if not mirror.is_dir():
                    raise
    verify_mirror(mirror)
    return mirror


def official_repo():
    repo = os.getenv("BLOOD_PKG_OFFICIAL_REPO")
    if repo:
        return repo
    cache = Path(os.getenv("XDG_CACHE_HOME", Path.home() / ".cache"))
    mirror = cache.resolve() / "http-server" / f"blood-{BLOOD_COMMIT}.git"
    return str(package_mirror(mirror))


def prepare():
    os.environ["BLOOD_PKG_OFFICIAL_REPO"] = official_repo()
    subprocess.run(["blood", "pkg", "fetch"], check=True)
    with tempfile.TemporaryDirectory(prefix=".embed-assets-", dir=".") as tmp:
        output = Path(tmp) / "assets.blood"
        subprocess.run(["blood", "run", "tools/embed-assets/main.blood", "--",
                        "internal/server/assets", output], check=True)
        output.replace("assets_generated.blood")


def archive_name(target):
    extension = "zip" if target.startswith("windows_") else "tar.gz"
    return f"http-server_{target}.{extension}"


def archive_files(target):
    notices = NOTICE_FILES + (("licenses/musl.txt",) if target.startswith("linux_") else ())
    binary = "http-server.exe" if target.startswith("windows_") else "http-server"
    return binary, ("README.md", *notices)


def extract_archive(archive_path, destination, target, source):
    binary, files = archive_files(target)
    expected = {binary, *files}
    if target.startswith("windows_"):
        with zipfile.ZipFile(archive_path) as archive:
            names = archive.namelist()
            if len(names) != len(expected) or set(names) != expected:
                raise ValueError(f"{archive_path}: unexpected archive contents {names}")
            for name in names:
                mode = archive.getinfo(name).external_attr >> 16
                if stat.S_IFMT(mode) not in (0, stat.S_IFREG):
                    raise ValueError(f"{archive_path}: {name} is not a regular file")
            archive.extractall(destination)
    else:
        with tarfile.open(archive_path, "r:gz") as archive:
            names = archive.getnames()
            if len(names) != len(expected) or set(names) != expected:
                raise ValueError(f"{archive_path}: unexpected archive contents {names}")
            if not all(member.isfile() for member in archive):
                raise ValueError(f"{archive_path}: expected regular files")
            if not archive.getmember(binary).mode & 0o111:
                raise ValueError(f"{archive_path}: {binary} is not executable")
            archive.extractall(destination, filter="data")
    for name in files:
        if (destination / name).read_bytes() != (source / name).read_bytes():
            raise ValueError(f"{archive_path}: contents of {name} differ from the source")
    return destination / binary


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
        executable, files = archive_files(target)
        binary = work / executable
        env = {**os.environ, "BLOOD_CPU": "generic"}
        if target.startswith("darwin_"):
            env["MACOSX_DEPLOYMENT_TARGET"] = "14.4"
        # Mach-O x86_64 rejects Blood's trap offsets across separate object files.
        lto = ["--lto", "full"] if target == "darwin_x86_64" else []
        subprocess.run(["blood", "build", "--target", TARGETS[target], *lto, "-o", binary.name],
                       cwd=work, env=env, check=True)
        staged_archive = work / archive_name(target)
        members = {executable: binary, **{name: Path(name) for name in files}}
        if target.startswith("windows_"):
            with zipfile.ZipFile(staged_archive, "w", zipfile.ZIP_DEFLATED) as out:
                for name, file in members.items():
                    out.write(file, name)
        else:
            with tarfile.open(staged_archive, "w:gz") as out:
                for name, file in members.items():
                    out.add(file, name)
        staged_archive.replace(dist / staged_archive.name)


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
