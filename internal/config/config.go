// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package config parses and validates the spawnah TOML spec.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	ModeNAT      = "nat"
	ModeIsolated = "isolated"
)

// maxMachineLen is the longest "<project>-<vm>" whose tap name, "vt-" plus
// that, still fits in an interface name.
const maxMachineLen = 12

type Config struct {
	Project  string             `toml:"project"`
	Networks map[string]Network `toml:"network"`
	VMs      map[string]VM      `toml:"vm"`
}

type Network struct {
	Mode   string `toml:"mode"`
	Subnet string `toml:"subnet"`

	// Prefix is Subnet parsed; set by Load.
	Prefix netip.Prefix `toml:"-"`
}

type VM struct {
	Image      string   `toml:"image"`
	CPUs       int      `toml:"cpus"`
	Memory     Size     `toml:"memory"`
	Disk       Size     `toml:"disk"`
	Networks   []string `toml:"networks"`
	TPM        bool     `toml:"tpm"`
	SecureBoot bool     `toml:"secure_boot"`
	Inject     Inject   `toml:"inject"`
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
}

var (
	nameRe     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
	projectRe  = regexp.MustCompile(`^[a-z][a-z0-9]{0,23}$`)
	hostnameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	sshKeyRe   = regexp.MustCompile(`^(ssh-|ecdsa-|sk-)\S+ \S+`)
)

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
		// systemd-vmspawn names the VM's tap "vt-<project>-<vm>" and shortens
		// it unpredictably past the kernel's 15 characters, so the network
		// configuration could no longer match it.
		if n := len(c.Project) + 1 + len(name); len(v.Networks) > 0 && n > maxMachineLen {
			errs = append(errs, fmt.Errorf("vm.%s: project and VM name together are %d characters; a VM on a network allows %d",
				name, n-1, maxMachineLen-1))
		}
		for _, err := range v.validate(c.Networks, baseDir) {
			errs = append(errs, fmt.Errorf("vm.%s: %w", name, err))
		}
		c.VMs[name] = v
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &c, nil
}

func (n *Network) validate() error {
	if n.Mode == "" {
		n.Mode = ModeNAT
	}
	if n.Mode != ModeNAT && n.Mode != ModeIsolated {
		return fmt.Errorf("mode %q: want %q or %q", n.Mode, ModeNAT, ModeIsolated)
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
	if v.Image == "" {
		errs = append(errs, errors.New("image is required"))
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
	// systemd-vmspawn creates a single tap device per VM.
	if len(v.Networks) > 1 {
		errs = append(errs, errors.New("networks: only one network per VM is supported"))
	}
	for i, n := range v.Networks {
		if _, ok := nets[n]; !ok {
			errs = append(errs, fmt.Errorf("networks: %q is not a defined network", n))
		}
		if slices.Contains(v.Networks[:i], n) {
			errs = append(errs, fmt.Errorf("networks: %q listed twice", n))
		}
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
	return errs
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
