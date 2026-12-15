# A release: its files, signatures & publishing

cosign_image := shell(_pin, root / "tools/Containerfile", "cosign")

[group('release')]
[positional-arguments]
release-check-tag tag:
    #!/usr/bin/env bash
    set -euo pipefail
    tag=$1
    core='(0|[1-9][0-9]*)'
    pre='(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)'
    [[ "$tag" =~ ^v$core\.$core\.$core(-$pre(\.$pre)*)?$ ]] \
        || { echo "tag '$tag' is not vMAJOR.MINOR.PATCH with an optional SemVer prerelease" >&2; exit 1; }

[group('release')]
[positional-arguments]
release-assets tag out=(dist / "release"):
    #!/usr/bin/env bash
    set -euo pipefail
    # the tag is an argument, never script text: a tag may hold "$("
    tag=$1 out=$2
    just release-check-tag "$tag"
    if [[ -e "$out" ]] && [[ -n "$(ls -A "$out")" ]]; then echo "$out is not empty; give a new or empty directory" >&2; exit 1; fi
    RELEASE_TAG="$tag" just build "$out"
    just static-check "$out"
    RELEASE_TAG="$tag" just rpm "$out"

# SHA256SUMS of the binaries & RPMs in DIR, once the RPMs are signed: signing changes them
[group('release')]
[positional-arguments]
release-sums dir:
    #!/usr/bin/env bash
    set -euo pipefail
    cd "$1"
    shopt -s failglob
    sha256sum spawnah-linux-amd64 spawnah-linux-arm64 spawnah-*.rpm > SHA256SUMS
    cat SHA256SUMS

[group('release')]
[positional-arguments]
release-commitlint commit:
    #!/usr/bin/env bash
    set -euo pipefail
    # every commit since the previous release
    base=$(git describe --tags --abbrev=0 "$1^" 2>/dev/null || git rev-list --max-parents=0 "$1")
    # a TITLE in the environment would be linted in place of the commits
    env -u TITLE just commitlint "$base" "$1"

[group('release')]
[positional-arguments]
release-sign tag dir provenance:
    #!/usr/bin/env bash
    set -euo pipefail
    # CI: keyless, with the workflow's OIDC token. RELEASE_DRY_RUN=1: a throwaway key, offline
    tag=$1 dir=$(realpath "$2")
    just release-check-tag "$tag"
    cp -- "$3" "$dir/spawnah-$tag-provenance.sigstore.json"
    # a home of its own: keyless cosign caches its trust root there, & it is else the working directory
    run=(podman run --rm --userns=keep-id --user "$(id -u):$(id -g)" --tmpfs /home:mode=1777 -e HOME=/home -v "$dir:/release:z" -w /release)
    if [[ "${RELEASE_DRY_RUN:-}" == 1 ]]; then
        key=$(mktemp -d); trap 'rm -rf "$key"' EXIT
        # what keyless signing fetches & caches, which a key does not need
        "${run[@]}" {{ cosign_image }} initialize
        run+=(--network=none -e COSIGN_PASSWORD= -v "$key:/key:z")
        "${run[@]}" {{ cosign_image }} generate-key-pair --output-key-prefix /key/cosign >/dev/null
        sign=(--key /key/cosign.key --use-signing-config=false --tlog-upload=false)
        verify=(--key /key/cosign.pub --insecure-ignore-tlog=true)
    else
        run+=(-e ACTIONS_ID_TOKEN_REQUEST_URL -e ACTIONS_ID_TOKEN_REQUEST_TOKEN)
        sign=()
        verify=(--certificate-identity "https://github.com/$GITHUB_REPOSITORY/.github/workflows/release.yml@refs/tags/$tag"
            --certificate-oidc-issuer https://token.actions.githubusercontent.com)
    fi
    (
        cd "$dir"
        shopt -s failglob
        for f in spawnah-linux-amd64 spawnah-linux-arm64 spawnah-*.rpm SHA256SUMS; do
            "${run[@]}" {{ cosign_image }} sign-blob --yes "${sign[@]}" --bundle "$f.sigstore.json" "$f"
            "${run[@]}" {{ cosign_image }} verify-blob --bundle "$f.sigstore.json" "${verify[@]}" "$f"
        done
    )
    just release-files "$tag" "$dir"

# Fails unless DIR holds exactly the files a release publishes, their sums matching
[group('release')]
[positional-arguments]
release-files tag dir:
    #!/usr/bin/env bash
    set -euo pipefail
    tag=$1
    just release-check-tag "$tag"
    cd "$2"
    shopt -s nullglob
    fail() { echo "${2:-$PWD}: $1" >&2; exit 1; }
    amd=(spawnah-*-1.x86_64.rpm) arm=(spawnah-*-1.aarch64.rpm)
    (( ${#amd[@]} == 1 && ${#arm[@]} == 1 )) || fail "want one x86_64 and one aarch64 rpm"
    assets=(spawnah-linux-amd64 spawnah-linux-arm64 "${amd[0]}" "${arm[0]}")
    want=("${assets[@]}" SHA256SUMS spawnah-"$tag"-provenance.sigstore.json)
    for f in "${assets[@]}" SHA256SUMS; do want+=("$f.sigstore.json"); done
    got=$(ls -A | LC_ALL=C sort) expect=$(printf '%s\n' "${want[@]}" | LC_ALL=C sort)
    [[ "$got" == "$expect" ]] || fail "files differ from a release's:"$'\n'"$(diff <(echo "$expect") <(echo "$got") || true)"
    [[ "$(awk '{print $2}' SHA256SUMS | LC_ALL=C sort)" == "$(printf '%s\n' "${assets[@]}" | LC_ALL=C sort)" ]] \
        || fail "does not list exactly the binaries & rpms" SHA256SUMS
    sha256sum --quiet -c SHA256SUMS
    echo "release-files: ${#want[@]} files"

# Packs DIR into a scratch image REF
[group('release')]
[positional-arguments]
release-image dir ref:
    #!/usr/bin/env bash
    set -euo pipefail
    work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
    printf 'FROM scratch\nCOPY . /release/\n' > "$work/Containerfile"
    label=()
    [[ -z "${GITHUB_REPOSITORY:-}" ]] || label=(--label "org.opencontainers.image.source=https://github.com/$GITHUB_REPOSITORY")
    podman build -q -f "$work/Containerfile" "${label[@]}" -t "$2" "$1" >/dev/null

# Copies the files of a release-image REF into DIR, which must not exist
[group('release')]
[positional-arguments]
release-unpack ref dir:
    #!/usr/bin/env bash
    set -euo pipefail
    [[ ! -e "$2" ]] || { echo "$2 exists" >&2; exit 1; }
    c=$(podman create -q "$1" /none); trap 'podman rm -f "$c" >/dev/null 2>&1 || true' EXIT
    mkdir -p "$2"
    podman cp "$c:/release/." "$2"

# Hands the release files to the publish job, as a scratch image on GHCR
[group('release')]
[positional-arguments]
release-stash tag dir:
    #!/usr/bin/env bash
    set -euo pipefail
    tag=$1 dir=$(realpath "$2")
    just release-check-tag "$tag"
    ref="ghcr.io/${GITHUB_REPOSITORY,,}-release:$tag"
    work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
    just release-image "$dir" "$ref"
    podman login -u "$GITHUB_ACTOR" --password-stdin ghcr.io <<<"$GH_TOKEN"
    podman push -q --digestfile "$work/digest" "$ref"
    echo "ref=${ref%:*}@$(cat "$work/digest")" | tee -a "${GITHUB_OUTPUT:-/dev/null}"

[group('release')]
[positional-arguments]
release-publish tag ref:
    #!/usr/bin/env bash
    set -euo pipefail
    # CI only: nothing of what was built runs here
    tag=$1 ref=$2
    just release-check-tag "$tag"
    [[ "$ref" =~ ^ghcr\.io/${GITHUB_REPOSITORY,,}-release@sha256:[0-9a-f]{64}$ ]] || { echo "::error::unexpected ref $ref" >&2; exit 1; }
    now=$(gh api "repos/$GITHUB_REPOSITORY/commits/$tag" --jq .sha)
    [[ "$now" == "$GITHUB_SHA" ]] || { echo "::error::$tag now names $now, not the $GITHUB_SHA that was built" >&2; exit 1; }
    work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
    dir=$work/release
    podman login -u "$GITHUB_ACTOR" --password-stdin ghcr.io <<<"$GH_TOKEN"
    just release-unpack "$ref" "$dir"
    just release-files "$tag" "$dir"
    cd "$dir"
    shopt -s failglob
    # GitHub makes the release published last the latest, which spawnah update installs
    pre=(--prerelease)
    if [[ "$tag" != *-* ]]; then
        newest=$( (gh release list --repo "$GITHUB_REPOSITORY" --exclude-pre-releases --exclude-drafts --limit 1000 --json tagName --jq '.[].tagName'; echo "$tag") | sort -V | tail -1)
        pre=(--latest="$([[ "$newest" == "$tag" ]] && echo true || echo false)")
    fi
    gh release create "$tag" --repo "$GITHUB_REPOSITORY" --verify-tag --title "$tag" --generate-notes "${pre[@]}" \
        spawnah-linux-amd64 spawnah-linux-arm64 spawnah-*.rpm SHA256SUMS ./*.sigstore.json

# CI fills ASSETS with release-assets & signs its RPMs with a throwaway key first; without it the
# RPMs stay unsigned.
# The release, signed with a throwaway key & published nowhere: what CI runs on each PR
[group('release')]
[positional-arguments]
release-dry-run assets="":
    #!/usr/bin/env bash
    set -euo pipefail
    tag=v0.0.0-dryrun
    # outside the checkout, as in CI: a recipe that runs just from the wrong directory fails here too
    work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/release-dry-run.XXXXXX") image=localhost/spawnah-release-dry-run:$$
    trap 'rm -rf "$work"; podman rmi -f "$image" >/dev/null 2>&1 || true' EXIT
    assets=${1:-}
    if [[ -z "$assets" ]]; then
        assets=$work/assets
        just release-assets "$tag" "$assets"
    fi
    just release-sums "$assets"
    echo '{}' > "$work/provenance.json"
    RELEASE_DRY_RUN=1 just release-sign "$tag" "$assets" "$work/provenance.json"
    just release-image "$assets" "$image"
    just release-unpack "$image" "$work/unpacked"
    just release-files "$tag" "$work/unpacked"
    echo "release-dry-run: built, signed, packed & unpacked as a release would be"
