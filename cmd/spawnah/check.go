// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
	"github.com/defrostediceman/spawnah/internal/vmspawn"
)

type prerequisite struct {
	name     string
	required bool
	probe    func(ctx context.Context, e env) (string, error)
}

func prerequisites() []prerequisite {
	return []prerequisite{
		{"kvm", true, func(context.Context, env) (string, error) {
			if _, err := os.Stat("/dev/kvm"); err != nil {
				return "", fmt.Errorf("/dev/kvm is missing: enable virtualisation in the firmware, or nested virtualisation if this is a VM")
			}
			return "/dev/kvm", nil
		}},
		{"systemd-vmspawn", true, func(ctx context.Context, e env) (string, error) {
			out, err := e.run(ctx, "systemd-vmspawn", "--version")
			if err != nil {
				return "", fmt.Errorf("not found: install systemd's vmspawn package")
			}
			first, _, _ := strings.Cut(string(out), "\n")
			return first, nil
		}},
		{"qemu", true, func(context.Context, env) (string, error) {
			for _, name := range []string{"qemu-kvm", "qemu-system-x86_64", "qemu-system-aarch64", "/usr/libexec/qemu-kvm"} {
				if path, err := exec.LookPath(name); err == nil {
					return path, nil
				}
			}
			return "", fmt.Errorf("no QEMU binary found: install qemu-kvm")
		}},
		// vmspawn makes each run's SSH key with it, and will not start without.
		{"ssh-keygen", true, func(context.Context, env) (string, error) {
			path, err := exec.LookPath("ssh-keygen")
			if err != nil {
				return "", fmt.Errorf("not found: install openssh-clients (Debian: openssh-client); systemd-vmspawn needs it to start a VM")
			}
			return path, nil
		}},
		{"uefi firmware", true, func(ctx context.Context, e env) (string, error) {
			n := len(firmware(ctx, e))
			if n == 0 {
				return "", fmt.Errorf("systemd-vmspawn lists no firmware: install edk2-ovmf")
			}
			return fmt.Sprintf("%d firmware definitions", n), nil
		}},
		{"podman", true, func(ctx context.Context, e env) (string, error) {
			out, err := e.run(ctx, "podman", "--version")
			if err != nil {
				return "", fmt.Errorf("not found: needed to pull images and run bootc install")
			}
			return strings.TrimSpace(string(out)), nil
		}},
		{"secure boot firmware", false, func(ctx context.Context, e env) (string, error) {
			list := firmware(ctx, e)
			if f := vmspawn.FindEnrolled([]byte(strings.Join(list, "\n"))); f != "" {
				return f, nil
			}
			for _, f := range list {
				if strings.Contains(f, "enrolled") {
					return f, nil
				}
			}
			return "", fmt.Errorf("no firmware with enrolled keys: vms with secure_boot = true and no secure_boot_vars will not start")
		}},
		{"firewalld zones", false, firewalldZones},
		{"swtpm", false, func(context.Context, env) (string, error) {
			path, err := exec.LookPath("swtpm")
			if err != nil {
				return "", fmt.Errorf("not found: vms with tpm = true will not start")
			}
			return path, nil
		}},
	}
}

// firewalldZones finds what has kept guests from the outside on hosts with
// firewalld: the uplink in no zone, or the bridge of a network with a way out
// in another zone than the uplink's. A bridge in no zone is in the default
// zone.
func firewalldZones(ctx context.Context, e env) (string, error) {
	if out, err := e.run(ctx, "systemctl", "is-active", "firewalld"); err != nil || strings.TrimSpace(string(out)) != "active" {
		return "firewalld is not running", nil
	}
	out, err := e.run(ctx, "ip", "-j", "route", "show", "default")
	var routes []struct {
		Dev      string `json:"dev"`
		Nexthops []struct {
			Dev string `json:"dev"`
		} `json:"nexthops"`
	}
	uplink := ""
	if err == nil && json.Unmarshal(out, &routes) == nil && len(routes) > 0 {
		uplink = routes[0].Dev
		if uplink == "" && len(routes[0].Nexthops) > 0 {
			uplink = routes[0].Nexthops[0].Dev
		}
	}
	if uplink == "" {
		return "no IPv4 default route", nil
	}
	cannot := func(err error) error {
		var ce *commandError
		if errors.As(err, &ce) && ce.output != "" {
			err = errors.New(ce.output)
		}
		if strings.Contains(strings.ToLower(err.Error()), "authoriz") {
			return warning{fmt.Errorf("could not ask firewalld (%v); run check as root", err)}
		}
		return warning{fmt.Errorf("could not ask firewalld: %v", err)}
	}
	def, err := e.run(ctx, "firewall-cmd", "--get-default-zone")
	if err != nil {
		return "", cannot(err)
	}
	defZone := strings.TrimSpace(string(def))
	// "" for no zone: firewall-cmd says so on its error output.
	zone := func(dev string) (string, error) {
		out, err := e.run(ctx, "firewall-cmd", "--get-zone-of-interface="+dev)
		var ce *commandError
		if errors.As(err, &ce) && strings.Contains(ce.output, "no zone") {
			return "", nil
		}
		if err != nil {
			return "", cannot(err)
		}
		return strings.TrimSpace(string(out)), nil
	}
	up, err := zone(uplink)
	if err != nil {
		return "", err
	}
	nets, err := host.DiscoverNetworks(e.unitDir)
	if err != nil {
		return "", err
	}
	var bridges, astray []string
	for _, x := range nets {
		var n resource.Network
		if json.Unmarshal([]byte(x.Spec), &n) != nil || (n.Mode != config.ModeNAT && n.Mode != config.ModeRouted) {
			continue
		}
		z, err := zone(n.Bridge)
		if err != nil {
			return "", err
		}
		bridges = append(bridges, n.Bridge)
		if z == "" {
			z = defZone
		}
		// With the uplink in none, the default zone is the one to share.
		if want := cmp.Or(up, defZone); z != want {
			astray = append(astray, n.Bridge)
		}
	}
	if len(bridges) == 0 {
		return fmt.Sprintf("no nat or routed network here; %s, the uplink, is in %s", uplink, orNone(up)), nil
	}
	if up != "" && len(astray) == 0 {
		return fmt.Sprintf("%s, the uplink, and every nat or routed network's bridge are in %s (a bridge in no zone is in the default zone, %s)",
			uplink, up, defZone), nil
	}
	fix := func(zone string, devs []string) string {
		return fmt.Sprintf("firewall-cmd --permanent --zone=%s --change-interface=%s, then firewall-cmd --reload", zone, strings.Join(devs, " --change-interface="))
	}
	if up == "" {
		return "", warning{fmt.Errorf("%s, the uplink, is in no zone: guests may have no way out; %s", uplink, fix(defZone, append([]string{uplink}, astray...)))}
	}
	are := "are"
	if len(astray) == 1 {
		are = "is"
	}
	return "", warning{fmt.Errorf("%s %s in another zone than %s, the uplink %s's: guests on them may have no way out; %s",
		strings.Join(astray, ", "), are, up, uplink, fix(up, astray))}
}

func orNone(zone string) string {
	if zone == "" {
		return "no zone"
	}
	return zone
}

// warning is what check reports as warn: something that may be wrong.
type warning struct{ error }

func firmware(ctx context.Context, e env) []string {
	out, err := e.run(ctx, "systemd-vmspawn", "--firmware=list")
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

// capabilities are the kinds of VM whose units pass different vmspawn options.
var capabilities = []struct {
	name string
	vm   resource.VM
}{
	{"uefi vms", resource.VM{}},
	{"bios vms", resource.VM{Firmware: "bios"}},
	{"ephemeral vms", resource.VM{Ephemeral: true}},
	{"data disks", resource.VM{Data: 1}},
	{"network cards", resource.VM{Bridge: "b"}},
	{"tpm", resource.VM{TPM: true}},
	{"secure boot", resource.VM{SecureBoot: true}},
	{"own secure boot keys", resource.VM{SecureBoot: true, SecureBootVars: "v"}},
}

func cmdCheck(e env) int {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	w := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	code := exitOK
	report := func(name string, required bool, found string, err error) {
		switch {
		case err == nil:
			fmt.Fprintf(w, "ok\t%s\t%s\n", name, found)
		case required:
			fmt.Fprintf(w, "failed\t%s\t%v\n", name, err)
			code = exitError
		case errors.As(err, new(warning)):
			fmt.Fprintf(w, "warn\t%s\t%v\n", name, err)
		default:
			fmt.Fprintf(w, "missing\t%s\t%v\n", name, err)
		}
	}
	for _, p := range prerequisites() {
		found, err := p.probe(ctx, e)
		report(p.name, p.required, found, err)
	}
	if f, err := vmspawn.Probe(ctx, e.run); err == nil {
		// Only what every VM passes is required; the rest limit some VMs.
		var every []string
		for i, c := range capabilities {
			opts := unit.VMSpawnOptions(&c.vm)
			if i == 0 {
				every = opts
			}
			every = slices.DeleteFunc(every, func(o string) bool { return !slices.Contains(opts, o) })
		}
		report("vmspawn options", true, found(f, every), needs(f, every))
		// Each line after the firmware's is what it adds to a default VM.
		uefi := unit.VMSpawnOptions(&capabilities[0].vm)
		firmware := 0
		for i, c := range capabilities {
			base := uefi
			if i < 2 {
				base = every
			}
			opts := slices.DeleteFunc(unit.VMSpawnOptions(&c.vm), func(o string) bool { return slices.Contains(base, o) })
			err := needs(f, opts)
			if i < 2 && err == nil {
				firmware++
			}
			report(c.name, false, found(f, opts), err)
		}
		if firmware == 0 {
			report("vm firmware", true, "", fmt.Errorf("neither uefi nor bios vms can run here"))
		}
	} else {
		report("vmspawn options", true, "", err)
	}
	_ = w.Flush()
	return code
}

func needs(f vmspawn.Features, opts []string) error {
	missing := f.Unmet(opts)
	if len(missing) == 0 {
		return nil
	}
	err := fmt.Errorf("needs %s (systemd %d or later)", strings.Join(missing, " "), vmspawn.Needs(missing))
	if slices.Contains(missing, vmspawn.BIOS) && f.CanSeaBIOS() {
		err = fmt.Errorf("%w, or %s from seabios-bin", err, vmspawn.SeaBIOS)
	}
	return err
}

// found is the options, or how those this vmspawn lacks are done without.
func found(f vmspawn.Features, opts []string) string {
	if notes := f.Notes(opts); len(notes) > 0 {
		return strings.Join(notes, ", ")
	}
	return strings.Join(opts, " ")
}
