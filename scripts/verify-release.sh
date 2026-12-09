#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 The spawnah authors
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

repo=defrostediceman/spawnah
workflow=defrostediceman/spawnah/.github/workflows/release.yml
issuer=https://token.actions.githubusercontent.com

[[ $# == 3 || $# == 4 ]] || { echo "usage: $0 DIRECTORY TAG ASSET [FILE]" >&2; exit 2; }
dir=$1 tag=$2 asset=$3 file=${4:-$3}
core='(0|[1-9][0-9]*)'
pre='(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)'
[[ "$tag" =~ ^v$core\.$core\.$core(-$pre(\.$pre)*)?$ ]] \
    || { echo "invalid release tag: $tag" >&2; exit 2; }
[[ "$asset" == spawnah-linux-amd64 || "$asset" == spawnah-linux-arm64 ]] \
    || { echo "invalid release asset: $asset" >&2; exit 2; }

cd "$dir"
mapfile -t sums < <(grep -E "^[0-9a-fA-F]{64} [ *]$asset$" SHA256SUMS || true)
[[ ${#sums[@]} == 1 ]] || { echo "SHA256SUMS must name $asset exactly once" >&2; exit 1; }
expected=${sums[0]%% *}
actual=$(sha256sum "$file")
actual=${actual%% *}
[[ "$actual" == "$expected" ]] || { echo "$file: checksum does not match $asset" >&2; exit 1; }
gh attestation verify "$file" -R "$repo" --signer-workflow "$workflow" \
    --source-ref "refs/tags/$tag" --deny-self-hosted-runners
cosign verify-blob "$file" --bundle "$asset.sigstore.json" \
    --certificate-identity "https://github.com/$workflow@refs/tags/$tag" \
    --certificate-oidc-issuer "$issuer"
