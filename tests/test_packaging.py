import hashlib
import os
import shutil
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest
import zipfile
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime
from threading import Barrier
from unittest.mock import MagicMock, patch

from tools import build

ROOT = Path(__file__).resolve().parents[1]


class MirrorTests(unittest.TestCase):
    def setUp(self):
        self.temp = self.enterContext(tempfile.TemporaryDirectory())
        self.mirror = Path(self.temp) / "mirror.git"

    def test_concurrent_writers_publish_only_a_verified_mirror(self):
        cloned = Barrier(2, timeout=5)

        def clone(destination):
            destination.mkdir()
            self.assertFalse(self.mirror.exists())
            cloned.wait()
            (destination / "pin").write_text("verified\n")

        def verify(destination):
            self.assertEqual((destination / "pin").read_text(), "verified\n")

        with patch.object(build, "clone_mirror", side_effect=clone), patch.object(
            build, "verify_mirror", side_effect=verify
        ):
            with ThreadPoolExecutor(max_workers=2) as workers:
                results = list(workers.map(lambda _: build.package_mirror(self.mirror), range(2)))
        self.assertEqual(results, [self.mirror, self.mirror])
        self.assertEqual(list(self.mirror.parent.iterdir()), [self.mirror])

    def test_failed_verification_does_not_publish_a_mirror(self):
        def clone(destination):
            destination.mkdir()

        with patch.object(build, "clone_mirror", side_effect=clone), patch.object(
            build, "verify_mirror", side_effect=RuntimeError("bad pinned commit")
        ):
            with self.assertRaisesRegex(RuntimeError, "bad pinned commit"):
                build.package_mirror(self.mirror)
        self.assertEqual(list(self.mirror.parent.iterdir()), [])


class ArchiveTests(unittest.TestCase):
    def setUp(self):
        self.temp = self.enterContext(tempfile.TemporaryDirectory())
        self.root = Path(self.temp)
        self.license_files = {
            "LICENSE", "THIRD_PARTY_NOTICES.md", "licenses/blood/LICENSE",
            "licenses/blood/THIRD-PARTY-NOTICES.md", "licenses/blood/UNICODE-LICENSE.txt",
            "licenses/musl.txt",
        }
        for name in self.license_files | {"README.md", "package.lock"}:
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes((ROOT / name).read_bytes())
        (self.root / "options.blood").write_text('pub const VERSION: str = "development"\n')

    def write_archive(self, target, payload=b"compiled binary"):
        def compile_binary(args, *, cwd, **kwargs):
            self.assertIn('"2.10.4"', (cwd / "options.blood").read_text())
            binary = cwd / args[-1]
            binary.write_bytes(payload)
            binary.chmod(0o755)

        prior = Path.cwd()
        try:
            os.chdir(self.root)
            with patch.object(subprocess, "run", side_effect=compile_binary):
                build.archive(target, "2.10.4")
        finally:
            os.chdir(prior)
        return self.root / "dist" / build.archive_name(target)

    def test_tar_and_zip_include_exact_notice_texts(self):
        for target in ("linux_x86_64", "darwin_x86_64", "windows_arm64"):
            with self.subTest(target=target):
                archive = self.write_archive(target)
                binary = build.extract_archive(archive, self.root / target, target, self.root)
                self.assertEqual(binary.read_bytes(), b"compiled binary")
                for name in self.license_files:
                    if name != "licenses/musl.txt" or target.startswith("linux_"):
                        self.assertEqual((binary.parent / name).read_bytes(), (self.root / name).read_bytes())

    def test_archive_rejects_missing_files_and_nonexecutables(self):
        archive = self.write_archive("linux_x86_64")
        with tarfile.open(archive) as original:
            members = original.getmembers()
            for fault in ("notice", "mode"):
                with self.subTest(fault=fault):
                    broken = self.root / f"{fault}.tar.gz"
                    with tarfile.open(broken, "w:gz") as out:
                        for member in members:
                            if fault == "notice" and member.name == "licenses/blood/LICENSE":
                                continue
                            if fault == "mode" and member.name == "http-server":
                                member.mode = 0o644
                            out.addfile(member, original.extractfile(member))
                    with self.assertRaisesRegex(ValueError, "contents|executable"):
                        build.extract_archive(broken, self.root / fault, "linux_x86_64", self.root)

    def test_archive_rejects_a_modified_notice(self):
        archive = self.write_archive("linux_x86_64")
        (self.root / "licenses/blood/LICENSE").write_text("changed")
        with self.assertRaisesRegex(ValueError, "licenses/blood/LICENSE"):
            build.extract_archive(archive, self.root / "result", "linux_x86_64", self.root)

    def test_smoke_check_rejects_an_x64_binary_on_the_arm_windows_runner(self):
        from tools import smoke_archive

        binary = self.root / "http-server.exe"
        binary.write_bytes(b"MZ" + bytes(58) + b"\x40\x00\x00\x00PE\x00\x00\x64\x86")
        with patch("platform.machine", return_value="ARM64"), patch("platform.system", return_value="Windows"):
            with self.assertRaisesRegex(ValueError, "does not contain a windows_arm64 executable"):
                smoke_archive.check_native(binary, "windows_arm64")

    def test_smoke_check_rejects_wrong_reported_version(self):
        from tools import smoke_archive

        with patch.object(subprocess, "run", return_value=subprocess.CompletedProcess(
            args=[], returncode=0, stdout="http-server version development\n"
        )):
            with self.assertRaisesRegex(ValueError, "development"):
                smoke_archive.check_version(self.root / "http-server", "2.10.4")

    def test_windows_listing_labels(self):
        from tools import smoke_archive

        for key, offset, label in (
            ("Tokyo Standard Time", "+0900", "JST"),
            ("Afghanistan Standard Time", "+0430", "+0430"),
            ("Marquesas Standard Time", "-0930", "-0930"),
            ("SA Pacific Standard Time", "-0500", "-05"),
            ("Eastern Standard Time", "-0500", "EST"),
            ("Eastern Standard Time", "-0400", "EDT"),
            ("Cen. Australia Standard Time", "+1030", "ACDT"),
            ("Azores Standard Time", "+0000", "+00"),
            ("Tokyo", "+0900", "+0900"),
            ("Custom Standard Time", "-0500", "-0500"),
            ("", "+0000", "UTC"),
        ):
            with self.subTest(key=key, offset=offset):
                date = datetime.strptime(offset, "%z")
                self.assertEqual(smoke_archive.listing_label(key, date), label)

    def test_windows_smoke_rejects_wrong_html_labels(self):
        from tools import smoke_archive

        registry = MagicMock()
        with (
            patch.dict("sys.modules", winreg=registry),
            patch.object(smoke_archive.os, "name", "nt"),
            patch.object(smoke_archive, "windows_local_time") as local_time,
            patch("http.client.HTTPConnection") as connection,
        ):
            response = connection.return_value.getresponse.return_value.__enter__.return_value
            response.status = 200
            for key, offset, wrong, expected in (
                ("Afghanistan Standard Time", "+0430", "BOGUS", "+0430"),
                ("Tokyo Standard Time", "+0900", "BOGUS", "JST"),
                ("Tokyo Standard Time", "+0900", "+09", "JST"),
            ):
                with self.subTest(key=key, wrong=wrong):
                    registry.QueryValueEx.return_value = (key, 1)
                    local_time.return_value = datetime.strptime("2024-01-01" + offset, "%Y-%m-%d%z")
                    response.read.return_value = (
                        f'<li data-name="probe.txt"><span class="date">Jan 1, 2024 12:00am {wrong}</span></li>'
                    ).encode()
                    with self.assertRaises(ValueError) as error:
                        smoke_archive.check_listing_dates(8080, {"probe.txt": 1704067200})
                    self.assertIn(f"12:00am {expected}", str(error.exception))

    def test_publish_verifies_draft_assets_before_editing(self):
        from tools import release

        artifacts = self.root / "dist"
        for target in build.TARGETS:
            self.write_archive(target)
        commands = []

        def run(args, **kwargs):
            commands.append(args[2])
            if args[2] == "download":
                destination = Path(args[args.index("--dir") + 1])
                shutil.copytree(artifacts, destination, dirs_exist_ok=True)
                if corrupt:
                    (destination / release.ARCHIVES[0]).write_bytes(b"wrong")

        with patch.object(release, "run", side_effect=run):
            corrupt = True
            with patch.object(release, "release_state", return_value={"isDraft": True}):
                with self.assertRaisesRegex(ValueError, "checksum"):
                    release.publish_release("v2.10.4", artifacts)
                self.assertEqual(commands, ["upload", "download"])
            commands.clear()
            corrupt = False
            with patch.object(release, "release_state", side_effect=[{"isDraft": True}, {"isDraft": False}]):
                release.publish_release("v2.10.4", artifacts)
                self.assertEqual(commands, ["upload", "download", "edit"])

    def test_retry_promotes_only_the_tested_payloads(self):
        from tools import release

        tested = self.root / "tested"
        tested.mkdir()
        for target in build.TARGETS:
            archive = self.write_archive(target)
            shutil.copyfile(archive, tested / archive.name)

        def download(args):
            self.assertEqual(args[:4], ["gh", "release", "download", "v2.10.4"])
            destination = Path(args[args.index("--dir") + 1])
            shutil.copytree(self.root / "dist", destination, dirs_exist_ok=True)
            (destination / release.CHECKSUMS).write_text("".join(
                f"{release.checksum(destination / name)}  {name}\n" for name in release.ARCHIVES
            ))

        with patch.object(release, "run", side_effect=download), patch.object(
            release, "release_state", return_value={"isDraft": False}
        ), patch.object(release, "stage_images", return_value="staged"), patch.object(
            release, "promote_images"
        ) as promote:
            args = ("image", "2.10.4", "v2.10.4", "stage", "commit", tested)
            os.utime(self.root / "README.md", (1600000000, 1600000000))
            for target in ("linux_arm64", "windows_arm64"):
                rebuilt = self.write_archive(target)
                self.assertNotEqual(rebuilt.read_bytes(), (tested / rebuilt.name).read_bytes())
            release.publish(*args)
            promote.assert_called_once()
            promote.reset_mock()

            for target in ("linux_arm64", "windows_arm64"):
                with self.subTest(target=target):
                    archive = self.write_archive(target, b"wrong version")
                    with self.assertRaisesRegex(ValueError, "executable"):
                        release.publish(*args)
                    notice = self.root / "LICENSE"
                    notice.write_bytes(b"changed")
                    self.write_archive(target)
                    shutil.copyfile(ROOT / "LICENSE", notice)
                    with self.assertRaisesRegex(ValueError, "LICENSE"):
                        release.publish(*args)
                    archive.write_bytes(b"invalid")
                    with self.assertRaises((tarfile.ReadError, zipfile.BadZipFile)):
                        release.publish(*args)
                    promote.assert_not_called()
                    shutil.copyfile(tested / archive.name, archive)


class ReleaseTests(unittest.TestCase):
    def test_release_verification_detects_a_missing_or_changed_archive(self):
        from tools import release

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            payload = b"archive"
            digest = hashlib.sha256(payload).hexdigest()
            (root / "checksums.txt").write_text(f"{digest}  http-server_example.zip\n")
            with patch.object(release, "ARCHIVES", ("http-server_example.zip",)):
                with self.assertRaises((FileNotFoundError, ValueError)):
                    release.verify_archives(root)
                archive = root / "http-server_example.zip"
                archive.write_bytes(b"wrong")
                with self.assertRaisesRegex(ValueError, "checksum"):
                    release.verify_archives(root)
                archive.write_bytes(payload)
                release.verify_archives(root)

    def test_image_aliases_each_compare_against_their_current_version(self):
        from tools import release

        with patch.object(release, "inspect_image", side_effect=[
            {"amd64": {"version": "2.9.0"}, "arm64": {"version": "2.9.0"}},
            {"amd64": {"version": "3.0.0"}, "arm64": {"version": "3.0.0"}},
        ]), patch.object(release, "create_manifest") as create:
            release.promote_aliases("image", "2.10.0", "image@sha256:test")
        create.assert_called_once_with("image:v2", "image@sha256:test")

    def test_versions_compare_numerically_and_follow_semver_precedence(self):
        from tools import release

        versions = ("2.9.1", "2.10.0-rc.2", "2.10.0-rc.10", "2.10.0", "3.0.0")
        self.assertEqual(sorted(reversed(versions), key=release.version_key), list(versions))
        self.assertEqual(release.version_key("2.10.0+build.1"), release.version_key("2.10.0"))

    def test_release_failure_stops_promotion_and_rerun_can_finish(self):
        from tools import release

        events = []

        def stage(*args):
            events.append("stage")
            return "staged"

        def publish(*args):
            events.append("publish")
            if events == ["stage", "publish"]:
                raise ValueError("incomplete release")

        with patch.object(release, "stage_images", side_effect=stage), patch.object(
            release, "publish_release", side_effect=publish
        ), patch.object(release, "promote_images", side_effect=lambda *args: events.append("promote")):
            with self.assertRaisesRegex(ValueError, "incomplete release"):
                release.publish("image", "2.10.0", "v2.10.0", "stage-test", "commit", ROOT)
            self.assertEqual(events, ["stage", "publish"])
            release.publish("image", "2.10.0", "v2.10.0", "stage-test", "commit", ROOT)
        self.assertEqual(events, ["stage", "publish", "stage", "publish", "promote"])
