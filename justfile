set shell := ["bash", "-euo", "pipefail", "-c"]
set ignore-comments := true

root := justfile_directory()
dist := root / "dist"

go_image := "docker.io/library/golang:1.27.4-trixie@sha256:430985542100b871e108ccc00e8dcc5eef08ca14ee5825e98ebf563d8ffec4ee"
go_volume := "spawnah-go"
golangci_lint := "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0"
govulncheck := "golang.org/x/vuln/cmd/govulncheck@v1.10.0"
commitlint_image := "docker.io/commitlint/commitlint:21.2.3@sha256:33f225c84111a38ebac0c81fa21c488a79709b8a8e04056dfaaf4f80ef20be25"

_lib := '''
version() {
    local v="${RELEASE_TAG:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
    [[ "$v" =~ ^[0-9A-Za-z._-]+$ ]] || { echo "unsafe version '$v'" >&2; return 1; }
    printf '%s' "$v"
}
gobuild() { # out version arch
    # reproducible: no paths, no VCS stamp, no build ID, so the same commit and Go give the same bytes
    local out commit
    out=$(realpath -e "$1")
    commit=$(git rev-parse HEAD 2>/dev/null || echo unknown)
    # dirty only if what's compiled changed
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
    # Every Go command runs in the pinned image, so each machine and CI get the
    # same Go; GOTOOLCHAIN=local refuses a go.mod newer than the image. Only the
    # repo, and GO_OUT if set, are mounted (at their own paths). CGO_ENABLED
    # (default 0) passes through, host GOFLAGS don't. -buildvcs=false: git in
    # the container can't follow a worktree's .git. GO_FRESH_CACHE=1 starts empty.
    root={{ quote(root) }}
    mounts=(-v "$root:$root:z")
    if [[ -n "${GO_OUT:-}" ]]; then o=$(realpath -e "$GO_OUT"); [[ "$o" == "$root" || "$o" == "$root"/* ]] || mounts+=(-v "$o:$o:z"); fi
    cache=/cache/build
    [[ -z "${GO_FRESH_CACHE:-}" ]] || cache=/tmp/gocache
    podman run --rm --userns=keep-id -e HOME=/tmp -e GOTOOLCHAIN=local -e GOFLAGS=-buildvcs=false \
        -e CGO_ENABLED="${CGO_ENABLED:-0}" -e GOCACHE="$cache" -e GOMODCACHE=/cache/mod \
        -v {{ go_volume }}:/cache:U "${mounts[@]}" -w "$root" {{ go_image }} "$@"

[group('dev')]
fmt:
    just go go run {{ golangci_lint }} fmt ./...

[group('dev')]
[positional-arguments]
spawnah *args:
    #!/usr/bin/env bash
    set -euo pipefail
    # built in the Go image, run here
    just go go build -o dist/dev/spawnah ./cmd/spawnah
    exec dist/dev/spawnah "$@"

[group('dev')]
install dir="/usr/local/bin":
    #!/usr/bin/env bash
    set -euo pipefail
    # spawnah's units call back into the binary, so it has to live where
    # systemd may run it: a home directory will not do under SELinux. On an
    # image-based host /usr/local is read-only; /var/opt/spawnah/bin works there
    just go go build -o dist/dev/spawnah ./cmd/spawnah
    sudo install -D -m 0755 dist/dev/spawnah "{{ dir }}/spawnah"
    ! command -v restorecon >/dev/null || sudo restorecon -F "{{ dir }}/spawnah"

[group('dev')]
clean:
    rm -rf {{ dist }}

[group('ci')]
ci: check build static-check reproducible

[group('ci')]
check: mod fmt-check vet lint license-check vuln test test-race

[group('ci')]
mod:
    just go go mod tidy -diff
    just go go mod verify

[group('ci')]
test:
    just go go test ./...

[group('ci')]
test-e2e:
    #!/usr/bin/env bash
    set -euo pipefail
    # not part of `just ci`: needs sudo. Makes a real bridge, nftables table & DHCP
    # exchange on this host, and removes them again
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
    just go go run {{ golangci_lint }} run ./...

[group('ci')]
fmt-check:
    #!/usr/bin/env bash
    set -euo pipefail
    out=$(just go gofmt -l $(git ls-files '*.go'))
    [[ -z "$out" ]] || { echo "needs gofmt:"; echo "$out"; exit 1; }

[group('ci')]
license-check:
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
    just go go run {{ govulncheck }} ./...

[group('ci')]
commitlint from to="HEAD":
    # checks the commits after FROM up to TO against commitlint.config.mjs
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

[group('ci')]
static-check dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    # every binary in DIR must be static, stripped & built without cgo: no libc
    # at all, no loader, no symbol table, no debug info
    n=0 d=$(realpath -e "{{ dir }}")
    for f in "$d"/spawnah-linux-{amd64,arm64}; do
        [[ -e "$f" ]] || continue
        n=$((n + 1))
        fail() { echo "$f: $1" >&2; exit 1; }
        # readelf only warns on a truncated file, and its section names are then
        # lost. The Go image's, so the host needs no binutils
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
    # build twice, the second time with an empty Go cache, and require identical output
    a=$(mktemp -d) b=$(mktemp -d)
    trap 'rm -rf "$a" "$b"' EXIT
    just build "$a"
    GO_FRESH_CACHE=1 just build "$b"
    diff -r "$a" "$b"
    echo "reproducible: $(ls "$a" | wc -l) binaries byte-identical"

[group('ci')]
runner-podman:
    #!/usr/bin/env bash
    set -euo pipefail
    # rootless podman on a GitHub runner: allow user namespaces & skip systemd
    [[ "${CI:-}" == true ]] || { echo "runner-podman is for CI runners only" >&2; exit 1; }
    sudo sysctl kernel.apparmor_restrict_unprivileged_userns=0 || true
    mkdir -p ~/.config/containers
    printf '[engine]\ncgroup_manager="cgroupfs"\nevents_logger="file"\n' > ~/.config/containers/containers.conf
    podman --version
