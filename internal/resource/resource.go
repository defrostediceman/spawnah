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
	"net/netip"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/defrostediceman/spawnah/internal/config"
)

// netSchema and vmSchema are mixed into every network's and every VM's Hash;
// bump one when the way that kind's spec is realised on the host changes, so
// existing resources show up as needing an update. They are apart because a
// network that is updated restarts every VM on it: a change to VM units alone
// must not cost that. diskSchema is mixed into DiskHash only, and bumping it
// makes every VM's disk be rebuilt, losing its data: do that only when
// existing disks cannot be used any more.
const (
	netSchema  = "2"
	vmSchema   = "3"
	diskSchema = "1"
	// credSchema is mixed in as well for a VM with credential commands, so
	// that a change to how those are run restarts only the VMs that have
	// them; ephemeralSchema likewise for ephemeral VMs.
	credSchema      = "2"
	ephemeralSchema = "2"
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

	// Hash covers the whole spec. DiskHash (VMs only) covers what the disk is
	// built from: when it changes the disk must be rebuilt.
	Hash     string
	DiskHash string
	// ImageDigest (VMs only) is what the image's name stood for when it was
	// last looked up, if it could be. It is in no hash: a plan compares it
	// with the one recorded when the VM's disk was built.
	ImageDigest string
	// Base (VMs only) names the cached disk the VM's own was copied from, so
	// that pruning the cache can tell which disks are still some VM's. In no
	// hash: it is a record of what was done, not part of what is asked for.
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
	// Containers is set while a container is on the network. Its daemon
	// knows containers' ports and reservations only from this version of
	// spawnah on, so one started by an older spawnah is restarted for its
	// first container, and the ones on it with it; a network with no
	// container keeps its hash.
	Containers bool `json:"containers,omitempty"`
}

type VM struct {
	Machine string `json:"machine"`
	Image   string `json:"image"`
	// DiskFrom is the disk file the VM's disk is a copy of, for one with no
	// image.
	DiskFrom string `json:"disk_from,omitempty"`
	CPUs     int    `json:"cpus"`
	Memory   uint64 `json:"memory"`
	Disk     uint64 `json:"disk"`
	Network  string `json:"network,omitempty"`
	Bridge   string `json:"bridge,omitempty"`
	// Restart is "always" or "never"; empty for systemd's on-failure.
	Restart string `json:"restart,omitempty"`
	// Manual is a VM that is not started at boot or by `up`.
	Manual bool `json:"manual,omitempty"`
	// DependsOn names the VMs and containers whose units are started before
	// this one's, and After is their units' names.
	DependsOn []string `json:"depends_on,omitempty"`
	// DependsOnContainers are those of DependsOn that are containers, so
	// that one becoming a VM of the same name, or the other way, rewrites
	// the unit. Omitted when there are none, so VMs keep their hash.
	DependsOnContainers []string `json:"depends_on_containers,omitempty"`
	After               []string `json:"-"`
	// HostBridge is a bridge the host owns that the VM joins instead of one
	// of the spec's networks.
	HostBridge string `json:"host_bridge,omitempty"`
	// NICs are the VM's network cards after the first, which the fields
	// above and below describe. Omitted when there are none, so that VMs
	// made before a VM could have several keep their hash.
	NICs []NIC `json:"nics,omitempty"`
	// MAC is set for every VM with a network card: the spec's, or one
	// derived from the project and VM names. IP is the address reserved for it, if the
	// spec has one.
	MAC        string `json:"mac,omitempty"`
	IP         string `json:"ip,omitempty"`
	TPM        bool   `json:"tpm"`
	SecureBoot bool   `json:"secure_boot"`
	// SecureBootVars is the file the VM's firmware variables start as a copy
	// of, for Secure Boot with the operator's own keys, and SecureBootVarsSum
	// a sum of its content. Empty for the firmware's vendor keys.
	SecureBootVars    string `json:"secure_boot_vars,omitempty"`
	SecureBootVarsSum string `json:"secure_boot_vars_content,omitempty"`
	// Firmware is "bios" for a VM that boots with one; empty for UEFI.
	Firmware    string   `json:"firmware,omitempty"`
	Hostname    string   `json:"hostname,omitempty"`
	RootSSHKeys []string `json:"root_ssh_keys,omitempty"`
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
	// Credentials maps a credential's name to the host file it is loaded
	// from at each start. Values never appear here.
	Credentials map[string]string `json:"credentials,omitempty"`
	// Files are what inject.files writes in the guest at each boot: where,
	// from which host file, and a sum of what it held, so that a change to
	// it is a change to the VM. What they hold never appears here.
	Files []File `json:"files,omitempty"`
	// CredentialCommands maps a credential's name to the command whose
	// output is its value, run before each start.
	CredentialCommands map[string][]string `json:"credential_commands,omitempty"`
	// CredentialEnv is added to those commands' environment.
	CredentialEnv map[string]string `json:"credential_env,omitempty"`
	// Secrets maps a name to the encrypted file systemd decrypts for those
	// commands.
	Secrets map[string]string `json:"secrets,omitempty"`
}

// NIC is a network card of a VM beyond its first. Network and Bridge are set
// for one on a network of the spec's, HostBridge for one on a bridge of the
// host's. Tap is the host's end of it.
type NIC struct {
	Network    string `json:"network,omitempty"`
	Bridge     string `json:"bridge,omitempty"`
	HostBridge string `json:"host_bridge,omitempty"`
	MAC        string `json:"mac"`
	Tap        string `json:"tap"`
}

// ExtraTap is the host's interface for a VM's card, beyond its first, on the
// named network or host bridge: stable, and within the kernel's 15
// characters whatever the names are. It starts "vt-" as vmspawn's own taps
// do, so that a network's rules for VMs' ports hold it too, and cannot be
// one of those: a machine's name always has a "-" in it.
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

func (r Resource) UnitName() string { return UnitName(r.Project, r.Kind, r.Name) }

// File is one of a VM's inject.files.
type File struct {
	Path string `json:"path"`
	From string `json:"from"`
	Mode uint32 `json:"mode"`
	Sum  string `json:"sum"`
}

func UnitName(project string, kind Kind, name string) string {
	return fmt.Sprintf("spawnah-%s-%s-%s.service", project, kind, name)
}

// UnitGlob matches every unit name a project could own. Callers still check
// the Project recorded inside the unit.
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

// DataPath is the file behind a VM's data disk. It is outside the VM's own
// directory because it outlives the VM's disk, and here in particular because
// this is the one place the storage provider serves.
func DataPath(project, vm string) string {
	return filepath.Join(StorageDir, DataVolume(project, vm)+".volume")
}

// NextDisk is where a disk waits for an ephemeral VM to change over to it at
// its next start.
func NextDisk(project, vm string) string {
	return filepath.Join(VMDir(project, vm), "disk.next")
}

// TroubleFile is where a VM with credential commands keeps a note of its
// trouble between starts. It is in the VM's directory because the unit's
// runtime directory is emptied at every stop.
func TroubleFile(project, vm string) string {
	return filepath.Join(VMDir(project, vm), "trouble.json")
}

// Encrypted reports whether a credential's file is one encrypted with
// systemd-creds, which by this tool's convention is named so: "*.cred".
func Encrypted(path string) bool { return strings.HasSuffix(path, ".cred") }

// DataRecord is an empty file that says a VM has a data disk. It is kept
// apart from the disk, in the project's directory, so that a disk whose own
// directory is not there can be told from one that was never made.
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

func MachineName(project, vm string) string { return project + "-" + vm }

// FromConfig returns the desired resources, networks first and sorted by
// name, then VMs, each after the ones it depends on and otherwise by name.
// That is also a valid creation order.
func FromConfig(c *config.Config) []Resource {
	var out []Resource
	for _, name := range sortedKeys(c.Networks) {
		n := c.Networks[name]
		spec := &Network{
			Bridge:  BridgeName(c.Project, name),
			Mode:    n.Mode,
			Subnet:  n.Prefix,
			Gateway: n.Prefix.Addr().Next(),

			IsolateGuests: n.IsolateGuests,
		}
		for _, ct := range c.Containers {
			if slices.Contains(ct.Networks, name) {
				spec.Containers = true
			}
		}
		out = append(out, Resource{
			Project: c.Project, Kind: KindNetwork, Name: name,
			Hash: hash(netSchema, spec), Network: spec,
		})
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
			CPUs:                v.CPUs,
			Memory:              uint64(v.Memory),
			Disk:                uint64(v.Disk),
			TPM:                 v.TPM,
			SecureBoot:          v.SecureBoot,
			SecureBootVars:      v.SecureBootVars,
			SecureBootVarsSum:   v.SecureBootVarsSum,
			Firmware:            v.Firmware,
			Hostname:            v.Inject.Hostname,
			RootSSHKeys:         v.Inject.RootSSHKeys,

			ConsoleAutologin:   v.Inject.ConsoleAutologin,
			RebootOnPanic:      v.Inject.RebootOnPanic,
			LogConsole:         v.LogConsole,
			Ephemeral:          v.Ephemeral,
			HealthyStatus:      v.HealthyStatus,
			MaxUptime:          uint64(time.Duration(v.MaxUptime) / time.Second), //nolint:gosec // config refuses a negative one
			Data:               uint64(v.Data),
			Credentials:        v.Inject.Credentials,
			CredentialCommands: v.Inject.CredentialCommands,
			CredentialEnv:      v.Inject.CredentialEnv,
			Secrets:            v.Inject.Secrets,
		}
		for _, f := range v.Inject.FileList {
			spec.Files = append(spec.Files, File{Path: f.Path, From: f.From, Mode: f.Mode, Sum: f.Sum})
		}
		if in := v.Install; in.Filesystem != "" || in.Bootloader != "" || in.Composefs || len(in.KernelArgs) > 0 {
			spec.Install = &Install{
				Filesystem: in.Filesystem, Bootloader: in.Bootloader,
				Composefs: in.Composefs, KernelArgs: in.KernelArgs,
			}
		}
		for i, card := range v.Cards() {
			switch {
			case i == 0 && card.Bridge != "":
				spec.HostBridge = card.Bridge
				spec.MAC = v.MAC
			case i == 0:
				spec.Network = card.Network
				spec.Bridge = BridgeName(c.Project, card.Network)
				spec.MAC = v.MAC
				spec.IP = v.IP
			case card.Bridge != "":
				spec.NICs = append(spec.NICs, NIC{HostBridge: card.Bridge, MAC: v.ExtraMACs[i-1],
					Tap: ExtraTap(c.Project, name, "bridge "+card.Bridge)})
			default:
				spec.NICs = append(spec.NICs, NIC{Network: card.Network, Bridge: BridgeName(c.Project, card.Network),
					MAC: v.ExtraMACs[i-1], Tap: ExtraTap(c.Project, name, "network "+card.Network)})
			}
		}
		out = append(out, Resource{
			Project: c.Project, Kind: KindVM, Name: name,
			Hash: hash(vmVersion(spec), spec),
			DiskHash: hash(diskSchema, struct {
				Image    string
				Disk     uint64
				Install  *Install `json:",omitempty"`
				DiskFrom string   `json:",omitempty"`
			}{spec.Image, spec.Disk, spec.Install, spec.DiskFrom}),
			VM: spec,
		})
	}
	return out
}

// containersOf are those of the names that are containers.
func containersOf(c *config.Config, names []string) []string {
	var out []string
	for _, n := range names {
		if _, ok := c.Containers[n]; ok {
			out = append(out, n)
		}
	}
	return out
}

// afterUnits are the units of the VMs and containers named.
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

// startOrder is the names, of VMs and containers, with each after the ones
// it depends on, and by name where that leaves a choice. The spec has none
// that wait for each other: config refuses them.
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
	for _, name := range sortedKeys(deps) {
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
	return version
}

func hash(version string, v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err) // specs are plain data
	}
	sum := sha256.Sum256(append([]byte(version+"\n"), data...))
	return hex.EncodeToString(sum[:])[:16]
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
