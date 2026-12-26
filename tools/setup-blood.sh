#!/usr/bin/env bash
set -euo pipefail

version=0.0.23
case "$RUNNER_OS-$RUNNER_ARCH" in
  Linux-X64)
    host=linux-x86_64.tar.gz
    sha=22bc7b4896607dfc0d69dab91db54416b94367b81646e77d12054f682866ec9a ;;
  Linux-ARM64)
    host=linux-arm64.tar.gz
    sha=d91624e00ac7560d213b17b6e0e44bd147710971a15a4fbd6985bf6efb506d7e ;;
  macOS-ARM64)
    host=macos-arm64.tar.gz
    sha=f211878a859e2c230a952092a10b07979783afc18d68ab321f4ea927c3e34355 ;;
  Windows-X64)
    host=windows-x86_64.zip
    sha=5db3eb5c56217271f373b0000e5e6f8943a2eb22bf043af9d9da8aa95a2869dc ;;
  *) echo "Unsupported compiler host $RUNNER_OS-$RUNNER_ARCH" >&2; exit 1 ;;
esac

cd "$RUNNER_TEMP"
archive="blood-$version-$host"
gh release download "v$version" --repo anomalyco/blood --pattern "$archive"
if command -v sha256sum >/dev/null; then
  echo "$sha  $archive" | sha256sum -c -
else
  echo "$sha  $archive" | shasum -a 256 -c -
fi

mkdir toolchain
if [[ $archive == *.zip ]]; then
  python -m zipfile -e "$archive" toolchain
  cygpath -w "$PWD/toolchain/bin" >> "$GITHUB_PATH"
else
  tar -xzf "$archive" -C toolchain
  echo "$PWD/toolchain" >> "$GITHUB_PATH"
fi
