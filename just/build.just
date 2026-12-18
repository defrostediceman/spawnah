# The binaries & RPMs, & the checks on them

fedora_image := shell(_pin, root / "tools/Containerfile", "fedora")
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
            amd64) rpmarch=x86_64 firmware=edk2-ovmf recommends="swtpm-tools, seabios-bin, qemu-device-display-virtio-vga, virtiofsd" ;;
            arm64) rpmarch=aarch64 firmware=edk2-aarch64 recommends="swtpm-tools, qemu-device-display-virtio-gpu-pci, virtiofsd" ;;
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

# A systemd-sysext image of each RPM in dir, for image-based hosts such as bootc: the RPM's files,
# for any distribution with systemd 252 or later, and the RPM's architecture, built by the shared
# sysext recipe. Its needs, such as QEMU, are not in it: the host has them. Named as
# systemd-sysupdate's pattern spawnah_@v_%a.raw reads it: spawnah_0.11.0_x86-64.raw.
[group('ci')]
[positional-arguments]
sysext dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    dir=$(realpath -e "${1:-{{ dist }}}")
    shopt -s failglob
    rpms=("$dir"/spawnah-*.rpm)
    shopt -u failglob
    (( ${#rpms[@]} == 2 )) || { echo "sysext: want the two RPMs in $dir, not ${#rpms[@]}" >&2; exit 1; }
    rm -f "$dir"/spawnah[-_]*.raw
    actions=$({{ just_executable() }} --justfile {{ justfile() }} _actions)
    for r in "${rpms[@]}"; do
        [[ "${r##*/}" =~ ^spawnah-(.+)-1\.(x86_64|aarch64)\.rpm$ ]] || { echo "sysext: $r is not a spawnah RPM" >&2; exit 1; }
        v=${BASH_REMATCH[1]} arch=x86-64
        [[ ${BASH_REMATCH[2]} == x86_64 ]] || arch=arm64
        SYSEXT_NAME=spawnah SYSEXT_VERSION="$v" SYSEXT_ARCH="$arch" SYSEXT_RPMS="$r" GITHUB_OUTPUT= \
            {{ just_executable() }} --justfile "$actions/just/shared.just" --working-directory "{{ root }}" sysext "$dir" \
            2> >(grep -v "has scriptlets or triggers" >&2)
        mv -- "$dir/spawnah-$v-$arch.raw" "$dir/spawnah_${v}_$arch.raw"
    done
    ls "$dir"/*.raw

# Each sysext image holds exactly its RPM's files and an extension-release for any distribution and
# the RPM's architecture, every path with an SELinux label, and this machine's spawnah runs from it
[group('ci')]
sysext-check dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    d=$(realpath -e "{{ dir }}")
    podman run --rm -v "$d:/dist:ro,z" {{ fedora_image }} bash -euo pipefail -c '
        fail() { echo "sysext-check: $1" >&2; exit 1; }
        dnf -q install -y squashfs-tools cpio >/dev/null 2>&1 || fail "dnf could not install squashfs-tools and cpio"
        shopt -s failglob
        cd /dist
        id=/usr/lib/extension-release.d/extension-release.spawnah
        case $(uname -m) in x86_64) native=x86-64 ;; aarch64) native=arm64 ;; esac
        for pair in x86_64:x86-64 aarch64:arm64; do
            rarch=${pair%:*} arch=${pair#*:}
            rpm=(spawnah-*-1."$rarch".rpm)
            (( ${#rpm[@]} == 1 )) || fail "not one RPM for $arch"
            v=${rpm[0]#spawnah-} v=${v%-1."$rarch".rpm}
            raw=(spawnah_"$v"_"$arch".raw)
            want=$( (rpm -qp --nosignature --qf "[%{FILEMODES:perms} %{FILENAMES}\n]" "${rpm[0]}"; echo "- $id") \
                | awk "\$1 !~ /^d/ {print \$2}" | LC_ALL=C sort)
            out=$(mktemp -d)
            unsquashfs -q -n -no-xattrs -d "$out/root" "${raw[0]}"
            got=$(cd "$out/root" && find . ! -type d -printf "/%P\n" | LC_ALL=C sort)
            [[ $got == "$want" ]] || fail "${raw[0]} does not hold the files of ${rpm[0]}: $(diff <(echo "$want") <(echo "$got") || true)"
            release=$(<"$out/root$id")
            [[ $release == "ID=_any"$'"'"'\n'"'"'"ARCHITECTURE=$arch"$'"'"'\n'"'"'"SYSEXT_SCOPE=system" ]] || fail "${raw[0]}: $id says: $release"
            [[ $(stat -c %u:%g:%a "$out/root/usr/bin/spawnah") == 0:0:755 ]] || fail "${raw[0]}: spawnah has the wrong owner or mode"
            mkdir "$out/rpm"
            rpm2cpio "${rpm[0]}" > "$out/payload.cpio"
            (cd "$out/rpm" && cpio -idm --quiet < "$out/payload.cpio")
            while IFS= read -r f; do
                [[ $f == "$id" ]] && continue
                [[ $(sha256sum < "$out/rpm$f") == "$(sha256sum < "$out/root$f")" ]] || fail "${raw[0]}: $f is not the one in ${rpm[0]}"
            done <<<"$want"
            # the definitions only: unsquashfs puts every file'"'"'s data after them
            unsquashfs -q -no-progress -pf "$out/listing.pf" "${raw[0]}"
            awk '"'"'/^[^ ]+ (x [^ ]+|[A-Z]( .*)?)$/ { print; next } { exit }'"'"' "$out/listing.pf" > "$out/defs"
            grep -qx "${id#/} x user.extension-release.strict=false" "$out/defs" || fail "${raw[0]}: $id is not marked strict=false, so it merges only as spawnah.raw"
            labels=$(grep -ac " x security\.selinux=system_u:object_r:[a-z_]*_t:s0$" "$out/defs")
            # and the root, which mounts as unlabeled_t without one
            paths=$(( $(cd "$out/root" && find usr | wc -l) + 1 ))
            (( labels == paths )) || fail "${raw[0]}: $labels SELinux labels for $paths paths"
            grep -aqx "usr/bin/spawnah x security.selinux=system_u:object_r:bin_t:s0" "$out/defs" || fail "${raw[0]}: /usr/bin/spawnah is not bin_t"
            grep -aqx "/ x security.selinux=system_u:object_r:root_t:s0" "$out/defs" || fail "${raw[0]}: its root is not root_t"
            [[ $arch == "$native" ]] || continue
            "$out/root/usr/bin/spawnah" version
        done
        [[ $(ls spawnah*.raw | wc -l) == 2 ]] || fail "not exactly the two images: $(ls spawnah*.raw)"
        echo "sysext-check: 2 images"'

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

# GitHub's runners only: merges this machine's sysext image into /usr with systemd-sysext, runs
# spawnah from it, and unmerges it
[group('ci')]
sysext-merge-test dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    [[ "${RUNNER_ENVIRONMENT:-}" == github-hosted ]] || { echo "sysext-merge-test changes /usr: GitHub's runners only" >&2; exit 1; }
    [[ "${ACT:-}" != true ]] || { echo "sysext-merge-test changes /usr: not under act, which runs on this host" >&2; exit 1; }
    case $(uname -m) in x86_64) arch=x86-64 ;; aarch64) arch=arm64 ;; esac
    shopt -s failglob
    raw=("{{ dir }}"/spawnah_*_"$arch".raw)
    command -v systemd-sysext >/dev/null || { sudo apt-get update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq systemd; }
    [[ ! -e /usr/bin/spawnah ]] || { echo "/usr/bin/spawnah is there already" >&2; exit 1; }
    # under its release name, as systemd-sysupdate keeps it: merged by its strict=false mark
    file=/run/extensions/${raw[0]##*/}
    sudo install -D -m 0644 "${raw[0]}" "$file"
    trap 'sudo systemd-sysext unmerge || true; sudo rm -f "$file"' EXIT
    sudo systemd-sysext refresh
    systemd-sysext status
    systemd-sysext list --json=short | grep -q '"name":"spawnah_' || { echo "sysext-merge-test: not merged under its release name" >&2; exit 1; }
    /usr/bin/spawnah version
    spec=$(mktemp --suffix=.toml)
    printf '%s\n' 'project = "lab"' '[vm_template.t]' 'image = "quay.io/example/x:1"' '[vm.a]' 'template = "t"' > "$spec"
    /usr/bin/spawnah config -f "$spec" | grep -qx '  \[vm.a\]' || { echo "sysext-merge-test: spawnah config did not fill the template in" >&2; exit 1; }
    for f in /usr/lib/tmpfiles.d/spawnah.conf /usr/share/man/man1/spawnah.1 /usr/share/bash-completion/completions/spawnah; do
        test -s "$f" || { echo "sysext-merge-test: $f is not merged" >&2; exit 1; }
    done
    echo "sysext-merge-test: merged and ran ${raw[0]##*/}"
