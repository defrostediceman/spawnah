// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// PrepareUnit is the service that makes what a guest runs from, before its
// first start.
func PrepareUnit(kind resource.Kind, machine string) string {
	if kind == resource.KindContainer {
		return "prepare-nspawn-" + machine + ".service"
	}
	return "prepare-vmspawn-" + machine + ".service"
}

// DataUnit is the service that makes a VM's data disk.
func DataUnit(machine string) string { return "prepare-data-" + machine + ".service" }

// dataNote is the file beside a VM's disk that says it has had its data disk.
const dataNote = "data-disk"

// prepareVM adds the services that make a VM's disks, and returns their names.
func (x *exporter) prepareVM(r resource.Resource, dir string) []string {
	v := r.VM
	name := PrepareUnit(r.Kind, v.Machine)
	p := preparation{name: name, makes: filepath.Join(dir, "disk.raw"), reads: []string{dir}}
	// Beside the disk, so that putting it in place is a rename.
	work := filepath.Join(dir, ".prepare")
	made := filepath.Join(work, "disk.raw")
	switch {
	case v.UKI != "":
		p.makes = unit.UKIRoot(dir)
		p.run("/usr/bin/mkdir", "-p", "-m", "0700", dir, p.makes)
	case v.DiskImport != "":
		x.fail(hint.New(r.ID()+": disk_import: the disk is in the store of the spawnah that imported it, which the host these files are for does not have",
			"put the disk file on that host and name it with disk_from"))
	case v.DiskFrom != "":
		p.reads = append(p.reads, v.DiskFrom)
		p.clean("/usr/bin/rm", "-rf", "--", work)
		p.run("/usr/bin/mkdir", "-p", "-m", "0700", dir, work)
		p.run("/bin/sh", "-ec", copyScript, "sh", v.DiskFrom, made)
		p.finish(made, v.Disk)
		x.warn(r, "disk_from", "the host needs qemu-img if it is a qcow2, to copy it at the first start")
	default:
		podman := strings.TrimSuffix(name, ".service")
		p.clean("/usr/bin/podman", "rm", "--force", "--volumes", "--ignore", "--", podman)
		p.clean("/bin/sh", "-ec", detachScript, "sh", made)
		p.clean("/usr/bin/rm", "-rf", "--", work)
		p.run("/usr/bin/mkdir", "-p", "-m", "0700", dir, work)
		x.pull(r, &p, v.Image, work)
		p.run("/usr/bin/truncate", fmt.Sprintf("--size=%d", v.Disk), made)
		var opts image.Options
		if in := v.Install; in != nil {
			opts = image.Options{Filesystem: in.Filesystem, Bootloader: in.Bootloader, Composefs: in.Composefs, KernelArgs: in.KernelArgs}
		}
		p.run(append([]string{"/usr/bin/podman"}, image.InstallArgs(v.Image, "", work, podman, opts)...)...)
		p.finish(made, 0)
		x.warn(r, "image", "the host needs podman, to build the disk at the first start")
	}
	x.prepareUnit(r, "Disk of VM "+v.Machine, p)
	if v.Data == 0 {
		return []string{name}
	}

	data, note := resource.DataPath(r.Project, r.Name), filepath.Join(dir, dataNote)
	d := preparation{name: DataUnit(v.Machine), makes: data, note: note, reads: []string{dir, data}}
	d.run("/usr/bin/mkdir", "-p", "-m", "0700", filepath.Dir(data), dir)
	d.run("/bin/sh", "-ec", dataScript, "sh", data, note, fmt.Sprint(v.Data))
	x.prepareUnit(r, "Data disk of VM "+v.Machine, d)
	return []string{name, d.name}
}

// pullLimit is far more than a big image takes on a slow line.
const pullLimit = "2h"

const (
	// copyScript copies a disk file, told by its first bytes: qcow2 or raw.
	copyScript = `if [ "$(head -c 4 -- "$1" | od -An -tx1 | tr -d " ")" = 514649fb ]; then qemu-img convert -f qcow2 -O raw "$1" "$2"; ` +
		`else cp --sparse=always -- "$1" "$2"; fi`
	// detachScript lets go of the loop devices a killed bootc leaves on a file.
	detachScript = `for dev in $(losetup --noheadings --output NAME --associated "$1"); do losetup --detach "$dev"; done`
	// dataScript makes an empty data disk, once. The note says the VM had
	// one: should the file go, its storage is most likely not mounted, and
	// the guest would take an empty disk for its own.
	dataScript = `if [ ! -e "$1" ]; then if [ -e "$2" ]; then echo "$1 is gone: mount what holds it, or remove $2 for a new, empty one" >&2; exit 1; fi; ` +
		`rm -f "$1.new"; truncate --size="$3" "$1.new"; chmod 0600 "$1.new"; sync "$1.new"; mv --no-clobber --no-target-directory "$1.new" "$1"; fi; : >"$2"`
	// mountedScript fails while a mount the unit wants is not there, so that
	// the guest does not start on the empty directory under it and is tried
	// again. It waits a little first. systemctl quotes the names.
	// One whose conditions were looked at and not met, as systemd's own
	// var-lib-machines.mount, has nothing to mount and is let pass.
	mountedScript = `i=0; while :; do late=; all=$(systemctl show --property=Wants --value -- "$1"); ` +
		`for m in $(printf "%s\n" "$all" | sed 's/"//g; s/\\\\/\\/g'); do case $m in *.mount) ` +
		`[ "$(systemctl show --property=LoadState --value -- "$m")" != loaded ] || systemctl --quiet is-active -- "$m" || ` +
		`{ [ "$(systemctl show --property=ConditionResult --value -- "$m")" = no ] && [ "$(systemctl show --property=ConditionTimestampMonotonic --value -- "$m")" != 0 ]; } || ` +
		`late="$late $m" ;; esac; done; ` +
		`[ -n "$late" ] || exit 0; [ $i -lt 20 ] || break; i=$((i+1)); sleep 0.5; done; printf "not mounted:%s\n" "$late" >&2; exit 1`
)

// prepareContainer adds the service that unpacks a container's image at root,
// with podman and tar, and returns its name.
func (x *exporter) prepareContainer(r resource.Resource, root string) string {
	ct := r.Container
	name := PrepareUnit(r.Kind, ct.Machine)
	// In the same directory, so that putting it in place is a rename; its
	// dot hides it from machinectl.
	work := filepath.Join(MachinesDir, ".prepare-"+ct.Machine)
	made, archive := filepath.Join(work, "rootfs"), filepath.Join(work, "image.tar")
	podman := strings.TrimSuffix(name, ".service")

	p := preparation{name: name, makes: root, reads: []string{root}}
	p.clean("/usr/bin/podman", "rm", "--force", "--volumes", "--ignore", "--", podman)
	p.clean("/usr/bin/rm", "-rf", "--", work)
	p.run("/usr/bin/mkdir", "-p", "-m", "0700", MachinesDir, work)
	x.pull(r, &p, ct.Image, work)
	// The container's /: every user in it must be able to look in it.
	p.run("/usr/bin/mkdir", "-m", "0755", made)
	// Never started: podman refuses an image with no program without one.
	p.run("/usr/bin/podman", "create", "--quiet", "--pull=never", "--name", podman, "--image-volume=ignore",
		"--entrypoint=/never-run", "--", ct.Image)
	// What the program is, from the very image unpacked.
	config := filepath.Join(work, "image-config")
	p.run("/bin/sh", "-ec", `umask 077; id=$(podman container inspect --format "{{.Image}}" -- "$1"); podman image inspect --format "$2" -- "$id" >"$3"`,
		"sh", podman, imageTemplate, config)
	p.run("/usr/bin/podman", "export", "--output", archive, "--", podman)
	p.run("/usr/bin/tar", "--extract", "--file", archive, "--directory", made,
		"--numeric-owner", "--same-permissions", "--same-owner", "--xattrs", "--xattrs-include=*")
	// On disk before it is in place.
	p.run("/usr/bin/sync", "--file-system", made)
	// Before the root, so that one never goes with another's: a file of an
	// older root, there without it, is replaced when the root is made again.
	p.run("/usr/bin/mv", "--force", "--no-target-directory", "--", config, ImageConfigPath(ct.Machine))
	p.run("/usr/bin/sync", "--file-system", ImageConfigPath(ct.Machine))
	p.run("/usr/bin/mv", "--no-clobber", "--no-target-directory", "--", made, root)

	x.prepareUnit(r, "Root of container "+ct.Machine, p)
	x.warn(r, "image", "the host needs podman, tar and bash, to unpack it at the first start and run it")
	return name
}

// preparation is what a service that makes something once does.
type preparation struct {
	// makes is the path it makes, and runs for only if it is not there, or
	// note is not.
	name, makes, note string
	// reads are the paths whose mounts it waits for.
	reads []string
	// cleanup are the commands that remove what a run left, before a run and
	// after it.
	cleanup [][]string
	// service are its settings, and pre and commands its commands.
	service       string
	pre, commands []string
}

func (p *preparation) run(args ...string) { p.commands = append(p.commands, execLine(args...)) }

func (p *preparation) clean(args ...string) { p.cleanup = append(p.cleanup, args) }

// finish puts a disk in place, size bytes at least, once it is all on the
// host's own disk.
func (p *preparation) finish(made string, size uint64) {
	if size > 0 {
		p.run("/usr/bin/truncate", fmt.Sprintf("--size=>%d", size), made)
	}
	p.run("/usr/bin/chmod", "0600", made)
	p.run("/usr/bin/sync", made)
	p.run("/usr/bin/mv", "--no-clobber", "--no-target-directory", "--", made, p.makes)
}

// pull has p pull an image, unless it is one built on the host. work is a
// directory that p makes before and cleans up.
func (x *exporter) pull(r resource.Resource, p *preparation, ref, work string) {
	if image.IsLocal(ref) {
		x.warn(r, "image", "%s is not pulled: the host's root must have it in podman", ref)
		return
	}
	auth := x.opts.AuthFile
	if auth != "" {
		auth = x.authFile()
		x.authUsed = true
		x.onHost(auth)
		p.reads = append(p.reads, auth)
		if resource.Encrypted(auth) {
			dir := strings.TrimSuffix(p.name, ".service")
			p.service += fmt.Sprintf("RuntimeDirectory=%s\nRuntimeDirectoryMode=0700\n", dir)
			plain := filepath.Join("/run", dir, "auth.json")
			p.pre = append(p.pre, execLine("/usr/bin/systemd-creds", "decrypt", "--no-ask-password", "--name=", auth, plain))
			auth = plain
		}
	}
	// Here and not as a dependency, which every later start of the guest
	// would wait for too.
	p.pre = append(p.pre, "-"+execLine("/usr/bin/systemctl", "start", "network-online.target"))
	// A pull that stalls ends here and is tried again, with the layers it had
	// finished. Stopped, podman leaves the rest where it downloads to, which
	// is /var/tmp unless it is told of a place that is cleaned up.
	tmp := filepath.Join(work, "pull")
	p.run("/usr/bin/mkdir", "-m", "0700", tmp)
	p.run(append([]string{"/usr/bin/env", "TMPDIR=" + tmp, "/usr/bin/timeout", "--kill-after=60s", pullLimit, "/usr/bin/podman"}, image.PullArgs(ref, auth, false)...)...)
}

func (x *exporter) prepareUnit(r resource.Resource, description string, p preparation) {
	var b strings.Builder
	fmt.Fprintf(&b, "%s# It makes what is not there, and never changes what is.\n[Unit]\nDescription=%s\n", header(r), description)
	if p.note == "" {
		fmt.Fprintf(&b, "ConditionPathExists=!%s\n", p.makes)
	} else {
		fmt.Fprintf(&b, "ConditionPathExists=|!%s\nConditionPathExists=|!%s\n", p.makes, p.note)
	}
	wants, mounted := x.mountsFor(r, p.reads...)
	// Tried again for as long as it fails, while the guest waits: direct has
	// systemd not fail the guest's start too. The stop timeout is for the
	// clean-up, which can be slow.
	fmt.Fprintf(&b, "%sStartLimitIntervalSec=0\n\n[Service]\nType=oneshot\nTimeoutStartSec=infinity\n"+
		"TimeoutStopSec=10min\nRestart=on-failure\nRestartMode=direct\nRestartSec=30\nRestartSteps=5\nRestartMaxDelaySec=300\n%s%s", wants, p.service, mounted)
	if len(p.cleanup) > 0 {
		b.WriteString("# What an interrupted run left.\n")
	}
	for _, c := range p.cleanup {
		fmt.Fprintf(&b, "ExecStartPre=%s\n", execLine(c...))
	}
	for _, c := range p.pre {
		fmt.Fprintf(&b, "ExecStartPre=%s\n", c)
	}
	for _, c := range p.commands {
		fmt.Fprintf(&b, "ExecStart=%s\n", c)
	}
	for _, c := range p.cleanup {
		fmt.Fprintf(&b, "ExecStopPost=-%s\n", execLine(c...))
	}
	x.add(filepath.Join(UnitDir, p.name), b.String())
}

// onHost notes files that the host must have.
func (x *exporter) onHost(paths ...string) {
	for _, p := range paths {
		if p != "" && !slices.Contains(x.needs, p) {
			x.needs = append(x.needs, p)
		}
	}
}

// warnHost warns of the files noted for a guest, and of what else of it
// depends on the host.
func (x *exporter) warnHost(r resource.Resource) {
	if len(x.needs) > 0 {
		x.warn(r, "files", "the host must have %s", list(x.needs))
	}
	x.needs = nil
	x.notes(r.ID(), r.ID()+": host: ")
}

// notes warns of what of the spec depends on where it was read, or notes a
// path that cannot be used at all.
func (x *exporter) notes(who, prefix string) {
	for _, n := range x.opts.Notes[who] {
		switch {
		case n.Path == "" || !n.Unknown && !x.opts.Contained:
			x.warnings = append(x.warnings, prefix+n.Text)
		case strings.HasPrefix(n.Path, "~"):
			x.home = append(x.home, who+": "+n.Path)
		default:
			x.relative = append(x.relative, who+": "+n.Path)
		}
	}
}

// refuse fails for the paths of which nobody can say where they lead.
func (x *exporter) refuse() {
	var why, do []string
	if len(x.relative) > 0 {
		why = append(why, "relative paths, which in a container start from a directory the host does not have: "+strings.Join(x.relative, ", "))
		do = append(do, "give --base-dir DIR, the directory on the host that they start from")
	}
	if len(x.home) > 0 {
		why = append(why, "paths in a home directory, which cannot be told from here: "+strings.Join(x.home, ", "))
		do = append(do, "write those with ~ in the spec as full paths on the host")
	}
	if len(why) > 0 {
		x.fail(hint.New("export: "+strings.Join(why, "; "), "%s", strings.Join(do, "; ")))
	}
}

// authFile is the login file's path, which config takes as it is.
func (x *exporter) authFile() string {
	p := x.opts.AuthFile
	if strings.ContainsFunc(p, func(c rune) bool { return c < ' ' || c == 0x7f }) {
		x.fail(hint.New(fmt.Sprintf("auth_file: %q has a control character, which a unit cannot hold", p), "rename the file"))
	}
	return p
}

// varLinks are the directories that are links into /var on an image-based
// host. Where they lead cannot be looked up here, so both are waited for.
var varLinks = [][2]string{{"/srv", "/var/srv"}, {"/mnt", "/var/mnt"}, {"/home", "/var/home"}, {"/opt", "/var/opt"}, {"/root", "/var/roothome"}}

// mountsFor is the WantsMountsFor= lines for the host paths a unit reads, the
// empty ones left out, and the command that checks the mounts are there.
// Wanted and not required: a mount that fails, or an automount left idle,
// would stop the guest for good.
//
// systemd splits each line at spaces and unquotes it, keeping a backslash as
// written, then expands "%".
func (x *exporter) mountsFor(r resource.Resource, paths ...string) (wants, check string) {
	var all, lines []string
	for _, p := range paths {
		all = append(all, p)
		for _, l := range varLinks {
			if rest, ok := strings.CutPrefix(p, l[0]); ok && (rest == "" || rest[0] == '/') {
				all = append(all, l[1]+rest)
			}
		}
	}
	for _, p := range all {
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
			x.warn(r, "paths", "no WantsMountsFor= on %s: a unit cannot hold both kinds of quote in it", p)
			continue
		case strings.Contains(p, `"`):
			word = "'" + word + "'"
		case strings.ContainsAny(p, " '\\"):
			word = `"` + word + `"`
		}
		if line := "WantsMountsFor=" + word + "\n"; !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, ""), "# The mounts above, which may come late.\nExecStartPre=" + execLine("/bin/sh", "-ec", mountedScript, "sh", unitName) + "\n"
}
