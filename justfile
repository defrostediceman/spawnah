set shell := ["bash", "-euo", "pipefail", "-c"]
set ignore-comments

# One file an area. Optional, as the README's one-line install runs this file alone: what it needs
# stays here.
import? 'just/dev.just'
import? 'just/ci.just'
import? 'just/build.just'
import? 'just/release.just'
import? 'just/image.just'

root := justfile_directory()
dist := root / "dist"

# The image a stage of tools/Containerfile names
_pin := 'v=$(sed -nE "s/^FROM[[:space:]]+([^[:space:]]+)[[:space:]]+AS[[:space:]]+$2[[:space:]]*\r?$/\1/Ip" "$1"); [ -n "$v" ] && [ "$(printf "%s\n" "$v" | wc -l)" -eq 1 ] || { echo "$1: need exactly one FROM ... AS $2" >&2; exit 1; }; printf %s "$v"'

[private]
default:
    @just --list

[group('release')]
install-release tag="" dir="/usr/local/bin":
    #!/usr/bin/env bash
    set -euo pipefail
    repo=defrostediceman/spawnah
    issuer=https://token.actions.githubusercontent.com
    release_tag={{ quote(tag) }}
    install_dir={{ quote(dir) }}
    [[ "$install_dir" == /* ]] || { echo "install directory must be an absolute path" >&2; exit 2; }
    required=(gh cosign sha256sum)
    (( EUID == 0 )) || required+=(sudo)
    for command in "${required[@]}"; do
        command -v "$command" >/dev/null || { echo "$command is required" >&2; exit 1; }
    done
    as_root=()
    (( EUID == 0 )) || as_root=(sudo)
    if [[ -z "$release_tag" ]]; then
        release_tag=$(gh release view -R "$repo" --json tagName --jq .tagName)
    fi
    core='(0|[1-9][0-9]*)'
    pre='(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)'
    [[ "$release_tag" =~ ^v$core\.$core\.$core(-$pre(\.$pre)*)?$ ]] \
        || { echo "invalid release tag: $release_tag" >&2; exit 2; }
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
        if [[ -n "$stage" ]]; then "${as_root[@]}" rm -f -- "$stage"; fi
    }
    trap cleanup EXIT
    gh release download "$release_tag" -R "$repo" -D "$work" \
        -p "$asset" -p SHA256SUMS -p "$asset.sigstore.json"
    verify() {
        local file=$1 expected actual
        local -a sums
        mapfile -t sums < <(grep -E "^[0-9a-fA-F]{64} [ *]$asset$" "$work/SHA256SUMS" || true)
        [[ ${#sums[@]} == 1 ]] || { echo "SHA256SUMS must name $asset exactly once" >&2; return 1; }
        expected=${sums[0]%% *}
        actual=$(sha256sum "$file"); actual=${actual%% *}
        [[ "$actual" == "$expected" ]] || { echo "$file: checksum does not match $asset" >&2; return 1; }
        # the shared release workflow signs every repository's releases: so this one & the tag as
        # the source too, with both checks passing for one signer (as spawnah update)
        local signer
        for signer in "https://github.com/defrostediceman/actions/.github/workflows/release.yaml@refs/heads/main" \
            "https://github.com/$repo/.github/workflows/release.yml@refs/tags/$release_tag"; do
            if gh attestation verify "$file" -R "$repo" --cert-identity "$signer" --cert-oidc-issuer "$issuer" \
                    --source-ref "refs/tags/$release_tag" --deny-self-hosted-runners \
                && cosign verify-blob "$file" --bundle "$work/$asset.sigstore.json" \
                    --certificate-identity "$signer" --certificate-oidc-issuer "$issuer" \
                    --certificate-github-workflow-repository "$repo" \
                    --certificate-github-workflow-ref "refs/tags/$release_tag"; then
                return 0
            fi
        done
        echo "$file: no signature from a release workflow of $repo at $release_tag" >&2
        return 1
    }
    verify "$work/$asset"
    target=${install_dir%/}/spawnah
    [[ ! -d "$target" ]] || { echo "$target is a directory" >&2; exit 1; }
    "${as_root[@]}" mkdir -p -- "$install_dir"
    stage=$("${as_root[@]}" mktemp "$install_dir/.spawnah-update.XXXXXXXX")
    "${as_root[@]}" install -m 0644 "$work/$asset" "$stage"
    # Verify the root-owned staged bytes before the atomic replacement.
    verify "$stage"
    "${as_root[@]}" chmod 0755 "$stage"
    "${as_root[@]}" mv -fT -- "$stage" "$target"
    stage=
    if command -v restorecon >/dev/null; then "${as_root[@]}" restorecon -F "$target"; fi
    echo "installed spawnah $release_tag at $target"
