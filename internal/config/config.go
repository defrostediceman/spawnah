// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package config parses and validates the spawnah TOML spec.
package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	ModeNAT      = "nat"
	ModeRouted   = "routed"
	ModeIsolated = "isolated"
)

// maxMachineLen is the longest "<project>-<vm>" whose tap name, "vt-" plus
// that, still fits in an interface name.
const maxMachineLen = 12

// maxEphemeralLen is the longest project and VM name together for an
// ephemeral VM. vmspawn's sockets for one are under the VM's data directory,
// which has both names in it twice, and a socket's path is at most 107 bytes.
const maxEphemeralLen = 32

type Config struct {
	Project string `toml:"project"`
	// AuthFile is a registry login file, in podman's format, for pulling the
	// spec's images. Load makes the path absolute. It is how images are
	// fetched, not part of any resource: changing it changes no VM.
	AuthFile string             `toml:"auth_file"`
	Networks map[string]Network `toml:"network"`
	VMs      map[string]VM      `toml:"vm"`
	// Containers run under systemd-nspawn, from a root directory that is
	// already there.
	Containers map[string]Container `toml:"container"`
}

type Network struct {
	Mode   string `toml:"mode"`
	Subnet string `toml:"subnet"`
	// IsolateGuests keeps the VMs on the network from reaching each other:
	// each still reaches the host, and through it whatever the mode allows.
	IsolateGuests bool `toml:"isolate_guests"`

	// Prefix is Subnet parsed; set by Load.
	Prefix netip.Prefix `toml:"-"`
}

type VM struct {
	Image string `toml:"image"`
	// DiskFrom is a disk file, raw or qcow2, that the VM's disk is a copy of,
	// in place of an image: for a VM moved from elsewhere. Load makes the
	// path absolute.
	DiskFrom string   `toml:"disk_from"`
	CPUs     int      `toml:"cpus"`
	Memory   Size     `toml:"memory"`
	Disk     Size     `toml:"disk"`
	Networks []string `toml:"networks"`
	// Bridge is a bridge the host already has, for a VM that joins the
	// host's own network instead of one of the spec's. spawnah attaches the
	// VM to it and does nothing else to it.
	Bridge string `toml:"bridge"`
	// Autostart off keeps the VM from being started at boot or by `up`: it
	// is made, kept and put right like any other, and runs when it is
	// started by hand. Unset is on.
	Autostart *bool `toml:"autostart"`
	// Restart is when systemd starts the VM again after it stops by itself:
	// on-failure (the default), always, or never. An ephemeral VM is
	// always started again.
	Restart string `toml:"restart"`
	// Labels are for picking VMs out with `-l key=value`. They change
	// nothing about the VM.
	Labels map[string]string `toml:"labels"`
	// DependsOn names the VMs of the spec that are started before this one.
	DependsOn []string `toml:"depends_on"`
	// MAC is the address of the VM's network card. Left out of the spec,
	// Load derives one from the project and VM names for a VM with a
	// network card, so it is the same every time.
	MAC string `toml:"mac"`
	// ExtraMACs are the addresses of the VM's cards after the first, in the
	// order of Cards; set by Load, each derived from the names.
	ExtraMACs []string `toml:"-"`
	// IP is the address the VM's network always leases to it. Empty, the
	// VM gets one from the network's pool.
	IP string `toml:"ip"`
	// LogConsole keeps what the VM prints on its console in the host's
	// journal, under the VM's unit, so that a boot that failed can be read
	// after the VM has gone or been replaced.
	LogConsole bool `toml:"log_console"`
	TPM        bool `toml:"tpm"`
	SecureBoot bool `toml:"secure_boot"`
	// Firmware is what the VM boots with: uefi (the default) or bios.
	Firmware string `toml:"firmware"`
	// SecureBootVars is a file of firmware variables that holds the
	// operator's own Secure Boot keys. The VM's variables start as a copy of
	// it instead of the firmware's vendor keys. Load makes the path absolute.
	SecureBootVars string `toml:"secure_boot_vars"`
	// SecureBootVarsSum is a sum of that file's content; set by Load.
	SecureBootVarsSum string `toml:"-"`
	// Ephemeral makes every start begin from the VM's disk as it stands: what
	// the guest writes is thrown away when the VM stops.
	Ephemeral bool `toml:"ephemeral"`
	// MaxUptime is the longest an ephemeral VM runs from one start. The host
	// then stops it, and it starts again with a new root: for a guest that
	// is stuck where nothing inside it can tell.
	MaxUptime Duration `toml:"max_uptime"`
	// HealthyStatus is the status an ephemeral VM's guest reports once it
	// is in working order. A start that ends without it counts as trouble,
	// and the VM's starts are slowed while that lasts.
	HealthyStatus string `toml:"healthy_status"`
	// Data is the size of a second disk that outlives the first: it is kept
	// when the VM's disk is rebuilt, and when the VM is ephemeral.
	Data   Size   `toml:"data"`
	Inject Inject `toml:"inject"`
	// Install is how the image is put on the VM's disk.
	Install Install `toml:"install"`
}

// Install holds options for `bootc install`. Each is part of what the disk
// is, so changing one rebuilds it.
type Install struct {
	// Filesystem of the root: xfs (the default), ext4 or btrfs.
	Filesystem string `toml:"filesystem"`
	// Bootloader is grub or systemd. Empty leaves the choice to bootc.
	Bootloader string `toml:"bootloader"`
	// Composefs installs with bootc's composefs backend.
	Composefs bool `toml:"composefs"`
	// KernelArgs are added to the kernel's command line.
	KernelArgs []string `toml:"kernel_args"`
}

func (in *Install) validate() []error {
	var errs []error
	if !slices.Contains([]string{"", "xfs", "ext4", "btrfs"}, in.Filesystem) {
		errs = append(errs, fmt.Errorf("install.filesystem %q: want xfs, ext4 or btrfs", in.Filesystem))
	}
	if !slices.Contains([]string{"", "grub", "systemd"}, in.Bootloader) {
		errs = append(errs, fmt.Errorf("install.bootloader %q: want grub or systemd", in.Bootloader))
	}
	for _, arg := range in.KernelArgs {
		// One argument each: anything the kernel takes for a space would
		// make two of it on its command line, and a quote would join it to
		// the next, whatever was meant.
		if arg == "" || strings.ContainsFunc(arg, func(r rune) bool { return r <= ' ' || r >= 0x7f || r == '"' }) {
			errs = append(errs, fmt.Errorf(`install.kernel_args %q: one argument each, in plain characters with no spaces or quotes`, arg))
		}
	}
	// The default is said one way, so a spec that spells it out builds the
	// same disk as one that does not.
	if in.Filesystem == "xfs" {
		in.Filesystem = ""
	}
	return errs
}

type Inject struct {
	Hostname string `toml:"hostname"`
	// RootSSHKeys entries are either a literal public key or a path to one.
	// Load replaces paths with the file's contents.
	RootSSHKeys []string `toml:"root_ssh_keys"`
	// ConsoleAutologin logs root in on the VM's console without a password,
	// for images that ship with no way to log in. Off, the console shows
	// whatever login the image provides.
	ConsoleAutologin bool `toml:"console_autologin"`
	// RebootOnPanic makes the guest reboot ten seconds after a kernel panic.
	// Off, a guest that panics does whatever its image says, which is
	// usually to hang: the VM then stays running and unreachable.
	RebootOnPanic bool `toml:"reboot_on_panic"`
	// Credentials maps a systemd credential's name to the host file that
	// holds its value. The file is read each time the VM starts and its
	// content never passes through spawnah. Load makes the paths absolute.
	Credentials map[string]string `toml:"credentials"`
	// CredentialCommands maps a credential's name to a command the host runs
	// before every start of the VM. What it prints is the credential's value
	// for that start: a token that may be used once, for instance.
	CredentialCommands map[string][]string `toml:"credential_commands"`
	// CredentialEnv is added to the environment of the VM's credential
	// commands, which otherwise get systemd's bare one: where a tool's
	// login is, for instance.
	CredentialEnv map[string]string `toml:"credential_env"`
	// Secrets maps a name to a file encrypted with systemd-creds. Each is
	// decrypted in memory for the VM's credential commands, which read it
	// from $CREDENTIALS_DIRECTORY, and is not passed to the guest: it is
	// for what a command needs in order to make a credential, such as the
	// token that lets it ask for one.
	Secrets map[string]string `toml:"secrets"`
	// Files maps a path in the guest to the host file whose content is
	// written there at every boot, by the guest's systemd-tmpfiles from the
	// tmpfiles.extra credential. Load makes the host paths absolute.
	Files map[string]string `toml:"files"`
	// FileList is Files as Load read them, in the guest's paths' order.
	FileList []File `toml:"-"`
}

// File is one of inject.files: where it goes in the guest, the host file
// it is from, the mode it is given there, the host file's own, and a sum of
// its content, which is the VM's to change on.
type File struct {
	Path string
	From string
	Mode uint32
	Sum  string
}

// maxFiles is the most inject.files may hold in all. They reach the guest as
// one credential, an entry in the firmware's SMBIOS tables, and in base64
// twice over: tmpfiles' and vmspawn's. An entry has room for 64 KiB, so
// files of about 36 KiB; past that the guest is given none of its
// credentials at all, its SSH keys and hostname included. This leaves room.
const maxFiles = 30 << 10

var (
	nameRe       = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
	projectRe    = regexp.MustCompile(`^[a-z][a-z0-9]{0,23}$`)
	hostnameRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	sshKeyRe     = regexp.MustCompile(`^(ssh-|ecdsa-|sk-)\S+ \S+`)
	bridgeRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)
	envRe        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	labelKeyRe   = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,62}$`)
	labelValueRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,63}$`)
	credRe       = regexp.MustCompile(`^[A-Za-z0-9_@][A-Za-z0-9._@-]{0,127}$`)
)

// ownCredentials are the credentials spawnah sets itself from other keys.
var ownCredentials = map[string]string{
	"ssh.authorized_keys.root": "inject.root_ssh_keys",
	"system.hostname":          "inject.hostname",
	"sysctl.extra":             "inject.reboot_on_panic",
	"systemd.unit-dropin.serial-getty@hvc0.service": "inject.console_autologin",
}

// nameRule says what nameRe allows, for error messages.
const nameRule = `must start with a letter and use only a-z, 0-9 and "-", at most 24 characters`

// Load reads, defaults and validates a spec file. All problems found are
// reported together.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(string(data), filepath.Dir(path))
}

// Parse is Load on in-memory TOML; baseDir resolves relative key paths.
func Parse(data, baseDir string) (*Config, error) {
	var c Config
	md, err := toml.Decode(data, &c)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, k := range md.Undecoded() {
		errs = append(errs, fmt.Errorf("unknown key %q", k.String()))
	}

	// No "-" in a project: unit and machine names join project and resource
	// name with one, and must not read two ways ("lab" + "b-web" against
	// "lab-b" + "web").
	if !projectRe.MatchString(c.Project) {
		errs = append(errs, fmt.Errorf("project %q: must start with a letter and use only a-z and 0-9, at most 24 characters", c.Project))
	}
	// Projects keep their data beside the disk cache, which has this name.
	if c.Project == "images" {
		errs = append(errs, errors.New(`project "images": the name is reserved`))
	}

	if c.AuthFile != "" {
		path, err := resolveAuthFile(c.AuthFile, baseDir)
		if err != nil {
			errs = append(errs, fmt.Errorf("auth_file: %w", err))
		}
		c.AuthFile = path
	}

	for _, name := range sortedKeys(c.Networks) {
		n := c.Networks[name]
		if err := n.validate(); err != nil {
			errs = append(errs, fmt.Errorf("network.%s: %w", name, err))
		}
		if !nameRe.MatchString(name) {
			errs = append(errs, fmt.Errorf("network.%s: name "+nameRule, name))
		}
		c.Networks[name] = n
	}
	errs = append(errs, overlaps(c.Networks)...)

	for _, name := range sortedKeys(c.VMs) {
		v := c.VMs[name]
		if !nameRe.MatchString(name) {
			errs = append(errs, fmt.Errorf("vm.%s: name "+nameRule, name))
		}
		// The VM's name ends its machine's, and systemd takes no machine
		// name that ends so: the VM would be built and then never start.
		if strings.HasSuffix(name, "-") {
			errs = append(errs, fmt.Errorf(`vm.%s: name must not end with "-"`, name))
		}
		// systemd-vmspawn names the VM's tap "vt-<project>-<vm>" and shortens
		// it unpredictably past the kernel's 15 characters, so the network
		// configuration could no longer match it.
		if n := len(c.Project) + 1 + len(name); v.connected() && n > maxMachineLen {
			errs = append(errs, fmt.Errorf("vm.%s: project and VM name together are %d characters; a VM with a network card allows %d",
				name, n-1, maxMachineLen-1))
		}
		if n := len(c.Project) + len(name); v.Ephemeral && n > maxEphemeralLen {
			errs = append(errs, fmt.Errorf("vm.%s: project and VM name together are %d characters; an ephemeral VM allows %d",
				name, n, maxEphemeralLen))
		}
		for _, err := range v.validate(c.Networks, baseDir) {
			errs = append(errs, fmt.Errorf("vm.%s: %w", name, err))
		}
		switch {
		case v.MAC != "" || !v.connected():
		case v.Bridge != "":
			// The host's bridge is likely on a network other hosts are on,
			// and the same spec on two of them must not give one address.
			v.MAC = deriveMAC(c.Project, name, hostID())
		default:
			v.MAC = deriveMAC(c.Project, name, "")
		}
		v.ExtraMACs = nil
		if cards := v.Cards(); len(cards) > 1 {
			for _, card := range cards[1:] {
				host := ""
				if card.Bridge != "" {
					host = hostID()
				}
				v.ExtraMACs = append(v.ExtraMACs, deriveMAC(c.Project, name+" card "+card.Network+card.Bridge, host))
			}
		}
		c.VMs[name] = v
	}
	for _, name := range sortedKeys(c.Containers) {
		ct := c.Containers[name]
		if !nameRe.MatchString(name) || strings.HasSuffix(name, "-") {
			errs = append(errs, fmt.Errorf("container.%s: name "+nameRule+", and not ending in \"-\"", name))
		}
		if _, ok := c.VMs[name]; ok {
			errs = append(errs, fmt.Errorf("container.%s: vm.%s has the name: a VM and a container are told apart by name, as machines", name, name))
		}
		for _, err := range ct.validate(c.Networks, baseDir) {
			errs = append(errs, fmt.Errorf("container.%s: %w", name, err))
		}
		// As a VM's: the same name on the same network keeps its address.
		ct.ExtraMACs = nil
		if len(ct.Networks) > 0 {
			if ct.MAC == "" {
				ct.MAC = deriveMAC(c.Project, name, "")
			}
			for _, n := range ct.Networks[1:] {
				ct.ExtraMACs = append(ct.ExtraMACs, deriveMAC(c.Project, name+" card "+n, ""))
			}
		}
		// The host's network is likely one other hosts are on, and the same
		// spec on two of them must not give one address twice.
		ct.HostMAC = ""
		if kind, parent := ct.HostLink(); kind == "bridge" || kind == "macvlan" {
			ct.HostMAC = deriveMAC(c.Project, name+" card "+kind+" "+parent, hostID())
		}
		c.Containers[name] = ct
	}
	errs = append(errs, addressClashes(c.VMs, c.Containers)...)
	errs = append(errs, hostLinkClashes(c.VMs, c.Containers)...)
	deps, kinds := map[string][]string{}, map[string]string{}
	for name, v := range c.VMs {
		deps[name], kinds[name] = v.DependsOn, "vm"
	}
	for name, ct := range c.Containers {
		if _, ok := kinds[name]; !ok {
			deps[name], kinds[name] = ct.DependsOn, "container"
		}
	}
	errs = append(errs, dependencyErrors(deps, kinds)...)
	// The order the names are given in means nothing, so it is not part of
	// what the VM is.
	for name, v := range c.VMs {
		v.DependsOn = slices.Clone(v.DependsOn)
		sort.Strings(v.DependsOn)
		c.VMs[name] = v
	}
	for name, ct := range c.Containers {
		ct.DependsOn = slices.Clone(ct.DependsOn)
		sort.Strings(ct.DependsOn)
		c.Containers[name] = ct
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &c, nil
}

// dependencyErrors says what is wrong with the depends_on of the VMs and
// containers, each name's list in deps and its kind in kinds: a name that is
// none of the spec's, one given twice, one that names itself, and ones that
// wait for each other, which would never start.
func dependencyErrors(deps map[string][]string, kinds map[string]string) []error {
	var errs []error
	sound := true
	for _, name := range sortedKeys(deps) {
		seen := map[string]bool{}
		for _, dep := range deps[name] {
			_, known := deps[dep]
			switch {
			case dep == name:
				errs = append(errs, fmt.Errorf("%s.%s: depends_on names itself", kinds[name], name))
			case !known:
				errs = append(errs, fmt.Errorf("%s.%s: depends_on %q: the spec has no VM or container of that name", kinds[name], name, dep))
			case seen[dep]:
				errs = append(errs, fmt.Errorf("%s.%s: depends_on names %q twice", kinds[name], name, dep))
			default:
				seen[dep] = true
				continue
			}
			sound = false
		}
	}
	if !sound {
		return errs
	}
	// 1 is a VM being followed, 2 one that is done with.
	state := map[string]int{}
	var follow func(name string, path []string) error
	follow = func(name string, path []string) error {
		path = append(path, name)
		switch state[name] {
		case 1:
			return fmt.Errorf("depends_on: %s wait for each other and would never start", strings.Join(path[slices.Index(path, name):], " -> "))
		case 2:
			return nil
		}
		state[name] = 1
		for _, dep := range deps[name] {
			if err := follow(dep, path); err != nil {
				return err
			}
		}
		state[name] = 2
		return nil
	}
	for _, name := range sortedKeys(deps) {
		if err := follow(name, nil); err != nil {
			return append(errs, err)
		}
	}
	return errs
}

func (n *Network) validate() error {
	if n.Mode == "" {
		n.Mode = ModeNAT
	}
	if n.Mode != ModeNAT && n.Mode != ModeRouted && n.Mode != ModeIsolated {
		return fmt.Errorf("mode %q: want %q, %q or %q", n.Mode, ModeNAT, ModeRouted, ModeIsolated)
	}
	p, err := netip.ParsePrefix(n.Subnet)
	if err != nil {
		return fmt.Errorf("subnet %q: %v", n.Subnet, err)
	}
	if !p.Addr().Is4() {
		return fmt.Errorf("subnet %q: only IPv4 is supported", n.Subnet)
	}
	if p != p.Masked() {
		return fmt.Errorf("subnet %q: host bits set; the network address is %s", n.Subnet, p.Masked())
	}
	if p.Bits() < 16 || p.Bits() > 29 {
		return fmt.Errorf("subnet %q: prefix length must be between /16 and /29", n.Subnet)
	}
	n.Prefix = p
	return nil
}

func overlaps(nets map[string]Network) []error {
	var errs []error
	names := sortedKeys(nets)
	for i, a := range names {
		for _, b := range names[i+1:] {
			pa, pb := nets[a].Prefix, nets[b].Prefix
			if pa.IsValid() && pb.IsValid() && pa.Overlaps(pb) {
				errs = append(errs, fmt.Errorf("network.%s and network.%s: subnets %s and %s overlap", a, b, pa, pb))
			}
		}
	}
	return errs
}

func (v *VM) validate(nets map[string]Network, baseDir string) []error {
	var errs []error
	switch {
	case v.Image != "" && v.DiskFrom != "":
		errs = append(errs, errors.New("disk_from: a VM's disk is made from an image or from a disk file, not both"))
	case v.DiskFrom != "":
		path, err := resolveDiskFrom(v.DiskFrom, baseDir)
		if err != nil {
			errs = append(errs, fmt.Errorf("disk_from: %w", err))
		}
		v.DiskFrom = path
		if in := v.Install; in.Filesystem != "" || in.Bootloader != "" || in.Composefs || len(in.KernelArgs) > 0 {
			errs = append(errs, errors.New("install: is how an image is put on a disk, and a VM with disk_from has no image"))
		}
	}
	if v.Image == "" && v.DiskFrom == "" {
		errs = append(errs, errors.New("image is required, or disk_from"))
	} else if v.Image == "" {
	} else if strings.ContainsAny(v.Image, " \t\n") {
		errs = append(errs, fmt.Errorf("image %q: contains whitespace", v.Image))
	} else if strings.HasPrefix(v.Image, "-") {
		errs = append(errs, fmt.Errorf("image %q: is not an image reference", v.Image))
	}
	if v.CPUs == 0 {
		v.CPUs = 1
	}
	if v.CPUs < 0 {
		errs = append(errs, fmt.Errorf("cpus %d: must be positive", v.CPUs))
	}
	if v.Memory == 0 {
		v.Memory = 2 * GiB
	}
	if v.Memory < 256*MiB {
		errs = append(errs, fmt.Errorf("memory %s: must be at least 256M", v.Memory))
	}
	if v.Disk == 0 {
		v.Disk = 10 * GiB
	}
	if v.Disk < 4*GiB {
		errs = append(errs, fmt.Errorf("disk %s: must be at least 4G", v.Disk))
	}
	switch {
	case v.Data == 0:
	case v.Data < 64*MiB:
		errs = append(errs, fmt.Errorf("data %s: must be at least 64M", v.Data))
	case v.Data > 1<<50:
		errs = append(errs, fmt.Errorf("data %s: is more than a disk can be", v.Data))
	case v.Data%512 != 0:
		errs = append(errs, fmt.Errorf("data %d: must be a whole number of 512-byte sectors", uint64(v.Data)))
	}
	switch {
	case v.MaxUptime == 0:
	case !v.Ephemeral:
		errs = append(errs, errors.New("max_uptime: is for a VM with ephemeral = true, whose root is thrown away at every stop anyway"))
	case v.MaxUptime < Duration(time.Minute):
		errs = append(errs, fmt.Errorf("max_uptime %s: must be at least 1m", v.MaxUptime))
	}
	switch {
	case v.HealthyStatus == "":
	case !v.Ephemeral:
		errs = append(errs, errors.New("healthy_status: is for a VM with ephemeral = true, which is started again whenever it stops"))
	case len(v.HealthyStatus) > 64 || strings.ContainsFunc(v.HealthyStatus, func(r rune) bool { return r < ' ' || r > '~' }) ||
		strings.TrimSpace(v.HealthyStatus) != v.HealthyStatus:
		errs = append(errs, fmt.Errorf("healthy_status %q: must be at most 64 printable ASCII characters, with no space at either end", v.HealthyStatus))
	}
	errs = append(errs, labelErrors(v.Labels)...)
	switch v.Restart {
	case "":
	case "on-failure":
		if v.Ephemeral {
			errs = append(errs, fmt.Errorf("restart %q: an ephemeral VM is always started again, for a new root", v.Restart))
		}
		v.Restart = ""
	case "always", "never":
		if v.Ephemeral {
			errs = append(errs, fmt.Errorf("restart %q: an ephemeral VM is always started again, for a new root", v.Restart))
		}
	default:
		errs = append(errs, fmt.Errorf("restart %q: want on-failure, always or never", v.Restart))
	}
	switch v.Firmware {
	case "", "uefi":
		// The default is said one way, so a spec that spells it out is the
		// same VM as one that does not.
		v.Firmware = ""
	case "bios":
		if v.SecureBoot {
			errs = append(errs, errors.New(`firmware "bios": has no Secure Boot; take out secure_boot`))
		}
		if v.Install.Bootloader == "systemd" {
			errs = append(errs, errors.New(`firmware "bios": cannot start install.bootloader "systemd", which boots under UEFI only`))
		}
	default:
		errs = append(errs, fmt.Errorf("firmware %q: want uefi or bios", v.Firmware))
	}
	switch {
	case v.SecureBootVars == "":
	case v.Firmware == "bios":
		errs = append(errs, errors.New(`secure_boot_vars: is not for a VM with firmware "bios", which has no Secure Boot`))
	case !v.SecureBoot:
		errs = append(errs, errors.New("secure_boot_vars: is for a VM with secure_boot = true"))
	default:
		path, sum, err := resolveVars(v.SecureBootVars, baseDir)
		if err != nil {
			errs = append(errs, fmt.Errorf("secure_boot_vars: %w", err))
		}
		v.SecureBootVars, v.SecureBootVarsSum = path, sum
	}
	errs = append(errs, checkNetworks(v.Networks, nets)...)
	switch {
	case v.Bridge == "":
	case !bridgeRe.MatchString(v.Bridge):
		errs = append(errs, fmt.Errorf("bridge %q: not an interface name", v.Bridge))
	case strings.HasPrefix(v.Bridge, "sp-"):
		errs = append(errs, fmt.Errorf(`bridge %q: names starting "sp-" are spawnah's own networks; use networks for one of this spec's`, v.Bridge))
	}
	if v.Bridge != "" && v.IP != "" && len(v.Networks) == 0 {
		errs = append(errs, errors.New("ip: spawnah gives out no addresses on a bridge of the host's; reserve it where that network's addresses come from"))
	}
	if v.MAC != "" {
		mac, err := checkMAC(v.MAC)
		switch {
		case err != nil:
			errs = append(errs, err)
		case !v.connected():
			errs = append(errs, errors.New("mac: the VM is on no network"))
		default:
			v.MAC = mac
		}
	}
	errs = append(errs, v.Install.validate()...)
	if v.IP != "" && (v.Bridge == "" || len(v.Networks) > 0) {
		errs = append(errs, v.validateIP(nets)...)
	}
	if h := v.Inject.Hostname; h != "" && !hostnameRe.MatchString(h) {
		errs = append(errs, fmt.Errorf("inject.hostname %q: not a valid hostname", h))
	}
	keys := make([]string, 0, len(v.Inject.RootSSHKeys))
	for _, k := range v.Inject.RootSSHKeys {
		key, err := resolveKey(k, baseDir)
		if err != nil {
			errs = append(errs, fmt.Errorf("inject.root_ssh_keys: %w", err))
			continue
		}
		keys = append(keys, key)
	}
	v.Inject.RootSSHKeys = keys
	for _, name := range sortedKeys(v.Inject.Credentials) {
		path, err := resolveCredential(name, v.Inject.Credentials[name], baseDir)
		if err != nil {
			errs = append(errs, fmt.Errorf("inject.credentials: %w", err))
			continue
		}
		v.Inject.Credentials[name] = path
	}
	for _, name := range sortedKeys(v.Inject.CredentialCommands) {
		err := checkCredentialName(name)
		if _, both := v.Inject.Credentials[name]; both && err == nil {
			err = fmt.Errorf("%q: is in inject.credentials too", name)
		}
		if err == nil {
			err = checkCommand(name, v.Inject.CredentialCommands[name])
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("inject.credential_commands: %w", err))
		}
	}
	for _, name := range sortedKeys(v.Inject.Secrets) {
		path, err := resolveCredential(name, v.Inject.Secrets[name], baseDir)
		_, guest := v.Inject.Credentials[name]
		_, made := v.Inject.CredentialCommands[name]
		switch {
		case err != nil:
		case guest || made:
			err = fmt.Errorf("%q: is the name of a credential of the VM too", name)
		case len(v.Inject.CredentialCommands) == 0:
			err = fmt.Errorf("%q: the VM has no inject.credential_commands to read it", name)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("inject.secrets: %w", err))
			continue
		}
		v.Inject.Secrets[name] = path
	}
	// An encrypted file's path goes into a unit setting of its own, where
	// nothing quotes it.
	for _, table := range []map[string]string{v.Inject.Secrets, v.Inject.Credentials} {
		for _, name := range sortedKeys(table) {
			encrypted := strings.HasSuffix(table[name], ".cred") || table[name] == v.Inject.Secrets[name]
			if encrypted && strings.ContainsAny(table[name], " \t%") {
				errs = append(errs, fmt.Errorf(`%q: the path of an encrypted file must not contain a space or "%%"`, name))
			}
		}
	}
	for _, name := range sortedKeys(v.Inject.CredentialEnv) {
		switch value := v.Inject.CredentialEnv[name]; {
		case !envRe.MatchString(name):
			errs = append(errs, fmt.Errorf("inject.credential_env: %q: not a variable's name", name))
		case strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r == 0x7f }):
			errs = append(errs, fmt.Errorf("inject.credential_env: %q: the value contains a control character", name))
		}
	}
	errs = append(errs, v.resolveFiles(baseDir)...)
	if len(v.Inject.CredentialEnv) > 0 && len(v.Inject.CredentialCommands) == 0 {
		errs = append(errs, errors.New("inject.credential_env: the VM has no inject.credential_commands to give it to"))
	}
	return errs
}

// tmpfilesCred is the credential inject.files reaches the guest in.
const tmpfilesCred = "tmpfiles.extra" //nolint:gosec // a credential's name, not a secret

// resolveFiles reads inject.files: each guest path is checked and each host
// file read for its mode and a sum of what it holds.
func (v *VM) resolveFiles(baseDir string) []error {
	if len(v.Inject.Files) == 0 {
		return nil
	}
	var errs []error
	if _, both := v.Inject.Credentials[tmpfilesCred]; both {
		errs = append(errs, fmt.Errorf("inject.files: the VM's inject.credentials has %s too, which they reach the guest in: put those lines in a file of inject.files' own, or the files in those lines", tmpfilesCred))
	}
	if _, both := v.Inject.CredentialCommands[tmpfilesCred]; both {
		errs = append(errs, fmt.Errorf("inject.files: the VM's inject.credential_commands has %s too, which they reach the guest in", tmpfilesCred))
	}
	total := 0
	v.Inject.FileList = nil
	for _, guest := range sortedKeys(v.Inject.Files) {
		// The path goes on a line of systemd-tmpfiles', which splits at
		// spaces and expands "%" and "\\".
		if !strings.HasPrefix(guest, "/") || path.Clean(guest) != guest || guest == "/" ||
			strings.ContainsFunc(guest, func(r rune) bool { return r <= ' ' || r >= 0x7f || strings.ContainsRune(`"'\%`, r) }) {
			errs = append(errs, fmt.Errorf("inject.files: %q: a full path in the guest, in plain characters with no spaces, quotes, \"%%\" or \"..\"", guest))
			continue
		}
		from, err := expandHome(v.Inject.Files[guest])
		if err == nil && !filepath.IsAbs(from) {
			from = filepath.Join(baseDir, from)
		}
		if err == nil {
			from, err = filepath.Abs(from)
		}
		var info os.FileInfo
		if err == nil {
			info, err = os.Stat(from)
		}
		if err == nil && !info.Mode().IsRegular() {
			err = fmt.Errorf("%s: not a file", from)
		}
		var data []byte
		if err == nil {
			data, err = os.ReadFile(from) //nolint:gosec // the spec names the file
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("inject.files: %q: %w", guest, err))
			continue
		}
		total += len(data)
		sum := sha256.Sum256(data)
		v.Inject.Files[guest] = from
		v.Inject.FileList = append(v.Inject.FileList, File{
			Path: guest, From: from, Mode: uint32(info.Mode().Perm()), Sum: fmt.Sprintf("%x", sum[:8]),
		})
	}
	if total > maxFiles {
		errs = append(errs, fmt.Errorf("inject.files: %d bytes in all, more than the %d a credential has room for: put what is large in the image, or have the guest fetch it", total, maxFiles))
	}
	return errs
}

// checkCommand checks a command that goes on a unit's ExecStartPre= line.
func checkCommand(name string, argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("%q: needs a command, as a list of its words", name)
	}
	// The unit runs it with no shell and no search path to speak of.
	if !filepath.IsAbs(argv[0]) || filepath.Clean(argv[0]) != argv[0] {
		return fmt.Errorf("%q: %s: name the program by its full path, with no \"..\" in it", name, argv[0])
	}
	for _, arg := range argv {
		if strings.ContainsFunc(arg, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return fmt.Errorf("%q: the command contains a control character", name)
		}
	}
	return nil
}

var vmspawnCredentials = map[string]bool{
	"ssh.ephemeral-authorized_keys-all":       true,
	"systemd.unit-dropin.sshd-vsock@.service": true,
}

// resolveCredential checks a credential's name and returns the absolute path
// of its file. Whether the file is there is for `up` to find out: one that
// has gone must not stop `down` or `destroy`.
func resolveCredential(name, entry, baseDir string) (string, error) {
	if err := checkCredentialName(name); err != nil {
		return "", err
	}
	if entry == "" {
		return "", fmt.Errorf("%q: needs the path of a file", name)
	}
	path, err := expandHome(entry)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(baseDir, path)
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", err
	}
	// The path is one of the VM's settings, so a spec reached through a
	// symlink (/home for /var/home, say) must give the same one, or the plan
	// shows a change. The file's own name is kept: a link there is the
	// writer's to repoint.
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		path = filepath.Join(dir, filepath.Base(path))
	}
	// The path goes on a unit's command line as it is.
	if strings.ContainsFunc(path, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", fmt.Errorf("%q: the path contains a control character", name)
	}
	return path, nil
}

// checkCredentialName refuses names systemd would, and names that are
// already taken.
func checkCredentialName(name string) error {
	if !credRe.MatchString(name) {
		return fmt.Errorf(`%q: a name uses only letters, digits, ".", "_", "@" and "-", does not start with "." or "-" and has at most 128 characters`, name)
	}
	if key, ok := ownCredentials[name]; ok {
		return fmt.Errorf("%q: spawnah sets this one itself, from %s", name, key)
	}
	// vmspawn passes settings of its own to every guest, and does not start
	// a VM given one of them twice.
	if strings.HasPrefix(name, "vmm.") || vmspawnCredentials[name] {
		return fmt.Errorf("%q: systemd-vmspawn sets this one itself", name)
	}
	return nil
}

// maxNetworks is how many of the spec's networks one VM may be on. vmspawn's
// machine has PCI slots for 26 network cards and its other devices share
// them, so this leaves room.
const maxNetworks = 16

// Card is one of a VM's network cards: on one of the spec's networks, or on
// a bridge of the host's.
type Card struct {
	Network string
	Bridge  string
}

// Cards are the VM's network cards in the order the guest is given them:
// the spec's networks as listed, then the host's bridge. `mac` and `ip` are
// the first one's.
func (v *VM) Cards() []Card {
	var out []Card
	for _, n := range v.Networks {
		out = append(out, Card{Network: n})
	}
	if v.Bridge != "" {
		out = append(out, Card{Bridge: v.Bridge})
	}
	return out
}

// Starts reports whether the VM is started at boot and by `up`.
func (v *VM) Starts() bool { return v.Autostart == nil || *v.Autostart }

// Matches reports whether the VM has every one of the labels, each given
// as key=value.
func (v *VM) Matches(selector []string) bool { return matches(v.Labels, selector) }

func matches(labels map[string]string, selector []string) bool {
	for _, s := range selector {
		key, value, _ := strings.Cut(s, "=")
		if got, ok := labels[key]; !ok || got != value {
			return false
		}
	}
	return true
}

// labelErrors says what is wrong with a VM's or a container's labels.
func labelErrors(labels map[string]string) []error {
	var errs []error
	for _, key := range sortedKeys(labels) {
		if !labelKeyRe.MatchString(key) {
			errs = append(errs, fmt.Errorf("labels: %q: a key starts with a letter and has only a-z, 0-9, \"_\", \".\" and \"-\", at most 63 characters", key))
		}
		if !labelValueRe.MatchString(labels[key]) {
			errs = append(errs, fmt.Errorf("labels.%s = %q: a value is 1 to 63 of a-z, A-Z, 0-9, \"_\", \".\" and \"-\"", key, labels[key]))
		}
	}
	return errs
}

// connected reports whether the VM has a network card.
func (v *VM) connected() bool { return len(v.Networks) > 0 || v.Bridge != "" }

// validateIP checks a fixed address against the network the VM is on.
func (v *VM) validateIP(nets map[string]Network) []error {
	if len(v.Networks) == 0 {
		if _, err := checkIP(v.IP, "", nets); err != nil {
			return []error{err}
		}
		return []error{errors.New("ip: the VM is on no network")}
	}
	ip, err := checkIP(v.IP, v.Networks[0], nets)
	v.IP = ip
	if err != nil {
		return []error{err}
	}
	return nil
}

// checkIP checks a fixed address against the network it is to be on, which
// may be "" when there is none, and returns it written the usual way.
func checkIP(s, network string, nets map[string]Network) (string, error) {
	ip, err := netip.ParseAddr(s)
	if err != nil || !ip.Is4() {
		return s, fmt.Errorf("ip %q: not an IPv4 address", s)
	}
	n, ok := nets[network]
	if !ok || !n.Prefix.IsValid() {
		return ip.String(), nil // reported as the network's problem
	}
	p := n.Prefix
	switch {
	case !p.Contains(ip):
		return ip.String(), fmt.Errorf("ip %s: outside network %s (%s)", ip, network, p)
	case ip == p.Addr(), ip == p.Addr().Next():
		return ip.String(), fmt.Errorf("ip %s: is the network's own or the host's address on %s", ip, network)
	case !p.Contains(ip.Next()):
		return ip.String(), fmt.Errorf("ip %s: is the broadcast address of %s", ip, network)
	}
	return ip.String(), nil
}

// checkMAC checks a card's address and returns it written the usual way.
func checkMAC(s string) (string, error) {
	mac, err := net.ParseMAC(s)
	switch {
	case err != nil || len(mac) != 6:
		return s, fmt.Errorf("mac %q: want six bytes, such as 52:54:00:12:34:56", s)
	case mac.String() == "00:00:00:00:00:00":
		return s, fmt.Errorf("mac %q: is not an address a card can have", s)
	case mac[0]&1 != 0:
		return s, fmt.Errorf("mac %q: is a group address, not one card's", s)
	}
	return mac.String(), nil
}

// checkNetworks checks the list of the spec's networks a VM or a container
// is on.
func checkNetworks(list []string, nets map[string]Network) []error {
	var errs []error
	if len(list) > maxNetworks {
		errs = append(errs, fmt.Errorf("networks: at most %d of the spec's networks", maxNetworks))
	}
	for i, n := range list {
		if _, ok := nets[n]; !ok {
			errs = append(errs, fmt.Errorf("networks: %q is not a defined network", n))
		}
		if slices.Contains(list[:i], n) {
			errs = append(errs, fmt.Errorf("networks: %q listed twice", n))
		}
	}
	return errs
}

// hostID tells this host from others. Empty if it has no machine ID, when
// the address is the same wherever the spec is used.
var hostID = func() string {
	id, err := os.ReadFile("/etc/machine-id")
	if err != nil {
		return ""
	}
	return " on " + strings.TrimSpace(string(id))
}

// deriveMAC is a stable, locally administered address for a VM's network
// card, so its DHCP lease can be found, and reserved, without asking the
// guest.
func deriveMAC(project, vm, host string) string {
	sum := sha256.Sum256([]byte("spawnah vm " + project + "/" + vm + host))
	mac := net.HardwareAddr(sum[:6])
	mac[0] = mac[0]&0xfe | 0x02 // unicast, locally administered
	return mac.String()
}

// addressClashes reports MAC and fixed IP addresses given to more than one
// VM or container.
func addressClashes(vms map[string]VM, cts map[string]Container) []error {
	type cards struct {
		who      string
		mac, ip  string
		extra    []string
		networks []string
	}
	var all []cards
	for _, name := range sortedKeys(vms) {
		v := vms[name]
		all = append(all, cards{"vm." + name, v.MAC, v.IP, v.ExtraMACs, v.Networks})
	}
	for _, name := range sortedKeys(cts) {
		ct := cts[name]
		extra := ct.ExtraMACs
		if ct.HostMAC != "" {
			extra = append(slices.Clone(extra), ct.HostMAC)
		}
		all = append(all, cards{"container." + name, ct.MAC, ct.IP, extra, ct.Networks})
	}
	var errs []error
	macs, ips := map[string]string{}, map[string]string{}
	for _, name := range sortedKeys(cts) {
		if a, err := netip.ParsePrefix(cts[name].Address); err == nil {
			key := "address " + a.Addr().String()
			if other, ok := ips[key]; ok {
				errs = append(errs, fmt.Errorf("container.%s: address %s is also %s's", name, a.Addr(), other))
			}
			ips[key] = "container." + name
		}
	}
	for _, c := range all {
		if other, ok := macs[c.mac]; ok && c.mac != "" {
			errs = append(errs, fmt.Errorf("%s: mac %s is also %s's", c.who, c.mac, other))
		}
		macs[c.mac] = c.who
		for _, mac := range c.extra {
			if other, ok := macs[mac]; ok {
				errs = append(errs, fmt.Errorf("%s: the address derived for one of its cards, %s, is also %s's; give that one another mac", c.who, mac, other))
			}
			macs[mac] = c.who
		}
		if c.ip == "" || len(c.networks) == 0 {
			continue
		}
		key := c.networks[0] + " " + c.ip
		if other, ok := ips[key]; ok {
			errs = append(errs, fmt.Errorf("%s: ip %s is also %s's", c.who, c.ip, other))
		}
		ips[key] = c.who
	}
	return errs
}

// resolveAuthFile returns the absolute path of a registry login file. Whether
// it is there is for the pull to find out: a login file that has gone must not
// stop `down` or `destroy`, which pull nothing.
func resolveAuthFile(entry, baseDir string) (string, error) {
	path, err := expandHome(entry)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(baseDir, path)
	}
	return filepath.Abs(path)
}

// resolveDiskFrom returns the absolute path of a disk file to copy. It is
// not read here: that is up's to do, and it may be large.
func resolveDiskFrom(entry, baseDir string) (string, error) {
	path, err := expandHome(entry)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(baseDir, path)
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", err
	}
	// The path goes on a command line.
	if strings.ContainsFunc(path, func(r rune) bool { return r <= ' ' || r >= 0x7f || strings.ContainsRune(`"'\\%$,`, r) }) {
		return "", fmt.Errorf("%q: a path in plain characters with no spaces, quotes or commas", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s: not a disk file", path)
	}
	return path, nil
}

// maxVars is more than any firmware's variables take: OVMF's are 528 KiB.
const maxVars = 64 << 20

// resolveVars returns the absolute path of a file of firmware variables and
// a sum of its content. The sum is part of what the VM is, so that a file
// with other keys in it is seen as a change.
func resolveVars(entry, baseDir string) (path, sum string, err error) {
	if path, err = expandHome(entry); err != nil {
		return "", "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(baseDir, path)
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", "", err
	}
	// The path goes on a command line in the VM's unit.
	if strings.ContainsFunc(path, func(r rune) bool { return r <= ' ' || r >= 0x7f || strings.ContainsRune(`"'\%$`, r) }) {
		return "", "", fmt.Errorf("%q: a path in plain characters with no spaces or quotes", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxVars {
		return "", "", fmt.Errorf("%s: not a file of firmware variables", path)
	}
	data, err := os.ReadFile(path) //nolint:gosec // the spec names the file
	if err != nil {
		return "", "", err
	}
	digest := sha256.Sum256(data)
	return path, fmt.Sprintf("%x", digest[:8]), nil
}

// resolveKey returns a literal public key as is, or reads it from a path.
func resolveKey(entry, baseDir string) (string, error) {
	entry = strings.TrimSpace(entry)
	if sshKeyRe.MatchString(entry) {
		return entry, nil
	}
	path, err := expandHome(entry)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(baseDir, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(data))
	if !sshKeyRe.MatchString(key) {
		return "", fmt.Errorf("%s: not an SSH public key", path)
	}
	return key, nil
}

// expandHome expands a leading ~ to the invoking user's home. Under sudo that
// is the user who ran sudo, not root, so "~/.ssh/id_ed25519.pub" means what
// the person writing the spec expects.
func expandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home := ""
	if name := os.Getenv("SUDO_USER"); name != "" && os.Geteuid() == 0 {
		u, err := user.Lookup(name)
		if err != nil {
			return "", err
		}
		home = u.HomeDir
	} else {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = h
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
