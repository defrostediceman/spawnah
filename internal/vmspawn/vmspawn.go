// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package vmspawn finds which of the options spawnah passes this host's
// systemd-vmspawn has.
package vmspawn

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/hint"
)

// BIOS stands for --firmware=bios, a value --help may not list.
const BIOS = "--firmware=bios"

// Since is the systemd release that first has each option spawnah passes.
var Since = map[string]int{
	"--machine": 255, "--image": 255, "--secure-boot": 255, "--load-credential": 255,
	"--cpus": 256, "--ram": 256, "--tpm": 256, "--firmware": 256, "--console": 256,
	"--tpm-state": 258, "--keep-unit": 258,
	"--ephemeral":   260,
	"--bind-volume": 261, "--efi-nvram-state": 261, "--efi-nvram-template": 261, "--firmware-features": 261, BIOS: 261,
}

// Features is what this host's systemd-vmspawn accepts.
type Features struct {
	// Version is systemd's release number; 0 if it could not be read.
	Version int
	options map[string]bool
	seaBIOS bool
	// enrolled is a firmware description with vendor keys enrolled, for a
	// vmspawn without --firmware-features.
	enrolled string
}

// Only at an option's own indent: a wrapped description may begin with one.
var optionRe = regexp.MustCompile(`(?m)^ {1,6}(?:-\S\s+)?(--[a-z0-9][a-z0-9-]*)(=\S*)?`)

// Parse reads the first line of --version and the whole of --help.
func Parse(version, help string) Features {
	f := Features{options: map[string]bool{}}
	_, _ = fmt.Sscanf(version, "systemd %d", &f.Version)
	for _, m := range optionRe.FindAllStringSubmatch(help, -1) {
		f.options[m[1]] = true
		// A release that lists --firmware's values says whether bios is one;
		// one that does not is judged by its version.
		if m[1] == "--firmware" && strings.Contains(m[2], "|") {
			f.options[BIOS] = strings.Contains(m[2], "bios")
		}
	}
	if _, listed := f.options[BIOS]; !listed && f.options["--firmware"] {
		f.options[BIOS] = f.Version >= Since[BIOS]
	}
	return f
}

// Probe asks the host's systemd-vmspawn.
func Probe(ctx context.Context, run func(ctx context.Context, name string, args ...string) ([]byte, error)) (Features, error) {
	version, err := run(ctx, "systemd-vmspawn", "--version")
	if err != nil {
		return Features{}, err
	}
	help, err := run(ctx, "systemd-vmspawn", "--help")
	if err != nil {
		return Features{}, err
	}
	first, _, _ := strings.Cut(string(version), "\n")
	f := Parse(first, string(help))
	// Help in a form not understood says nothing missing, rather than all.
	if !f.Has("--image") {
		return Features{}, fmt.Errorf("systemd-vmspawn --help lists no --image")
	}
	_, err = os.Stat(SeaBIOS)
	f.seaBIOS = err == nil
	if !f.Has("--firmware-features") && f.Has("--firmware") {
		if list, err := run(ctx, "systemd-vmspawn", "--firmware=list"); err == nil {
			f.enrolled = FindEnrolled(list)
		}
	}
	return f, nil
}

// ControlSince is the systemd release whose vmspawn first serves a control
// socket, on which a guest is asked to shut down.
const ControlSince = 261

// Control reports whether vmspawn serves a control socket.
func (f Features) Control() bool { return f.Version >= ControlSince }

// Has reports whether the option, such as "--ephemeral" or BIOS, is accepted.
func (f Features) Has(option string) bool { return f.options[option] }

// Missing is those of the options not accepted, in order.
func (f Features) Missing(options []string) []string {
	var out []string
	for _, o := range options {
		if !f.Has(o) && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out
}

// Needs is the systemd release that has all of the options.
func Needs(options []string) int {
	n := 0
	for _, o := range options {
		n = max(n, Since[o])
	}
	return n
}

// Check is an error, with a hint, unless vmspawn accepts each of the options
// or can do without it.
func (f Features) Check(options []string) error {
	missing := f.Unmet(options)
	if len(missing) == 0 {
		return nil
	}
	here := "this host's systemd-vmspawn"
	if f.Version > 0 {
		here = fmt.Sprintf("this host's systemd-vmspawn (systemd %d)", f.Version)
	}
	if slices.Contains(missing, BIOS) && f.CanSeaBIOS() {
		return hint.New(fmt.Sprintf("%s has no %s, and there is no %s", here, strings.Join(missing, ", "), SeaBIOS),
			"install seabios-bin, or systemd %d or later; spawnah check lists what this host can run", Needs(missing))
	}
	if slices.Equal(missing, []string{"--firmware-features"}) && f.Has("--firmware") {
		return hint.New(fmt.Sprintf("%s has no --firmware-features, and lists no firmware with vendor keys enrolled", here),
			"install edk2-ovmf, or systemd %d or later; spawnah check lists what this host can run", Needs(missing))
	}
	return hint.New(fmt.Sprintf("%s has no %s", here, strings.Join(missing, ", ")),
		"these need systemd %d or later; spawnah check lists what this host can run", Needs(missing))
}
