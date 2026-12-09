#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 The spawnah authors
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

repo=defrostediceman/spawnah
script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
tag=${1:-}
install_dir=${2:-/usr/local/bin}
[[ "$install_dir" == /* ]] || { echo "install directory must be an absolute path" >&2; exit 2; }

for command in gh cosign sha256sum sudo; do
    command -v "$command" >/dev/null || { echo "$command is required" >&2; exit 1; }
done
if [[ -z "$tag" ]]; then
    tag=$(gh release view -R "$repo" --json tagName --jq .tagName)
fi
case $(uname -m) in
    x86_64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) echo "no spawnah release for $(uname -m)" >&2; exit 1 ;;
esac
asset=spawnah-linux-$arch
work=$(mktemp -d)
stage=
cleanup() {
    rm -rf -- "$work"
    if [[ -n "$stage" ]]; then
        sudo rm -f -- "$stage"
    fi
}
trap cleanup EXIT

gh release download "$tag" -R "$repo" -D "$work" \
    -p "$asset" -p SHA256SUMS -p "$asset.sigstore.json"
"$script_dir/verify-release.sh" "$work" "$tag" "$asset"

target=${install_dir%/}/spawnah
sudo mkdir -p -- "$install_dir"
stage=$(sudo mktemp "$install_dir/.spawnah-update.XXXXXXXX")
sudo install -m 0644 "$work/$asset" "$stage"
# Verify the root-owned staging copy too: the downloaded file cannot be
# swapped between the unprivileged verification and privileged installation.
"$script_dir/verify-release.sh" "$work" "$tag" "$asset" "$stage"
sudo chmod 0755 "$stage"
sudo mv -fT -- "$stage" "$target"
stage=
if command -v restorecon >/dev/null; then
    sudo restorecon -F "$target"
fi
echo "installed spawnah $tag at $target"
