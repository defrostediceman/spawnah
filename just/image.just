# The container image, for spawnah export & config where spawnah is not installed

cosign_image := shell(_pin, root / "tools/Containerfile", "cosign")
image_name := "ghcr.io/defrostediceman/spawnah"

# An image of the binaries in dir for each architecture, as the local manifest list name. Their IDs
# go to files named after the architectures in IMAGE_IDS, if that is set.
[group('release')]
[positional-arguments]
image dir=dist name="localhost/spawnah:dev":
    #!/usr/bin/env bash
    set -euo pipefail
    {{ _lib }}
    dir=$(realpath -e "$1") name=$2 v=$(version)
    ids=${IMAGE_IDS:-$(mktemp -d)}
    [[ -n ${IMAGE_IDS:-} ]] || trap 'rm -rf "$ids"' EXIT
    podman manifest rm "$name" >/dev/null 2>&1 || true
    podman manifest create "$name" >/dev/null
    for arch in amd64 arm64; do
        podman build -q --layers=false --platform "linux/$arch" --build-arg "TARGETARCH=$arch" --iidfile "$ids/$arch" \
            --timestamp "$(git log -1 --format=%ct)" -f packaging/Containerfile \
            --label org.opencontainers.image.source=https://github.com/defrostediceman/spawnah \
            --label org.opencontainers.image.description="Virtual machines and containers from a TOML spec, as systemd units" \
            --label org.opencontainers.image.licenses=Apache-2.0 \
            --label "org.opencontainers.image.version=$v" \
            --label "org.opencontainers.image.revision=$(git rev-parse HEAD)" "$dir" >/dev/null
        id=$(<"$ids/$arch")
        podman manifest add "$name" "containers-storage:${id#sha256:}" >/dev/null
    done

# The image holds both architectures & only the binary, & this machine's exports a spec as the
# binary does: with no network, nothing writable & a user it does not know
[group('ci')]
image-check dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    fail() { echo "image-check: $1" >&2; exit 1; }
    dir=$(realpath -e "{{ dir }}") name=localhost/spawnah:image-check
    work=$(mktemp -d)
    mkdir "$work/ids"
    trap 'podman manifest rm "$name" >/dev/null 2>&1 || true; podman rmi "$(<"$work/ids/amd64")" "$(<"$work/ids/arm64")" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT
    IMAGE_IDS="$work/ids" {{ just_executable() }} --justfile {{ justfile() }} image "$dir" "$name"
    got=$(podman manifest inspect "$name" | grep -oE '"architecture": "[a-z0-9]+"' | LC_ALL=C sort | tr -d '\n')
    [[ $got == '"architecture": "amd64""architecture": "arm64"' ]] || fail "it is for $got"
    case $(uname -m) in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; esac
    for a in amd64 arm64; do
        id=$(podman create --platform "linux/$a" "$(<"$work/ids/$a")")
        # without the empty places podman makes to mount on
        files=$(podman export "$id" | tar -t | { grep -vE '^(dev|etc|proc|run|sys)/|/$' || true; } | tr '\n' ' ')
        podman cp "$id:/spawnah" "$work/binary"
        podman rm "$id" >/dev/null
        [[ $files == "spawnah " ]] || fail "for $a it holds: $files"
        cmp "$work/binary" "$dir/spawnah-linux-$a" || fail "for $a its binary is not the one in $dir"
    done
    mkdir "$work/spec"
    printf '%s\n' 'project = "lab"' '[container.web]' 'image = "quay.io/example/web:1"' 'command = ["/bin/web"]' \
        'binds = ["/srv/site:/srv:ro"]' > "$work/spec/lab.toml"
    chmod 0755 "$work/spec" && chmod 0644 "$work/spec/lab.toml"
    for verb in config export; do
        (cd "$work/spec" && "$dir/spawnah-linux-$arch" $verb -f lab.toml) > "$work/want" 2>/dev/null
        podman run --rm --network=none --read-only --cap-drop=all --user 12345 -v "$work/spec:/work:ro,Z" \
            "$name" $verb -f lab.toml > "$work/got" 2>"$work/err" || fail "$verb failed: $(<"$work/err")"
        [[ -s $work/want ]] || fail "$verb prints nothing"
        diff "$work/want" "$work/got" >&2 || fail "$verb differs from the binary's"
    done
    echo "image-check: amd64 & arm64"

# Pushes the image of the release TAG, made of the release's own binaries, & gives the workflow its
# name & digest
[group('release')]
[positional-arguments]
image-publish tag:
    #!/usr/bin/env bash
    set -euo pipefail
    tag=$1
    {{ just_executable() }} --justfile {{ justfile() }} release-check-tag "$tag"
    work=$(mktemp -d)
    trap 'rm -rf "$work"' EXIT
    gh release download "$tag" -R defrostediceman/spawnah -D "$work" -p 'spawnah-linux-amd64' -p 'spawnah-linux-arm64'
    # the image is signed too: so first prove that what is in it is the release's
    for arch in amd64 arm64; do
        gh attestation verify "$work/spawnah-linux-$arch" -R defrostediceman/spawnah --source-ref "refs/tags/$tag" \
            --cert-identity https://github.com/defrostediceman/actions/.github/workflows/release.yaml@refs/heads/main \
            --deny-self-hosted-runners
    done
    RELEASE_TAG="$tag" {{ just_executable() }} --justfile {{ justfile() }} image "$work" "{{ image_name }}:$tag"
    # where actions/attest & cosign look for it
    mkdir -p ~/.docker
    podman login --authfile ~/.docker/config.json ghcr.io -u "$GITHUB_ACTOR" --password-stdin <<<"$GH_TOKEN"
    podman manifest push --all --authfile ~/.docker/config.json --digestfile "$work/digest" \
        "{{ image_name }}:$tag" "docker://{{ image_name }}:$tag"
    digest=$(<"$work/digest")
    [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "image-publish: no digest: $digest" >&2; exit 1; }
    printf '%s\n' "name={{ image_name }}" "digest=$digest" >> "$GITHUB_OUTPUT"

# Signs the pushed image with the workflow's identity, checks that, & points latest at it if TAG is
# the latest release
[group('release')]
[positional-arguments]
image-sign tag digest:
    #!/usr/bin/env bash
    set -euo pipefail
    tag=$1 digest=$2
    [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "image-sign: invalid digest: $digest" >&2; exit 2; }
    home=$(mktemp -d)
    trap 'rm -rf "$home"' EXIT
    cosign() {
        podman run --rm --userns=keep-id --user "$(id -u):$(id -g)" -e HOME=/home -v "$home:/home:Z" \
            -e DOCKER_CONFIG=/docker -v "$HOME/.docker:/docker:ro,z" \
            -e GITHUB_ACTIONS -e ACTIONS_ID_TOKEN_REQUEST_TOKEN -e ACTIONS_ID_TOKEN_REQUEST_URL {{ cosign_image }} "$@"
    }
    cosign sign --yes --recursive "{{ image_name }}@$digest"
    cosign verify --certificate-identity "https://github.com/defrostediceman/spawnah/.github/workflows/release.yaml@refs/tags/$tag" \
        --certificate-oidc-issuer https://token.actions.githubusercontent.com "{{ image_name }}@$digest" >/dev/null
    if [[ $(gh release view -R defrostediceman/spawnah --json tagName --jq .tagName) == "$tag" ]]; then
        podman manifest push --all --authfile ~/.docker/config.json "{{ image_name }}:$tag" "docker://{{ image_name }}:latest"
    fi
