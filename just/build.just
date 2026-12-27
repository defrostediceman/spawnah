# The binaries & RPMs, & the checks on them

fedora_image := shell(_pin, root / "tools/Containerfile", "fedora")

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

# RPMs of the binaries in dir, for dnf and for system extensions, built by the shared rpm-build recipe
[group('ci')]
[positional-arguments]
rpm dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    {{ _lib }}
    dir=$(realpath "${1:-{{ dist }}}") v=$(version)
    v=${v#v}
    if ! [[ "$v" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
        [[ -z "${RELEASE_TAG:-}" ]] || { echo "rpm: no RPM version for $RELEASE_TAG" >&2; exit 1; }
        v=0.0.0-dev
    fi
    rm -f "$dir"/spawnah-*.rpm
    actions=$({{ just_executable() }} --justfile {{ justfile() }} _actions)
    {{ just_executable() }} --justfile "$actions/just/shared.just" --working-directory "{{ root }}" rpm-build packaging/spawnah.spec "$v" "$dir"
    ls "$dir"/*.rpm

# A systemd-sysext image of each RPM in dir, for image-based hosts such as bootc: the RPM's files,
# for any distribution with systemd 252 or later, and the RPM's architecture, built from the RPM's
# unpacked files by the shared ext recipe (mkosi's tools, no packages installed): a disk image of an
# erofs file system & its dm-verity hash tree, unsigned, which systemd-sysext's default image policy
# merges, and then reloads systemd for the units in it. It alone has a transfer file for
# systemd-sysupdate, to be copied into /etc: on a host with the RPM, sysupdate would put the image
# over it. Its needs, such as QEMU, are not in it: the host has them. Named as systemd-sysupdate's
# pattern spawnah_@v_%a.raw reads it: spawnah_0.11.0_x86-64.raw.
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
    # as the RPMs': reproducible from the last commit
    epoch=$(git log -1 --format=%ct 2>/dev/null || echo 0)
    work=$(mktemp -d)
    # what the container unpacked belongs to its user
    trap 'podman unshare rm -rf -- "$work"' EXIT
    for r in "${rpms[@]}"; do
        [[ "${r##*/}" =~ ^spawnah-(.+)-1\.(x86_64|aarch64)\.rpm$ ]] || { echo "sysext: $r is not a spawnah RPM" >&2; exit 1; }
        v=${BASH_REMATCH[1]} arch=x86-64
        [[ ${BASH_REMATCH[2]} == x86_64 ]] || arch=arm64
        tree=$work/$arch
        mkdir "$tree"
        # the RPM's files as it installs them, owned by root; scriptlets are left out, as the host's
        # systemd-tmpfiles makes what %post makes
        podman run --rm -i --network=none -v "$r:/spawnah.rpm:ro,z" -v "$tree:/tree:z" {{ fedora_image }} \
            bash -euo pipefail -c 'umask 022; rpm2archive -n < /spawnah.rpm | tar -x -p --numeric-owner -C /tree
                install -D -m 0644 /dev/stdin /tree/usr/share/spawnah/spawnah.transfer' < packaging/spawnah.transfer
        EXT_NAME=spawnah EXT_VERSION="$v" EXT_ARCH="$arch" EXT_TREE="$tree" EXT_FILE="spawnah_${v}_$arch.raw" \
            EXT_RELOAD_MANAGER=1 \
            SOURCE_DATE_EPOCH="$epoch" GITHUB_OUTPUT= \
            {{ just_executable() }} --justfile "$actions/just/shared.just" --working-directory "{{ root }}" ext-build "$dir"
    done
    ls "$dir"/*.raw

# Each sysext image is a disk image of one erofs partition of the RPM's architecture & its dm-verity
# hash tree, which checks against the root hash its partitions are named by, and holds exactly its
# RPM's files, owned by root, systemd-sysupdate's transfer file where sysupdate does not look for
# one, and an extension-release for any distribution and the RPM's architecture, which has systemd
# read the units, marked strict=false; every path has an SELinux label, the root root_t (read where
# this host's SELinux does not hide them, as on GitHub's runners); and this machine's spawnah runs
# from it
[group('ci')]
sysext-check dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    d=$(realpath -e "{{ dir }}")
    # erofsfuse mounts each image's file system as the systemd-sysext of a host would
    podman run --rm --security-opt label=disable --device /dev/fuse --cap-add SYS_ADMIN \
        -v "$d:/dist:ro" -v "{{ root }}/packaging/spawnah.transfer:/spawnah.transfer:ro" {{ fedora_image }} bash -euo pipefail -c '
        fail() { echo "sysext-check: $1" >&2; exit 1; }
        dnf -q install -y --setopt=install_weak_deps=False erofs-fuse fuse3 attr cpio jq util-linux veritysetup diffutils >/dev/null 2>&1 \
            || fail "dnf could not install the tools to read the images"
        shopt -s failglob
        cd /dist
        id=/usr/lib/extension-release.d/extension-release.spawnah
        transfer=/usr/share/spawnah/spawnah.transfer
        case $(uname -m) in x86_64) native=x86-64 ;; aarch64) native=arm64 ;; *) native=none ;; esac
        mnt=$(mktemp -d)
        trap "fusermount3 -u $mnt 2>/dev/null || true" EXIT
        for pair in x86_64:x86-64 aarch64:arm64; do
            rarch=${pair%:*} arch=${pair#*:}
            rpm=(spawnah-*-1."$rarch".rpm)
            (( ${#rpm[@]} == 1 )) || fail "not one RPM for $arch"
            v=${rpm[0]#spawnah-} v=${v%-1."$rarch".rpm}
            raw=(spawnah_"$v"_"$arch".raw)
            out=$(mktemp -d)
            # two partitions, root-ARCH & its verity, whose UUIDs together are the root hash
            parts=$(sfdisk --json "${raw[0]}" | jq -r ".partitiontable as \$t | \$t.partitions[] | \"\(.name) \(.uuid) \(.start * \$t.sectorsize) \(.size * \$t.sectorsize)\"")
            [[ $(cut -d" " -f1 <<<"$parts") == "root-$arch"$'"'"'\n'"'"'"root-$arch-verity" ]] || fail "${raw[0]}: not a root-$arch partition & its verity, but: $(echo $parts)"
            read -r _ duuid doff dsize <<<"$(sed -n 1p <<<"$parts")"
            read -r _ huuid hoff hsize <<<"$(sed -n 2p <<<"$parts")"
            hash=$(tr -d - <<<"$duuid$huuid" | tr A-F a-f)
            dd if="${raw[0]}" of="$out/data" bs=512 skip=$((doff / 512)) count=$((dsize / 512)) status=none
            dd if="${raw[0]}" of="$out/hash" bs=512 skip=$((hoff / 512)) count=$((hsize / 512)) status=none
            veritysetup verify "$out/data" "$out/hash" "$hash" || fail "${raw[0]}: its data does not check against its verity root hash"
            rm "$out/data" "$out/hash"
            erofsfuse --offset="$doff" "${raw[0]}" "$mnt" >/dev/null 2>&1 || fail "${raw[0]}: its file system does not mount"
            want=$( (rpm -qp --nosignature --qf "[%{FILEMODES:perms} %{FILENAMES}\n]" "${rpm[0]}"; echo "- $id"; echo "- $transfer") \
                | awk "\$1 !~ /^d/ {print \$2}" | LC_ALL=C sort)
            got=$(cd "$mnt" && find . ! -type d -printf "/%P\n" | LC_ALL=C sort)
            [[ $got == "$want" ]] || fail "${raw[0]} does not hold the files of ${rpm[0]} & the transfer file: $(diff <(echo "$want") <(echo "$got") || true)"
            release=$(<"$mnt$id")
            [[ $release == "ID=_any"$'"'"'\n'"'"'"ARCHITECTURE=$arch"$'"'"'\n'"'"'"SYSEXT_SCOPE=system"$'"'"'\n'"'"'"EXTENSION_RELOAD_MANAGER=1" ]] || fail "${raw[0]}: $id says: $release"
            [[ $(getfattr -h --absolute-names --only-values -n user.extension-release.strict "$mnt$id") == false ]] \
                || fail "${raw[0]}: $id is not marked strict=false, so it merges only as spawnah.raw"
            [[ $(stat -c %u:%g:%a "$mnt/usr/bin/spawnah") == 0:0:755 ]] || fail "${raw[0]}: spawnah has the wrong owner or mode"
            notroot=$(cd "$mnt" && find . \( ! -uid 0 -o ! -gid 0 \) -printf "/%P\n" | head -5)
            [[ -z $notroot ]] || fail "${raw[0]}: not owned by root: $(echo $notroot)"
            [[ $(stat -c %a "$mnt$transfer") == 644 ]] && cmp -s /spawnah.transfer "$mnt$transfer" || fail "${raw[0]}: $transfer is not the one in packaging, mode 644"
            mkdir "$out/rpm"
            rpm2cpio "${rpm[0]}" > "$out/payload.cpio"
            (cd "$out/rpm" && cpio -idm --quiet < "$out/payload.cpio")
            while IFS= read -r f; do
                [[ $f == "$id" || $f == "$transfer" ]] && continue
                [[ $(stat -c %a "$out/rpm$f") == "$(stat -c %a "$mnt$f")" ]] || fail "${raw[0]}: $f has not the mode it has in ${rpm[0]}"
                cmp -s "$out/rpm$f" "$mnt$f" || fail "${raw[0]}: $f is not the one in ${rpm[0]}"
            done <<<"$want"
            label() { getfattr -h --absolute-names --only-values -n security.selinux "$1" 2>/dev/null | tr -d "\0"; }
            if [[ $(label "$mnt") == *:fusefs_t:* ]]; then
                echo "sysext-check: this host'"'"'s SELinux hides ${raw[0]}'"'"'s labels: not read" >&2
            else
                # the root too, which mounts as unlabeled_t without one
                unlabelled=$(cd "$mnt" && find . -print | while IFS= read -r p; do
                    [[ $(label "$p") =~ ^system_u:object_r:[A-Za-z0-9_]+_t:s0$ ]] || echo "/${p#./}"; done | head -5)
                [[ -z $unlabelled ]] || fail "${raw[0]}: no SELinux label on: $(echo $unlabelled)"
                [[ $(label "$mnt/usr/bin/spawnah") == system_u:object_r:bin_t:s0 ]] || fail "${raw[0]}: /usr/bin/spawnah is not bin_t"
                [[ $(label "$mnt") == system_u:object_r:root_t:s0 ]] || fail "${raw[0]}: its root is not root_t"
            fi
            if [[ $arch == "$native" ]]; then "$mnt/usr/bin/spawnah" version; fi
            fusermount3 -u "$mnt"
        done
        [[ $(ls spawnah*.raw | wc -l) == 2 ]] || fail "not exactly the two images: $(ls spawnah*.raw)"
        echo "sysext-check: 2 images"'

# Each RPM's files the ones listed here, its needs all in Fedora, and the x86_64
# one installed in a clean Fedora: its units run the commands they are for, without a complaint from
# systemd, and its timers are off, and once enabled start at boot from a system extension too; and
# the local API's interface is valid, by that Fedora's varlinkctl
[group('ci')]
rpm-check dir=dist:
    #!/usr/bin/env bash
    set -euo pipefail
    d=$(realpath "{{ dir }}")
    # tmpfiles is not run: the image has no systemd
    podman run --rm -v "$d:/rpms:ro,z" -v "{{ root }}/api/io.spawnah.Project.varlink:/api.varlink:ro,z" {{ fedora_image }} bash -euo pipefail -c '
        shopt -s failglob
        # a mirror that fails is said as such, not as a missing package
        for arch in x86_64 aarch64; do
            for try in 1 2 3; do
                dnf -q makecache --forcearch="$arch" && break
                (( try < 3 )) || { echo "dnf could not fetch Fedora metadata for $arch" >&2; exit 1; }
                sleep 10
            done
        done
        # all of them, so that nothing comes along that turns a timer on, such as a link in
        # timers.target.wants, or that systemd-sysupdate reads
        want=$(tr -d " " <<<"/usr/bin/spawnah
        /usr/lib/firewalld/zones/spawnah.xml
        /usr/lib/systemd/system/spawnah-check.service
        /usr/lib/systemd/system/spawnah-check.timer
        /usr/lib/systemd/system/spawnah-refresh@.service
        /usr/lib/systemd/system/spawnah-refresh@.timer
        /usr/lib/tmpfiles.d/spawnah.conf
        /usr/share/bash-completion/completions/spawnah
        /usr/share/fish/vendor_completions.d/spawnah.fish
        /usr/share/licenses/spawnah/LICENSE
        /usr/share/man/man1/spawnah.1
        /usr/share/zsh/site-functions/_spawnah" | LC_ALL=C sort)
        for r in /rpms/spawnah-*.rpm; do
            needs=$(rpm -qp --nosignature --requires --recommends "$r")
            arch=$(rpm -qp --nosignature --qf "%{ARCH}" "$r")
            files=$(rpm -qlp --nosignature "$r" | LC_ALL=C sort)
            [[ "$files" == "$want" ]] || { echo "$r: not the files it should hold: $(LC_ALL=C comm -3 <(echo "$want") <(echo "$files"))" >&2; exit 1; }
            firmware=edk2-ovmf
            [[ "$arch" == x86_64 ]] || firmware=edk2-aarch64
            grep -qx "$firmware" <<<"$needs" || { echo "$r: needs $firmware" >&2; exit 1; }
            while IFS= read -r need; do
                # /bin/sh runs the scriptlet: a path is not in the metadata fetched above, and every Fedora has it
                [[ -z "$need" || "$need" == rpmlib\(* || "$need" == /bin/sh ]] && continue
                [[ -n "$(dnf -q -C repoquery --forcearch="$arch" --arch="$arch,noarch" --whatprovides "$need")" ]] \
                    || { echo "$r: nothing in Fedora provides $need" >&2; exit 1; }
            done <<<"$needs"
        done
        # rpm 6 refuses a package with no GPG signature; these are signed with Cosign
        rpm -i --nodeps --nosignature /rpms/spawnah-*.x86_64.rpm
        spawnah version
        for f in $want; do
            test -s "$f" || { echo "rpm-check: $f is missing" >&2; exit 1; }
        done
        dnf -q install -y --setopt=install_weak_deps=False systemd >/dev/null 2>&1 \
            || { echo "rpm-check: dnf could not install systemd to check the units" >&2; exit 1; }
        for u in spawnah-{refresh@lab,check}.{service,timer}; do
            said=$(systemd-analyze verify --man=no "$u" 2>&1) && [[ -z "$said" ]] \
                || { echo "rpm-check: $u: $said" >&2; exit 1; }
        done
        runs() { # unit command
            [[ "$(grep "^Exec" "/usr/lib/systemd/system/$1")" == "ExecStart=$2" ]] || { echo "rpm-check: $1 does not run $2" >&2; exit 1; }
        }
        runs spawnah-check.service "spawnah status --check"
        runs spawnah-refresh@.service "spawnah refresh -f /etc/spawnah/%i.toml"
        for u in spawnah-{refresh@lab,check}.timer; do
            [[ "$(systemctl is-enabled "$u")" == disabled ]] || { echo "rpm-check: $u is not off by default" >&2; exit 1; }
            systemctl -q enable "$u"
            [[ -L "/etc/systemd/system/timers.target.upholds/$u" ]] || { echo "rpm-check: $u, enabled, is not upheld by timers.target" >&2; exit 1; }
        done
        varlinkctl validate-idl /api.varlink >/dev/null || { echo "rpm-check: the interface of the local API is not valid" >&2; exit 1; }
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
    for f in /usr/lib/tmpfiles.d/spawnah.conf /usr/share/man/man1/spawnah.1 /usr/share/bash-completion/completions/spawnah \
        /usr/lib/systemd/system/spawnah-{refresh@,check}.{service,timer}; do
        test -s "$f" || { echo "sysext-merge-test: $f is not merged" >&2; exit 1; }
    done
    echo "sysext-merge-test: merged and ran ${raw[0]##*/}"
