# Working on spawnah: Go in its pinned container, & a development build

go_image := shell(_pin, root / "tools/Containerfile", "go")
go_volume := "spawnah-go"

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

[group('dev')]
clean:
    rm -rf {{ dist }}
