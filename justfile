# Build, check and release spawnah
# Install just: https://github.com/casey/just

set shell := ["bash", "-euo", "pipefail", "-c"]

root := justfile_directory()
dist := root / "dist"

# Tool versions, pinned (Go tools by module version, images by digest)
# Every Go command runs in this image (`just go ...`), so each machine and CI
# get the same Go; GOTOOLCHAIN=local refuses a go.mod newer than the image.
go_image := "docker.io/library/golang:1.27.4-trixie@sha256:430985542100b871e108ccc00e8dcc5eef08ca14ee5825e98ebf563d8ffec4ee"
# module & build cache, kept between runs
go_volume := "spawnah-go"
golangci_lint := "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0"
govulncheck := "golang.org/x/vuln/cmd/govulncheck@v1.10.0"
commitlint_image := "docker.io/commitlint/commitlint:21.2.3@sha256:33f225c84111a38ebac0c81fa21c488a79709b8a8e04056dfaaf4f80ef20be25"

# Shell functions for bash recipes ({{ _lib }}). Reproducible builds: no paths,
# no VCS stamp, no build ID, so the same commit and Go give the same bytes.
_lib := '''
version() {
    local v="${RELEASE_TAG:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
    [[ "$v" =~ ^[0-9A-Za-z._-]+$ ]] || { echo "unsafe version '$v'" >&2; return 1; }
    printf '%s' "$v"
}
gobuild() { # out version arch
    local out commit # canonical, so -o names the path that go mounts
    out=$(realpath -e "$1")
    commit=$(git rev-parse HEAD 2>/dev/null || echo unknown)
    # dirty only if what's compiled changed
    [[ -z "$(git status --porcelain --untracked-files=all -- cmd internal go.mod go.sum 2>/dev/null)" ]] || commit+="-dirty"
    CGO_ENABLED=0 GO_OUT="$out" just go env GOOS=linux GOARCH="$3" go build -trimpath -buildvcs=false \
        -ldflags "-s -w -buildid= -X main.version=$2 -X main.commit=$commit" -o "$out/spawnah-linux-$3" ./cmd/spawnah
}
'''

# List available recipes
default:
    @just --list

# Only the repo, and GO_OUT if set, are mounted (at their own paths); CGO_ENABLED
# (default 0) passes through, host GOFLAGS don't. -buildvcs=false: git in the
# container can't follow a worktree's .git. GO_FRESH_CACHE=1 starts empty
# Run a command in the Go image
[group('dev')]
[positional-arguments]
go *args:
    #!/usr/bin/env bash
    set -euo pipefail
    root={{ quote(root) }}
    mounts=(-v "$root:$root:z")
    if [[ -n "${GO_OUT:-}" ]]; then o=$(realpath -e "$GO_OUT"); [[ "$o" == "$root" || "$o" == "$root"/* ]] || mounts+=(-v "$o:$o:z"); fi
    cache=/cache/build
    [[ -z "${GO_FRESH_CACHE:-}" ]] || cache=/tmp/gocache
    podman run --rm --userns=keep-id -e HOME=/tmp -e GOTOOLCHAIN=local -e GOFLAGS=-buildvcs=false \
        -e CGO_ENABLED="${CGO_ENABLED:-0}" -e GOCACHE="$cache" -e GOMODCACHE=/cache/mod \
        -v {{ go_volume }}:/cache:U "${mounts[@]}" -w "$root" {{ go_image }} "$@"

# Format the code
[group('dev')]
fmt:
    just go go run {{ golangci_lint }} fmt ./...

# Run spawnah (built in the Go image, run here)
[group('dev')]
[positional-arguments]
spawnah *args:
    #!/usr/bin/env bash
    set -euo pipefail
    just go go build -o dist/dev/spawnah ./cmd/spawnah
    exec dist/dev/spawnah "$@"

# Remove build output
[group('dev')]
clean:
    rm -rf {{ dist }}

# --- Checks ---

# Everything CI gates a merge on
[group('ci')]
ci: check build static-check reproducible

# Every static and test check
[group('ci')]
check: mod fmt-check vet lint vuln test test-race

# go.mod and go.sum are tidy and every module matches its checksum
[group('ci')]
mod:
    just go go mod tidy -diff
    just go go mod verify

# Run all tests
[group('ci')]
test:
    just go go test ./...

# Run all tests with the race detector
[group('ci')]
test-race:
    CGO_ENABLED=1 just go go test -race ./...

# go vet
[group('ci')]
vet:
    just go go vet ./...

# golangci-lint: standard linters, staticcheck all, gosec (.golangci.yml)
[group('ci')]
lint:
    just go go run {{ golangci_lint }} run ./...

# Fail if any file needs gofmt
[group('ci')]
fmt-check:
    #!/usr/bin/env bash
    set -euo pipefail
    out=$(just go gofmt -l $(git ls-files '*.go'))
    [[ -z "$out" ]] || { echo "needs gofmt:"; echo "$out"; exit 1; }

# Known vulnerabilities in the code paths we call (stdlib and modules)
[group('ci')]
vuln:
    just go go run {{ govulncheck }} ./...

# Conventional-commit check of the commits after FROM up to TO (commitlint.config.mjs)
[group('ci')]
commitlint from to="HEAD":
    podman run --rm -v "{{ root }}:{{ root }}:ro,z" -w "{{ root }}" -e GIT_CONFIG_COUNT=1 \
        -e GIT_CONFIG_KEY_0=safe.directory -e GIT_CONFIG_VALUE_0="{{ root }}" \
        {{ commitlint_image }} --config commitlint.config.mjs --from "{{ from }}" --to "{{ to }}" --verbose

# Build static spawnah binaries for amd64 and arm64 into OUT
[group('ci')]
build out=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    {{ _lib }}
    v=$(version)
    mkdir -p "{{ out }}"
    for arch in amd64 arm64; do gobuild "{{ out }}" "$v" "$arch"; done

# Fail unless every binary in DIR is static, stripped & built without cgo: no
# libc at all (glibc or musl), no loader, no symbol table, no debug info
[group('ci')]
static-check dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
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

# Build twice, the second time with an empty Go cache, and require identical output
[group('ci')]
reproducible:
    #!/usr/bin/env bash
    set -euo pipefail
    a=$(mktemp -d) b=$(mktemp -d)
    trap 'rm -rf "$a" "$b"' EXIT
    just build "$a"
    GO_FRESH_CACHE=1 just build "$b"
    diff -r "$a" "$b"
    echo "reproducible: $(ls "$a" | wc -l) binaries byte-identical"

# Rootless podman on a GitHub runner: allow user namespaces & skip systemd
[group('ci')]
runner-podman:
    #!/usr/bin/env bash
    set -euo pipefail
    [[ "${CI:-}" == true ]] || { echo "runner-podman is for CI runners only" >&2; exit 1; }
    sudo sysctl kernel.apparmor_restrict_unprivileged_userns=0 || true
    mkdir -p ~/.config/containers
    printf '[engine]\ncgroup_manager="cgroupfs"\nevents_logger="file"\n' > ~/.config/containers/containers.conf
    podman --version
