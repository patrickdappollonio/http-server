import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import tempfile

from tools import build


ARCHIVES = tuple(build.archive_name(target) for target in build.TARGETS)
CHECKSUMS = "checksums.txt"
ARCHITECTURES = ("amd64", "arm64")
VERSION = r"(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
IDENTIFIERS = r"[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*"
IMAGETOOLS = ["docker", "buildx", "imagetools"]


def version_key(version):
    match = re.fullmatch(f"{VERSION}(?:-({IDENTIFIERS}))?(?:\\+{IDENTIFIERS})?", version)
    if match is None:
        raise ValueError(f"invalid release version {version!r}")
    major, minor, patch, prerelease = match.groups()
    order = []
    for item in prerelease.split(".") if prerelease else ():
        if item.isdigit():
            if len(item) > 1 and item.startswith("0"):
                raise ValueError(f"invalid numeric prerelease identifier in {version!r}")
            order.append((0, int(item)))
        else:
            order.append((1, item))
    return int(major), int(minor), int(patch), prerelease is None, order


def run(args, **kwargs):
    return subprocess.run(args, stdin=subprocess.DEVNULL, check=True, **kwargs)


def query(args, missing=None):
    result = subprocess.run(args, stdin=subprocess.DEVNULL, capture_output=True, text=True)
    if result.returncode == 0:
        return json.loads(result.stdout)
    if missing is not None and result.stderr.strip() == missing:
        return None
    raise RuntimeError(f"{' '.join(args)} failed: {result.stderr.strip()}")


def checksum(path):
    with path.open("rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def verify_archives(directory):
    expected = {}
    for line in (directory / CHECKSUMS).read_text(encoding="utf-8").splitlines():
        match = re.fullmatch(r"([a-f0-9]{64})  (.+)", line)
        if match is None or match[2] in expected:
            raise ValueError(f"invalid checksum entry: {line!r}")
        expected[match[2]] = match[1]
    if set(expected) != set(ARCHIVES):
        raise ValueError("checksum entries differ from the expected archive inventory")
    for archive, digest in expected.items():
        if checksum(directory / archive) != digest:
            raise ValueError(f"{archive}: checksum did not match the published release")


def verify_payloads(downloads, artifacts):
    source = Path(__file__).resolve().parents[1]
    for target in build.TARGETS:
        name = build.archive_name(target)
        with tempfile.TemporaryDirectory() as tmp:
            tested = build.extract_archive(artifacts / name, Path(tmp) / "tested", target, source)
            published = build.extract_archive(downloads / name, Path(tmp) / "published", target, source)
            if checksum(published) != checksum(tested):
                raise ValueError(f"{name}: executable differs from the tested archive")


def release_state(tag):
    return query(["gh", "release", "view", tag, "--json", "isDraft"], "release not found")


def publish_release(tag, artifacts):
    release = release_state(tag)
    if release is None:
        run(["gh", "release", "create", tag, "--verify-tag", "--title", tag, "--generate-notes", "--draft"])
    draft = release is None or release["isDraft"]
    if draft:
        checksums = artifacts / CHECKSUMS
        checksums.write_text("".join(f"{checksum(artifacts / name)}  {name}\n" for name in ARCHIVES),
                             encoding="utf-8")
        run(["gh", "release", "upload", tag, "--clobber",
             str(checksums), *(str(artifacts / name) for name in ARCHIVES)])
    patterns = [argument for name in (CHECKSUMS, *ARCHIVES) for argument in ("--pattern", name)]
    with tempfile.TemporaryDirectory(prefix="release-assets-") as tmp:
        run(["gh", "release", "download", tag, "--dir", tmp, *patterns])
        verify_archives(Path(tmp))
        verify_payloads(Path(tmp), artifacts)
    if draft:
        run(["gh", "release", "edit", tag, "--draft=false"])
        if release_state(tag) != {"isDraft": False}:
            raise RuntimeError(f"could not confirm {tag} is published")


def create_manifest(tag, *sources):
    run([*IMAGETOOLS, "create", "--prefer-index=false", "-t", tag, *sources])


def manifest(reference):
    return query([*IMAGETOOLS, "inspect", "--format", "{{json .Manifest}}", reference],
                 f"ERROR: {reference}: not found")


def inspect_image(reference):
    index = manifest(reference)
    if index is None:
        return None
    image_name = reference.rsplit(":", 1)[0]
    images = {}
    for entry in index.get("manifests", []):
        platform = entry.get("platform", {})
        arch = platform.get("architecture")
        if platform.get("os") != "linux" or arch not in ARCHITECTURES:
            continue
        if arch in images:
            raise ValueError(f"{reference} contains multiple Linux {arch} images")
        source = f"{image_name}@{entry['digest']}"
        config = query([*IMAGETOOLS, "inspect", "--format", "{{json .Image}}", source])
        labels = config["config"]["Labels"]
        images[arch] = {
            "version": labels["org.opencontainers.image.version"],
            "revision": labels["org.opencontainers.image.revision"],
            "source": source,
        }
    if set(images) != set(ARCHITECTURES):
        raise ValueError(f"{reference} does not contain both Linux architectures")
    return images


def expect_image(images, reference, version, revision):
    if images is None or any(
        (entry["version"], entry["revision"]) != (version, revision) for entry in images.values()
    ):
        raise ValueError(f"{reference} does not match {version} at {revision}")


def stage_images(image, tag, staging_tag, version, revision, artifacts):
    sources = []
    for arch in ARCHITECTURES:
        source = f"{image}:{staging_tag}-{arch}"
        run(["docker", "load", "-i", str(artifacts / f"image-{arch}.tar")])
        run(["docker", "tag", f"{image}:{tag}-{arch}", source])
        run(["docker", "push", source])
        sources.append(source)
    staged = f"{image}:{staging_tag}"
    create_manifest(staged, *sources)
    expect_image(inspect_image(staged), staged, version, revision)
    return staged


def promote_aliases(image, version, source):
    candidate = version_key(version)
    for tag in (f"v{candidate[0]}", "latest"):
        reference = f"{image}:{tag}"
        images = inspect_image(reference)
        if images is not None:
            versions = {entry["version"] for entry in images.values()}
            if len(versions) != 1:
                raise ValueError(f"{reference} contains multiple published versions: {sorted(versions)}")
            current = versions.pop()
            if version_key(current) >= candidate:
                print(f"Keeping {reference} at {current}")
                continue
        create_manifest(reference, source)


def promote_images(image, tag, version, revision, staged):
    reference = f"{image}:{tag}"
    published = inspect_image(reference)
    if published is None:
        create_manifest(reference, staged)
        published = inspect_image(reference)
    expect_image(published, reference, version, revision)
    for arch, entry in published.items():
        architecture_tag = f"{reference}-{arch}"
        old = manifest(architecture_tag)
        if old is None:
            create_manifest(architecture_tag, entry["source"])
        elif old["digest"] != entry["source"].split("@", 1)[1]:
            raise ValueError(f"{architecture_tag} points to a different published image")
    promote_aliases(image, version, reference)


def publish(image, version, tag, staging_tag, revision, artifacts):
    version_key(version)
    staged = stage_images(image, tag, staging_tag, version, revision, artifacts)
    publish_release(tag, artifacts)
    promote_images(image, tag, version, revision, staged)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("image")
    parser.add_argument("version")
    parser.add_argument("tag")
    parser.add_argument("staging_tag")
    parser.add_argument("revision")
    parser.add_argument("artifacts", type=Path)
    args = parser.parse_args()
    publish(args.image, args.version, args.tag, args.staging_tag, args.revision, args.artifacts)


if __name__ == "__main__":
    main()
