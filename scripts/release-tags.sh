#!/usr/bin/env bash
# Prints the shared image tags that releasing TAG may move, one per line.
set -euo pipefail

tag="${1:?usage: release-tags.sh TAG}"
printf '%s\n' latest "${tag%%.*}"
