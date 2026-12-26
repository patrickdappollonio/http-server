import argparse
from datetime import datetime, timezone
import errno
import html
import http.client
import json
import os
from pathlib import Path
import platform
import re
import socket
import struct
import subprocess
import tempfile
import time

from tools import build


TIMEOUT = 10
PAYLOAD = b"http-server archive smoke test\n"


def check_native(binary, target):
    system, _, machine = target.partition("_")
    host = platform.machine().lower()
    if machine == "x86_64":
        host_matches = host in ("x86_64", "amd64")
    else:
        host_matches = host in ("arm64", "aarch64")
    if not host_matches or system != platform.system().lower():
        raise ValueError(f"{target} archive requires a native runner, found {platform.system()} {host}")

    with binary.open("rb") as executable:
        header = executable.read(64)
        if system == "windows" and len(header) == 64 and header[:2] == b"MZ":
            executable.seek(struct.unpack_from("<I", header, 60)[0])
            expected = 0x8664 if machine == "x86_64" else 0xAA64
            matches = executable.read(6) == struct.pack("<4sH", b"PE\x00\x00", expected)
        elif system == "darwin" and len(header) >= 8 and header[:4] == b"\xcf\xfa\xed\xfe":
            expected = 0x1000007 if machine == "x86_64" else 0x100000C
            matches = struct.unpack_from("<I", header, 4)[0] == expected
        elif system == "linux" and len(header) >= 20 and header[:6] == b"\x7fELF\x02\x01":
            expected = 62 if machine == "x86_64" else 183
            matches = struct.unpack_from("<H", header, 18)[0] == expected
        else:
            matches = False
    if not matches:
        raise ValueError(f"{binary} does not contain a {target} executable")


def check_version(binary, version):
    result = subprocess.run([binary, "--version"], check=True, capture_output=True,
                            text=True, stdin=subprocess.DEVNULL, timeout=TIMEOUT)
    expected = f"http-server version {version}"
    if result.stdout.rstrip("\r\n") != expected:
        raise ValueError(f"wanted {expected!r}, got {result.stdout!r}")


def loopback_addresses():
    yield "127.0.0.1"
    if not socket.has_ipv6:
        return
    try:
        with socket.socket(socket.AF_INET6) as probe:
            probe.bind(("::1", 0))
    except OSError as error:
        if error.errno not in (errno.EAFNOSUPPORT, errno.EADDRNOTAVAIL, errno.EPROTONOSUPPORT,
                              10047, 10049):
            raise
        print(f"IPv6 loopback unavailable: {error}")
    else:
        yield "::1"


def check_request(process, address, port):
    deadline = time.monotonic() + TIMEOUT
    while process.poll() is None:
        connection = http.client.HTTPConnection(address, port, timeout=1)
        try:
            connection.request("GET", "/probe.txt")
            with connection.getresponse() as response:
                body = response.read()
                if response.status != 200 or body != PAYLOAD:
                    raise ValueError(f"{address} returned HTTP {response.status} and {body!r}")
                return
        except (OSError, http.client.HTTPException) as error:
            if time.monotonic() >= deadline:
                raise RuntimeError(f"{address} did not respond: {error}") from error
            time.sleep(0.05)
        finally:
            connection.close()
    raise RuntimeError(f"server exited with status {process.returncode} before responding on {address}")


def listing_dates(output, body):
    if output == "json":
        return {entry["name"]: entry["mod_time"] for entry in json.loads(body)["files"]}
    if output == "terminal":
        return {fields[1]: fields[3] for line in body.splitlines()
                if (fields := line.split()) and fields[0] == "FILE" and len(fields) == 4}
    dates = {}
    for row in body.split("</li>"):
        name = re.search(r'data-name="([^"]+)"', row)
        date = re.search(r'<span class="date">([^<]+)</span>', row)
        if name and date:
            dates[html.unescape(name[1])] = html.unescape(date[1])
    return dates


def windows_local_time(utc):
    import ctypes

    system_time = ctypes.c_ushort * 8
    source = system_time(utc.year, utc.month, 0, utc.day, utc.hour, utc.minute, utc.second, 0)
    result = system_time()
    if not ctypes.windll.kernel32.SystemTimeToTzSpecificLocalTimeEx(None, source, result):
        raise ctypes.WinError()
    local = datetime(result[0], result[1], result[3], result[4], result[5], result[6])
    return local.replace(tzinfo=timezone(local - utc.replace(tzinfo=None)))


FIXED_LABELS = {
    "ACST": {"AUS Central Standard Time"},
    "AEST": {"E. Australia Standard Time"},
    "AWST": {"W. Australia Standard Time"},
    "CAT": {"Namibia Standard Time", "South Sudan Standard Time", "Sudan Standard Time"},
    "CST": {
        "Canada Central Standard Time",
        "Central America Standard Time",
        "Central Standard Time (Mexico)",
        "China Standard Time",
        "Taipei Standard Time",
    },
    "EAT": {"E. Africa Standard Time"},
    "EET": {"Kaliningrad Standard Time", "Libya Standard Time"},
    "EST": {"Eastern Standard Time (Mexico)"},
    "GMT": {"Greenwich Standard Time", "Sao Tome Standard Time"},
    "HST": {"Hawaiian Standard Time"},
    "IST": {"India Standard Time"},
    "JST": {"Tokyo Standard Time"},
    "KST": {"Korea Standard Time", "North Korea Standard Time"},
    "MSK": {"Russian Standard Time", "Volgograd Standard Time"},
    "MST": {"Mountain Standard Time (Mexico)", "US Mountain Standard Time", "Yukon Standard Time"},
    "PKT": {"Pakistan Standard Time"},
    "SAST": {"South Africa Standard Time"},
    "UTC": {"UTC"},
    "WAT": {"W. Central Africa Standard Time"},
}

SEASONAL_LABELS = {
    ("ACST", "ACDT", "+1030"): {"Cen. Australia Standard Time"},
    ("AEST", "AEDT", "+1100"): {"AUS Eastern Standard Time", "Tasmania Standard Time"},
    ("AKST", "AKDT", "-0800"): {"Alaskan Standard Time"},
    ("AST", "ADT", "-0300"): {"Atlantic Standard Time"},
    ("CET", "CEST", "+0200"): {
        "Central Europe Standard Time",
        "Central European Standard Time",
        "Romance Standard Time",
        "W. Europe Standard Time",
    },
    ("CST", "CDT", "-0500"): {"Central Standard Time"},
    ("CST", "CDT", "-0400"): {"Cuba Standard Time"},
    ("EET", "EEST", "+0300"): {
        "E. Europe Standard Time",
        "Egypt Standard Time",
        "FLE Standard Time",
        "GTB Standard Time",
        "Middle East Standard Time",
        "West Bank Standard Time",
    },
    ("EST", "EDT", "-0400"): {
        "Eastern Standard Time",
        "Haiti Standard Time",
        "Turks And Caicos Standard Time",
        "US Eastern Standard Time",
    },
    ("GMT", "BST", "+0100"): {"GMT Standard Time"},
    ("HST", "HDT", "-0900"): {"Aleutian Standard Time"},
    ("IST", "IDT", "+0300"): {"Israel Standard Time"},
    ("MST", "MDT", "-0600"): {"Mountain Standard Time"},
    ("NST", "NDT", "-0230"): {"Newfoundland Standard Time"},
    ("NZST", "NZDT", "+1300"): {"New Zealand Standard Time"},
    ("PST", "PDT", "-0700"): {"Pacific Standard Time", "Pacific Standard Time (Mexico)"},
}

NUMERIC_ZONES = {
    "Afghanistan Standard Time", "Altai Standard Time", "Arab Standard Time", "Arabian Standard Time",
    "Arabic Standard Time", "Argentina Standard Time", "Astrakhan Standard Time",
    "Aus Central W. Standard Time", "Azerbaijan Standard Time", "Azores Standard Time",
    "Bahia Standard Time", "Bangladesh Standard Time", "Belarus Standard Time",
    "Bougainville Standard Time", "Cape Verde Standard Time", "Caucasus Standard Time",
    "Central Asia Standard Time", "Central Brazilian Standard Time", "Central Pacific Standard Time",
    "Chatham Islands Standard Time", "Dateline Standard Time", "E. South America Standard Time",
    "Easter Island Standard Time", "Ekaterinburg Standard Time", "Fiji Standard Time",
    "Georgian Standard Time", "Greenland Standard Time", "Iran Standard Time", "Jordan Standard Time",
    "Line Islands Standard Time", "Lord Howe Standard Time", "Magadan Standard Time",
    "Magallanes Standard Time", "Marquesas Standard Time", "Mauritius Standard Time",
    "Montevideo Standard Time", "Morocco Standard Time", "Myanmar Standard Time",
    "N. Central Asia Standard Time", "Nepal Standard Time", "Norfolk Standard Time",
    "North Asia East Standard Time", "North Asia Standard Time", "Omsk Standard Time",
    "Pacific SA Standard Time", "Paraguay Standard Time", "Qyzylorda Standard Time",
    "Russia Time Zone 10", "Russia Time Zone 11", "Russia Time Zone 3", "SA Eastern Standard Time",
    "SA Pacific Standard Time", "SA Western Standard Time", "SE Asia Standard Time",
    "Saint Pierre Standard Time", "Sakhalin Standard Time", "Samoa Standard Time",
    "Saratov Standard Time", "Singapore Standard Time", "Sri Lanka Standard Time",
    "Syria Standard Time", "Tocantins Standard Time", "Tomsk Standard Time", "Tonga Standard Time",
    "Transbaikal Standard Time", "Turkey Standard Time", "UTC+12", "UTC+13", "UTC-02", "UTC-08",
    "UTC-09", "UTC-11", "Ulaanbaatar Standard Time", "Venezuela Standard Time",
    "Vladivostok Standard Time", "W. Mongolia Standard Time", "West Asia Standard Time",
    "West Pacific Standard Time", "Yakutsk Standard Time",
}


def listing_label(key, date):
    offset = date.strftime("%z")
    for label, zones in FIXED_LABELS.items():
        if key in zones:
            return label
    for (standard, daylight, summer_offset), zones in SEASONAL_LABELS.items():
        if key in zones:
            return daylight if offset == summer_offset else standard
    if key in NUMERIC_ZONES:
        return offset[:-2] if offset.endswith("00") else offset
    return "UTC" if offset == "+0000" else offset


def check_listing_dates(port, stamps):
    key = "UTC"
    if os.name == "nt":
        import winreg

        path = r"SYSTEM\CurrentControlSet\Control\TimeZoneInformation"
        with winreg.OpenKey(winreg.HKEY_LOCAL_MACHINE, path) as settings:
            key = winreg.QueryValueEx(settings, "TimeZoneKeyName")[0].rstrip("\0")
    for output in ("html", "json", "terminal"):
        connection = http.client.HTTPConnection("127.0.0.1", port, timeout=TIMEOUT)
        try:
            connection.request("GET", f"/?output={output}")
            with connection.getresponse() as response:
                body = response.read().decode()
                if response.status != 200:
                    raise ValueError(f"{output} listing returned HTTP {response.status}")
        finally:
            connection.close()
        dates = listing_dates(output, body)
        for filename, stamp in stamps.items():
            actual = dates.get(filename, "")
            date = datetime.fromtimestamp(stamp, timezone.utc)
            if os.name == "nt":
                date = windows_local_time(date)
            if output == "html":
                hour = date.hour % 12 or 12
                expected = f"{date:%b} {date.day}, {date.year} {hour}:{date:%M}{date.strftime('%p').lower()} "
                expected += listing_label(key, date)
            else:
                expected = date.isoformat().replace("+00:00", "Z")
            if actual != expected:
                raise ValueError(f"{output} {filename} expected {expected!r}, got {actual!r}")


def check_server(binary, root):
    site = root / "site"
    site.mkdir()
    stamps = {"probe.txt": 1704067200, "summer.txt": 1719792000, "historic.txt": 1514808000}
    for filename, stamp in stamps.items():
        path = site / filename
        path.write_bytes(PAYLOAD)
        os.utime(path, (stamp, stamp))
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        port = probe.getsockname()[1]
    env = {name: os.environ[name] for name in ("SYSTEMROOT", "WINDIR") if name in os.environ}
    if os.name != "nt":
        env["TZ"] = "UTC"
    with tempfile.TemporaryFile(dir=root) as log:
        process = subprocess.Popen(
            [binary, "-d", "site", "-p", str(port)], cwd=root, env=env,
            stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT,
        )
        try:
            for address in loopback_addresses():
                check_request(process, address, port)
                print(f"HTTP loopback smoke check passed on {address}")
            check_listing_dates(port, stamps)
        except (OSError, RuntimeError, ValueError) as error:
            log.seek(0)
            raise RuntimeError(f"{error}\n{log.read().decode(errors='replace')}") from error
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=TIMEOUT)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=TIMEOUT)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("archive", type=Path)
    parser.add_argument("target", choices=build.TARGETS)
    parser.add_argument("version")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="http-server-archive-") as tmp:
        root = Path(tmp)
        binary = build.extract_archive(args.archive, root / "archive", args.target, Path.cwd())
        check_native(binary, args.target)
        check_version(binary, args.version)
        check_server(binary, root)
    print(f"{args.target} archive verified at version {args.version}")


if __name__ == "__main__":
    main()
