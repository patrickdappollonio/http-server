#!/usr/bin/env bash
# Prints the shared image tags that releasing TAG may move, one per line:
# "latest" when TAG is the highest stable version in the repository, and the
# major tag (for example "v2") when TAG is the highest stable version of its
# major. Pre-releases never move either.
set -euo pipefail

tag="${1:?usage: release-tags.sh TAG}"
stable='^v[0-9]+\.[0-9]+\.[0-9]+$'

if ! [[ $tag =~ $stable ]]; then
  echo "latest and the major tag not moved: $tag is not a vX.Y.Z version, and pre-releases never move them" >&2
  exit 0
fi

major="${tag%%.*}"
tags="$(git tag --list 'v*')"
# grep exits with 1 when nothing matches.
stable_tags="$(grep -E "$stable" <<<"$tags" || [[ $? == 1 ]])"

# sort -V compares each dot-separated part as a number, so 2.10 > 2.9.
highest() { sort -V | tail -n 1; }

top="$(highest <<<"$stable_tags")"
if [[ $top == "$tag" ]]; then
  echo latest
else
  echo "latest not moved: $top is the highest stable version" >&2
fi

major_top="$(grep -E "^${major}\." <<<"$stable_tags" | highest || [[ $? == 1 ]])"
if [[ $major_top == "$tag" ]]; then
  echo "$major"
else
  echo "$major not moved: $major_top is the highest stable $major version" >&2
fi
