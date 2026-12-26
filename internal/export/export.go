// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package export renders a spec's resources as plain systemd configuration:
// systemd-networkd files for its networks, nspawn's own settings files for
// its containers and a service running systemd-vmspawn for each VM, so that
// they can be run without spawnah.
package export

import (
	"fmt"
	"net/netip"
	"path/filepath"
	"sort"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// Where each kind of file goes on a host.
const (
	NetworkDir = "/etc/systemd/network"
	NspawnDir  = "/etc/systemd/nspawn"
	UnitDir    = "/etc/systemd/system"
	// MachinesDir is where nspawn looks for a container's root.
	MachinesDir = "/var/lib/machines"
	// PresetDir is where systemd looks for what to enable at a first boot.
	PresetDir = "/etc/systemd/system-preset"
	// VMDir holds each VM's disk and state, a directory per machine.
	VMDir = "/var/lib/vmspawn"
)

// File is one file to put on a host, at Path: a symbolic link to Link if that
// is set.
type File struct {
	Path    string
	Content string
	Link    string
}

const nspawnTemplate = "/usr/lib/systemd/system/systemd-nspawn@.service"

// enableLink has systemd start a unit at boot, as systemctl enable does.
// Containers too are put under multi-user.target: the target nspawn's
// template names, machines.target, would have to be enabled itself.
func enableLink(name, target string) File {
	return File{Path: filepath.Join(UnitDir, "multi-user.target.wants", name), Link: target}
}

// VMUnit is the service an exported VM runs under.
func VMUnit(machine string) string { return "vmspawn-" + machine + ".service" }

// ContainerUnit is the service nspawn runs a container under, from its
// .nspawn file.
func ContainerUnit(machine string) string { return "systemd-nspawn@" + machine + ".service" }

// Options are what the files hold that the spec's resources do not say.
type Options struct {
	// AuthFile is the spec's registry login file, if it names one.
	AuthFile string
	// Arch is the host's architecture, as Go names it.
	Arch string
	// Notes are what config.LoadPortable found, to be warned of.
	Notes map[string][]config.Note
	// Contained is whether export runs in a container, whose own paths mean
	// nothing on the host.
	Contained bool
}

// Render returns the files for the resources pick picks out, and the
// networks they are on, with a warning for each setting that does not carry
// over. all is every resource of the spec: addresses are reserved on a
// network for every guest of the spec, picked or not. The error is for a
// value a file cannot hold.
func Render(all []resource.Resource, pick func(resource.Resource) bool, o Options) ([]File, []string, error) {
	x := exporter{opts: o, nets: map[string]*resource.Network{}, kinds: map[string]resource.Resource{}}
	used := map[string]bool{}
	for _, r := range all {
		switch r.Kind {
		case resource.KindNetwork:
			x.nets[r.Name] = r.Network
		default:
			x.kinds[r.Name] = r
			if pick(r) {
				for _, n := range guestNetworks(r) {
					used[n] = true
				}
			}
		}
	}
	for _, r := range all {
		switch {
		case r.Kind == resource.KindNetwork && (used[r.Name] || pick(r)):
			x.network(r, all)
		case r.Kind == resource.KindVM && pick(r):
			x.vm(r)
		case r.Kind == resource.KindContainer && pick(r):
			x.container(r)
		}
	}
	if x.authUsed {
		x.notes("auth_file", "auth_file: ")
	}
	x.refuse()
	if x.err != nil {
		return nil, x.warnings, x.err
	}
	return x.files, x.warnings, nil
}

type exporter struct {
	opts     Options
	nets     map[string]*resource.Network
	kinds    map[string]resource.Resource
	files    []File
	warnings []string
	err      error
	// needs are the files the host must have for the guest at hand.
	needs []string
	// relative and home are the paths that lead nowhere on the host, with
	// who has them.
	relative, home []string
	authUsed       bool
}

// enable adds the link, and a preset without which a first boot may remove
// it: some distributions then disable every unit that no preset names.
func (x *exporter) enable(r resource.Resource, link File, preset string) {
	x.files = append(x.files, link)
	x.add(presetFile(r.Kind, resource.MachineName(r.Project, r.Name)), header(r)+preset+"\n")
}

func presetFile(kind resource.Kind, machine string) string {
	name := "50-vmspawn-"
	if kind == resource.KindContainer {
		name = "50-nspawn-"
	}
	return filepath.Join(PresetDir, name+machine+".preset")
}

func (x *exporter) add(path, content string) {
	x.files = append(x.files, File{Path: path, Content: content})
}

func (x *exporter) warn(r resource.Resource, setting, format string, args ...any) {
	x.warnings = append(x.warnings, fmt.Sprintf("%s: %s: %s", r.ID(), setting, fmt.Sprintf(format, args...)))
}

// portsLeft says what of a guest's ports is left to do.
func (x *exporter) portsLeft(r resource.Resource) {
	if ports, _, ip := r.Published(); len(ports) > 0 {
		x.warn(r, "ports", "not carried over: networkd has no firewall; publish %s with DNAT rules of your own, to %s", strings.Join(ports, ", "), ip)
	}
}

func header(r resource.Resource) string {
	kind := map[resource.Kind]string{resource.KindNetwork: "network", resource.KindVM: "vm", resource.KindContainer: "container"}[r.Kind]
	return fmt.Sprintf("# Exported from %s %s of project %s.\n", kind, r.Name, r.Project)
}

func guestNetworks(r resource.Resource) []string {
	var out []string
	if v := r.VM; v != nil {
		if v.Network != "" {
			out = append(out, v.Network)
		}
		for _, n := range v.NICs {
			if n.Network != "" {
				out = append(out, n.Network)
			}
		}
	}
	if ct := r.Container; ct != nil {
		for _, n := range ct.NICs {
			out = append(out, n.Network)
		}
	}
	return out
}

// lease is an address reserved for a card on a network.
type lease struct{ mac, ip string }

func leases(all []resource.Resource, network string) []lease {
	var out []lease
	for _, r := range all {
		if v := r.VM; v != nil {
			if v.Network == network && v.IP != "" {
				out = append(out, lease{v.MAC, v.IP})
			}
			for _, n := range v.NICs {
				if n.Network == network && n.IP != "" {
					out = append(out, lease{n.MAC, n.IP})
				}
			}
		}
		if ct := r.Container; ct != nil && len(ct.NICs) > 0 && ct.NICs[0].Network == network && ct.IP != "" {
			out = append(out, lease{ct.NICs[0].MAC, ct.IP})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ip < out[j].ip })
	return out
}

func (x *exporter) network(r resource.Resource, all []resource.Resource) {
	n := r.Network
	x.add(filepath.Join(NetworkDir, "10-"+n.Bridge+".netdev"), header(r)+fmt.Sprintf(`[NetDev]
Name=%s
Kind=bridge
`, n.Bridge))

	var b strings.Builder
	b.WriteString(header(r))
	fmt.Fprintf(&b, "[Match]\nName=%s\n\n[Link]\nRequiredForOnline=no\n\n[Network]\n", n.Bridge)
	if n.Mode != config.ModeSwitch {
		fmt.Fprintf(&b, "Address=%s\n", netip.PrefixFrom(n.Gateway, n.Subnet.Bits()))
	}
	// spawnah's networks are IPv4 only.
	b.WriteString("ConfigureWithoutCarrier=yes\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n")
	if n.Mode == config.ModeSwitch {
		x.add(filepath.Join(NetworkDir, "10-"+n.Bridge+".network"), b.String())
		return
	}
	b.WriteString("DHCPServer=yes\n")
	switch n.Mode {
	case config.ModeNAT:
		b.WriteString("IPMasquerade=ipv4\n")
	case config.ModeRouted:
		b.WriteString("IPv4Forwarding=yes\n")
	case config.ModeIsolated:
		// Else another network's forwarding would reach this one too.
		b.WriteString("IPv4Forwarding=no\n")
	}
	// A router and DNS servers only where there is a way out, and the
	// network gives the default route.
	out := n.Mode != config.ModeIsolated && !n.NoDefaultRoute
	fmt.Fprintf(&b, "\n[DHCPServer]\nEmitRouter=%s\nEmitDNS=%s\n", yesNo(out), yesNo(out))
	reserved := leases(all, r.Name)
	if len(reserved) > 0 {
		// networkd gives a reserved address to the first client ID that
		// takes it: a short lease lets a guest whose ID changed have it
		// sooner.
		fmt.Fprintf(&b, "DefaultLeaseTimeSec=%d\nMaxLeaseTimeSec=%d\n", leaseTime, leaseTime)
	}
	for _, l := range reserved {
		fmt.Fprintf(&b, "\n[DHCPServerStaticLease]\nMACAddress=%s\nAddress=%s\n", l.mac, l.ip)
	}
	x.add(filepath.Join(NetworkDir, "10-"+n.Bridge+".network"), b.String())

	x.warn(r, "mode", "guests are not held to their own MAC and addresses: spawnah's guard has no networkd equivalent")
	if n.Mode == config.ModeIsolated {
		x.warn(r, "mode", "guests can still reach the host: networkd keeps them in only by not forwarding, and has no firewall")
	}
	if n.Mode == config.ModeNAT {
		x.warn(r, "mode", "new connections to the guests from the host's other links and networks are let in: spawnah's firewall drops them, and networkd has none")
	}
	if len(reserved) > 0 {
		x.warn(r, "ip", "networkd gives a reserved address to the first client ID that takes it: a guest whose ID changes (a new machine-id, an ephemeral VM, a reinstall) waits for that lease to end, up to %d minutes, or for its file in /var/lib/systemd/network/dhcp-server-lease/ to be deleted", leaseTime/60)
	}
	if n.IsolateGuests && n.Mode != config.ModeIsolated {
		x.warn(r, "isolate_guests", "ports are isolated on the bridge, but guests can still reach each other by way of the host")
	}
	if len(n.Block) > 0 {
		x.warn(r, "block", "not held: networkd has no firewall. Drop new connections from %s to %s with rules of your own, but for port 53 of the DNS servers", n.Bridge, strings.Join(n.Block, ", "))
	}
}

// leaseTime is the lease, in seconds, on a network with reserved addresses.
const leaseTime = 600

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// portNetwork is the .network file that has networkd put a VM's tap, or a
// container's veth, on its bridge. Named to come before systemd's own files
// for vt-* and vb-* links.
func (x *exporter) portNetwork(r resource.Resource, name, kind, bridge string, isolated bool) {
	var b strings.Builder
	b.WriteString(header(r))
	fmt.Fprintf(&b, "[Match]\nName=%s\nKind=%s\n\n[Link]\nRequiredForOnline=no\n\n[Network]\n", name, kind)
	if bridge != "" {
		fmt.Fprintf(&b, "Bridge=%s\n", bridge)
	} else {
		// nspawn puts it on the bridge.
		b.WriteString("KeepMaster=yes\n")
	}
	b.WriteString("LinkLocalAddressing=no\nIPv6AcceptRA=no\n")
	if isolated {
		b.WriteString("\n[Bridge]\nIsolated=yes\n")
	}
	x.add(filepath.Join(NetworkDir, "10-"+name+".network"), b.String())
}

func (x *exporter) isolated(network string) bool {
	n := x.nets[network]
	return n != nil && n.IsolateGuests
}

// deps are the After= of a guest's units on those it depends on.
func (x *exporter) deps(names []string) string {
	var b strings.Builder
	for _, name := range names {
		d, ok := x.kinds[name]
		if !ok {
			continue
		}
		u := VMUnit(resource.MachineName(d.Project, d.Name))
		if d.Kind == resource.KindContainer {
			u = ContainerUnit(resource.MachineName(d.Project, d.Name))
		}
		// Order only, as spawnah's: a guest that does not start by
		// itself is not started for another.
		fmt.Fprintf(&b, "After=%s\n", u)
	}
	return b.String()
}

// Placeholders for what systemd fills in, which QuoteArgs would escape.
const (
	credsDir = "\x00d\x00"
	instance = "\x00i\x00"
	unitName = "\x00n\x00"
	mainPID  = "\x00m\x00"
)

func execLine(args ...string) string {
	return strings.NewReplacer(credsDir, "%d", instance, "%i", unitName, "%n", mainPID, "${MAINPID}").Replace(unit.QuoteArgs(args...))
}

// credential is a --set-credential value: vmspawn reads C escapes in it.
func credential(s string) string {
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(s)
}

func (x *exporter) vm(r resource.Resource) {
	v := r.VM
	dir := filepath.Join(VMDir, v.Machine)
	name := VMUnit(v.Machine)

	args := []string{"/usr/bin/systemd-vmspawn", "--machine=" + v.Machine}
	if v.UKI != "" {
		args = append(args, "--linux="+v.UKI, "--directory="+unit.UKIRoot(dir))
	} else {
		args = append(args, "--image="+filepath.Join(dir, "disk.raw"))
	}
	console := "headless"
	if v.LogConsole {
		console = "read-only"
	}
	args = append(args, fmt.Sprintf("--cpus=%d", v.CPUs), fmt.Sprintf("--ram=%d", v.Memory), "--console="+console, "--keep-unit")
	if v.Console == "serial" {
		args = append(args, "--console-transport=serial")
	}
	if v.Ephemeral {
		args = append(args, "--ephemeral")
	}
	if v.Data > 0 {
		args = append(args, "--bind-volume=fs:"+resource.DataVolume(r.Project, r.Name)+"::read-only=no,create=open")
	}
	if v.TPM {
		args = append(args, "--tpm=yes", "--tpm-state="+filepath.Join(dir, "tpm"))
	} else {
		args = append(args, "--tpm=no")
	}
	switch {
	case v.Firmware == "bios":
		args = append(args, "--firmware=bios")
	case v.SecureBoot && v.SecureBootVars != "":
		args = append(args, "--secure-boot=yes", "--efi-nvram-template="+v.SecureBootVars,
			"--efi-nvram-state="+filepath.Join(dir, "efi-vars-own"))
	case v.SecureBoot:
		args = append(args, "--secure-boot=yes", "--firmware-features=enrolled-keys",
			"--efi-nvram-state="+filepath.Join(dir, "efi-vars-secure-boot"))
	default:
		args = append(args, "--secure-boot=no", "--efi-nvram-state="+filepath.Join(dir, "efi-vars"))
	}
	// What spawnah writes to files before each start is given as it is.
	if v.ConsoleAutologin {
		args = append(args, "--set-credential="+unit.ConsoleCred(v, x.opts.Arch)+":"+credential(unit.ConsoleDropIn))
	}
	if v.RebootOnPanic {
		args = append(args, "--set-credential="+unit.CredSysctl+":"+credential(unit.PanicSysctl))
	}
	if len(v.RootSSHKeys) > 0 {
		args = append(args, "--set-credential="+unit.CredSSHKeys+":"+credential(strings.Join(v.RootSSHKeys, "\n")+"\n"))
	}
	if v.Hostname != "" {
		args = append(args, "--set-credential="+unit.CredHostname+":"+credential(v.Hostname))
	}
	var service strings.Builder
	for _, cred := range sortedNames(v.Credentials) {
		from := v.Credentials[cred]
		if resource.Encrypted(from) {
			fmt.Fprintf(&service, "LoadCredentialEncrypted=%s:%s\n", cred, strings.ReplaceAll(from, "%", "%%"))
			from = credsDir + "/" + cred
		}
		args = append(args, "--load-credential="+cred+":"+from)
	}

	var deps strings.Builder
	cards := false
	card := func(tap, network, hostBridge string) {
		cards = true
		bridge := hostBridge
		if network != "" {
			bridge = x.nets[network].Bridge
		} else {
			x.warn(r, "bridge", "networkd puts the tap on %s only if %s is a bridge networkd makes, from a .netdev of its own", hostBridge, hostBridge)
		}
		x.portNetwork(r, tap, "tun", bridge, network != "" && x.isolated(network))
	}
	if v.Network != "" || v.HostBridge != "" {
		card(unit.TapName(v.Machine), v.Network, v.HostBridge)
	}
	for _, n := range v.NICs {
		card(n.Tap, n.Network, n.HostBridge)
	}
	if cards {
		// networkd puts the taps QEMU makes on their bridges.
		deps.WriteString("Wants=systemd-networkd.service\nAfter=systemd-networkd.service\n")
	}
	deps.WriteString(x.deps(v.DependsOn))
	for _, prepare := range x.prepareVM(r, dir) {
		fmt.Fprintf(&deps, "Requires=%s\nAfter=%s\n", prepare, prepare)
	}
	reads := []string{dir, v.UKI, v.SecureBootVars}
	if v.Data > 0 {
		reads = append(reads, resource.DataPath(r.Project, r.Name))
	}
	for _, cred := range sortedNames(v.Credentials) {
		reads = append(reads, v.Credentials[cred])
	}
	wants, mounted := x.mountsFor(r, reads...)
	deps.WriteString(wants)
	x.onHost(append([]string{v.UKI, v.SecureBootVars, v.DiskFrom}, reads[len(reads)-len(v.Credentials):]...)...)
	x.warnHost(r)

	if v.Display == "vnc" {
		fmt.Fprintf(&service, "RuntimeDirectory=%s\nRuntimeDirectoryMode=0700\n", strings.TrimSuffix(name, ".service"))
	}
	vnc := filepath.Join("/run", strings.TrimSuffix(name, ".service"), "vnc")
	extra := unit.QEMUExtra(v, vnc, x.opts.Arch)
	if v.Ephemeral && x.opts.Arch == "amd64" {
		extra = append(extra, unit.PanicDevice)
	}
	if len(extra) > 0 {
		fmt.Fprintf(&service, "Environment=\"SYSTEMD_VMSPAWN_QEMU_EXTRA=%s\"\n", strings.Join(extra, " "))
	}
	service.WriteString(unit.NoIOUring)
	// vmspawn copies credentials to /var/tmp for QEMU, and a killed vmspawn
	// leaves them there.
	fmt.Fprintf(&service, "TemporaryFileSystem=/var/tmp:mode=0700\n%sExecStart=%s\nKillMode=mixed\nTimeoutStopSec=120\n", mounted, execLine(args...))
	restart := map[string]string{"": "on-failure", "always": "always", "never": "no"}[v.Restart]
	if v.Ephemeral {
		restart = "always"
	}
	fmt.Fprintf(&service, "Restart=%s\n", restart)
	if strings.Contains(service.String(), "LoadCredentialEncrypted=") {
		// systemd reads these before any command, so a file on a late mount
		// would use up the starts it allows at once.
		service.WriteString("RestartSec=5\n")
	}
	if v.Ephemeral && v.MaxUptime > 0 {
		fmt.Fprintf(&service, "RuntimeMaxSec=%d\n", v.MaxUptime)
	}
	if v.LogConsole {
		service.WriteString("LogRateLimitIntervalSec=0\n")
	}

	var b strings.Builder
	b.WriteString(header(r))
	fmt.Fprintf(&b, "[Unit]\nDescription=VM %s\n%s\n[Service]\nType=exec\n%s", v.Machine, deps.String(), service.String())
	if !v.Manual {
		b.WriteString("\n[Install]\nWantedBy=multi-user.target\n")
	}
	x.add(filepath.Join(UnitDir, name), b.String())
	if !v.Manual {
		x.enable(r, enableLink(name, filepath.Join(UnitDir, name)), "enable "+name)
	}

	x.portsLeft(r)
	if len(v.CredentialCommands) > 0 {
		x.warn(r, "inject.credential_commands", "not carried over: spawnah runs them before each start; load what they make with --load-credential")
	}
	if len(v.Files) > 0 {
		x.warn(r, "inject.files", "not carried over: spawnah writes them into the guest through a tmpfiles.extra credential it makes before each start")
	}
	if v.HealthyStatus != "" {
		x.warn(r, "healthy_status", "not carried over: only spawnah watches for it")
	}
	if v.Ephemeral && v.Image != "" {
		x.warn(r, "ephemeral", "a moved image is not changed over to between runs: that is spawnah refresh's")
	}
	if v.Image != "" && !v.Ephemeral && !v.GuestUpgrades {
		x.warn(r, "upgrade", "a moved image does not rebuild the disk: that is spawnah up's. The guest can still upgrade itself")
	}
}

// nspawnName is what nspawn calls an interface it makes: prefix and the
// name, when that fits an interface's 15 characters.
func nspawnName(prefix, name string) (string, bool) {
	return prefix + name, len(prefix+name) <= 15
}

func (x *exporter) container(r resource.Resource) {
	ct := r.Container
	root := filepath.Join(MachinesDir, ct.Machine)

	if len(ct.EnvFiles) > 0 {
		// A .nspawn file gives a variable by value only, and its environment
		// is in place of the command line's.
		x.fail(hint.New(r.ID()+": env_files: spawnah reads them into the environment at each start, and a .nspawn file could only hold the values themselves",
			"give the container credentials, which are exported, or name the other guests to export"))
	}

	if ct.HostLink.DHCP() {
		x.fail(hint.New(r.ID()+": address: nothing asks a DHCP server for it without spawnah, as nspawn runs the program with no init of its own",
			"give the container a fixed address, or name the other guests to export"))
	}

	var exec strings.Builder
	exec.WriteString("[Exec]\nBoot=no\n# nspawn's small init is PID 1 and the program PID 2, so a stop reaches it.\nProcessTwo=yes\nKillSignal=SIGRTMIN+3\nPrivateUsers=pick\n")
	switch {
	case !ct.OwnNetwork():
		exec.WriteString("ResolvConf=copy-host\n")
	case ct.Isolated:
		exec.WriteString("ResolvConf=off\n")
	default:
		exec.WriteString("ResolvConf=copy-uplink\n")
	}
	if len(ct.Capabilities) > 0 {
		fmt.Fprintf(&exec, "Capability=%s\n", strings.Join(ct.Capabilities, " "))
	}

	var files strings.Builder
	files.WriteString("\n[Files]\nVolatile=overlay\nPrivateUsersOwnership=map\n")
	for _, bind := range ct.Binds {
		if pair, ok := strings.CutSuffix(bind, ":ro"); ok {
			fmt.Fprintf(&files, "BindReadOnly=%s\n", pair)
		} else {
			fmt.Fprintf(&files, "Bind=%s:idmap\n", bind)
		}
	}

	x.portsLeft(r)
	var ifaces []iface
	var devices []string
	var net strings.Builder
	net.WriteString("\n[Network]\n")
	if !ct.OwnNetwork() {
		net.WriteString("Private=no\nVirtualEthernet=no\n")
	}
	bridged := false
	for i, nic := range ct.NICs {
		if i > 0 {
			x.warn(r, "networks", "only its first network, %s, is carried over: a .nspawn file has one Bridge=; not %s", ct.NICs[0].Network, nic.Network)
			continue
		}
		bridged = true
		fmt.Fprintf(&net, "Bridge=%s\n", nic.Bridge)
		devices = append(devices, nic.Bridge)
		in := iface{name: "host0", mac: nic.MAC}
		n := x.nets[nic.Network]
		switch {
		case nic.Switch:
		case ct.IP == "":
			x.warn(r, "ip", "nothing gives it an address on %s without spawnah: give it an ip", nic.Network)
		default:
			ip, _ := netip.ParseAddr(ct.IP)
			in.addr = netip.PrefixFrom(ip, n.Subnet.Bits())
			if n.Mode != config.ModeIsolated && !n.NoDefaultRoute {
				in.gw = n.Gateway
			}
		}
		ifaces = append(ifaces, in)
		if n.IsolateGuests {
			if veth, ok := nspawnName("vb-", ct.Machine); ok {
				x.portNetwork(r, veth, "veth", "", true)
			} else {
				x.warn(r, "networks", "%s's isolate_guests does not hold it: its veth's name is too long to match", nic.Network)
			}
		}
	}
	if hl := ct.HostLink; hl != nil {
		var in iface
		in.addr, _ = netip.ParsePrefix(hl.Address)
		if hl.Gateway != "" {
			in.gw, _ = netip.ParseAddr(hl.Gateway)
		}
		ok := true
		switch hl.Kind {
		case "bridge":
			if bridged {
				x.warn(r, "bridge", "not carried over: a .nspawn file has one Bridge=, and its first network has it")
				ok = false
				break
			}
			bridged = true
			fmt.Fprintf(&net, "Bridge=%s\n", hl.Parent)
			in.name, in.mac = "host0", hl.MAC
		case "macvlan":
			fmt.Fprintf(&net, "MACVLAN=%s\n", hl.Parent)
			in.name, ok = nspawnName("mv-", hl.Parent)
			in.mac = hl.MAC
		case "ipvlan":
			fmt.Fprintf(&net, "IPVLAN=%s\n", hl.Parent)
			in.name, ok = nspawnName("iv-", hl.Parent)
		default:
			fmt.Fprintf(&net, "Interface=%s\n", hl.Parent)
			in.name = hl.Parent
		}
		if ok {
			devices = append(devices, hl.Parent)
			ifaces = append(ifaces, in)
		} else if hl.Kind != "bridge" {
			devices = append(devices, hl.Parent)
			x.warn(r, hl.Kind, "its address is not set: nspawn's name for the interface on %s cannot be told", hl.Parent)
		}
	}
	if ct.OwnNetwork() && !bridged {
		net.WriteString("VirtualEthernet=no\n")
	}

	var nspawn strings.Builder
	nspawn.WriteString(header(r))
	nspawn.WriteString(exec.String() + files.String() + net.String())
	// Not the .nspawn file itself: the one the start makes, with the program,
	// would not be read beside it.
	x.add(SettingsIn(ct.Machine), nspawn.String())

	// The rest is the service's: a drop-in for systemd-nspawn@.service.
	var unitDeps, service strings.Builder
	for _, d := range devices {
		dev := deviceUnit(d)
		fmt.Fprintf(&unitDeps, "Requires=%s\nAfter=%s\n", dev, dev)
	}
	if len(ct.NICs) > 0 {
		unitDeps.WriteString("Wants=systemd-networkd.service\nAfter=systemd-networkd.service\n")
	}
	unitDeps.WriteString(x.deps(ct.DependsOn))
	prepare := x.prepareContainer(r, root)
	fmt.Fprintf(&unitDeps, "Requires=%s\nAfter=%s\n", prepare, prepare)
	reads := []string{root}
	for _, bind := range ct.Binds {
		from, _, _ := strings.Cut(bind, ":")
		reads = append(reads, from)
	}
	for _, cred := range sortedNames(ct.Credentials) {
		reads = append(reads, ct.Credentials[cred])
	}
	wants, mounted := x.mountsFor(r, reads...)
	unitDeps.WriteString(wants)
	service.WriteString(mounted)
	x.onHost(reads[1:]...)
	x.warnHost(r)
	if ct.Memory > 0 {
		fmt.Fprintf(&service, "MemoryMax=%d\n", ct.Memory)
	}
	if ct.CPUQuota > 0 {
		fmt.Fprintf(&service, "CPUQuota=%d%%\n", ct.CPUQuota)
	}
	restart := map[string]string{"": "always", "on-failure": "on-failure", "never": "no"}[ct.Restart]
	fmt.Fprintf(&service, "Restart=%s\nRestartSec=1\nRestartSteps=10\nRestartMaxDelaySec=300\n", restart)
	// The program comes partly from the image, known only once it is
	// unpacked: its settings are made at each start, with it.
	program, err := runArgs(ct)
	if err != nil {
		x.fail(fmt.Errorf("%s: %w", r.ID(), err))
	}
	for _, a := range program {
		// A directory and a user are written whole, quotes and all.
		if strings.HasPrefix(a, "--chdir=") || strings.HasPrefix(a, "--user=") {
			continue
		}
		x.quote(r, "program", a)
	}
	fmt.Fprintf(&service, "ExecStartPre=%s\n", execLine(append([]string{"/bin/bash", "-ec", settingsScript, "bash",
		SettingsIn(ct.Machine), ImageConfigPath(ct.Machine), root, filepath.Join(RunSettingsDir, ct.Machine+".nspawn"),
		filepath.Join(NspawnDir, ct.Machine+".nspawn")}, program...)...))
	if len(ct.Credentials) > 0 {
		// A .nspawn file passes no credentials: the template's command line
		// is given again, with them.
		args := []string{"/usr/bin/systemd-nspawn", "--quiet", "--keep-unit", "--boot", "--link-journal=try-guest",
			"--network-veth", "-U", "--settings=override", "--machine=" + instance}
		for _, cred := range sortedNames(ct.Credentials) {
			from := ct.Credentials[cred]
			if resource.Encrypted(from) {
				fmt.Fprintf(&service, "LoadCredentialEncrypted=%s:%s\n", cred, strings.ReplaceAll(from, "%", "%%"))
			} else {
				fmt.Fprintf(&service, "LoadCredential=%s:%s\n", cred, strings.ReplaceAll(from, "%", "%%"))
			}
			args = append(args, "--load-credential="+cred+":"+credsDir+"/"+cred)
		}
		fmt.Fprintf(&service, "ExecStart=\nExecStart=%s\n", execLine(args...))
	}
	if script := addressScript(ct.Machine, ifaces); script != "" {
		x.warn(r, "networks", "its program may start before its MAC and addresses are set, from the host, just after nspawn starts it")
		// Nothing in a container that runs one program sets its addresses.
		fmt.Fprintf(&service, "ExecStartPost=%s\n", execLine("/bin/sh", "-ec", script))
	}
	// As spawnah's own units, whose start ends only once a stop would work.
	fmt.Fprintf(&service, "ExecStartPost=-%s\n", execLine("/bin/sh", "-ec", readyScript, "sh", ct.Machine, mainPID))
	var dropIn strings.Builder
	dropIn.WriteString(header(r))
	fmt.Fprintf(&dropIn, "[Unit]\n%s\n[Service]\n%s", unitDeps.String(), service.String())
	x.add(filepath.Join(UnitDir, ContainerUnit(ct.Machine)+".d", "spawnah.conf"), dropIn.String())
	if !ct.Manual {
		// Not enable: presets go by the template, and the first that names
		// instances of it wins, be it another project's.
		x.enable(r, enableLink(ContainerUnit(ct.Machine), nspawnTemplate), "ignore "+filepath.Base(nspawnTemplate))
	}

}

// iface is a container's interface: what nspawn calls it, its MAC, its
// address and the default route through it.
type iface struct {
	name, mac string
	addr      netip.Prefix
	gw        netip.Addr
}

// readyScript waits, for about ten seconds at most, until nspawn's init in the
// container blocks SIGHUP, SIGUSR1 and SIGTERM: before that it drops the
// signal that stops it, and the stop hangs until its timeout.
const readyScript = `i=0; while [ -d "/proc/$2" ] && [ $i -lt 150 ]; do ` +
	`pid=$(machinectl show --property=Leader --value "$1" 2>/dev/null) || pid=; ` +
	`mask=$(sed -n "s/^SigBlk:.*\(....\)$/0x\1/p" "/proc/${pid:-none}/status" 2>/dev/null) || mask=; ` +
	`[ $((${mask:-0} & 0x4201)) -ne $((0x4201)) ] || exit 0; i=$((i+1)); sleep 0.05; done`

// addressScript sets the interfaces' addresses, from the host, in the
// container's network namespace.
func addressScript(machine string, ifaces []iface) string {
	if len(ifaces) == 0 {
		return ""
	}
	var cmds []string
	// setpriv keeps SELinux from moving ip to a domain of its own, which may
	// not change a network that belongs to a container's user namespace.
	ip := func(args string) { cmds = append(cmds, `setpriv --no-new-privs nsenter -t "$pid" -n ip `+args) }
	for _, in := range ifaces {
		if in.mac != "" {
			ip("link set dev " + in.name + " address " + in.mac)
		}
		ip("link set dev " + in.name + " up")
		if in.addr.IsValid() {
			ip("address add " + in.addr.String() + " dev " + in.name)
		}
	}
	// The host's network's gateway is preferred, as spawnah prefers it.
	for i := len(ifaces) - 1; i >= 0; i-- {
		if ifaces[i].gw.IsValid() {
			ip("route add default via " + ifaces[i].gw.String() + " dev " + ifaces[i].name)
			break
		}
	}
	return "pid=$(machinectl show --property=Leader --value " + machine + "); " + strings.Join(cmds, "; ")
}

// deviceUnit is systemd's unit for a network interface.
func deviceUnit(ifname string) string {
	var b strings.Builder
	b.WriteString("sys-subsystem-net-devices-")
	for i := 0; i < len(ifname); i++ {
		c := ifname[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == ':', c == '.' && i > 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String() + ".device"
}

// quote is a word for a .nspawn file's lists, which nspawn splits at spaces
// and unquotes, keeping any escape as written: so none is used, and a value
// with both kinds of quote or a line break cannot be written. A backslash at
// the end joins the next line on, unless it is in quotes. settingsScript's
// word quotes the image's values as this does.
func (x *exporter) quote(r resource.Resource, setting, s string) string {
	switch {
	case strings.ContainsFunc(s, func(c rune) bool { return c < ' ' && c != '\t' || c == 0x7f }):
		x.fail(hint.New(fmt.Sprintf("%s: %s: %q has a control character, which a .nspawn file cannot hold", r.ID(), setting, s),
			"put it in a script in the image, or a bind, and run that"))
	case strings.Contains(s, `"`) && strings.Contains(s, "'"):
		x.fail(hint.New(fmt.Sprintf("%s: %s: %q has both kinds of quote, which a .nspawn file cannot hold", r.ID(), setting, s),
			"put it in a script in the image, or a bind, and run that"))
	case strings.Contains(s, `"`):
		return "'" + s + "'"
	case s == "" || strings.ContainsAny(s, " \t'") || strings.HasSuffix(s, `\`):
		return `"` + s + `"`
	}
	return s
}

func (x *exporter) fail(err error) {
	if x.err == nil {
		x.err = err
	}
}

func list(words []string) string {
	switch len(words) {
	case 1:
		return words[0]
	case 2:
		return words[0] + " and " + words[1]
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

func sortedNames[V any](m map[string]V) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
