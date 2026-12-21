# What a pull request must pass, & running it here as CI does

tool := "go tool -modfile=tools/go.mod"

[group('ci')]
ci: check build static-check image-check rpm rpm-check sysext sysext-check reproducible

[group('ci')]
check: mod fmt-check vet lint licence-check vuln test test-race install-alone

# The README's one-line install runs the root justfile by itself, read from stdin
[group('ci')]
install-alone:
    cd "$(mktemp -d)" && {{ just_executable() }} --justfile - --evaluate < {{ quote(justfile()) }} >/dev/null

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

# Lints the commits after FROM up to TO, or TITLE, with the shared config, as CI does
[group('ci')]
[positional-arguments]
commitlint from="origin/main" to="HEAD":
    #!/usr/bin/env bash
    set -euo pipefail
    d=$({{ just_executable() }} --justfile {{ justfile() }} _actions)
    FROM=$1 TO=$2 exec {{ just_executable() }} --justfile "$d/just/shared.just" --working-directory . lint

# The shared actions at main, cached, or the local copy ACTIONS names
[private]
_actions:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ -n ${ACTIONS:-} ]]; then realpath -e -- "$ACTIONS"; exit 0; fi
    d=${XDG_CACHE_HOME:-$HOME/.cache}/defrostediceman-actions/repo
    if [[ ! -d "$d/.git" ]]; then
        rm -rf "$d.new"
        git clone -q -b feat/ext-builder https://github.com/defrostediceman/actions "$d.new"
        rm -rf "$d" && mv "$d.new" "$d"
    elif git -C "$d" fetch -q origin feat/ext-builder; then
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
