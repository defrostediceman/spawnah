// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package resource turns a validated spec into the concrete things spawnah
// manages on a host, with deterministic names and content hashes.
package resource

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/defrostediceman/spawnah/internal/config"
)

// netSchema and vmSchema are mixed into each Hash; bump one when the way that
// kind is realised changes. They are apart because updating a network restarts
// every VM on it. What systemd alone reads of a network's unit needs no bump:
// see unit.Retext.
const (
	netSchema = "2"
	vmSchema  = "3"
	// diskSchema is mixed into DiskHash: bumping it rebuilds every VM's disk and
	// loses its data.
	diskSchema = "1"
	// credSchema and ephemeralSchema apply only to VMs with credential commands
	// or that are ephemeral.
	credSchema      = "2"
	ephemeralSchema = "2"
	// cardSchema applies only to VMs with a network card: 2 puts each at a PCI
	// address of spawnah's.
	cardSchema = "2"
	// switchSchema applies only to switch networks: 1 names their owner.
	switchSchema = "1"
)

const (
	DataDir = "/var/lib/spawnah"
	UnitDir = "/etc/systemd/system"
)

type Kind string

const (
	KindNetwork Kind = "net"
	KindVM      Kind = "vm"
	// KindContainer is a program run under systemd-nspawn.
	KindContainer Kind = "ct"
)

type Resource struct {
	Project string
	Kind    Kind
	Name    string

	// Hash covers the whole spec. SameAs are hashes that earlier versions
	// gave the same spec, which a unit may still carry: one is no change.
	Hash     string
	SameAs   []string
	DiskHash string
	// ImageDigest (VMs only) is what the image's name stood for when it was
	// last looked up, if it could be.
	ImageDigest string
	// Base (VMs only) names the cached disk the VM's own was copied from, so
	// that pruning the cache can tell which disks are still some VM's.
	Base string

	Network   *Network
	VM        *VM
	Container *Container
}

type Network struct {
	Bridge  string       `json:"bridge"`
	Mode    string       `json:"mode"`
	Subnet  netip.Prefix `json:"subnet"`
	Gateway netip.Addr   `json:"gateway"`
	// IsolateGuests is omitted when off so that networks made before the
	// setting existed keep their hash, and are not restarted for it.
	IsolateGuests bool `json:"isolate_guests,omitempty"`
	// Block is what the guests may open no connection to, as the spec has it,
	// and omitted when there is nothing, likewise.
	Block []string `json:"block,omitempty"`
	// NoDefaultRoute is omitempty, so networks that give one keep their hash.
	NoDefaultRoute bool `json:"no_default_route,omitempty"`
	// Containers was set while a container was on the network, so that the
	// first one restarted it. Its daemon reads the containers on it as it does
	// VMs, so it no longer is; a unit written with it is the same network.
	Containers bool `json:"containers,omitempty"`
}

type VM struct {
	Machine string `json:"machine"`
	Image   string `json:"image"`
	// DiskImport is the digest of an imported disk file the VM's disk is a
	// copy of.
	DiskImport string `json:"disk_import,omitempty"`
	// DiskFrom is the disk file the VM's disk is a copy of, for one with no
	// image.
	DiskFrom string `json:"disk_from,omitempty"`
	// UKI is the unified kernel image a VM with no disk boots, and UKISum
	// its content's sum: a new one is a change, and a restart.
	UKI     string `json:"uki,omitempty"`
	UKISum  string `json:"uki_content,omitempty"`
	CPUs    int    `json:"cpus"`
	Memory  uint64 `json:"memory"`
	Disk    uint64 `json:"disk"`
	Network string `json:"network,omitempty"`
	Bridge  string `json:"bridge,omitempty"`
	// Restart is "always" or "never"; empty for systemd's on-failure.
	Restart string `json:"restart,omitempty"`
	// Manual is a VM that is not started at boot or by `up`.
	Manual bool `json:"manual,omitempty"`
	// DependsOn names the VMs and containers whose units are started before
	// this one's, and After is their units' names.
	DependsOn []string `json:"depends_on,omitempty"`
	// DependsOnContainers are those of DependsOn that are containers, so a
	// change of kind rewrites the unit; omitempty, so VMs keep their hash.
	DependsOnContainers []string `json:"depends_on_containers,omitempty"`
	After               []string `json:"-"`
	// HostBridge is a bridge the host owns that the VM joins instead of one
	// of the spec's networks.
	HostBridge string `json:"host_bridge,omitempty"`
	// NICs are the VM's network cards after the first; omitempty, so VMs
	// with one card keep their hash.
	NICs []NIC `json:"nics,omitempty"`
	// MAC is set for every VM with a network card: the spec's, or one
	// derived from the project and VM names.
	MAC string `json:"mac,omitempty"`
	IP  string `json:"ip,omitempty"`
	// Ports are the ports of the host's published for it, which its network's
	// daemon reads from here. They are no part of its hash: see PortsDiffer.
	Ports      []string `json:"ports,omitempty"`
	TPM        bool     `json:"tpm"`
	SecureBoot bool     `json:"secure_boot"`
	// SecureBootVars is the file the VM's firmware variables start from, and
	// SecureBootVarsSum its sum.
	SecureBootVars    string `json:"secure_boot_vars,omitempty"`
	SecureBootVarsSum string `json:"secure_boot_vars_content,omitempty"`
	// Firmware is "bios" for a VM that boots with one; empty for UEFI.
	Firmware string `json:"firmware,omitempty"`
	// Console is "serial" for a VM whose console is its first serial port.
	Console string `json:"console,omitempty"`
	// Display is "vnc" for a VM whose screen is served over VNC.
	Display string `json:"display,omitempty"`
	// SMBIOS is nil for a VM that keeps QEMU's, so that it keeps its hash.
	SMBIOS      *config.SMBIOS `json:"smbios,omitempty"`
	Hostname    string         `json:"hostname,omitempty"`
	RootSSHKeys []string       `json:"root_ssh_keys,omitempty"`
	// ConsoleAutologin is omitted when off so that VMs made before the
	// setting existed keep their hash.
	ConsoleAutologin bool `json:"console_autologin,omitempty"`
	RebootOnPanic    bool `json:"reboot_on_panic,omitempty"`
	LogConsole       bool `json:"log_console,omitempty"`
	Ephemeral        bool `json:"ephemeral,omitempty"`
	// MaxUptime is how many seconds an ephemeral VM may run from one start;
	// zero for no limit.
	MaxUptime uint64 `json:"max_uptime,omitempty"`
	// HealthyStatus is what the guest reports when it is in working order;
	// empty for a VM that is not held to it.
	HealthyStatus string `json:"healthy_status,omitempty"`
	// Install is nil when the image is installed the default way, so that
	// VMs made before the options existed keep their hashes.
	Install *Install `json:"install,omitempty"`
	// Data is the size of the VM's data disk; zero for none.
	Data uint64 `json:"data,omitempty"`
	// GuestUpgrades leaves a moved image to the guest. Only a plan reads it:
	// it is in neither the hash nor the unit, so changing it changes no VM.
	GuestUpgrades bool `json:"-"`
	// Credentials maps a credential's name to the host file it is loaded
	// from at each start.
	Credentials map[string]string `json:"credentials,omitempty"`
	// Files maps a path in the guest to the host file written there at each
	// boot, read at each start.
	Files map[string]string `json:"files,omitempty"`
	// CredentialCommands maps a credential's name to the command whose
	// output is its value, run before each start.
	CredentialCommands map[string][]string `json:"credential_commands,omitempty"`
	// CredentialEnv is added to those commands' environment.
	CredentialEnv map[string]string `json:"credential_env,omitempty"`
	// Secrets maps a name to the encrypted file systemd decrypts for those
	// commands.
	Secrets map[string]string `json:"secrets,omitempty"`
}

// DiskHash covers what the VM's disk is made from.
func (v *VM) DiskHash() string {
	return hash(diskSchema, struct {
		Image      string
		Disk       uint64
		Install    *Install `json:",omitempty"`
		DiskFrom   string   `json:",omitempty"`
		DiskImport string   `json:",omitempty"`
		// Which UKI is not: a VM that boots one has no disk.
		UKI bool `json:",omitempty"`
	}{v.Image, v.Disk, v.Install, v.DiskFrom, v.DiskImport, v.UKI != ""})
}

// NIC is a network card of a VM beyond its first.
type NIC struct {
	Network    string `json:"network,omitempty"`
	Bridge     string `json:"bridge,omitempty"`
	HostBridge string `json:"host_bridge,omitempty"`
	MAC        string `json:"mac"`
	// IP is omitempty so that cards with none keep their VM's hash.
	IP  string `json:"ip,omitempty"`
	Tap string `json:"tap"`
	// Switch is a card on a network that gives out no addresses.
	Switch bool `json:"switch,omitempty"`
}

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

// ExtraTap is a stable host interface name, within 15 characters, for a VM's
// card beyond its first.
func ExtraTap(project, vm, card string) string {
	sum := sha256.Sum256([]byte(project + "/" + vm + "/" + card))
	return "vt-" + hex.EncodeToString(sum[:])[:10]
}

// Install is how `bootc install` is asked to put the image on the disk.
type Install struct {
	Filesystem string   `json:"filesystem,omitempty"`
	Bootloader string   `json:"bootloader,omitempty"`
	Composefs  bool     `json:"composefs,omitempty"`
	KernelArgs []string `json:"kernel_args,omitempty"`
}

// ID is how a resource is addressed in plans, such as "vm.web".
func (r Resource) ID() string {
	kind := "network"
	switch r.Kind {
	case KindVM:
		kind = "vm"
	case KindContainer:
		kind = "container"
	}
	return kind + "." + r.Name
}

// SpecJSON is the resource's spec on one line, recorded in its unit so that a
// later plan can say which settings differ.
func (r Resource) SpecJSON() string {
	var v any = r.VM
	switch r.Kind {
	case KindNetwork:
		v = r.Network
	case KindContainer:
		v = r.Container
	}
	data, err := json.Marshal(v)
	if err != nil {
		panic(err) // specs are plain data
	}
	return string(data)
}

// PortsDiffer reports whether the ports published for a guest are not those
// in spec, recorded in its unit. They are no part of its Hash, as they change
// nothing of how it runs: only its network's daemon reads them.
func (r Resource) PortsDiffer(spec string) bool {
	want, _, _ := r.Published()
	return !slices.Equal(want, PortsIn(spec))
}

// PortsIn are the ports in a guest's spec as its unit records it.
func PortsIn(spec string) []string {
	var have struct {
		Ports []string `json:"ports"`
	}
	if json.Unmarshal([]byte(spec), &have) != nil {
		return nil
	}
	return have.Ports
}

// PortNetwork is the network a VM's ports are published on, and the address
// they go to: those of its first card that has an ip.
func (v *VM) PortNetwork() (network, ip string) {
	if v.IP != "" {
		return v.Network, v.IP
	}
	for _, n := range v.NICs {
		if n.IP != "" {
			return n.Network, n.IP
		}
	}
	return "", ""
}

// Published are the guest's ports, the network they are published on and the
// address they go to.
func (r Resource) Published() (ports []string, network, ip string) {
	switch {
	case r.VM != nil:
		network, ip = r.VM.PortNetwork()
		return r.VM.Ports, network, ip
	case r.Container != nil:
		network, ip = r.Container.PortNetwork()
		return r.Container.Ports, network, ip
	}
	return nil, "", ""
}

// Cards are a VM's network cards, or a container's on the spec's networks, in
// the guest's order, each with its tap and its reserved address. A VM keeps its
// first card apart from the rest, and a container only its first's address.
func (r Resource) Cards() []NIC {
	var out []NIC
	switch {
	case r.VM != nil:
		if v := r.VM; v.Network != "" || v.HostBridge != "" {
			out = append(out, NIC{Network: v.Network, Bridge: v.Bridge, HostBridge: v.HostBridge,
				MAC: v.MAC, IP: v.IP, Tap: TapName(v.Machine)})
		}
		out = append(out, r.VM.NICs...)
	case r.Container != nil:
		out = slices.Clone(r.Container.NICs)
		if len(out) > 0 {
			out[0].IP = r.Container.IP
		}
	}
	return out
}

func (r Resource) UnitName() string { return UnitName(r.Project, r.Kind, r.Name) }

func UnitName(project string, kind Kind, name string) string {
	return fmt.Sprintf("spawnah-%s-%s-%s.service", project, kind, name)
}

// UnitGlob matches every unit name a project could own. Callers still check
// the Project recorded in the unit.
func UnitGlob(project string) string {
	return filepath.Join(UnitDir, fmt.Sprintf("spawnah-%s-*.service", project))
}

func ProjectDir(project string) string { return filepath.Join(DataDir, project) }

// VMDir holds a VM's disk, TPM state and credentials.
func VMDir(project, name string) string {
	return filepath.Join(ProjectDir(project), "vms", name)
}

// OverlayDir is where an ephemeral VM's throwaway writes are kept while it
// runs.
func OverlayDir(project, name string) string {
	return filepath.Join(VMDir(project, name), "run")
}

// StorageDir is where systemd's storage provider looks for the volumes
// vmspawn asks it for by name.
const StorageDir = "/var/lib/storage"

// DataVolume is the name vmspawn knows a VM's data disk by.
func DataVolume(project, vm string) string { return "spawnah-" + MachineName(project, vm) }

// DataPath is the file behind a VM's data disk.
func DataPath(project, vm string) string {
	return filepath.Join(StorageDir, DataVolume(project, vm)+".volume")
}

// NextDisk is where a disk waits for an ephemeral VM to change over to it at
// its next start.
func NextDisk(project, vm string) string {
	return filepath.Join(VMDir(project, vm), "disk.next")
}

// TroubleFile is where a VM with credential commands keeps a note of its
// trouble between starts.
func TroubleFile(project, vm string) string {
	return filepath.Join(VMDir(project, vm), "trouble.json")
}

// Encrypted reports whether a credential's file is one encrypted with
// systemd-creds, which by this tool's convention is named so: "*.cred".
func Encrypted(path string) bool { return strings.HasSuffix(path, ".cred") }

// DataRecord is an empty file that says a VM has a data disk.
func DataRecord(project, vm string) string {
	return filepath.Join(ProjectDir(project), "data-disks", vm)
}

// LeaseFile is where a network's DHCP leases are kept.
func LeaseFile(project, network string) string {
	return filepath.Join(ProjectDir(project), "nets", network, "leases.json")
}

// BridgeName is a stable interface name within the kernel's 15 character limit.
func BridgeName(project, network string) string {
	sum := sha256.Sum256([]byte(project + "/" + network))
	return "sp-" + hex.EncodeToString(sum[:])[:10]
}

// BridgeOwner is the label a network's bridge carries, as its interface
// alias: BridgeName's hash is short enough that a client of the API could
// find a network name that clashes with another project's, and the label is
// how a bridge that is not a network's own is told apart.
func BridgeOwner(project, network string) string {
	return "spawnah:" + project + "/" + network
}

func MachineName(project, vm string) string { return project + "-" + vm }

// FromConfig returns the desired resources, networks first and sorted by
// name, then VMs, each after the ones it depends on and otherwise by name.
func FromConfig(c *config.Config) []Resource {
	var out []Resource
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		n := c.Networks[name]
		spec := &Network{
			Bridge:  BridgeName(c.Project, name),
			Mode:    n.Mode,
			Subnet:  n.Prefix,
			Gateway: n.Prefix.Addr().Next(),

			IsolateGuests:  n.IsolateGuests,
			Block:          n.Block,
			NoDefaultRoute: n.DefaultRoute != nil && !*n.DefaultRoute,
		}
		r := Resource{Project: c.Project, Kind: KindNetwork, Name: name, Hash: hash(netVersion(spec), spec), Network: spec}
		was := *spec
		was.Containers = true
		r.SameAs = []string{hash(netVersion(&was), &was)}
		out = append(out, r)
	}
	deps := map[string][]string{}
	for name, v := range c.VMs {
		deps[name] = v.DependsOn
	}
	for name, ct := range c.Containers {
		deps[name] = ct.DependsOn
	}
	for _, name := range startOrder(deps) {
		if ct, ok := c.Containers[name]; ok {
			out = append(out, containerResource(c, name, ct))
			continue
		}
		v := c.VMs[name]
		spec := &VM{
			DependsOn:           v.DependsOn,
			After:               afterUnits(c, v.DependsOn),
			DependsOnContainers: containersOf(c, v.DependsOn),
			Manual:              !v.Starts(),
			Restart:             v.Restart,
			Machine:             MachineName(c.Project, name),
			Image:               v.Image,
			DiskFrom:            v.DiskFrom,
			UKI:                 v.UKI,
			UKISum:              v.UKISum,
			Console:             v.Console,
			DiskImport:          v.DiskImport,
			CPUs:                v.CPUs,
			Memory:              uint64(v.Memory),
			Disk:                uint64(v.Disk),
			TPM:                 v.TPM,
			SecureBoot:          v.SecureBoot,
			SecureBootVars:      v.SecureBootVars,
			SecureBootVarsSum:   v.SecureBootVarsSum,
			Firmware:            v.Firmware,
			Display:             v.Display,
			Hostname:            v.Inject.Hostname,
			RootSSHKeys:         v.Inject.RootSSHKeys,

			ConsoleAutologin:   v.Inject.ConsoleAutologin,
			RebootOnPanic:      v.Inject.RebootOnPanic,
			LogConsole:         v.LogConsole,
			Ephemeral:          v.Ephemeral,
			GuestUpgrades:      v.GuestUpgrades(),
			HealthyStatus:      v.HealthyStatus,
			MaxUptime:          uint64(time.Duration(v.MaxUptime) / time.Second), //nolint:gosec // config refuses a negative one
			Data:               uint64(v.Data),
			Ports:              v.Ports,
			Credentials:        v.Inject.Credentials,
			CredentialCommands: v.Inject.CredentialCommands,
			CredentialEnv:      v.Inject.CredentialEnv,
			Secrets:            v.Inject.Secrets,
		}
		if v.SMBIOS != (config.SMBIOS{}) {
			spec.SMBIOS = &v.SMBIOS
		}
		if len(v.Inject.Files) > 0 {
			spec.Files = v.Inject.Files
		}
		if in := v.Install; in.Filesystem != "" || in.Bootloader != "" || in.Composefs || len(in.KernelArgs) > 0 {
			spec.Install = &Install{
				Filesystem: in.Filesystem, Bootloader: in.Bootloader,
				Composefs: in.Composefs, KernelArgs: in.KernelArgs,
			}
		}
		for i, card := range v.NetCards() {
			switch {
			case i == 0 && card.Bridge != "":
				spec.HostBridge = card.Bridge
				spec.MAC = card.MAC
			case i == 0:
				spec.Network = card.Network
				spec.Bridge = BridgeName(c.Project, card.Network)
				spec.MAC = card.MAC
				spec.IP = card.IP
			case card.Bridge != "":
				spec.NICs = append(spec.NICs, NIC{HostBridge: card.Bridge, MAC: card.MAC,
					Tap: ExtraTap(c.Project, name, "bridge "+card.Bridge)})
			default:
				spec.NICs = append(spec.NICs, NIC{Network: card.Network, Bridge: BridgeName(c.Project, card.Network),
					MAC: card.MAC, IP: card.IP, Tap: ExtraTap(c.Project, name, "network "+card.Network)})
			}
		}
		unpublished := *spec
		unpublished.Ports = nil
		out = append(out, Resource{
			Project: c.Project, Kind: KindVM, Name: name,
			Hash:     hash(vmVersion(spec), &unpublished),
			DiskHash: spec.DiskHash(),
			VM:       spec,
		})
	}
	return out
}

func containersOf(c *config.Config, names []string) []string {
	var out []string
	for _, n := range names {
		if _, ok := c.Containers[n]; ok {
			out = append(out, n)
		}
	}
	return out
}

func afterUnits(c *config.Config, names []string) []string {
	var out []string
	for _, n := range names {
		kind := KindVM
		if _, ok := c.Containers[n]; ok {
			kind = KindContainer
		}
		out = append(out, UnitName(c.Project, kind, n))
	}
	return out
}

func startOrder(deps map[string][]string) []string {
	var out []string
	placed := map[string]bool{}
	var place func(name string)
	place = func(name string) {
		if placed[name] {
			return
		}
		placed[name] = true
		before := slices.Clone(deps[name])
		sort.Strings(before)
		for _, dep := range before {
			if _, ok := deps[dep]; ok {
				place(dep)
			}
		}
		out = append(out, name)
	}
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		place(name)
	}
	return out
}

func vmVersion(v *VM) string {
	version := vmSchema
	if len(v.CredentialCommands) > 0 {
		version += "+" + credSchema
	}
	if v.Ephemeral {
		version += "+e" + ephemeralSchema
	}
	if v.Bridge != "" || v.HostBridge != "" || len(v.NICs) > 0 {
		version += "+c" + cardSchema
	}
	return version
}

func netVersion(n *Network) string {
	if n.Mode == config.ModeSwitch {
		return netSchema + "+s" + switchSchema
	}
	return netSchema
}

func hash(version string, v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err) // specs are plain data
	}
	sum := sha256.Sum256(append([]byte(version+"\n"), data...))
	return hex.EncodeToString(sum[:])[:16]
}
