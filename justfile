set shell := ["bash", "-euo", "pipefail", "-c"]
set ignore-comments

root := justfile_directory()
dist := root / "dist"

_pin := 'v=$(sed -nE "s/^FROM[[:space:]]+([^[:space:]]+)[[:space:]]+AS[[:space:]]+$2[[:space:]]*\r?$/\1/Ip" "$1"); [ -n "$v" ] && [ "$(printf "%s\n" "$v" | wc -l)" -eq 1 ] || { echo "$1: need exactly one FROM ... AS $2" >&2; exit 1; }; printf %s "$v"'
go_image := shell(_pin, root / "tools/Containerfile", "go")
commitlint_image := shell(_pin, root / "tools/Containerfile", "commitlint")
cosign_image := shell(_pin, root / "tools/Containerfile", "cosign")
fedora_image := shell(_pin, root / "tools/Containerfile", "fedora")
go_volume := "spawnah-go"
tool := "go tool -modfile=tools/go.mod"
nfpm := "go tool -modfile=tools/nfpm/go.mod nfpm"

_lib := '''
version() {
    local v="${RELEASE_TAG:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
    [[ "$v" =~ ^[0-9A-Za-z._-]+$ ]] || { echo "unsafe version '$v'" >&2; return 1; }
    printf '%s' "$v"
}
gobuild() { # out version arch
    # reproducible: no paths, VCS stamp or build ID
    local out commit
    out=$(realpath "$1")
    commit=$(git rev-parse HEAD 2>/dev/null || echo unknown)
    [[ -z "$(git status --porcelain --untracked-files=all -- cmd internal go.mod go.sum 2>/dev/null)" ]] || commit+="-dirty"
    CGO_ENABLED=0 GO_OUT="$out" just go env GOOS=linux GOARCH="$3" go build -trimpath -buildvcs=false \
        -ldflags "-s -w -buildid= -X main.version=$2 -X main.commit=$commit" -o "$out/spawnah-linux-$3" ./cmd/spawnah
}
'''

[private]
default:
    @just --list

[group('dev')]
[positional-arguments]
go *args:
    #!/usr/bin/env bash
    set -euo pipefail
    # -buildvcs=false: git in the container can't follow a worktree's .git
    root={{ quote(root) }}
    mounts=(-v "$root:$root:z")
    if [[ -n "${GO_OUT:-}" ]]; then o=$(realpath "$GO_OUT"); [[ "$o" == "$root" || "$o" == "$root"/* ]] || mounts+=(-v "$o:$o:z"); fi
    cache=/cache/build
    [[ -z "${GO_FRESH_CACHE:-}" ]] || cache=/tmp/gocache
    podman run --rm --hostname spawnah-build --userns=keep-id -e HOME=/tmp -e GOTOOLCHAIN=local -e GOFLAGS=-buildvcs=false \
        -e CGO_ENABLED="${CGO_ENABLED:-0}" -e GOCACHE="$cache" -e GOMODCACHE=/cache/mod \
        -v {{ go_volume }}:/cache:U "${mounts[@]}" -w "$root" {{ go_image }} "$@"

[group('dev')]
fmt:
    just go {{ tool }} golangci-lint fmt ./...

[group('dev')]
[positional-arguments]
spawnah *args:
    #!/usr/bin/env bash
    set -euo pipefail
    just go go build -o dist/dev/spawnah ./cmd/spawnah
    exec dist/dev/spawnah "$@"

[group('dev')]
install dir="/usr/local/bin":
    #!/usr/bin/env bash
    set -euo pipefail
    # not under /home (SELinux); on an image-based host use /var/opt/spawnah/bin
    just go go build -o dist/dev/spawnah ./cmd/spawnah
    sudo install -D -m 0755 dist/dev/spawnah "{{ dir }}/spawnah"
    ! command -v restorecon >/dev/null || sudo restorecon -F "{{ dir }}/spawnah"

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

[group('dev')]
clean:
    rm -rf {{ dist }}

[group('ci')]
ci: check build static-check rpm rpm-check reproducible

[group('ci')]
check: mod fmt-check vet lint licence-check vuln test test-race

[group('ci')]
mod:
    just go go mod tidy -diff
    just go go mod verify
    just go sh -c 'cd tools && go mod tidy -diff && go mod verify'
    just go sh -c 'cd tools/nfpm && go mod tidy -diff && go mod verify'

[group('ci')]
test:
    just go go test ./...

[group('ci')]
test-e2e:
    #!/usr/bin/env bash
    set -euo pipefail
    # needs sudo: a real bridge, nftables table & DHCP exchange on this host
    mkdir -p dist/e2e
    just go go test -tags e2e -c -o dist/e2e/network.test ./internal/network
    sudo dist/e2e/network.test -test.run E2E -test.v

[group('ci')]
test-race:
    CGO_ENABLED=1 just go go test -race ./...

[group('ci')]
vet:
    just go go vet ./...

[group('ci')]
lint:
    just go {{ tool }} golangci-lint run ./...

[group('ci')]
fmt-check:
    #!/usr/bin/env bash
    set -euo pipefail
    out=$(just go gofmt -l $(git ls-files '*.go'))
    [[ -z "$out" ]] || { echo "needs gofmt:"; echo "$out"; exit 1; }

[group('ci')]
licence-check:
    #!/usr/bin/env bash
    set -euo pipefail
    rc=0
    for f in $(git ls-files '*.go'); do
        head -5 "$f" | grep -q '^// SPDX-License-Identifier: Apache-2.0$' \
            && head -5 "$f" | grep -q '^// SPDX-FileCopyrightText: .*The spawnah authors$' \
            || { echo "missing SPDX header: $f"; rc=1; }
    done
    exit $rc

[group('ci')]
vuln:
    just go {{ tool }} govulncheck ./...

[group('ci')]
commitlint from to="HEAD":
    podman run --rm -v "{{ root }}:{{ root }}:ro,z" -w "{{ root }}" -e GIT_CONFIG_COUNT=1 \
        -e GIT_CONFIG_KEY_0=safe.directory -e GIT_CONFIG_VALUE_0="{{ root }}" \
        {{ commitlint_image }} --config commitlint.config.mjs --from "{{ from }}" --to "{{ to }}" --verbose

[group('ci')]
build out=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    {{ _lib }}
    v=$(version)
    mkdir -p "{{ out }}"
    for arch in amd64 arm64; do gobuild "{{ out }}" "$v" "$arch"; done

# RPMs of the binaries in dir, for dnf and for system extensions
[group('ci')]
[positional-arguments]
rpm dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    {{ _lib }}
    dir=$(realpath "${1:-{{ dist }}}") v=$(version)
    # substituted into sed and YAML below
    [[ "$dir" =~ ^[A-Za-z0-9._/+-]+$ ]] || { echo "rpm: $dir: use a plainer path" >&2; exit 1; }
    v=${v#v}
    if ! [[ "$v" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
        [[ -z "${RELEASE_TAG:-}" ]] || { echo "rpm: no RPM version for $RELEASE_TAG" >&2; exit 1; }
        v=0.0.0-dev
    fi
    epoch=$(git log -1 --format=%ct 2>/dev/null || echo 0)
    rm -f "$dir"/spawnah-*.rpm
    for arch in amd64 arm64; do
        case $arch in
            amd64) rpmarch=x86_64 firmware=edk2-ovmf recommends="swtpm-tools, seabios-bin, qemu-device-display-virtio-vga" ;;
            arm64) rpmarch=aarch64 firmware=edk2-aarch64 recommends="swtpm-tools, qemu-device-display-virtio-gpu-pci" ;;
        esac
        conf="$dir/.nfpm-$arch.yaml"
        sed -e "s|@ARCH@|$arch|" -e "s|@VERSION@|$v|" -e "s|@BIN@|$dir/spawnah-linux-$arch|" \
            -e "s|@FIRMWARE@|$firmware|" -e "s|@RECOMMENDS@|$recommends|" packaging/nfpm.yaml > "$conf"
        # the file's name keeps the tag's "-": GitHub renames a "~"
        GO_OUT="$dir" just go env SOURCE_DATE_EPOCH="$epoch" \
            {{ nfpm }} package -f "$conf" -p rpm -t "$dir/spawnah-$v-1.$rpmarch.rpm"
        rm "$conf"
    done
    ls "$dir"/*.rpm

# Each RPM's files under /usr only, its needs all in Fedora, and the x86_64
# one installed in a clean Fedora
[group('ci')]
rpm-check dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    d=$(realpath "{{ dir }}")
    # tmpfiles is not run: the image has no systemd
    podman run --rm -v "$d:/rpms:ro,z" {{ fedora_image }} bash -euo pipefail -c '
        shopt -s failglob
        # a mirror that fails is said as such, not as a missing package
        for arch in x86_64 aarch64; do
            for try in 1 2 3; do
                dnf -q makecache --forcearch="$arch" && break
                (( try < 3 )) || { echo "dnf could not fetch Fedora metadata for $arch" >&2; exit 1; }
                sleep 10
            done
        done
        for r in /rpms/spawnah-*.rpm; do
            files=$(rpm -qlp --nosignature "$r")
            needs=$(rpm -qp --nosignature --requires --recommends "$r")
            arch=$(rpm -qp --nosignature --qf "%{ARCH}" "$r")
            if grep -v "^/usr/" <<<"$files"; then echo "$r: files outside /usr" >&2; exit 1; fi
            firmware=edk2-ovmf
            [[ "$arch" == x86_64 ]] || firmware=edk2-aarch64
            grep -qx "$firmware" <<<"$needs" || { echo "$r: needs $firmware" >&2; exit 1; }
            while IFS= read -r need; do
                [[ -z "$need" || "$need" == rpmlib\(* ]] && continue
                [[ -n "$(dnf -q -C repoquery --forcearch="$arch" --arch="$arch,noarch" --whatprovides "$need")" ]] \
                    || { echo "$r: nothing in Fedora provides $need" >&2; exit 1; }
            done <<<"$needs"
        done
        # rpm 6 refuses a package with no GPG signature; these are signed with Cosign
        rpm -i --nodeps --nosignature /rpms/spawnah-*.x86_64.rpm
        spawnah version
        for f in /usr/bin/spawnah /usr/lib/tmpfiles.d/spawnah.conf /usr/share/bash-completion/completions/spawnah \
            /usr/share/zsh/site-functions/_spawnah /usr/share/fish/vendor_completions.d/spawnah.fish \
            /usr/share/man/man1/spawnah.1; do
            test -s "$f" || { echo "rpm-check: $f is missing" >&2; exit 1; }
        done
        [[ "$(spawnah completion bash)" == "$(< /usr/share/bash-completion/completions/spawnah)" ]] \
            || { echo "rpm-check: the bash completion is not what spawnah makes" >&2; exit 1; }
        echo "rpm-check: $(ls /rpms/spawnah-*.rpm | wc -l) rpms"'

[group('ci')]
static-check dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    n=0 d=$(realpath "{{ dir }}")
    for f in "$d"/spawnah-linux-{amd64,arm64}; do
        [[ -e "$f" ]] || continue
        n=$((n + 1))
        fail() { echo "$f: $1" >&2; exit 1; }
        # readelf only warns on a truncated file
        hdr=$(GO_OUT="$d" just go env LC_ALL=C readelf -lW "$f" 2>&1) || fail "$hdr"
        dyn=$(GO_OUT="$d" just go env LC_ALL=C readelf -dW "$f" 2>&1) || fail "$dyn"
        sec=$(GO_OUT="$d" just go env LC_ALL=C readelf -SW "$f" 2>&1) || fail "$sec"
        ! printf '%s\n' "$hdr" "$dyn" "$sec" | grep -Eq '^readelf: (Warning|Error)|<(no-strings|corrupt)>' \
            || fail "is not an ELF file readelf can read"
        ! grep -q INTERP <<<"$hdr" || fail "has a dynamic loader"
        grep -q "There is no dynamic section" <<<"$dyn" || fail "is dynamically linked"
        ! grep -Eq '\.(symtab|strtab|stab|gnu_debugdata|z?debug)| SYMTAB ' <<<"$sec" || fail "carries symbols or debug info"
        info=$(GO_OUT="$d" just go go version -m "$f")
        grep -q $'\tbuild\tCGO_ENABLED=0$' <<<"$info" || fail "was built with cgo"
        grep -q $'\tbuild\t-trimpath=true$' <<<"$info" || fail "was built without -trimpath"
    done
    (( n > 0 )) || { echo "no binaries in {{ dir }}" >&2; exit 1; }
    echo "static-check: $n binaries static & stripped"

[group('ci')]
reproducible:
    #!/usr/bin/env bash
    set -euo pipefail
    mkdir -p "{{ dist }}"
    a=$(mktemp -d "{{ dist }}/repro-a.XXXXXX") b=$(mktemp -d "{{ dist }}/repro-b.XXXXXX")
    trap 'rm -rf "$a" "$b"' EXIT
    just build "$a"
    just rpm "$a"
    GO_FRESH_CACHE=1 just build "$b"
    just rpm "$b"
    diff -r "$a" "$b"
    echo "reproducible: $(ls "$a" | wc -l) binaries & rpms byte-identical"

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

# The next release's tag, from the conventional commits since the last release, or nothing
[group('release')]
release-next:
    #!/usr/bin/env bash
    set -euo pipefail
    last=$(git describe --tags --abbrev=0 --match 'v[0-9]*' --exclude 'v*-*' 2>/dev/null) \
        || { echo "no release tag to count from" >&2; exit 1; }
    [[ "$last" =~ ^v([0-9]+)\.([0-9]+)\.([0-9]+)$ ]] || { echo "the last release tag, $last, is not vMAJOR.MINOR.PATCH" >&2; exit 1; }
    major=${BASH_REMATCH[1]} minor=${BASH_REMATCH[2]} patch=${BASH_REMATCH[3]}
    # 1 a patch, 2 a minor, 3 a major
    bump=0 re='^([a-z]+)(\([^)]*\))?(!)?: '
    while IFS= read -r -d '' message; do
        [[ "${message%%$'\n'*}" =~ $re ]] || continue
        b=0
        if [[ -n "${BASH_REMATCH[3]}" ]] || grep -qE '^BREAKING[ -]CHANGE: ' <<<"$message"; then b=3
        elif [[ "${BASH_REMATCH[1]}" == feat ]]; then b=2
        elif [[ "${BASH_REMATCH[1]}" =~ ^(fix|perf|revert)$ ]]; then b=1
        fi
        (( b <= bump )) || bump=$b
    done < <(git log -z --format=%B "$last..HEAD")
    # GitHub's Revert button
    ! grep -q '^Revert "' < <(git log --format=%s "$last..HEAD") || (( bump >= 1 )) || bump=1
    # before 1.0 a breaking change is a minor
    (( major > 0 || bump < 3 )) || bump=2
    case $bump in
        3) echo "v$((major + 1)).0.0" ;;
        2) echo "v$major.$((minor + 1)).0" ;;
        1) echo "v$major.$minor.$((patch + 1))" ;;
    esac

# Tags this commit with the next release's tag, if it calls for one, and starts Release on it
[group('release')]
release-main:
    #!/usr/bin/env bash
    set -euo pipefail
    # CI only. Run again, it starts Release on a tag here that has neither a release nor a run
    tag=$(git tag --points-at HEAD --list 'v*' | grep -v -- - | sort -V | tail -1 || true)
    if [[ -n "$tag" ]]; then
        if gh release view "$tag" --repo "$GITHUB_REPOSITORY" >/dev/null 2>&1; then echo "$tag is released"; exit 0; fi
        running=$(gh run list --repo "$GITHUB_REPOSITORY" --workflow release.yml --branch "$tag" --json status --jq '[.[] | select(.status != "completed")] | length')
        if (( running > 0 )); then echo "$tag is being released"; exit 0; fi
        gh workflow run release.yml --repo "$GITHUB_REPOSITORY" --ref "$tag"
        echo "started Release on $tag"
        exit 0
    fi
    tag=$(just release-next)
    [[ -n "$tag" ]] || { echo "nothing to release"; exit 0; }
    just release-check-tag "$tag"
    object=$(gh api "repos/$GITHUB_REPOSITORY/git/tags" -f tag="$tag" -f message="$tag" -f object="$GITHUB_SHA" -f type=commit --jq .sha)
    # fails if the tag is there already
    gh api "repos/$GITHUB_REPOSITORY/git/refs" -f ref="refs/tags/$tag" -f sha="$object" >/dev/null
    gh workflow run release.yml --repo "$GITHUB_REPOSITORY" --ref "$tag"
    echo "tagged $GITHUB_SHA $tag; Release publishes it"

[group('release')]
[positional-arguments]
release-verify-tag tag:
    #!/usr/bin/env bash
    set -euo pipefail
    # CI only: the tag must be annotated, name this commit and be on main
    tag=$1
    just release-check-tag "$tag"
    object=$(gh api "repos/$GITHUB_REPOSITORY/git/ref/tags/$tag" --jq 'select(.object.type == "tag") | .object.sha')
    [[ -n "$object" ]] || { echo "::error::$tag is not an annotated tag" >&2; exit 1; }
    info=$(gh api "repos/$GITHUB_REPOSITORY/git/tags/$object")
    jq -e --arg tag "$tag" --arg commit "$GITHUB_SHA" '.tag == $tag and .object.type == "commit" and .object.sha == $commit' \
        <<<"$info" >/dev/null || { echo "::error::$tag does not name $GITHUB_SHA" >&2; exit 1; }
    git merge-base --is-ancestor "$GITHUB_SHA" origin/main || { echo "::error::$tag is not on main" >&2; exit 1; }

[group('release')]
[positional-arguments]
release-commitlint commit:
    #!/usr/bin/env bash
    set -euo pipefail
    # every commit since the previous release
    base=$(git describe --tags --abbrev=0 "$1^" 2>/dev/null || git rev-list --max-parents=0 "$1")
    just commitlint "$base" "$1"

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

# The shared actions at main, cached
[private]
_actions:
    #!/usr/bin/env bash
    set -euo pipefail
    d=${XDG_CACHE_HOME:-$HOME/.cache}/defrostediceman-actions/repo
    if [[ ! -d "$d/.git" ]]; then
        rm -rf "$d.new"
        git clone -q https://github.com/defrostediceman/actions "$d.new"
        rm -rf "$d" && mv "$d.new" "$d"
    elif git -C "$d" fetch -q origin main; then
        git -C "$d" checkout -q --force --detach FETCH_HEAD && git -C "$d" clean -qfdx
    else
        echo "offline: using the cached actions at $(git -C "$d" rev-parse --short HEAD)" >&2
    fi
    echo "$d"

# CI under act, with the shared actions: just act [JOB] [WORKFLOW] [EVENT], by default every job of
# pr.yml. e2e uses sudo on this host, as just test-e2e does.
[group('ci')]
[positional-arguments]
act *args:
    #!/usr/bin/env bash
    set -euo pipefail
    (( $# >= 2 )) || set -- "${1:-all}" .github/workflows/pr.yml
    d=$({{ just_executable() }} --justfile {{ justfile() }} _actions)
    # the shared actions at the same commit as the recipe
    ACTIONS=${ACTIONS:-$d} exec {{ just_executable() }} --justfile "$d/just/shared.just" --working-directory . act "$@"
