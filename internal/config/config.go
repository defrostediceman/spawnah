// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package config parses and validates the spawnah TOML spec.
package config

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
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
	ModeSwitch   = "switch"
)

// maxEphemeralLen is the longest project and VM name together for an
// ephemeral VM: both are twice in its sockets' paths, which have 107 bytes.
const maxEphemeralLen = 32

type Config struct {
	Project string `toml:"project"`
	// AuthFile is a registry login file, in podman's format, for pulling the
	// spec's images.
	AuthFile string             `toml:"auth_file"`
	Networks map[string]Network `toml:"network"`
	VMs      map[string]VM      `toml:"vm"`
	// Containers run under systemd-nspawn, from a root directory that is
	// already there.
	Containers map[string]Container `toml:"container"`
	// Envs are environments: sets of VMs and networks whose names need only
	// be unique within the set. Parse makes each a VM or network of the
	// project's, named "<env>-<name>".
	Envs map[string]Env `toml:"env"`
	// Templates are VMs' shared keys: a VM that names one with template has
	// them, under its own. Parse fills them in and leaves this empty.
	Templates map[string]VM `toml:"vm_template"`
}

// Env is one environment's VMs and networks.
type Env struct {
	Networks map[string]Network `toml:"network"`
	VMs      map[string]VM      `toml:"vm"`
}

// EnvLabel is the label each VM of an environment carries, naming it.
const EnvLabel = "env"

// expandEnvs makes each environment's VMs and networks the project's own. A
// network or VM it names is its environment's own where that has one by the
// name, and the project's otherwise.
func (c *Config) expandEnvs() []error {
	var errs []error
	if len(c.Envs) > 0 && c.Networks == nil {
		c.Networks = map[string]Network{}
	}
	if len(c.Envs) > 0 && c.VMs == nil {
		c.VMs = map[string]VM{}
	}
	// Where each name came from, for a clash.
	from := map[string]string{}
	for name := range c.Networks {
		from["network."+name] = "network." + name
	}
	for name := range c.VMs {
		from["vm."+name] = "vm." + name
	}
	for _, env := range slices.Sorted(maps.Keys(c.Envs)) {
		e := c.Envs[env]
		if !nameRe.MatchString(env) {
			errs = append(errs, fmt.Errorf("env.%s: name "+nameRule, env))
			continue
		}
		full := func(kind, name string) (string, bool) {
			n := env + "-" + name
			if !nameRe.MatchString(name) || !nameRe.MatchString(n) {
				errs = append(errs, fmt.Errorf("env.%s.%s.%s: the environment's and the %s's names together, %q, %s",
					env, kind, name, kind, n, nameRule))
				return "", false
			}
			return n, true
		}
		for _, name := range slices.Sorted(maps.Keys(e.Networks)) {
			n, ok := full("network", name)
			if !ok {
				continue
			}
			if was, taken := from["network."+n]; taken {
				errs = append(errs, fmt.Errorf("env.%s.network.%s: is the project's network.%s, as %s is", env, name, n, was))
				continue
			}
			from["network."+n] = fmt.Sprintf("env.%s.network.%s", env, name)
			c.Networks[n] = e.Networks[name]
		}
		network := func(name string) string {
			if _, ok := e.Networks[name]; ok && name != "" {
				return env + "-" + name
			}
			return name
		}
		for _, name := range slices.Sorted(maps.Keys(e.VMs)) {
			n, ok := full("vm", name)
			if !ok {
				continue
			}
			if was, taken := from["vm."+n]; taken {
				errs = append(errs, fmt.Errorf("env.%s.vm.%s: is the project's vm.%s, as %s is", env, name, n, was))
				continue
			}
			from["vm."+n] = fmt.Sprintf("env.%s.vm.%s", env, name)
			v := e.VMs[name]
			v.Networks = slices.Clone(v.Networks)
			for i, net := range v.Networks {
				v.Networks[i] = network(net)
			}
			v.Cards = slices.Clone(v.Cards)
			for i := range v.Cards {
				v.Cards[i].Network = network(v.Cards[i].Network)
			}
			v.DependsOn = slices.Clone(v.DependsOn)
			for i, dep := range v.DependsOn {
				if _, ok := e.VMs[dep]; ok {
					v.DependsOn[i] = env + "-" + dep
				}
			}
			if l, ok := v.Labels[EnvLabel]; ok && l != env {
				errs = append(errs, fmt.Errorf("env.%s.vm.%s: label %s = %q: a VM of an environment is labelled with its name", env, name, EnvLabel, l))
			}
			v.Labels = maps.Clone(v.Labels)
			if v.Labels == nil {
				v.Labels = map[string]string{}
			}
			v.Labels[EnvLabel] = env
			c.VMs[n] = v
		}
	}
	c.Envs = nil
	return errs
}

type Network struct {
	Mode   string `toml:"mode"`
	Subnet string `toml:"subnet"`
	// IsolateGuests keeps the VMs on the network from reaching each other:
	// each still reaches the host, and through it whatever the mode allows.
	IsolateGuests bool `toml:"isolate_guests"`
	// Block is what the guests may open no connection to: IPv4 networks,
	// "private" and "host". See ParseBlock.
	Block []string `toml:"block"`
	// DefaultRoute, unset meaning true, has DHCP offer the host as the guests'
	// router.
	DefaultRoute *bool `toml:"default_route"`

	// Prefix is Subnet parsed; set by Load.
	Prefix netip.Prefix `toml:"-"`
}

type VM struct {
	// Template names the vm_template whose keys the VM has under its own;
	// Parse fills them in and leaves this empty.
	Template string `toml:"template" json:"-"`
	Image    string `toml:"image"`
	// DiskImport is the digest of a disk file `spawnah import` took in, the
	// same as DiskFrom without a path.
	DiskImport string `toml:"disk_import"`
	// DiskFrom is a disk file, raw or qcow2, that the VM's disk is a copy of,
	// in place of an image: for a VM moved from elsewhere.
	DiskFrom string `toml:"disk_from"`
	// Upgrade is who takes the VM to its image when the tag has moved: guest
	// or rebuild. Empty is DefaultUpgrade; see GuestUpgrades.
	Upgrade string `toml:"upgrade"`
	// UKI is a unified kernel image the VM boots directly, in place of a
	// disk: one whose root is in its own initrd runs from memory.
	UKI string `toml:"uki"`
	// UKISum is a sum of that file's content; set by Load.
	UKISum   string   `toml:"-"`
	CPUs     int      `toml:"cpus"`
	Memory   Size     `toml:"memory"`
	Disk     Size     `toml:"disk"`
	Networks []string `toml:"networks"`
	// Bridge is a bridge the host already has, for a VM that joins the
	// host's own network instead of one of the spec's.
	Bridge string `toml:"bridge"`
	// Autostart off keeps the VM from starting at boot or by `up`; it is still
	// made and kept up to date.
	Autostart *bool `toml:"autostart"`
	// Restart is when systemd starts the VM again after it stops by itself:
	// on-failure (the default), always, or never.
	Restart string `toml:"restart"`
	// Labels are for picking VMs out with `-l key=value`.
	Labels map[string]string `toml:"labels"`
	// DependsOn names the VMs of the spec that are started before this one.
	DependsOn []string `toml:"depends_on"`
	// MAC is the address of the VM's network card.
	MAC string `toml:"mac"`
	// ExtraMACs are the addresses of the VM's cards after the first, in the
	// order of Cards; set by Load, each derived from the names.
	ExtraMACs []string `toml:"-"`
	// IP is the address the VM's network always leases to it.
	IP string `toml:"ip"`
	// Ports are ports of the host's whose connections go to the VM, at its
	// first ip, each [ADDRESS:]HOSTPORT:PORT[/udp].
	Ports []string `toml:"ports"`
	// Cards are the VM's network cards in the guest's order, in place of
	// networks, bridge, mac and ip.
	Cards []Card `toml:"cards"`
	// derived marks the cards whose MAC Load derived.
	derived []bool
	// LogConsole copies the VM's console to the host's journal, so a failed
	// boot can be read afterwards.
	LogConsole bool `toml:"log_console"`
	TPM        bool `toml:"tpm"`
	SecureBoot bool `toml:"secure_boot"`
	// Firmware is what the VM boots with: uefi (the default) or bios.
	Firmware string `toml:"firmware"`
	// Console is "serial" for a VM whose console is its first serial port
	// (ttyS0) rather than a virtio console (hvc0); empty for virtio.
	Console string `toml:"console"`
	// Display is "vnc" for a VM with a graphics card whose screen QEMU
	// serves as VNC on a socket only root may open; empty for none.
	Display string `toml:"display"`
	// SMBIOS is what the VM's firmware says the machine is, in place of
	// QEMU's own.
	SMBIOS SMBIOS `toml:"smbios"`
	// SecureBootVars is a file of firmware variables that holds the
	// operator's own Secure Boot keys.
	SecureBootVars string `toml:"secure_boot_vars"`
	// SecureBootVarsSum is a sum of that file's content; set by Load.
	SecureBootVarsSum string `toml:"-"`
	// Ephemeral makes every start begin from the VM's disk as it stands: what
	// the guest writes is thrown away when the VM stops.
	Ephemeral bool `toml:"ephemeral"`
	// MaxUptime is the longest an ephemeral VM runs from one start.
	MaxUptime Duration `toml:"max_uptime"`
	// HealthyStatus is the status an ephemeral VM's guest reports once it
	// is in working order.
	HealthyStatus string `toml:"healthy_status"`
	// Data is the size of a second disk that outlives the first: it is kept
	// when the VM's disk is rebuilt, and when the VM is ephemeral.
	Data   Size   `toml:"data"`
	Inject Inject `toml:"inject"`
	// Install is how the image is put on the VM's disk.
	Install Install `toml:"install"`
}

// Who takes a VM that keeps its disk to its image when the tag has moved: the
// guest itself, with bootc, or `up`, with a new disk.
const (
	UpgradeGuest   = "guest"
	UpgradeRebuild = "rebuild"

	DefaultUpgrade = UpgradeGuest
)

// GuestUpgrades reports whether a moved image is left to the guest. An
// ephemeral VM keeps no upgrade: it is given a new disk.
func (v VM) GuestUpgrades() bool {
	return v.Image != "" && !v.Ephemeral && cmp.Or(v.Upgrade, DefaultUpgrade) == UpgradeGuest
}

// SMBIOS holds the system information (type 1) a guest reads as
// /sys/class/dmi/id. A field left empty stays QEMU's.
type SMBIOS struct {
	Manufacturer string `toml:"manufacturer" json:"manufacturer,omitempty"`
	Product      string `toml:"product" json:"product,omitempty"`
	Version      string `toml:"version" json:"version,omitempty"`
	Serial       string `toml:"serial" json:"serial,omitempty"`
	SKU          string `toml:"sku" json:"sku,omitempty"`
	Family       string `toml:"family" json:"family,omitempty"`
}

// Fields are the fields that are set, by QEMU's names for them, which are
// the spec's too.
func (s SMBIOS) Fields() [][2]string {
	var out [][2]string
	for _, f := range [][2]string{
		{"manufacturer", s.Manufacturer}, {"product", s.Product}, {"version", s.Version},
		{"serial", s.Serial}, {"sku", s.SKU}, {"family", s.Family},
	} {
		if f[1] != "" {
			out = append(out, f)
		}
	}
	return out
}

// validate refuses what would not survive the unit file, vmspawn's splitting
// of its extra arguments and QEMU's option syntax.
func (s SMBIOS) validate() []error {
	var errs []error
	for _, f := range s.Fields() {
		if len(f[1]) > 64 || strings.TrimSpace(f[1]) != f[1] ||
			strings.ContainsFunc(f[1], func(r rune) bool { return r < ' ' || r > '~' || strings.ContainsRune("\"'\\,", r) }) {
			errs = append(errs, fmt.Errorf("smbios.%s %q: must be at most 64 printable ASCII characters, with no quote, backslash or comma and no space at either end", f[0], f[1]))
		}
	}
	return errs
}

// Install holds options for `bootc install`.
type Install struct {
	// Filesystem of the root: xfs (the default), ext4 or btrfs.
	Filesystem string `toml:"filesystem"`
	// Bootloader is grub or systemd.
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
		// One argument each: a space or quote would split or join arguments on
		// the kernel command line.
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
	RootSSHKeys []string `toml:"root_ssh_keys"`
	// ConsoleAutologin logs root in on the VM's console without a password,
	// for images that ship with no way to log in.
	ConsoleAutologin bool `toml:"console_autologin"`
	// RebootOnPanic makes the guest reboot ten seconds after a kernel panic.
	RebootOnPanic bool `toml:"reboot_on_panic"`
	// Credentials maps a systemd credential's name to the host file that
	// holds its value.
	Credentials map[string]string `toml:"credentials"`
	// CredentialCommands maps a credential's name to a command the host runs
	// before every start of the VM.
	CredentialCommands map[string][]string `toml:"credential_commands"`
	// CredentialEnv is added to the credential commands' otherwise bare
	// environment.
	CredentialEnv map[string]string `toml:"credential_env"`
	// Secrets maps a name to a file encrypted with systemd-creds.
	Secrets map[string]string `toml:"secrets"`
	// Files maps a guest path to a host file written there at every boot by the
	// guest's systemd-tmpfiles.
	Files map[string]string `toml:"files"`
}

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

var ownCredentials = map[string]string{
	"ssh.authorized_keys.root": "inject.root_ssh_keys",
	"system.hostname":          "inject.hostname",
	"sysctl.extra":             "inject.reboot_on_panic",
	"systemd.unit-dropin.serial-getty@hvc0.service": "inject.console_autologin",
}

const nameRule = `must start with a letter and use only a-z, 0-9 and "-", at most 24 characters`

// Load reads, defaults and validates a spec file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(string(data), filepath.Dir(path))
}

// LoadPortable is Load for a spec that is to run on another host: the files
// it names are not looked at, but for SSH keys, which are read, and nothing
// is taken from this host. Relative paths start from baseDir on that host, or
// if it is empty from the spec's directory here. notes are what of each
// resource, by ID, or of auth_file that host may see otherwise.
func LoadPortable(path, baseDir string) (c *Config, notes map[string][]Note, err error) {
	data, err := os.ReadFile(path) //nolint:gosec // the spec the user named
	if err != nil {
		return nil, nil, err
	}
	b := base{dir: filepath.Dir(path), target: baseDir, portable: true, notes: map[string][]Note{}}
	c, err = parse(string(data), b)
	return c, b.notes, err
}

// Note is something in a spec that depends on where it is read.
type Note struct {
	// Path is the path it is about, if it is about one: relative, or one
	// that starts with "~".
	Path string
	Text string
	// Unknown is whether where Path leads could not be told at all.
	Unknown bool
}

// base is what a spec's paths start from.
type base struct {
	dir string
	// target is where relative paths start on the host the spec is for, if
	// that is given.
	target string
	// portable is whether the spec is for another host, and notes are what
	// is found, under the name who.
	portable bool
	who      string
	notes    map[string][]Note
}

func (b base) of(who string) base {
	b.who = who
	return b
}

func (b base) note(n Note) {
	if b.notes != nil {
		b.notes[b.who] = append(b.notes[b.who], n)
	}
}

// path is the full path of a file the spec names, on the host it is for.
func (b base) path(entry string) (string, error) {
	home := inHome(entry)
	if b.target != "" && !home && !filepath.IsAbs(entry) {
		return filepath.Join(b.target, entry), nil
	}
	path, err := b.local(entry)
	if err != nil && b.portable && home {
		b.note(Note{Path: entry, Unknown: true, Text: entry + ": " + err.Error()})
		return filepath.Join("/", entry), nil
	}
	if err == nil && !filepath.IsAbs(entry) {
		b.note(Note{Path: entry, Text: fmt.Sprintf("%s is %s on the host, as it is here: give its full path there if that is another", entry, path)})
	}
	return path, err
}

// unused is path for a file that a spec for another host has no use for.
func (b base) unused(entry string) (string, error) {
	if b.portable {
		return filepath.Join("/", entry), nil
	}
	return b.local(entry)
}

// local is path for a file that only this host reads.
func (b base) local(entry string) (string, error) {
	path, err := expandHome(entry)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(b.dir, path)
	}
	return filepath.Abs(path)
}

// Parse is Load on in-memory TOML; baseDir resolves relative key paths.
func Parse(data, baseDir string) (*Config, error) {
	return parse(data, base{dir: baseDir})
}

func parse(data string, b base) (*Config, error) {
	var c Config
	md, err := toml.Decode(data, &c)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, k := range md.Undecoded() {
		errs = append(errs, fmt.Errorf("unknown key %q", k.String()))
	}
	// Every key was checked above, where it is written: the VMs made of
	// templates only have keys from those two places.
	if usesTemplates(&c) {
		if terrs := templateErrors(&c); len(terrs) > 0 {
			return nil, errors.Join(append(errs, terrs...)...)
		}
		expanded, err := expandTemplates(data)
		if err != nil {
			return nil, errors.Join(append(errs, err)...)
		}
		c = Config{}
		if _, err := toml.Decode(expanded, &c); err != nil {
			return nil, fmt.Errorf("the spec with its templates filled in: %w", err)
		}
		// Each template was found above, so none can be left.
		left := func(at string, vms map[string]VM) error {
			for _, name := range slices.Sorted(maps.Keys(vms)) {
				if t := vms[name].Template; t != "" {
					return fmt.Errorf("%s.%s: template %q was not filled in", at, name, t)
				}
			}
			return nil
		}
		if err := left("vm", c.VMs); err != nil {
			return nil, err
		}
		for _, env := range slices.Sorted(maps.Keys(c.Envs)) {
			if err := left("env."+env+".vm", c.Envs[env].VMs); err != nil {
				return nil, err
			}
		}
	}

	// No "-" in a project: "lab" + "b-web" and "lab-b" + "web" would give the
	// same unit name.
	if !projectRe.MatchString(c.Project) {
		errs = append(errs, fmt.Errorf("project %q: must start with a letter and use only a-z and 0-9, at most 24 characters", c.Project))
	}
	// Projects keep their data beside the disk cache, which has this name.
	if c.Project == "images" {
		errs = append(errs, errors.New(`project "images": the name is reserved`))
	}

	if c.AuthFile != "" {
		path, err := b.of("auth_file").path(c.AuthFile)
		if err != nil {
			errs = append(errs, fmt.Errorf("auth_file: %w", err))
		}
		c.AuthFile = path
	}

	errs = append(errs, c.expandEnvs()...)
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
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

	for _, name := range slices.Sorted(maps.Keys(c.VMs)) {
		v := c.VMs[name]
		if !nameRe.MatchString(name) {
			errs = append(errs, fmt.Errorf("vm.%s: name "+nameRule, name))
		}
		// The VM's name ends its machine's, and systemd takes no machine
		// name that ends so: the VM would be built and then never start.
		if strings.HasSuffix(name, "-") {
			errs = append(errs, fmt.Errorf(`vm.%s: name must not end with "-"`, name))
		}
		if n := len(c.Project) + len(name); v.Ephemeral && n > maxEphemeralLen {
			errs = append(errs, fmt.Errorf("vm.%s: project and VM name together are %d characters; an ephemeral VM allows %d",
				name, n, maxEphemeralLen))
		}
		for _, err := range v.validate(c.Networks, b.of("vm."+name)) {
			errs = append(errs, fmt.Errorf("vm.%s: %w", name, err))
		}
		salted := !b.portable
		v.ExtraMACs = nil
		if len(v.Cards) > 0 {
			// The first card's address is salted when any card is on the
			// host's bridge, as it was with bridge, so a spec moved to cards
			// keeps it.
			anyBridge := slices.ContainsFunc(v.Cards, func(c Card) bool { return c.Bridge != "" })
			v.derived = make([]bool, len(v.Cards))
			for i, card := range v.Cards {
				if card.MAC == "" {
					v.Cards[i].MAC = cardMAC(c.Project, name, i, card, salted && (card.Bridge != "" || i == 0 && anyBridge))
					if card.Bridge != "" {
						b.of("vm."+name).sameMAC("bridge "+card.Bridge, v.Cards[i].MAC, "give the card a mac")
					}
					v.derived[i] = true
				}
			}
			c.VMs[name] = v
			continue
		}
		if v.MAC == "" && v.connected() {
			v.MAC = cardMAC(c.Project, name, 0, Card{}, salted && v.Bridge != "")
			if v.Bridge != "" && len(v.Networks) == 0 {
				b.of("vm."+name).sameMAC("bridge "+v.Bridge, v.MAC, "give the VM a mac")
			}
		}
		if cards := v.NetCards(); len(cards) > 1 {
			for i, card := range cards[1:] {
				v.ExtraMACs = append(v.ExtraMACs, cardMAC(c.Project, name, i+1, card, salted && card.Bridge != ""))
				if card.Bridge != "" {
					b.of("vm."+name).sameMAC("bridge "+card.Bridge, v.ExtraMACs[i], "give it cards, and that one a mac")
				}
			}
		}
		c.VMs[name] = v
	}
	for _, name := range slices.Sorted(maps.Keys(c.Containers)) {
		ct := c.Containers[name]
		if !nameRe.MatchString(name) || strings.HasSuffix(name, "-") {
			errs = append(errs, fmt.Errorf("container.%s: name "+nameRule+", and not ending in \"-\"", name))
		}
		if _, ok := c.VMs[name]; ok {
			errs = append(errs, fmt.Errorf("container.%s: vm.%s has the name: a VM and a container are told apart by name, as machines", name, name))
		}
		for _, err := range ct.validate(c.Networks, b.of("container."+name)) {
			errs = append(errs, fmt.Errorf("container.%s: %w", name, err))
		}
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
			host := ""
			if !b.portable {
				host = hostID()
			}
			ct.HostMAC = deriveMAC(c.Project, name+" card "+kind+" "+parent, host)
			b.of("container."+name).sameMAC(kind+" "+parent, ct.HostMAC, "change it in the drop-in of one")
		}
		c.Containers[name] = ct
	}
	errs = append(errs, addressClashes(c.VMs, c.Containers)...)
	errs = append(errs, hostLinkClashes(c.VMs, c.Containers)...)
	errs = append(errs, portClashes(c.VMs, c.Containers)...)
	errs = append(errs, tooManyPorts(c.VMs, c.Containers)...)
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

// dependencyErrors reports unknown, repeated, self and cyclic depends_on
// entries.
func dependencyErrors(deps map[string][]string, kinds map[string]string) []error {
	var errs []error
	sound := true
	for _, name := range slices.Sorted(maps.Keys(deps)) {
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
	for _, name := range slices.Sorted(maps.Keys(deps)) {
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
	if n.Mode != ModeNAT && n.Mode != ModeRouted && n.Mode != ModeIsolated && n.Mode != ModeSwitch {
		return fmt.Errorf("mode %q: want %q, %q, %q or %q", n.Mode, ModeNAT, ModeRouted, ModeIsolated, ModeSwitch)
	}
	if err := n.checkBlock(); err != nil {
		return err
	}
	if n.Mode == ModeSwitch {
		switch {
		case n.Subnet != "":
			return errors.New(`subnet: a switch has none; the guests use whatever addresses they are given`)
		case n.IsolateGuests:
			return errors.New(`isolate_guests: a switch has no guard to keep guests apart`)
		case n.DefaultRoute != nil:
			return errors.New(`default_route: a switch serves no DHCP`)
		}
		return nil
	}
	if n.Mode == ModeIsolated && n.DefaultRoute != nil {
		return errors.New(`default_route: an isolated network gives no default route already`)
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
	names := slices.Sorted(maps.Keys(nets))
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

func (v *VM) validate(nets map[string]Network, b base) []error {
	var errs []error
	switch {
	case v.UKI != "" && (v.Image != "" || v.DiskFrom != "" || v.DiskImport != ""):
		errs = append(errs, errors.New("uki: a VM boots a UKI in place of a disk, so not with image, disk_from or disk_import"))
	case v.UKI != "":
		path, sum, err := resolveUKI(v.UKI, b)
		if err != nil {
			errs = append(errs, fmt.Errorf("uki: %w", err))
		}
		v.UKI, v.UKISum = path, sum
		for _, bad := range []struct {
			set  bool
			what string
		}{
			{v.Disk != 0, "disk"},
			{v.Install.Filesystem != "" || v.Install.Bootloader != "" || v.Install.Composefs || len(v.Install.KernelArgs) > 0, "install"},
			{v.Ephemeral, "ephemeral"},
			{v.Firmware == "bios", `firmware = "bios"`},
		} {
			if bad.set {
				errs = append(errs, fmt.Errorf("%s: is not for a VM with uki, which has no disk and boots under UEFI", bad.what))
			}
		}
	case v.DiskImport != "" && (v.Image != "" || v.DiskFrom != ""):
		errs = append(errs, errors.New("disk_import: a VM's disk is made from one of image, disk_from and disk_import"))
	case v.DiskImport != "":
		if !importRe.MatchString(v.DiskImport) {
			errs = append(errs, fmt.Errorf("disk_import %q: want sha256: and 64 lower-case hex digits, as spawnah import prints", v.DiskImport))
		}
		if in := v.Install; in.Filesystem != "" || in.Bootloader != "" || in.Composefs || len(in.KernelArgs) > 0 {
			errs = append(errs, errors.New("install: is how an image is put on a disk, and a VM with disk_import has no image"))
		}
	case v.Image != "" && v.DiskFrom != "":
		errs = append(errs, errors.New("disk_from: a VM's disk is made from an image or from a disk file, not both"))
	case v.DiskFrom != "":
		path, err := resolveDiskFrom(v.DiskFrom, b)
		if err != nil {
			errs = append(errs, fmt.Errorf("disk_from: %w", err))
		}
		v.DiskFrom = path
		if in := v.Install; in.Filesystem != "" || in.Bootloader != "" || in.Composefs || len(in.KernelArgs) > 0 {
			errs = append(errs, errors.New("install: is how an image is put on a disk, and a VM with disk_from has no image"))
		}
	}
	if v.Image == "" && v.DiskFrom == "" && v.DiskImport == "" && v.UKI == "" {
		errs = append(errs, errors.New("image is required, or disk_from, disk_import or uki"))
	} else if v.Image == "" {
	} else if strings.ContainsAny(v.Image, " \t\n") {
		errs = append(errs, fmt.Errorf("image %q: contains whitespace", v.Image))
	} else if strings.HasPrefix(v.Image, "-") {
		errs = append(errs, fmt.Errorf("image %q: is not an image reference", v.Image))
	}
	switch {
	case v.Upgrade == "":
	case v.Upgrade != UpgradeGuest && v.Upgrade != UpgradeRebuild:
		errs = append(errs, fmt.Errorf("upgrade %q: want guest or rebuild", v.Upgrade))
	case v.Image == "":
		errs = append(errs, errors.New("upgrade: is for a VM made from an image, and this one has none"))
	case v.Upgrade == UpgradeGuest && v.Ephemeral:
		errs = append(errs, errors.New(`upgrade "guest": an ephemeral VM keeps nothing it upgrades; it is given a new disk when its image moves`))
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
	if v.Disk == 0 && v.UKI == "" {
		v.Disk = 10 * GiB
	}
	if v.Disk < 4*GiB && v.UKI == "" {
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
	if v.Console != "" && v.Console != "virtio" && v.Console != "serial" {
		errs = append(errs, fmt.Errorf("console %q: want virtio or serial", v.Console))
	}
	if v.Console == "virtio" {
		v.Console = ""
	}
	if v.Display != "" && v.Display != "vnc" {
		errs = append(errs, fmt.Errorf("display %q: want vnc, or leave it out for none", v.Display))
	}
	switch {
	case v.SecureBootVars == "":
	case v.Firmware == "bios":
		errs = append(errs, errors.New(`secure_boot_vars: is not for a VM with firmware "bios", which has no Secure Boot`))
	case !v.SecureBoot:
		errs = append(errs, errors.New("secure_boot_vars: is for a VM with secure_boot = true"))
	default:
		path, sum, err := resolveVars(v.SecureBootVars, b)
		if err != nil {
			errs = append(errs, fmt.Errorf("secure_boot_vars: %w", err))
		}
		v.SecureBootVars, v.SecureBootVarsSum = path, sum
	}
	if len(v.Cards) > 0 {
		errs = append(errs, v.validateCards(nets)...)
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
	errs = append(errs, v.SMBIOS.validate()...)
	if v.IP != "" && (v.Bridge == "" || len(v.Networks) > 0) {
		errs = append(errs, v.validateIP(nets)...)
	}
	ports, perrs := checkPorts(v.Ports, v.portNetwork(), nets)
	v.Ports, errs = ports, append(errs, perrs...)
	if h := v.Inject.Hostname; h != "" && !hostnameRe.MatchString(h) {
		errs = append(errs, fmt.Errorf("inject.hostname %q: not a valid hostname", h))
	}
	keys := make([]string, 0, len(v.Inject.RootSSHKeys))
	for _, k := range v.Inject.RootSSHKeys {
		key, err := resolveKey(k, b)
		if err != nil {
			errs = append(errs, fmt.Errorf("inject.root_ssh_keys: %w", err))
			continue
		}
		keys = append(keys, key)
	}
	v.Inject.RootSSHKeys = keys
	for _, name := range slices.Sorted(maps.Keys(v.Inject.Credentials)) {
		path, err := resolveCredential(name, v.Inject.Credentials[name], b.path, b)
		if err != nil {
			errs = append(errs, fmt.Errorf("inject.credentials: %w", err))
			continue
		}
		v.Inject.Credentials[name] = path
	}
	for _, name := range slices.Sorted(maps.Keys(v.Inject.CredentialCommands)) {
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
	for _, name := range slices.Sorted(maps.Keys(v.Inject.Secrets)) {
		path, err := resolveCredential(name, v.Inject.Secrets[name], b.unused, b)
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
		for _, name := range slices.Sorted(maps.Keys(table)) {
			encrypted := strings.HasSuffix(table[name], ".cred") || table[name] == v.Inject.Secrets[name]
			if encrypted && strings.ContainsAny(table[name], " \t%") {
				errs = append(errs, fmt.Errorf(`%q: the path of an encrypted file must not contain a space or "%%"`, name))
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(v.Inject.CredentialEnv)) {
		switch value := v.Inject.CredentialEnv[name]; {
		case !envRe.MatchString(name):
			errs = append(errs, fmt.Errorf("inject.credential_env: %q: not a variable's name", name))
		case strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r == 0x7f }):
			errs = append(errs, fmt.Errorf("inject.credential_env: %q: the value contains a control character", name))
		}
	}
	errs = append(errs, v.resolveFiles(b)...)
	if len(v.Inject.CredentialEnv) > 0 && len(v.Inject.CredentialCommands) == 0 {
		errs = append(errs, errors.New("inject.credential_env: the VM has no inject.credential_commands to give it to"))
	}
	return errs
}

const tmpfilesCred = "tmpfiles.extra" //nolint:gosec // a credential's name, not a secret

func (v *VM) resolveFiles(b base) []error {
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
	guests := slices.Sorted(maps.Keys(v.Inject.Files))
	for i, guest := range guests {
		// The path goes on a line of systemd-tmpfiles', which splits at
		// spaces and expands "%" and backslashes.
		if !strings.HasPrefix(guest, "/") || path.Clean(guest) != guest || guest == "/" ||
			strings.ContainsFunc(guest, func(r rune) bool { return r <= ' ' || r >= 0x7f || strings.ContainsRune(`"'\%`, r) }) {
			errs = append(errs, fmt.Errorf("inject.files: %q: a full path in the guest, in plain characters with no spaces, quotes, \"%%\" or \"..\"", guest))
			continue
		}
		// Sorted, one inside another comes right after it.
		if i+1 < len(guests) && strings.HasPrefix(guests[i+1], guest+"/") {
			errs = append(errs, fmt.Errorf("inject.files: %q is inside %q, which is a file", guests[i+1], guest))
		}
		from, err := b.unused(v.Inject.Files[guest])
		if v.Inject.Files[guest] == "" {
			err = errors.New("needs the path of a file")
		}
		// The path goes on the VM's unit's command line as it is.
		if err == nil && strings.ContainsFunc(from, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			err = errors.New("the path contains a control character")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("inject.files: %q: %w", guest, err))
			continue
		}
		v.Inject.Files[guest] = from
	}
	return errs
}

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

func resolveCredential(name, entry string, resolve func(string) (string, error), b base) (string, error) {
	if err := checkCredentialName(name); err != nil {
		return "", err
	}
	if entry == "" {
		return "", fmt.Errorf("%q: needs the path of a file", name)
	}
	path, err := resolve(entry)
	if err != nil {
		return "", err
	}
	// Resolved through symlinks, so /home and /var/home give the same setting.
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil && !b.portable {
		path = filepath.Join(dir, filepath.Base(path))
	}
	// The path goes on a unit's command line as it is.
	if strings.ContainsFunc(path, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", fmt.Errorf("%q: the path contains a control character", name)
	}
	return path, nil
}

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

// maxNetworks and maxCards: the cards fill PCI devices 0x0c to 0x0e, eight
// to a device, below vmspawn's own at 0x10.
const maxNetworks = 16

const maxCards = 20

// Card is one of a VM's network cards: on one of the spec's networks, or on
// a bridge of the host's.
type Card struct {
	Network string `toml:"network"`
	Bridge  string `toml:"bridge"`
	// MAC is derived from the names when the spec gives none; set by Load.
	MAC string `toml:"mac"`
	// IP is the address the card's network always leases to it.
	IP string `toml:"ip"`
}

// NetCards are the VM's network cards in the order the guest is given them,
// each with its MAC once loaded: cards as listed, or else the spec's
// networks as listed, then the host's bridge.
func (v VM) NetCards() []Card {
	if len(v.Cards) > 0 {
		return v.Cards
	}
	var out []Card
	for _, n := range v.Networks {
		out = append(out, Card{Network: n})
	}
	if v.Bridge != "" {
		out = append(out, Card{Bridge: v.Bridge})
	}
	for i := range out {
		switch {
		case i == 0:
			out[i].MAC = v.MAC
			if out[i].Network != "" {
				out[i].IP = v.IP
			}
		case i-1 < len(v.ExtraMACs):
			out[i].MAC = v.ExtraMACs[i-1]
		}
	}
	return out
}

// sameMAC notes an address that every host given the spec would use.
func (b base) sameMAC(on, mac, fix string) {
	b.note(Note{Text: fmt.Sprintf("its address on %s is %s on every host these files go to: for two on one network, %s", on, mac, fix)})
}

// cardMAC is a card's address when the spec gives none. One salted with the
// host is for a host's bridge, likely on a network other hosts are on: the
// same spec on two of them must not give one address.
func cardMAC(project, vm string, i int, card Card, salted bool) string {
	host := ""
	if salted {
		host = hostID()
	}
	if i == 0 {
		return deriveMAC(project, vm, host)
	}
	return deriveMAC(project, vm+" card "+card.Network+card.Bridge, host)
}

func (v *VM) validateCards(nets map[string]Network) []error {
	var errs []error
	if len(v.Networks) > 0 || v.Bridge != "" || v.MAC != "" || v.IP != "" {
		errs = append(errs, errors.New("cards: in place of networks, bridge, mac and ip; use one or the other"))
	}
	if len(v.Cards) > maxCards {
		errs = append(errs, fmt.Errorf("cards: at most %d", maxCards))
	}
	var networks []string
	for i, card := range v.Cards {
		where := fmt.Sprintf("cards[%d]", i)
		switch {
		case (card.Network == "") == (card.Bridge == ""):
			errs = append(errs, fmt.Errorf("%s: give network or bridge, one of them", where))
		case card.Network != "":
			networks = append(networks, card.Network)
		case !bridgeRe.MatchString(card.Bridge):
			errs = append(errs, fmt.Errorf("%s: bridge %q: not an interface name", where, card.Bridge))
		case strings.HasPrefix(card.Bridge, "sp-"):
			errs = append(errs, fmt.Errorf(`%s: bridge %q: names starting "sp-" are spawnah's own networks; use network for one of this spec's`, where, card.Bridge))
		case slices.ContainsFunc(v.Cards[:i], func(c Card) bool { return c.Bridge == card.Bridge }):
			errs = append(errs, fmt.Errorf("%s: bridge %q listed twice", where, card.Bridge))
		}
		if card.MAC != "" {
			mac, err := checkMAC(card.MAC)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", where, err))
			}
			v.Cards[i].MAC = mac
		}
		switch {
		case card.IP == "":
		case card.Network == "":
			errs = append(errs, fmt.Errorf("%s: ip: spawnah gives out no addresses on a bridge of the host's; reserve it where that network's addresses come from", where))
		default:
			ip, err := checkIP(card.IP, card.Network, nets)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", where, err))
			}
			v.Cards[i].IP = ip
		}
	}
	for _, err := range checkNetworks(networks, nets) {
		errs = append(errs, fmt.Errorf("cards: %w", err))
	}
	return errs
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

func labelErrors(labels map[string]string) []error {
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		if !labelKeyRe.MatchString(key) {
			errs = append(errs, fmt.Errorf("labels: %q: a key starts with a letter and has only a-z, 0-9, \"_\", \".\" and \"-\", at most 63 characters", key))
		}
		if !labelValueRe.MatchString(labels[key]) {
			errs = append(errs, fmt.Errorf("labels.%s = %q: a value is 1 to 63 of a-z, A-Z, 0-9, \"_\", \".\" and \"-\"", key, labels[key]))
		}
	}
	return errs
}

func (v *VM) connected() bool { return len(v.Networks) > 0 || v.Bridge != "" || len(v.Cards) > 0 }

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

func checkIP(s, network string, nets map[string]Network) (string, error) {
	ip, err := netip.ParseAddr(s)
	if err != nil || !ip.Is4() {
		return s, fmt.Errorf("ip %q: not an IPv4 address", s)
	}
	n, ok := nets[network]
	if ok && n.Mode == ModeSwitch {
		return ip.String(), fmt.Errorf("ip %s: network %s is a switch, and spawnah gives out no addresses on it", ip, network)
	}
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

var hostID = func() string {
	id, err := os.ReadFile("/etc/machine-id")
	if err != nil {
		return ""
	}
	return " on " + strings.TrimSpace(string(id))
}

// deriveMAC is a stable, locally administered MAC, so a lease can be found and
// reserved without asking the guest.
func deriveMAC(project, vm, host string) string {
	sum := sha256.Sum256([]byte("spawnah vm " + project + "/" + vm + host))
	mac := net.HardwareAddr(sum[:6])
	mac[0] = mac[0]&0xfe | 0x02 // unicast, locally administered
	return mac.String()
}

func addressClashes(vms map[string]VM, cts map[string]Container) []error {
	type cards struct {
		who      string
		mac, ip  string
		extra    []string
		networks []string
	}
	var all []cards
	for _, name := range slices.Sorted(maps.Keys(vms)) {
		v := vms[name]
		if len(v.Cards) == 0 {
			all = append(all, cards{"vm." + name, v.MAC, v.IP, v.ExtraMACs, v.Networks})
			continue
		}
		for i, card := range v.Cards {
			c := cards{who: "vm." + name, mac: card.MAC, ip: card.IP}
			if i < len(v.derived) && v.derived[i] {
				c.mac, c.extra = "", []string{card.MAC}
			}
			if card.Network != "" {
				c.networks = []string{card.Network}
			}
			all = append(all, c)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cts)) {
		ct := cts[name]
		extra := ct.ExtraMACs
		if ct.HostMAC != "" {
			extra = append(slices.Clone(extra), ct.HostMAC)
		}
		all = append(all, cards{"container." + name, ct.MAC, ct.IP, extra, ct.Networks})
	}
	var errs []error
	macs, ips := map[string]string{}, map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(cts)) {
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

func resolveDiskFrom(entry string, b base) (string, error) {
	path, err := b.path(entry)
	if err != nil {
		return "", err
	}
	// The path goes on a command line.
	if strings.ContainsFunc(path, func(r rune) bool { return r <= ' ' || r >= 0x7f || strings.ContainsRune(`"'\\%$,`, r) }) {
		return "", fmt.Errorf("%q: a path in plain characters with no spaces, quotes or commas", path)
	}
	if b.portable {
		return path, nil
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

// resolveUKI is the full path of the UKI a VM boots, and a sum of its
// content, so that a new one is a change to the VM.
func resolveUKI(entry string, b base) (path, sum string, err error) {
	if path, err = resolveDiskFrom(entry, b); err != nil || b.portable {
		return path, "", err
	}
	f, err := os.Open(path) //nolint:gosec // the spec names the file
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	head := make([]byte, 2)
	if _, err := io.ReadFull(f, head); err != nil || string(head) != "MZ" {
		return "", "", fmt.Errorf("%s: not an EFI program", path)
	}
	h := sha256.New()
	h.Write(head)
	if _, err := io.Copy(h, f); err != nil {
		return "", "", err
	}
	return path, fmt.Sprintf("%x", h.Sum(nil)), nil
}

var importRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// maxVars is more than any firmware's variables take: OVMF's are 528 KiB.
const maxVars = 64 << 20

func resolveVars(entry string, b base) (path, sum string, err error) {
	if path, err = b.path(entry); err != nil {
		return "", "", err
	}
	// The path goes on a command line in the VM's unit.
	if strings.ContainsFunc(path, func(r rune) bool { return r <= ' ' || r >= 0x7f || strings.ContainsRune(`"'\%$`, r) }) {
		return "", "", fmt.Errorf("%q: a path in plain characters with no spaces or quotes", path)
	}
	if b.portable {
		return path, "", nil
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

func resolveKey(entry string, b base) (string, error) {
	entry = strings.TrimSpace(entry)
	if sshKeyRe.MatchString(entry) {
		return entry, nil
	}
	path, err := b.local(entry)
	if err != nil {
		return "", err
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

func inHome(path string) bool { return path == "~" || strings.HasPrefix(path, "~/") }

func expandHome(path string) (string, error) {
	if !inHome(path) {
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

// ValidName is whether name is one a spec may give a VM, a container or a
// network, as the project has it: an environment's included.
func ValidName(name string) bool { return nameRe.MatchString(name) }

// ValidProject is whether project is one a spec may give.
func ValidProject(project string) bool { return projectRe.MatchString(project) }
