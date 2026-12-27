#!/usr/bin/env bash
# Prints the shared image tags that releasing TAG may move, one per line:
# "latest" when TAG is the highest stable version in the repository, and the
# major tag (for example "v2") when TAG is the highest stable version of its
# major. Pre-releases never move either.
set -euo pipefail

tag="${1:?usage: release-tags.sh TAG}"
stable='^v[0-9]+\.[0-9]+\.[0-9]+$'

[[ $tag =~ $stable ]] || exit 0

major="${tag%%.*}"
tags="$(git tag --list 'v*')"
# grep exits with 1 when nothing matches.
stable_tags="$(grep -E "$stable" <<<"$tags" || [[ $? == 1 ]])"

# sort -V compares each dot-separated part as a number, so 2.10 > 2.9.
highest() { sort -V | tail -n 1; }

if [[ "$(highest <<<"$stable_tags")" == "$tag" ]]; then
  echo latest
fi
if [[ "$(grep -E "^${major}\." <<<"$stable_tags" | highest)" == "$tag" ]]; then
  echo "$major"
fi
