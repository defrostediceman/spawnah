// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// PrepareAPI is the version of the arguments of spawnah internal vm-prepare,
// which is called from units people keep.
const PrepareAPI = 1

// DataNote is the file beside a VM's disk that says it has had its data disk.
const DataNote = "data-disk"

// PrepareUnit is the service that makes what a guest runs from, before its
// first start.
func PrepareUnit(kind resource.Kind, machine string) string {
	if kind == resource.KindContainer {
		return "prepare-nspawn-" + machine + ".service"
	}
	return "prepare-vmspawn-" + machine + ".service"
}

// prepareVM adds the service that makes a VM's disk in dir, with spawnah's
// own builder, and returns its name.
func (x *exporter) prepareVM(r resource.Resource, dir string) string {
	v := r.VM
	args := []string{x.opts.Bin, "internal", "vm-prepare", "--api", strconv.Itoa(PrepareAPI), "--dir", dir}
	made := filepath.Join(dir, "disk.raw")
	reads := []string{dir, resource.DataDir}
	pulls := false
	switch {
	case v.UKI != "":
		args = append(args, "--no-disk")
		made = unit.UKIRoot(dir)
		x.warn(r, "uki", "the first start makes its directories with %s, which must be on the host", x.opts.Bin)
	case v.DiskFrom != "" || v.DiskImport != "":
		setting := "disk_from"
		if v.DiskFrom != "" {
			args = append(args, "--disk-from", v.DiskFrom)
			reads = append(reads, v.DiskFrom)
		} else {
			setting = "disk_import"
			args = append(args, "--disk-import", v.DiskImport)
		}
		args = append(args, "--size", strconv.FormatUint(v.Disk, 10))
		x.warn(r, setting, "the first start makes its disk with %s and qemu-img, which must be on the host; to use a disk there is, such as spawnah's in %s, put it at %s before that",
			x.opts.Bin, resource.VMDir(r.Project, r.Name), made)
	default:
		args = append(args, "--image", v.Image, "--size", strconv.FormatUint(v.Disk, 10))
		if in := v.Install; in != nil {
			opts, err := json.Marshal(image.Options{Filesystem: in.Filesystem, Bootloader: in.Bootloader,
				Composefs: in.Composefs, KernelArgs: in.KernelArgs})
			if err != nil {
				panic(err) // plain data
			}
			args = append(args, "--install", string(opts))
		}
		if x.opts.AuthFile != "" {
			args = append(args, "--auth-file", x.authFile())
			reads = append(reads, x.opts.AuthFile)
		}
		pulls = !image.IsLocal(v.Image)
		x.warn(r, "image", "the first start builds its disk with %s and podman, which must be on the host; to use a disk there is, such as spawnah's in %s, put it at %s before that",
			x.opts.Bin, resource.VMDir(r.Project, r.Name), made)
	}
	// Any one of these starts it; none, and the VM does not need spawnah.
	conditions := []string{"|!" + made}
	if v.Data > 0 {
		data := resource.DataPath(r.Project, r.Name)
		args = append(args, "--data", data, "--data-size", strconv.FormatUint(v.Data, 10))
		conditions = append(conditions, "|!"+data, "|!"+filepath.Join(dir, DataNote))
		reads = append(reads, data)
	}
	name := PrepareUnit(r.Kind, v.Machine)
	x.add(filepath.Join(UnitDir, name), x.prepareUnit(r, "Disk of VM "+v.Machine, conditions, reads, pulls,
		"ExecStart="+execLine(args...)+"\n"))
	return name
}

// prepareContainer adds the service that unpacks a container's image at root,
// with podman and tar, and returns its name.
func (x *exporter) prepareContainer(r resource.Resource, root string) string {
	ct := r.Container
	name := PrepareUnit(r.Kind, ct.Machine)
	// In the same directory, so that putting it in place is a rename; its
	// dot hides it from machinectl.
	work := filepath.Join(MachinesDir, ".prepare-"+ct.Machine)
	made, archive := filepath.Join(work, "rootfs"), filepath.Join(work, "image.tar")
	temporary := "spawnah-prepare-" + ct.Machine
	removeContainer := execLine("/usr/bin/podman", "rm", "--force", "--volumes", "--ignore", "--", temporary)
	removeWork := execLine("/usr/bin/rm", "-rf", "--", work)

	var b strings.Builder
	run := func(args ...string) { fmt.Fprintf(&b, "ExecStart=%s\n", execLine(args...)) }
	reads := []string{root}
	pulls := !image.IsLocal(ct.Image)
	pull := []string{"/usr/bin/podman", "pull", "--quiet", "--policy=newer"}
	if pulls && x.opts.AuthFile != "" {
		auth := x.authFile()
		reads = append(reads, auth)
		if resource.Encrypted(auth) {
			fmt.Fprintf(&b, "RuntimeDirectory=%[1]s\nRuntimeDirectoryMode=0700\n", strings.TrimSuffix(name, ".service"))
			plain := filepath.Join("/run", strings.TrimSuffix(name, ".service"), "auth.json")
			fmt.Fprintf(&b, "ExecStartPre=%s\n", execLine("/usr/bin/systemd-creds", "decrypt", "--no-ask-password", "--name=", auth, plain))
			auth = plain
		}
		pull = append(pull, "--authfile="+auth)
	}
	fmt.Fprintf(&b, "# What an interrupted run left.\nExecStartPre=%s\nExecStartPre=%s\n", removeContainer, removeWork)
	if pulls {
		run(append(pull, "--", ct.Image)...)
	}
	run("/usr/bin/mkdir", "-p", "-m", "0700", MachinesDir)
	run("/usr/bin/mkdir", "-m", "0700", work)
	// The container's /: every user in it must be able to look in it.
	run("/usr/bin/mkdir", "-m", "0755", made)
	// Never started: podman refuses an image with no program without one.
	run("/usr/bin/podman", "create", "--quiet", "--pull=never", "--name", temporary, "--image-volume=ignore",
		"--entrypoint=/never-run", "--", ct.Image)
	run("/usr/bin/podman", "export", "--output", archive, "--", temporary)
	run("/usr/bin/tar", "--extract", "--file", archive, "--directory", made,
		"--numeric-owner", "--same-permissions", "--same-owner", "--xattrs", "--xattrs-include=*")
	// On disk before it is in place.
	run("/usr/bin/sync", "--file-system", made)
	run("/usr/bin/mv", "--no-clobber", "--no-target-directory", "--", made, root)
	fmt.Fprintf(&b, "ExecStopPost=-%s\nExecStopPost=-%s\n", removeContainer, removeWork)

	x.add(filepath.Join(UnitDir, name), x.prepareUnit(r, "Root of container "+ct.Machine, []string{"!" + root}, reads, pulls, b.String()))
	x.warn(r, "image", "the first start unpacks it with podman and tar, which must be on the host")
	return name
}

func (x *exporter) prepareUnit(r resource.Resource, description string, conditions, reads []string, pulls bool, service string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s# It makes what is not there, and never changes what is.\n[Unit]\nDescription=%s\n", header(r), description)
	for _, c := range conditions {
		fmt.Fprintf(&b, "ConditionPathExists=%s\n", c)
	}
	if pulls {
		b.WriteString("Wants=network-online.target\nAfter=network-online.target\n")
	}
	b.WriteString(x.mountsFor(r, reads...))
	fmt.Fprintf(&b, "\n[Service]\nType=oneshot\nTimeoutStartSec=infinity\n%s", service)
	return b.String()
}

// authFile is the login file's path, which config takes as it is.
func (x *exporter) authFile() string {
	p := x.opts.AuthFile
	if strings.ContainsFunc(p, func(c rune) bool { return c < ' ' || c == 0x7f }) {
		x.fail(hint.New(fmt.Sprintf("auth_file: %q has a control character, which a unit cannot hold", p), "rename the file"))
	}
	return p
}

// mountsFor is the RequiresMountsFor= lines for the host paths a unit reads,
// the empty ones left out. systemd splits each at spaces and unquotes it,
// keeping a backslash as written, then expands "%".
func (x *exporter) mountsFor(r resource.Resource, paths ...string) string {
	var lines []string
	for _, p := range paths {
		if p == "" {
			continue
		}
		word := strings.ReplaceAll(p, "%", "%%")
		if strings.HasSuffix(p, `\`) {
			// Else it would escape the quote, or the end of the line.
			word += "/"
		}
		switch {
		case strings.Contains(p, `"`) && strings.Contains(p, "'"):
			x.warn(r, "paths", "no RequiresMountsFor= on %s: a unit cannot hold both kinds of quote in it", p)
			continue
		case strings.Contains(p, `"`):
			word = "'" + word + "'"
		case strings.ContainsAny(p, " '\\"):
			word = `"` + word + `"`
		}
		if line := "RequiresMountsFor=" + word + "\n"; !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "")
}
