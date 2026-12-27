// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package unit renders the systemd service spawnah installs for each
// resource.
package unit

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"github.com/defrostediceman/spawnah/internal/hint"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

type File struct {
	Path    string
	Content string
}

// Options are host-specific values that are not part of a resource's identity.
type Options struct {
	// Bin is the absolute path of the spawnah binary that units call back into.
	Bin string
	// UnitDir defaults to the system location.
	UnitDir string
}

func (o Options) unitDir() string {
	if o.UnitDir != "" {
		return o.UnitDir
	}
	return resource.UnitDir
}

// Render returns the service unit to install for r.
func Render(r resource.Resource, o Options) File {
	var content string
	switch r.Kind {
	case resource.KindNetwork:
		content = networkService(r, o)
	case resource.KindContainer:
		content = containerService(r, o)
	default:
		content = vmService(r, o)
	}
	// The record ends with a sum of the rest, so that a unit changed by
	// hand since can be told from the one spawnah wrote.
	return File{Path: Path(r.Project, r.Kind, r.Name, o), Content: content + "Sum=" + host.Sum(content) + "\n"}
}

// Respec returns a unit's content with the spec it records replaced, and
// nothing else: for a change that is no part of how the unit runs.
func Respec(content, spec string) (string, error) {
	head, section, ok := strings.Cut(content, recordHead)
	if !ok {
		return "", fmt.Errorf("no [%s] section", host.Section)
	}
	line, ok := lineOf(section, "Spec=")
	if !ok {
		return "", fmt.Errorf("its [%s] section records no spec", host.Section)
	}
	return summed(head, strings.Replace(section, line, "Spec="+spec+"\n", 1)), nil
}

// NoIOUring has QEMU wait by epoll. From QEMU 10.2 its main loop waits by
// io_uring where it can, and may miss what should wake it: a guest then hangs as
// it starts, until something talks to QEMU. vmspawn sees for itself that it
// cannot use io_uring for the disks.
const NoIOUring = "SystemCallFilter=~io_uring_setup\nSystemCallErrorNumber=ENOSYS\n"

// Retext returns a unit as this version writes it, where that is another way
// and systemd takes it up from one that is running, and whether it is any
// other. Of a network's that is all but the command it runs, which stays as
// what runs was started by it, from wherever spawnah was then. Of a VM's it is
// what keeps its data disk, see dataDisk, and NoIOUring. A container's is returned as it is.
func Retext(content string, r resource.Resource) (string, bool) {
	head, section, ok := strings.Cut(content, recordHead)
	was, runs := lineOf(head, "ExecStart=")
	if !ok || !runs {
		return content, false
	}
	now := head
	switch {
	case r.Kind == resource.KindNetwork && r.Network != nil:
		now, _, _ = strings.Cut(networkService(r, Options{}), recordHead)
		line, _ := lineOf(now, "ExecStart=")
		now = strings.Replace(now, line, was, 1)
	case r.Kind == resource.KindVM && r.VM != nil:
		if r.VM.Data > 0 {
			now = dataDisk(head, was, r)
		}
		if !strings.Contains(now, "\nSystemCallFilter=") {
			now = strings.Replace(now, "\n[Service]\n", "\n[Service]\n"+NoIOUring, 1)
		}
	}
	if now == head {
		return content, false
	}
	return summed(now, section), true
}

// dataDisk is the unit, before its record, of a VM that v0.21.0 or older gave a
// data disk, with what such a unit has now: the VM waits for a disk that is
// late, and systemd makes nothing in place of one that is not there, which
// would keep it from coming back. It holds from the VM's next start.
func dataDisk(head, run string, r resource.Resource) string {
	disk := "--bind-volume=fs:" + resource.DataVolume(r.Project, r.Name) + "::read-only=no"
	if !strings.Contains(run, disk+" ") {
		return head
	}
	wants, check := mountsFor(Options{}, r.UnitName(), resource.DataPath(r.Project, r.Name))
	if strings.Contains(head, " internal mounts-ready ") {
		check = ""
	}
	bin, _, _ := strings.Cut(strings.TrimPrefix(run, "ExecStart="), " internal ")
	check = strings.Replace(check, quoteArgs(""), bin, 1)
	head = strings.Replace(head, run, check+strings.Replace(run, disk, disk+",create=open", 1), 1)
	return strings.Replace(head, "\n[Service]\n", wants+"\n[Service]\n", 1)
}

const recordHead = "\n[" + host.Section + "]\n"

// lineOf returns the first line of s that begins with prefix.
func lineOf(s, prefix string) (string, bool) {
	for line := range strings.Lines(s) {
		if strings.HasPrefix(line, prefix) {
			return line, true
		}
	}
	return "", false
}

// summed is a unit of the two, the record with its sum made again.
func summed(head, record string) string {
	if sum, ok := lineOf(record, "Sum="); ok {
		record = strings.Replace(record, sum, "", 1)
	}
	content := head + recordHead + record
	return content + "Sum=" + host.Sum(content) + "\n"
}

// Path is where a resource's unit lives.
func Path(project string, kind resource.Kind, name string, o Options) string {
	return filepath.Join(o.unitDir(), resource.UnitName(project, kind, name))
}

func metadata(r resource.Resource) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\nProject=%s\nKind=%s\nName=%s\nHash=%s\n", host.Section, r.Project, r.Kind, r.Name, r.Hash)
	if r.DiskHash != "" {
		fmt.Fprintf(&b, "DiskHash=%s\n", r.DiskHash)
	}
	if r.ImageDigest != "" {
		fmt.Fprintf(&b, "ImageDigest=%s\n", r.ImageDigest)
	}
	if r.Base != "" {
		fmt.Fprintf(&b, "Base=%s\n", r.Base)
	}
	fmt.Fprintf(&b, "Spec=%s\n", r.SpecJSON())
	return b.String()
}

func networkService(r resource.Resource, o Options) string {
	// A daemon that dies leaves its bridge for the restarted one to adopt.
	// RestartMode=direct, else every VM that Requires= it restarts too. One that
	// fails is tried again for some twenty seconds, as what it needs may be late
	// at boot, and not for ever: the boot, and an up, wait for it. The limit's
	// time has room for six tries that each hang. It counts the starts of
	// one that ran and was killed too, which can so be left down.
	return fmt.Sprintf(`[Unit]
Description=network %s/%s
After=network.target firewalld.service
StartLimitIntervalSec=600
StartLimitBurst=6

[Service]
Type=notify
ExecStart=%s
Restart=on-failure
RestartMode=direct
RestartSec=1
RestartSteps=5
RestartMaxDelaySec=8

[Install]
WantedBy=multi-user.target

%s`, r.Project, r.Name,
		quoteArgs(netdArgs(r, o)...),
		metadata(r))
}

func netdArgs(r resource.Resource, o Options) []string {
	n := r.Network
	if n.Mode == config.ModeSwitch {
		// The project and network name the bridge's owner.
		return []string{o.Bin, "internal", "netd", "--bridge", n.Bridge, "--mode", n.Mode,
			"--project", r.Project, "--network", r.Name}
	}
	args := []string{o.Bin, "internal", "netd", "--bridge", n.Bridge, "--subnet", n.Subnet.String(), "--mode", n.Mode,
		"--leases", resource.LeaseFile(r.Project, r.Name),
		"--units", o.UnitDir, "--project", r.Project, "--network", r.Name}
	if n.IsolateGuests {
		args = append(args, "--isolate-guests")
	}
	if len(n.Block) > 0 {
		args = append(args, "--block", strings.Join(n.Block, ","))
	}
	if n.NoDefaultRoute {
		args = append(args, "--no-default-route")
	}
	return args
}

func vmService(r resource.Resource, o Options) string {
	v := r.VM
	dir := resource.VMDir(r.Project, r.Name)

	var deps, attach, mac string
	run := []string{o.Bin, "internal", "vm-run", "--socket", console.SocketPath(v.Machine)}
	// An ephemeral VM's writes would otherwise go to its runtime directory, in
	// RAM. Every VM's power-off is told of it, for VMs started before a change.
	overlay := resource.OverlayDir(r.Project, r.Name)
	stop := []string{o.Bin, "internal", "vm-poweroff", "--machine", v.Machine, "--timeout", "90s", "--runtime", overlay}
	restart := map[string]string{"": "on-failure", "always": "always", "never": "no"}[v.Restart]
	if v.Ephemeral {
		// And a new disk that is waiting is changed over to before vmspawn
		// is started: see `spawnah refresh`.
		run = append(run, "--runtime", overlay, "--next", resource.NextDisk(r.Project, r.Name))
		// A guest that powers itself off has finished with this root and is
		// due a new one.
		restart = "always"
		// Stopped by ExecStop at its limit and counted as failed, so it is
		// started again.
		if v.MaxUptime > 0 {
			restart += fmt.Sprintf("\nRuntimeMaxSec=%d", v.MaxUptime)
		}
	}
	if len(v.Files) > 0 {
		run = append(run, "--tmpfiles", filepath.Join(dir, "creds", CredTmpfiles))
		for _, guest := range slices.Sorted(maps.Keys(v.Files)) {
			run = append(run, "--file", guest+"="+v.Files[guest])
		}
	}
	if v.LogConsole {
		// A booting guest prints more in a moment than journald lets one
		// unit log before it starts dropping lines.
		run = append(run, "--log-console")
		restart += "\nLogRateLimitIntervalSec=0"
	}
	var attaches [][]string
	hostBridge := v.HostBridge != ""
	for _, name := range append([]string{v.Network}, nicNetworks(v.NICs)...) {
		if name == "" {
			continue
		}
		netUnit := resource.UnitName(r.Project, resource.KindNetwork, name)
		deps += fmt.Sprintf("Requires=%s\nAfter=%s\n", netUnit, netUnit)
	}
	for _, n := range v.NICs {
		to := n.Bridge
		if n.HostBridge != "" {
			to, hostBridge = n.HostBridge, true
		}
		attaches = append(attaches, []string{o.Bin, "internal", "tap-attach", "--tap", n.Tap, "--bridge", to, "--timeout", "30s"})
	}
	if extra := QEMUExtra(v, VNCSocket(v.Machine), runtime.GOARCH); len(extra) > 0 {
		mac += "Environment=\"SYSTEMD_VMSPAWN_QEMU_EXTRA=" + strings.Join(extra, " ") + "\"\n"
	}
	bridge := v.Bridge
	if v.HostBridge != "" {
		bridge = v.HostBridge
	}
	if hostBridge {
		// The bridge is the host's to make, whatever makes it.
		deps += "After=network-online.target\nWants=network-online.target\n"
	}
	// Order only: a stop or failure of one does not stop or block the others.
	for _, after := range v.After {
		deps += "After=" + after + "\n"
	}
	reads := []string{v.UKI, v.SecureBootVars}
	if v.Data > 0 {
		reads = append(reads, resource.DataPath(r.Project, r.Name))
	}
	for _, from := range []map[string]string{v.Files, v.Credentials, v.Secrets} {
		for _, path := range from {
			reads = append(reads, path)
		}
	}
	wants, mounts := mountsFor(o, resource.UnitName(r.Project, r.Kind, r.Name), reads...)
	deps += wants
	// The first card's last: for a VM whose starts are slowed it is the one
	// that says the VM is attached.
	if bridge != "" {
		attaches = append(attaches, []string{o.Bin, "internal", "tap-attach",
			"--tap", TapName(v.Machine), "--bridge", bridge, "--timeout", "30s"})
	}

	// Command credentials are made before every start and kept in the runtime
	// directory, in memory.
	note := resource.TroubleFile(r.Project, r.Name)
	// A VM whose guest reports when it is in working order keeps the same
	// note, and is slowed by it the same way.
	slowed := len(v.CredentialCommands) > 0 || v.HealthyStatus != ""
	if v.HealthyStatus != "" {
		run = append(run, "--healthy", v.HealthyStatus)
	}
	if slowed {
		rundir := filepath.Dir(console.SocketPath(v.Machine))
		mac += "ExecStartPre=" + quoteArgs(o.Bin, "internal", "cred-wait", "--state", note) + "\n"
		run = append(run, "--trouble", note, "--stopping", filepath.Join(rundir, "stopping"))
		stop = append(stop, "--mark", filepath.Join(rundir, "stopping"))
		// Every attach that fails says so in the note; the last says when
		// all of them are done.
		if len(attaches) > 0 {
			run = append(run, "--await", filepath.Join(rundir, "attached"))
			for i := range attaches {
				attaches[i] = append(attaches[i], "--trouble", note)
			}
			last := len(attaches) - 1
			attaches[last] = append(attaches[last], "--done", filepath.Join(rundir, "attached"))
		}
	}
	for _, argv := range attaches {
		attach += "ExecStartPost=" + quoteArgs(argv...) + "\n"
	}
	// systemd decrypts encrypted files, in memory, into the unit's credentials
	// directory.
	for _, name := range slices.Sorted(maps.Keys(v.Secrets)) {
		mac += "LoadCredentialEncrypted=" + name + ":" + v.Secrets[name] + "\n"
	}
	for _, name := range slices.Sorted(maps.Keys(v.Credentials)) {
		if resource.Encrypted(v.Credentials[name]) {
			mac += "LoadCredentialEncrypted=" + name + ":" + v.Credentials[name] + "\n"
		}
	}
	// CredentialEnv goes to each command, not the unit, so vmspawn does not
	// inherit it.
	credRun := []string{o.Bin, "internal", "cred-run"}
	for _, name := range slices.Sorted(maps.Keys(v.CredentialEnv)) {
		credRun = append(credRun, "--env", name+"="+v.CredentialEnv[name])
	}
	for _, name := range slices.Sorted(maps.Keys(v.CredentialCommands)) {
		argv := append(append([]string{}, credRun...), "--state", note, "--name", name,
			"--out", commandCredPath(v.Machine, name), "--")
		mac += "ExecStartPre=" + quoteArgs(append(argv, v.CredentialCommands[name]...)...) + "\n"
	}
	// cred-wait may hold a start for five minutes, so each command needs that
	// long.
	if slowed {
		restart += "\nRestartSec=5\nTimeoutStartSec=400"
	} else if strings.Contains(mac, "LoadCredentialEncrypted=") {
		// systemd reads these before anything of the unit's runs, so a file on
		// a mount that is late would use up the starts systemd allows at once.
		restart += "\nRestartSec=5"
	}

	// vmspawn copies credentials to /var/tmp for QEMU, and a killed vmspawn
	// leaves them there. ExecStop asks for a clean power-off before the kill.
	return fmt.Sprintf(`[Unit]
Description=vm %s/%s
%s
[Service]
%sType=exec
RuntimeDirectory=%s
RuntimeDirectoryMode=0700
TemporaryFileSystem=/var/tmp:mode=0700
%s%sExecStart=%s
%sExecStop=%s
KillMode=mixed
TimeoutStopSec=120
Restart=%s

[Install]
WantedBy=multi-user.target

%s`, r.Project, r.Name, deps, NoIOUring,
		strings.TrimPrefix(filepath.Dir(console.SocketPath(v.Machine)), "/run/"),
		mounts, mac,
		// %d is systemd's own name for the unit's credentials directory.
		strings.ReplaceAll(quoteArgs(append(append(run, "--"), vmSpawnArgs(v, dir, resource.DataVolume(r.Project, r.Name))...)...), credsDir, "%d"),
		attach,
		quoteArgs(stop...),
		restart,
		metadata(r))
}

func nicNetworks(nics []resource.NIC) []string {
	var out []string
	for _, n := range nics {
		if n.Network != "" {
			out = append(out, n.Network)
		}
	}
	return out
}

// QEMUExtra is what a VM's unit has vmspawn pass QEMU. Every card is one
// QEMU is asked for outright, with a tap of a name spawnah chose, at a PCI
// address of its own, so the guest names it the same whatever
// systemd-vmspawn puts where. Then its screen, served on the socket vnc,
// and its system information. arch is the host's, as Go names it.
func QEMUExtra(v *resource.VM, vnc, arch string) []string {
	var extra []string
	card := func(i int, tap, mac string) {
		id := fmt.Sprintf("nic%d", i)
		extra = append(extra, "-netdev", "tap,id="+id+",ifname="+tap+",script=no,downscript=no",
			"-device", "virtio-net-pci,netdev="+id+",mac="+mac+","+CardAddr(i))
	}
	first := 0
	if v.Bridge != "" || v.HostBridge != "" {
		card(0, TapName(v.Machine), v.MAC)
		first = 1
	}
	for i, n := range v.NICs {
		card(first+i, n.Tap, n.MAC)
	}
	if v.Display == "vnc" {
		extra = append(extra, displayArgs(vnc, arch)...)
	}
	if v.SMBIOS != nil {
		extra = append(extra, smbiosArgs(v.SMBIOS)...)
	}
	return extra
}

// PanicDevice is what QEMU is asked for so that it ends when the guest's
// kernel reports a panic to it, and the unit's Restart=always gives the VM a
// new root. It is for ephemeral VMs alone: vmspawn exits 0 then too, so
// Restart=on-failure would leave another VM off. And for x86 alone: Fedora's
// kernel has no driver for the PCI device, and aarch64 has no ISA for this
// one. vm-run adds it as it starts the VM, so no unit has it.
const PanicDevice = "-device pvpanic"

// QuoteArgs is a command line as a unit file's Exec lines take it.
func QuoteArgs(args ...string) string { return quoteArgs(args...) }

// TapName is the host's interface for a VM's first card.
func TapName(machine string) string {
	// An interface name holds 15 characters. A machine whose name does not
	// fit gets a sum instead, as further cards do; one that fits keeps the
	// name it always had, so its unit does not change.
	if len("vt-"+machine) <= 15 {
		return "vt-" + machine
	}
	sum := sha256.Sum256([]byte(machine))
	return "vt-" + hex.EncodeToString(sum[:])[:10]
}

// displaySlot is the PCI device number of a VM's graphics card, and the one
// below it of its keyboard and pointer: clear of systemd-vmspawn's own
// devices and below the cards.
const displaySlot = 0x0b

// VNCSocket is where QEMU serves the screen of a VM with display "vnc":
// beside its console, in a directory only root may open.
func VNCSocket(machine string) string {
	return filepath.Join(filepath.Dir(console.SocketPath(machine)), "vnc")
}

// displayArgs give QEMU a graphics card, which systemd-vmspawn gives none,
// and have it serve the screen as VNC. vmspawn's -display none stays: it
// opens no window, and VNC is not one. A keyboard and an absolute pointer go
// with it: aarch64 has no PS/2 to fall back on, and a pointer that moves by
// steps drifts from the viewer's.
func displayArgs(socket, arch string) []string {
	// x86 firmware and boot loaders draw on a VGA; aarch64 has none.
	card := "virtio-vga"
	if arch == "arm64" {
		card = "virtio-gpu-pci"
	}
	in := displaySlot - 1
	return []string{
		"-device", fmt.Sprintf("%s,addr=0x%x", card, displaySlot),
		"-device", fmt.Sprintf("virtio-keyboard-pci,addr=0x%x.0,multifunction=on", in),
		"-device", fmt.Sprintf("virtio-tablet-pci,addr=0x%x.1", in),
		"-vnc", "unix:" + socket,
	}
}

// smbiosArgs give QEMU the machine's system information. vmspawn splits what
// it is given as a shell does, so the value is quoted for its spaces; config
// refuses a quote in one.
func smbiosArgs(s *config.SMBIOS) []string {
	arg := "type=1"
	for _, f := range s.Fields() {
		arg += "," + f[0] + "=" + strings.ReplaceAll(f[1], "%", "%%")
	}
	return []string{"-smbios", "'" + arg + "'"}
}

// cardSlot is the first PCI device number of the cards: above where
// systemd-vmspawn's own devices go, and below its root ports at 0x10.
const cardSlot = 0x0c

// CardAddr is the PCI address of the i-th card, eight to a device number.
// Each device number is multifunction from its first card, so the guest
// names a card enp0s12f0 however many come after it.
func CardAddr(i int) string {
	slot, fn := cardSlot+i/8, i%8
	addr := fmt.Sprintf("addr=0x%x.%d", slot, fn)
	if fn == 0 {
		addr += ",multifunction=on"
	}
	return addr
}

const (
	CredSSHKeys  = "ssh.authorized_keys.root"
	CredHostname = "system.hostname"
	// CredConsole is a drop-in for the guest's getty on the console device
	// vmspawn provides (virtio, hence hvc0).
	CredConsole = "systemd.unit-dropin.serial-getty@hvc0.service" //nolint:gosec // a credential's name, not a secret
	// CredSysctl is read by the guest's systemd-sysctl at boot.
	CredSysctl = "sysctl.extra" //nolint:gosec // a credential's name, not a secret
	// CredTmpfiles is read by the guest's systemd-tmpfiles at boot: it
	// writes inject.files.
	CredTmpfiles = "tmpfiles.extra" //nolint:gosec // a credential's name, not a secret
)

// MaxTmpfiles leaves room in the SMBIOS space all credentials share: past it
// the guest gets none. Measured: about 40 KB passed and 48 KB did not.
const MaxTmpfiles = 36 << 10

// TmpfilesLines renders files as systemd-tmpfiles f+ lines with the host file's
// mode and base64 content.
func TmpfilesLines(files map[string]string) (string, error) {
	var b strings.Builder
	for _, guest := range slices.Sorted(maps.Keys(files)) {
		from := files[guest]
		f, err := os.Open(from) //nolint:gosec // the spec names the file
		if err != nil {
			return "", fmt.Errorf("inject.files: %s: %w", guest, err)
		}
		info, err := f.Stat()
		var data []byte
		if err == nil && !info.Mode().IsRegular() {
			err = fmt.Errorf("%s is not a file", from)
		}
		if err == nil {
			// No more than could fit: a file that grows without end is not
			// read to its end.
			data, err = io.ReadAll(io.LimitReader(f, MaxTmpfiles+1))
		}
		_ = f.Close()
		if err != nil {
			return "", fmt.Errorf("inject.files: %s: %w", guest, err)
		}
		mode := uint32(info.Mode().Perm())
		for bit, set := range map[os.FileMode]uint32{os.ModeSetuid: 0o4000, os.ModeSetgid: 0o2000, os.ModeSticky: 0o1000} {
			if info.Mode()&bit != 0 {
				mode |= set
			}
		}
		if len(data) == 0 {
			fmt.Fprintf(&b, "f+ %s %04o root root -\n", guest, mode)
		} else {
			fmt.Fprintf(&b, "f+~ %s %04o root root - %s\n", guest, mode, base64.StdEncoding.EncodeToString(data))
		}
		if b.Len() > MaxTmpfiles {
			return "", hint.New(fmt.Sprintf("inject.files: more than the %d bytes the guest's credentials have room for, from %s on", MaxTmpfiles, guest),
				"inject.files are for a few small files, about 26 KiB in all: put what is larger in the image, or have the guest fetch it")
		}
	}
	return b.String(), nil
}

// PanicSysctl makes the guest's kernel reboot ten seconds after it panics
// instead of halting for ever.
const PanicSysctl = "kernel.panic = 10\n"

// ConsoleDropIn logs root in on the VM's console without a password. Not the
// agetty.autologin credential: Fedora's SELinux stops agetty reading it.
const ConsoleDropIn = `[Service]
ExecStart=
ExecStart=-/usr/sbin/agetty --autologin root --noreset --noclear --keep-baud 115200,57600,38400,9600 - ${TERM}
`

// OwnVars is the name, in a VM's directory, of the firmware variables that
// began as a copy of the operator's file with the given sum.
func OwnVars(sum string) string { return "efi-vars-own-" + sum }

// ConsoleCred is the credential that carries the VM's console drop-in, on a
// host of the architecture arch. With console "serial" the VM's console is
// its first serial port.
func ConsoleCred(v *resource.VM, arch string) string {
	if v.Console == "serial" {
		return serialConsole(arch)
	}
	return CredConsole
}

func serialConsole(arch string) string {
	tty := "ttyS0"
	if arch == "arm64" {
		tty = "ttyAMA0"
	}
	return "systemd.unit-dropin.serial-getty@" + tty + ".service"
}

// CredSerialConsole is this host's CredConsole for a VM with console "serial".
var CredSerialConsole = serialConsole(runtime.GOARCH)

// Cred is a credential spawnah makes itself.
type Cred struct{ Name, Content string }

// OwnCreds are the credentials spawnah makes for the VM, on a host of the
// architecture arch, in the order its unit loads them. That order is part of
// the unit: a new one goes at the end. What inject.files makes is not here, as
// it is written at each start.
func OwnCreds(v *resource.VM, arch string) []Cred {
	var out []Cred
	if v.ConsoleAutologin {
		out = append(out, Cred{ConsoleCred(v, arch), ConsoleDropIn})
	}
	if v.RebootOnPanic {
		out = append(out, Cred{CredSysctl, PanicSysctl})
	}
	if len(v.RootSSHKeys) > 0 {
		out = append(out, Cred{CredSSHKeys, strings.Join(v.RootSSHKeys, "\n") + "\n"})
	}
	if v.Hostname != "" {
		// No trailing newline: systemd rejects the hostname with one.
		out = append(out, Cred{CredHostname, v.Hostname})
	}
	return out
}

// UKIRoot is the empty directory a VM that boots a UKI is given as its root
// file system: vmspawn takes no VM without one, and a UKI whose root is in
// its own initrd never looks at it.
func UKIRoot(dir string) string { return filepath.Join(dir, "root") }

func vmSpawnArgs(v *resource.VM, dir, volume string) []string {
	args := []string{"/usr/bin/systemd-vmspawn", "--machine=" + v.Machine}
	if v.UKI != "" {
		args = append(args, "--linux="+v.UKI, "--directory="+UKIRoot(dir))
	} else {
		args = append(args, "--image="+filepath.Join(dir, "disk.raw"))
	}
	args = append(args,
		fmt.Sprintf("--cpus=%d", v.CPUs),
		fmt.Sprintf("--ram=%d", v.Memory),
		"--console=interactive",
		"--keep-unit",
	)
	if v.Console == "serial" {
		args = append(args, "--console-transport=serial")
	}
	if v.Ephemeral {
		args = append(args, "--ephemeral")
	}
	// Writable said outright: otherwise vmspawn silently attaches a volume it
	// cannot write read-only. And open: otherwise systemd makes a directory in
	// place of a disk that is not there.
	if v.Data > 0 && volume != "" {
		args = append(args, "--bind-volume=fs:"+volume+"::read-only=no,create=open")
	}
	if v.TPM {
		args = append(args, "--tpm=yes", "--tpm-state="+filepath.Join(dir, "tpm"))
	} else {
		args = append(args, "--tpm=no")
	}
	// --secure-boot=yes alone only picks firmware that is capable of Secure
	// Boot; without enrolled keys it boots in setup mode, enforcing nothing.
	// Variables are kept per mode and per key file's sum, so old keys do not
	// stay in force.
	switch {
	case v.Firmware == "bios":
		args = append(args, "--firmware=bios")
	case v.SecureBoot && v.SecureBootVars != "":
		args = append(args, "--secure-boot=yes", "--efi-nvram-template="+v.SecureBootVars,
			"--efi-nvram-state="+filepath.Join(dir, OwnVars(v.SecureBootVarsSum)))
	case v.SecureBoot:
		args = append(args, "--secure-boot=yes", "--firmware-features=enrolled-keys",
			"--efi-nvram-state="+filepath.Join(dir, "efi-vars-secure-boot"))
	default:
		args = append(args, "--secure-boot=no", "--efi-nvram-state="+filepath.Join(dir, "efi-vars"))
	}
	creds := filepath.Join(dir, "creds")
	for _, c := range OwnCreds(v, runtime.GOARCH) {
		args = append(args, "--load-credential="+c.Name+":"+filepath.Join(creds, c.Name))
	}
	if len(v.Files) > 0 {
		args = append(args, "--load-credential="+CredTmpfiles+":"+filepath.Join(creds, CredTmpfiles))
	}
	// The script is not here: vm-run writes it there before each start, from
	// the files as they are then.
	for _, name := range slices.Sorted(maps.Keys(v.Credentials)) {
		from := v.Credentials[name]
		if resource.Encrypted(from) {
			from = credsDir + "/" + name
		}
		args = append(args, "--load-credential="+name+":"+from)
	}
	for _, name := range slices.Sorted(maps.Keys(v.CredentialCommands)) {
		args = append(args, "--load-credential="+name+":"+commandCredPath(v.Machine, name))
	}
	return args
}

// credsDir stands in a command line for the unit's credentials directory,
// which only systemd knows; it is not a character a path can hold.
const credsDir = "\x00creds\x00"

func commandCredPath(machine, name string) string {
	return filepath.Join(filepath.Dir(console.SocketPath(machine)), "cred-"+name)
}

// mountsFor has a unit start the mounts that hold the host's paths, and wait
// for them. Wanted, not required: a mount that fails, or that its automount
// lets go when idle, would take the guest down for good. check, which runs
// before each start, is what keeps it from starting without them.
func mountsFor(o Options, unitName string, paths ...string) (deps, check string) {
	var all []string
	for _, p := range paths {
		if filepath.IsAbs(p) {
			all = append(all, p, realPath(p))
		}
	}
	if len(all) == 0 {
		return "", ""
	}
	sort.Strings(all)
	for _, p := range slices.Compact(all) {
		deps += "WantsMountsFor=\"" + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(p) + "\"\n"
	}
	return deps, "ExecStartPre=" + quoteArgs(o.Bin, "internal", "mounts-ready", "--unit", unitName) + "\n"
}

// realPath follows the links in as much of the path as is there: systemd takes
// a path as it is written, and /srv and /mnt are links into /var on an
// image-based host.
func realPath(p string) string {
	for dir, rest := p, ""; ; dir, rest = filepath.Dir(dir), filepath.Join(filepath.Base(dir), rest) {
		if at, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(at, rest)
		}
		if dir == filepath.Dir(dir) {
			return p
		}
	}
}

func quoteArgs(args ...string) string {
	out := make([]string, len(args))
	for i, a := range args {
		a = strings.ReplaceAll(a, "%", "%%")
		a = strings.ReplaceAll(a, "$", "$$")
		if a == "" || strings.ContainsAny(a, " \t\"'\\;") {
			a = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(a) + `"`
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}
