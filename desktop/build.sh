#!/usr/bin/env bash
# Build onedriver in a Fedora container (works on immutable hosts like
# Bazzite/Silverblue without installing Go or WebKit headers on the host).
#
#   desktop/build.sh            -> ./onedriver
#
# Container storage and Go caches go to $BUILD_TMP (default: a dir in
# /tmp (RAM on Fedora) so a nearly full disk doesn't break the build.
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"
fedora="$(. /etc/os-release && [ "${ID:-}" = fedora ] && echo "${VERSION_ID}" || echo latest)"
tmp="${BUILD_TMP:-${TMPDIR:-/tmp}/onedriver-build-$(id -u)}"
mkdir -p "$tmp/root" "$tmp/run" "$tmp/cache"

podman --root "$tmp/root" --runroot "$tmp/run" run --rm \
    -v "$repo":/src:Z -v "$tmp/cache":/cache:Z \
    -e GOCACHE=/cache/go-build -e GOMODCACHE=/cache/gomod \
    -w /src "registry.fedoraproject.org/fedora:${fedora}" bash -euc '
        dnf -y -q --setopt=install_weak_deps=False install \
            golang git gcc make pkg-config webkit2gtk4.1-devel >/dev/null
        git config --global --add safe.directory /src
        make onedriver'

echo "Built: $repo/onedriver"
