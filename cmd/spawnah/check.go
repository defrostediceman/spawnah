// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/network"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
	"github.com/defrostediceman/spawnah/internal/vmspawn"
	"golang.org/x/sys/unix"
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
		{"selinux label", false, binaryLabel},
		{"swtpm", false, func(context.Context, env) (string, error) {
			path, err := exec.LookPath("swtpm")
			if err != nil {
				return "", fmt.Errorf("not found: vms with tpm = true will not start")
			}
			return path, nil
		}},
	}
}

// firewalldZones says which zones the bridges of networks with a way out are
// in where firewalld runs. In none, firewalld rejects what their guests send
// out; each network's daemon puts its bridge in spawnah's zone while it runs.
func firewalldZones(ctx context.Context, e env) (string, error) {
	if out, err := e.run(ctx, "systemctl", "is-active", "firewalld"); err != nil || strings.TrimSpace(string(out)) != "active" {
		return "firewalld is not running", nil
	}
	nets, err := host.DiscoverNetworks(e.unitDir)
	if err != nil {
		return "", err
	}
	zones := map[string][]string{}
	var none []string
	for _, x := range nets {
		var n resource.Network
		if json.Unmarshal([]byte(x.Spec), &n) != nil || (n.Mode != config.ModeNAT && n.Mode != config.ModeRouted) ||
			e.systemd.State(ctx, x.UnitName()) != "active" {
			continue
		}
		out, err := e.run(ctx, "firewall-cmd", "--get-zone-of-interface="+n.Bridge)
		var ce *commandError
		switch {
		case errors.As(err, &ce) && strings.Contains(ce.output, "no zone"):
			none = append(none, n.Bridge)
		case err != nil:
			msg := err.Error()
			if errors.As(err, &ce) && ce.output != "" {
				msg = ce.output
			}
			if strings.Contains(strings.ToLower(msg), "authoriz") {
				return "", warning{fmt.Errorf("could not ask firewalld (%s); run check as root", msg)}
			}
			return "", warning{fmt.Errorf("could not ask firewalld: %s", msg)}
		default:
			z := strings.TrimSpace(string(out))
			zones[z] = append(zones[z], n.Bridge)
		}
	}
	if len(none) > 0 {
		return "", warning{fmt.Errorf("%s in no zone, so firewalld rejects what guests send out; each network puts its bridge in zone %s while it runs: is it up? (journalctl -u spawnah-PROJECT-net-NAME)",
			strings.Join(none, ", "), network.FirewalldZone)}
	}
	if len(zones) == 0 {
		return "no nat or routed network running", nil
	}
	var parts []string
	for _, z := range slices.Sorted(maps.Keys(zones)) {
		parts = append(parts, fmt.Sprintf("%s in %s", strings.Join(zones[z], ", "), z))
	}
	return strings.Join(parts, "; "), nil
}

// warning is what check reports as warn: something that may be wrong.
type warning struct{ error }

// What SELinux is doing, "" when it is off, and how a file's label is
// read: tests change them.
var (
	selinuxMode = func() string {
		v, err := os.ReadFile("/sys/fs/selinux/enforce")
		switch {
		case err != nil:
			return ""
		case strings.TrimSpace(string(v)) == "1":
			return "enforcing"
		}
		return "permissive"
	}
	fileLabel = func(path string) (string, error) {
		for {
			n, err := unix.Getxattr(path, "security.selinux", nil)
			if err != nil {
				return "", err
			}
			buf := make([]byte, n)
			n, err = unix.Getxattr(path, "security.selinux", buf)
			if errors.Is(err, unix.ERANGE) {
				continue // it grew between the two
			}
			if err != nil {
				return "", err
			}
			return strings.TrimRight(string(buf[:n]), "\x00"), nil
		}
	}
)

// binaryLabel warns of a spawnah binary that systemd, under SELinux, cannot
// run from the units: one under /var/lib is var_lib_t, and its units fail
// with status 203/EXEC. bin_t and usr_t both run as unconfined_service_t.
func binaryLabel(_ context.Context, e env) (string, error) {
	mode := selinuxMode()
	if mode == "" {
		return "SELinux is off", nil
	}
	label, err := fileLabel(e.bin)
	if err != nil {
		return "", warning{fmt.Errorf("%s: its label could not be read: %w", e.bin, err)}
	}
	// user:role:type:level, the level with colons of its own.
	parts := strings.SplitN(label, ":", 4)
	if len(parts) < 3 {
		return "", warning{fmt.Errorf("%s is labelled %q", e.bin, label)}
	}
	switch typ := parts[2]; typ {
	case "bin_t", "usr_t":
		return e.bin + ": " + typ, nil
	default:
		when := "systemd cannot run it from spawnah's units (status 203/EXEC)"
		if mode == "permissive" {
			when = "SELinux is permissive now, but enforcing, systemd could not run it from spawnah's units (status 203/EXEC)"
		}
		return "", warning{fmt.Errorf("%s is %s, not bin_t or usr_t: %s; label it: semanage fcontext -a -t bin_t %s && restorecon -v %s",
			e.bin, typ, when, shQuote(regexp.QuoteMeta(e.bin)), shQuote(e.bin))}
	}
}

// shQuote is s as one word for a shell.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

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
		shutdown := "control socket"
		if !f.Control() {
			shutdown = fmt.Sprintf("asked through QEMU (systemd %d has a control socket)", vmspawn.ControlSince)
		}
		report("clean shutdown", false, shutdown, nil)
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
