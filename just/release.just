# A release's files. The shared release workflow of defrostediceman/actions signs & publishes them.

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
    just sysext "$out"
    just sysext-check "$out"
    # the shared workflow publishes what is here, & cannot know that one is missing
    want=$(printf '%s\n' spawnah-linux-{amd64,arm64} "spawnah-${tag#v}-1."{x86_64,aarch64}.rpm \
        "spawnah-${tag#v}-"{x86-64,arm64}.raw | LC_ALL=C sort)
    diff <(echo "$want") <(ls -A "$out" | LC_ALL=C sort) >&2 || { echo "release-assets: not exactly a release's files" >&2; exit 1; }

# The release's files, signed with keys made for the run & checked as a release's are, published
# nowhere: what CI runs on each PR, with the shared recipe
[group('release')]
release-dry-run:
    #!/usr/bin/env bash
    set -euo pipefail
    # outside the checkout, as in CI: a recipe that runs just from the wrong directory fails here too
    work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/release-dry-run.XXXXXX")
    trap 'rm -rf "$work"' EXIT
    just release-assets v0.0.0-dryrun "$work/assets"
    d=$(just _actions)
    just --justfile "$d/just/shared.just" --working-directory . release-dry-run "$work/assets"
