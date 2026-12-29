#!/usr/bin/env bash
# Checks that every image is published under a tag, for amd64 and arm64. The CI runs it before
# opening the bump PR: the runtime starts the sandbox with its own commit SHA as the tag, so a
# bump with only one of the two images would break every run (kruzer-platform, phase 2 plan Q7;
# lesson 0010).
# Usage: scripts/check-images.sh <tag> <image>...
set -euo pipefail
[ $# -ge 2 ] || { echo "usage: check-images.sh <tag> <image>..." >&2; exit 2; }
tag=$1
shift
failed=0
for image in "$@"; do
  if ! index="$(docker buildx imagetools inspect --raw "$image:$tag" 2>&1)"; then
    echo "check-images: $image:$tag is not published: $index" >&2
    failed=1
    continue
  fi
  for arch in amd64 arm64; do
    if ! jq -e --arg a "$arch" 'any(.manifests[]?; .platform.os == "linux" and .platform.architecture == $a)' <<<"$index" >/dev/null; then
      echo "check-images: $image:$tag has no linux/$arch" >&2
      failed=1
    fi
  done
done
[ "$failed" = 0 ] || exit 1
echo "check-images: $* are published with the tag $tag, for amd64 and arm64"
