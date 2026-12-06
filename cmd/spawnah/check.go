// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"
	"time"
)

// prerequisite is one thing the host must have. A failed one that is not
// required only limits what a spec may use.
type prerequisite struct {
	name     string
	required bool
	// probe returns what was found, or an error saying what is missing.
	probe func(ctx context.Context, e env) (string, error)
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
			for _, f := range firmware(ctx, e) {
				if strings.Contains(f, "enrolled") {
					return f, nil
				}
			}
			return "", fmt.Errorf("no firmware with enrolled keys: vms with secure_boot = true and no secure_boot_vars will not start")
		}},
		{"swtpm", false, func(context.Context, env) (string, error) {
			path, err := exec.LookPath("swtpm")
			if err != nil {
				return "", fmt.Errorf("not found: vms with tpm = true will not start")
			}
			return path, nil
		}},
	}
}

// firmware is the firmware definitions systemd-vmspawn can use.
func firmware(ctx context.Context, e env) []string {
	out, err := e.run(ctx, "systemd-vmspawn", "--firmware=list")
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

// cmdCheck reports each prerequisite. It needs no root and changes nothing.
func cmdCheck(e env) int {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	w := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	code := exitOK
	for _, p := range prerequisites() {
		found, err := p.probe(ctx, e)
		switch {
		case err == nil:
			fmt.Fprintf(w, "ok\t%s\t%s\n", p.name, found)
		case p.required:
			fmt.Fprintf(w, "failed\t%s\t%v\n", p.name, err)
			code = exitError
		default:
			fmt.Fprintf(w, "missing\t%s\t%v\n", p.name, err)
		}
	}
	_ = w.Flush()
	return code
}
