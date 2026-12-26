# Packs a binary that is already built: just rpm passes version, dist_dir & goarch.
Name: spawnah
Version: %{version}
Release: 1
Summary: Runs VMs and containers on one host from a spec, as systemd units
License: Apache-2.0
URL: https://github.com/defrostediceman/spawnah
Packager: spawnah authors
Requires: systemd-container >= 262
Requires: qemu-kvm-core
Requires: qemu-img
Requires: podman
Requires: openssh-clients
Recommends: swtpm-tools
Recommends: virtiofsd
%ifarch x86_64
Requires: edk2-ovmf
Recommends: seabios-bin
Recommends: qemu-device-display-virtio-vga
%else
Requires: edk2-aarch64
Recommends: qemu-device-display-virtio-gpu-pci
%endif

%description
%{summary}

%install
cd %{_sourcedir}
install -D -m 0755 %{dist_dir}/spawnah-linux-%{goarch} %{buildroot}/usr/bin/spawnah
install -D -m 0644 packaging/tmpfiles.conf %{buildroot}/usr/lib/tmpfiles.d/spawnah.conf
install -D -m 0644 packaging/systemd/spawnah-check.service %{buildroot}/usr/lib/systemd/system/spawnah-check.service
install -D -m 0644 packaging/systemd/spawnah-check.timer %{buildroot}/usr/lib/systemd/system/spawnah-check.timer
install -D -m 0644 packaging/systemd/spawnah-refresh@.service %{buildroot}/usr/lib/systemd/system/spawnah-refresh@.service
install -D -m 0644 packaging/systemd/spawnah-refresh@.timer %{buildroot}/usr/lib/systemd/system/spawnah-refresh@.timer
install -D -m 0644 internal/network/spawnah-zone.xml %{buildroot}/usr/lib/firewalld/zones/spawnah.xml
install -D -m 0644 packaging/completions/spawnah.bash %{buildroot}/usr/share/bash-completion/completions/spawnah
install -D -m 0644 packaging/completions/_spawnah %{buildroot}/usr/share/zsh/site-functions/_spawnah
install -D -m 0644 packaging/completions/spawnah.fish %{buildroot}/usr/share/fish/vendor_completions.d/spawnah.fish
install -D -m 0644 packaging/spawnah.1 %{buildroot}/usr/share/man/man1/spawnah.1
install -D -m 0644 LICENSE %{buildroot}/usr/share/licenses/spawnah/LICENSE

# What the tmpfiles.d file makes at boot, made now; a sysext needs neither.
%post
systemd-tmpfiles --create spawnah.conf || :

%files
/usr/bin/spawnah
/usr/lib/tmpfiles.d/spawnah.conf
/usr/lib/systemd/system/spawnah-check.service
/usr/lib/systemd/system/spawnah-check.timer
/usr/lib/systemd/system/spawnah-refresh@.service
/usr/lib/systemd/system/spawnah-refresh@.timer
/usr/lib/firewalld/zones/spawnah.xml
/usr/share/bash-completion/completions/spawnah
/usr/share/zsh/site-functions/_spawnah
/usr/share/fish/vendor_completions.d/spawnah.fish
/usr/share/man/man1/spawnah.1
%license /usr/share/licenses/spawnah/LICENSE
