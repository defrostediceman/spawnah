set shell := ["bash", "-euc"]
set dotenv-load := false

root       := justfile_directory()
version    := env_var_or_default("VERSION", `git describe --tags --always --dirty 2>/dev/null || echo dev`)
ldflags    := "-s -w -X main.version=" + version
go_image   := env_var_or_default("GO_IMAGE", "docker.io/library/golang:1.27")
lint_image := env_var_or_default("LINT_IMAGE", "docker.io/golangci/golangci-lint:latest")

default: check build

# run a command in the pinned Go toolchain image
[private]
run image +args:
    podman run --rm -v "{{ root }}:/src:z" -w /src -e CGO_ENABLED=0 {{ image }} {{ args }}

# build the static binary in the pinned toolchain
[group('dev')]
build:
    podman run --rm -v "{{ root }}:/src:z" -w /src -e CGO_ENABLED=0 {{ go_image }} go build -trimpath -ldflags="{{ ldflags }}" -o spawnah .

# run the unit tests
[group('dev')]
[group('ci')]
test:
    just run {{ go_image }} go test ./...

# format the source
[group('dev')]
fmt:
    just run {{ go_image }} gofmt -l -w .

# fail if any file needs formatting
[group('ci')]
fmt-check:
    #!/usr/bin/env bash
    set -euo pipefail
    out="$(just run {{ go_image }} gofmt -l .)"
    [ -z "$out" ] || { echo "unformatted:"; echo "$out"; exit 1; }

# golangci-lint
[group('ci')]
lint:
    just run {{ lint_image }} golangci-lint run ./...

# fmt-check + lint + test
[group('ci')]
check: fmt-check lint test
