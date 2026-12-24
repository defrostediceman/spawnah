// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/resource"
)

func renderWith(t *testing.T, o Options, spec string) map[string]string {
	t.Helper()
	c, _ := load(t, spec)
	files, _, err := Render(resource.FromConfig(c), func(resource.Resource) bool { return true }, o)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		if f.Link == "" {
			out[f.Path] = f.Content
		}
	}
	return out
}

func TestPrepareVM(t *testing.T) {
	const dir = "/var/lib/vmspawn/lab-web"
	for _, tc := range []struct {
		name, spec string
		want, not  []string
	}{
		{
			name: "image",
			spec: "image = \"quay.io/fedora/fedora-bootc:45\"\ndisk = \"20G\"\ninstall = { filesystem = \"ext4\", kernel_args = [\"a=50%\"] }\n",
			want: []string{
				"\nConditionPathExists=!" + dir + "/disk.raw\n", "WantsMountsFor=\"/etc/lab 100%%/auth.json\"\n", "\nStartLimitIntervalSec=0\n",
				"Type=oneshot\nTimeoutStartSec=infinity\nTimeoutStopSec=10min\nRestart=on-failure\nRestartMode=direct\nRestartSec=30\n",
				"ExecStartPre=-/usr/bin/systemctl start network-online.target\n",
				"ExecStart=/usr/bin/env TMPDIR=" + dir + `/.prepare/pull /usr/bin/timeout --kill-after=60s 2h /usr/bin/podman pull --quiet --policy=newer "--authfile=/etc/lab 100%%/auth.json" -- quay.io/fedora/fedora-bootc:45` + "\n",
				"ExecStart=/usr/bin/truncate --size=21474836480 " + dir + "/.prepare/disk.raw\n",
				"ExecStart=/usr/bin/podman run --rm --name prepare-vmspawn-lab-web --privileged --pid=host ",
				" -v " + dir + "/.prepare:/output quay.io/fedora/fedora-bootc:45 bootc install to-disk --via-loopback --generic-image --filesystem ext4 --wipe --karg=a=50%% /output/disk.raw\n",
				"ExecStopPost=-/usr/bin/podman rm --force --volumes --ignore -- prepare-vmspawn-lab-web\n",
			},
			not: []string{"After=network-online", "Wants=network-online"},
		},
		{
			name: "an image of the host's",
			spec: "image = \"localhost/lab:1\"\n",
			want: []string{"/output localhost/lab:1 bootc install"},
			not:  []string{"network-online", "podman pull", "auth.json", "TMPDIR"},
		},
		{
			name: "a disk file, which is not here",
			spec: "disk_from = \"/srv/old.img\"\n",
			want: []string{" sh /srv/old.img " + dir + "/.prepare/disk.raw\n", "WantsMountsFor=/srv/old.img\nWantsMountsFor=/var/srv/old.img\n", "--size=>10737418240 "},
			not:  []string{"network-online", "auth.json", "podman"},
		},
		{
			name: "a UKI, which is not here",
			spec: "uki = \"/srv/lab.efi\"\n",
			want: []string{"ConditionPathExists=!" + dir + "/root\n", "ExecStart=/usr/bin/mkdir -p -m 0700 " + dir + " " + dir + "/root\n"},
			not:  []string{"network-online", "disk.raw", "podman"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := renderWith(t, Options{AuthFile: "/etc/lab 100%/auth.json"}, "[vm.web]\n"+tc.spec)
			check(t, "unit", files[UnitDir+"/prepare-vmspawn-lab-web.service"], tc.want, tc.not)
		})
	}

	c, _ := load(t, "[vm.web]\ndisk_import = \"sha256:"+strings.Repeat("a", 64)+"\"\n")
	if _, _, err := Render(resource.FromConfig(c), func(resource.Resource) bool { return true }, Options{}); err == nil || !strings.Contains(err.Error(), "vm.web: disk_import: ") {
		t.Errorf("disk_import: %v", err)
	}
}

// Every command an exported file runs is one of the host's own.
func TestRunsNoSpawnah(t *testing.T) {
	allowed := []string{"/bin/bash", "/bin/sh", "/usr/bin/chmod", "/usr/bin/env", "/usr/bin/mkdir", "/usr/bin/mv", "/usr/bin/podman", "/usr/bin/rm", "/usr/bin/sync",
		"/usr/bin/systemctl", "/usr/bin/systemd-creds", "/usr/bin/systemd-nspawn", "/usr/bin/systemd-vmspawn", "/usr/bin/tar", "/usr/bin/timeout", "/usr/bin/truncate"}
	files := renderWith(t, Options{AuthFile: "/etc/lab/auth.cred"}, `
[network.lan]
subnet = "10.50.0.0/24"
[vm.a]
image = "quay.io/fedora/fedora-bootc:45"
data = "1G"
networks = ["lan"]
[vm.b]
disk_from = "/srv/old.img"
[vm.c]
uki = "/srv/lab.efi"
[container.d]
image = "docker.io/library/caddy:2"
networks = ["lan"]
ip = "10.50.0.30"
credentials = { key = "/etc/lab/key" }
`)
	program := regexp.MustCompile(`(^|[/\s"';|&(])spawnah([\s"';|&)]|$)`)
	runs := 0
	for path, content := range files {
		for _, line := range strings.Split(content, "\n") {
			if strings.HasPrefix(line, "#") {
				continue
			}
			if program.MatchString(line) {
				t.Errorf("%s: %s", path, line)
			}
			key, value, _ := strings.Cut(line, "=")
			if !strings.HasPrefix(key, "Exec") || value == "" {
				continue
			}
			runs++
			if prog, _, _ := strings.Cut(strings.TrimPrefix(value, "-"), " "); !slices.Contains(allowed, prog) {
				t.Errorf("%s runs %s", path, prog)
			}
		}
	}
	if runs < 30 {
		t.Errorf("saw only %d commands: the test shows nothing", runs)
	}
}

func TestPrepareContainerAuth(t *testing.T) {
	const spec = "[container.web]\nimage = \"docker.io/library/caddy:2\"\n"
	unit := UnitDir + "/prepare-nspawn-lab-web.service"
	check(t, "plain", renderWith(t, Options{AuthFile: "/etc/lab/auth.json"}, spec)[unit],
		[]string{"podman pull --quiet --policy=newer --authfile=/etc/lab/auth.json -- docker.io/library/caddy:2\n", "start network-online.target\n"},
		[]string{"systemd-creds"})
	check(t, "encrypted", renderWith(t, Options{AuthFile: "/etc/lab/auth.cred"}, spec)[unit],
		[]string{"RuntimeDirectory=prepare-nspawn-lab-web\nRuntimeDirectoryMode=0700\n",
			"systemd-creds decrypt --no-ask-password --name= /etc/lab/auth.cred /run/prepare-nspawn-lab-web/auth.json\n",
			"--authfile=/run/prepare-nspawn-lab-web/auth.json --"}, nil)
	check(t, "local", renderWith(t, Options{AuthFile: "/etc/lab/auth.json"}, "[container.web]\nimage = \"localhost/web:1\"\n")[unit],
		[]string{"podman create"}, []string{"podman pull", "network-online", "auth"})
}

// words splits an Exec line as systemd does.
func words(line string) []string {
	var out []string
	var w strings.Builder
	in, quoted := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\\':
			i++
			w.WriteByte(map[byte]byte{'n': '\n', 't': '\t', '"': '"', '\\': '\\', '\'': '\''}[line[i]])
			in = true
		case c == '"':
			quoted, in = !quoted, true
		case c == ' ' && !quoted:
			if in {
				out = append(out, w.String())
				w.Reset()
			}
			in = false
		case (c == '$' || c == '%') && i+1 < len(line) && line[i+1] == c:
			i++
			fallthrough
		default:
			w.WriteByte(c)
			in = true
		}
	}
	if in {
		out = append(out, w.String())
	}
	return out
}

// fakeHost is a directory for /var/lib and one of programs to find first.
type fakeHost struct{ dir, bin string }

func newHost(t *testing.T) fakeHost {
	t.Helper()
	h := fakeHost{dir: t.TempDir()}
	h.bin = filepath.Join(h.dir, "bin")
	h.program(t, "systemctl", "case $1 in show) ;; esac")
	h.program(t, "losetup", "exit 0")
	return h
}

func (h fakeHost) program(t *testing.T, name, script string) {
	t.Helper()
	if err := os.MkdirAll(h.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.bin, name), []byte("#!/bin/sh\nset -e\n"+script+"\n"), 0o755); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
}

// run runs a oneshot's commands as systemd does, up to the n-th of its
// ExecStart= ones, which is where the host goes down.
func (h fakeHost) run(t *testing.T, content string, n int) error {
	t.Helper()
	content = strings.ReplaceAll(content, "/var/lib/", h.dir+"/")
	do := func(line string) error {
		argv := words(strings.TrimPrefix(line, "-"))
		for i, a := range argv {
			fake := filepath.Join(h.bin, filepath.Base(a))
			if _, err := os.Stat(fake); err == nil && strings.HasPrefix(a, "/usr/bin/") {
				argv[i] = fake
			}
		}
		cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // the unit under test
		cmd.Env = append(os.Environ(), "PATH="+h.bin+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%q: %v: %s", argv, err, out)
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	start := !strings.Contains(content, "ConditionPathExists=")
	var failed error
	for _, key := range []string{"ConditionPathExists=", "ExecStartPre=", "ExecStart=", "ExecStopPost="} {
		for _, line := range strings.Split(content, "\n") {
			line, ok := strings.CutPrefix(line, key)
			if !ok || failed != nil && key != "ExecStopPost=" {
				continue
			}
			if key == "ConditionPathExists=" {
				if _, err := os.Stat(line[strings.Index(line, "!")+1:]); err != nil {
					start = true
				}
				continue
			}
			if !start {
				return nil
			}
			if key == "ExecStart=" {
				if n == 0 {
					return nil
				}
				n--
			}
			if err := do(line); err != nil && !strings.HasPrefix(line, "-") {
				failed = err
			}
		}
	}
	return failed
}

const all = 1 << 10

func gone(t *testing.T, what string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s left %s", what, p)
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func holds(t *testing.T, path, want string) {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // in the test's directory
	if err != nil {
		t.Error(err)
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64)) // of a disk, its start
	if err != nil || strings.TrimRight(string(data), "\x00") != want {
		t.Errorf("%s: %.40q, %v; want %q", path, data, err, want)
	}
}

func TestPrepareVMRuns(t *testing.T) {
	h := newHost(t)
	state, loops := filepath.Join(h.dir, "state"), filepath.Join(h.dir, "loops")
	// As bootc does it: the disk is written to through a loop device.
	// A pull that is killed leaves its download, as podman's does.
	h.program(t, "podman", `case $1 in
pull) echo layer >"$TMPDIR/container_images_storage1"; [ ! -e `+h.dir+`/stalled ]; rm "$TMPDIR/container_images_storage1" ;;
run) [ ! -e `+state+` ]; [ ! -e `+loops+` ]; echo >`+state+`; echo /dev/loop7 >`+loops+`
	while [ "$1" != -v ] || [ "${2%:/output}" = "$2" ]; do shift; done
	printf new | dd of="${2%:/output}/disk.raw" conv=notrunc 2>/dev/null
	[ ! -e `+h.dir+`/killed ]; rm `+state+" "+loops+` ;;
rm) rm -f `+state+` ;;
esac`)
	h.program(t, "losetup", `case $1 in --detach) [ "$2" = /dev/loop7 ]; rm `+loops+` ;; *) [ ! -e `+loops+` ] || cat `+loops+` ;; esac`)
	unit := renderWith(t, Options{}, "[vm.web]\nimage = \"quay.io/fedora/fedora-bootc:45\"\ndisk = \"4G\"\n")[UnitDir+"/prepare-vmspawn-lab-web.service"]
	dir := filepath.Join(h.dir, "vmspawn/lab-web")
	disk, work := filepath.Join(dir, "disk.raw"), filepath.Join(dir, ".prepare")

	stalled, download := filepath.Join(h.dir, "stalled"), filepath.Join(work, "pull/container_images_storage1")
	write(t, stalled, "")
	if err := h.run(t, unit, all); err == nil {
		t.Error("a pull that was stopped was taken for success")
	}
	gone(t, "a stopped pull", disk, work)
	// The host goes down in a pull, and nothing of the unit's runs.
	_ = os.Remove(stalled)
	write(t, download, "layer")

	killed := filepath.Join(h.dir, "killed")
	write(t, killed, "")
	if err := h.run(t, unit, all); err == nil {
		t.Error("a build that failed was taken for success")
	}
	gone(t, "a failed run", disk, work, state, loops)
	_ = os.Remove(killed)
	for n := range strings.Count(unit, "\nExecStart=") {
		if err := h.run(t, unit, n); err != nil {
			t.Fatal(err)
		}
		gone(t, "an interrupted run", disk)
	}
	if err := h.run(t, unit, all); err != nil {
		t.Fatal(err)
	}
	gone(t, "a whole run", work, state, loops)
	if info, err := os.Stat(disk); err != nil || info.Size() != 4<<30 || info.Mode().Perm() != 0o600 {
		t.Errorf("the disk: %v, %v", info, err)
	}
	write(t, disk, "mine")
	if err := h.run(t, unit, all); err != nil {
		t.Fatal(err)
	}
	holds(t, disk, "mine")
}

func TestPrepareDiskFromRuns(t *testing.T) {
	for _, tc := range []struct{ name, content, want string }{
		{"raw", "raw disk", "raw disk"},
		{"qcow2", "QFI\xfb and more", "converted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			h.program(t, "qemu-img", `[ "$*" = "convert -f qcow2 -O raw $6 $7" ]; printf converted >"$7"`)
			from := filepath.Join(h.dir, "old.img")
			write(t, from, tc.content)
			unit := renderWith(t, Options{}, "[vm.web]\ndisk = \"4G\"\ndisk_from = \""+from+"\"\n")[UnitDir+"/prepare-vmspawn-lab-web.service"]
			if err := h.run(t, unit, all); err != nil {
				t.Fatal(err)
			}
			disk := filepath.Join(h.dir, "vmspawn/lab-web/disk.raw")
			holds(t, disk, tc.want)
			if info, err := os.Stat(disk); err != nil || info.Size() != 4<<30 {
				t.Errorf("the disk: %v, %v", info, err)
			}
			holds(t, from, tc.content)
		})
	}
}

func TestPrepareDataRuns(t *testing.T) {
	h := newHost(t)
	unit := renderWith(t, Options{}, "[vm.web]\nimage = \"localhost/a:1\"\ndata = \"64M\"\n")[UnitDir+"/prepare-data-lab-web.service"]
	data, note := filepath.Join(h.dir, "storage/spawnah-lab-web.volume"), filepath.Join(h.dir, "vmspawn/lab-web", dataNote)
	// Left by a run that was cut off.
	write(t, data+".new", "half")
	if err := h.run(t, unit, all); err != nil {
		t.Fatal(err)
	}
	holds(t, data, "")
	if info, err := os.Stat(data); err != nil || info.Size() != 64<<20 || info.Mode().Perm() != 0o600 {
		t.Errorf("the data disk: %v, %v", info, err)
	}
	gone(t, "a run", data+".new")
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	if err := h.run(t, unit, all); err == nil {
		t.Error("a data disk that went was made again")
	}
	gone(t, "that", data)
	// One there is taken as it is, and noted.
	_ = os.Remove(note)
	write(t, data, "mine")
	if err := h.run(t, unit, all); err != nil {
		t.Fatal(err)
	}
	holds(t, data, "mine")
	holds(t, note, "")
}

func TestMountedScript(t *testing.T) {
	h := newHost(t)
	h.program(t, "sleep", "exit 0")
	// Names as systemctl prints them: quoted if they hold a backslash.
	h.program(t, "systemctl", `case "$*" in
*--property=Wants*) [ "$5" = guest.service ]; printf '%s\n' 'prep.service -.mount "srv-a\\x2db.mount" gone.mount var-lib-machines.mount' ;;
*LoadState*gone.mount) echo not-found ;;
*LoadState*) echo loaded ;;
*ConditionResult*) echo no ;;
*ConditionTimestampMonotonic*var-lib-machines.mount) [ -e `+h.dir+`/looked ] && echo 1234 || echo 0 ;;
*ConditionTimestampMonotonic*) echo 0 ;;
*is-active*var-lib-machines.mount) exit 3 ;;
*is-active*'srv-a\x2db.mount') [ -e `+h.dir+`/mounted ] ;;
*is-active*) ;;
esac`)
	_, check := new(exporter).mountsFor(resource.Resource{}, "/srv/a-b")
	check = strings.ReplaceAll(check, "%n", "guest.service")
	if err := h.run(t, check, 0); err == nil {
		t.Error("a mount that is not there was let pass")
	}
	write(t, filepath.Join(h.dir, "mounted"), "")
	if err := h.run(t, check, 0); err == nil {
		t.Error("a mount that systemd has not tried was let pass")
	}
	write(t, filepath.Join(h.dir, "looked"), "")
	if err := h.run(t, check, 0); err != nil {
		t.Error(err)
	}
}

func TestReadyScript(t *testing.T) {
	if err := exec.Command("env", "--block-signal=HUP", "true").Run(); err != nil {
		t.Skip("env cannot block signals")
	}
	h := newHost(t)
	tries := filepath.Join(h.dir, "tries")
	h.program(t, "sleep", "echo >>"+tries)
	start := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...) //nolint:gosec // the test's own
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return strconv.Itoa(cmd.Process.Pid)
	}
	early := start("sleep", "60")
	ready := start("env", "--block-signal=HUP,USR1,TERM", "sleep", "60")
	for _, tc := range []struct {
		name, leader, main string
		least, most        int
	}{
		{"ready", ready, early, 0, 50},
		{"not ready", early, early, 150, 150},
		{"no leader", "", early, 150, 150},
		{"ended", early, "0", 0, 0},
	} {
		h.program(t, "machinectl", `[ "$*" = "show --property=Leader --value lab-web" ]; echo `+tc.leader)
		write(t, tries, "")
		line := "ExecStart=" + strings.ReplaceAll(execLine("/bin/sh", "-ec", readyScript, "sh", "lab-web", mainPID), "${MAINPID}", tc.main)
		if err := h.run(t, line, all); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		data, err := os.ReadFile(tries) //nolint:gosec // in the test's directory
		if n := strings.Count(string(data), "\n"); err != nil || n < tc.least || n > tc.most {
			t.Errorf("%s: waited %d times, %v", tc.name, n, err)
		}
	}
}

func TestPrepareContainerRuns(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar")
	}
	h := newHost(t)
	dir := h.dir
	machines, state := filepath.Join(dir, "machines"), filepath.Join(dir, "state")
	write(t, filepath.Join(dir, "image/etc/lab"), "new")
	// Keeps the one container by its name, and exports the image directory.
	h.program(t, "podman", `cmd=$1
for last; do :; done
case $cmd in
pull) [ ! -e `+dir+`/offline ] ;;
create) [ ! -e `+state+` ]; echo "$*" >`+state+` ;;
container) [ "$last" = prepare-nspawn-lab-web ]; [ -e `+state+` ]; echo 0123abcd ;;
image) [ "$last" = 0123abcd ]; printf 'Ccaddy\0' ;;
export) [ "$last" = prepare-nspawn-lab-web ]; [ -e `+state+` ]; tar -cf "$3" -C `+dir+`/image . ;;
rm) [ "$last" = prepare-nspawn-lab-web ]; rm -f `+state+` ;;
*) exit 1 ;;
esac`)
	unit := renderWith(t, Options{}, "[container.web]\nimage = \"docker.io/library/caddy:2\"\n")[UnitDir+"/prepare-nspawn-lab-web.service"]
	root, work := filepath.Join(machines, "lab-web"), filepath.Join(machines, ".prepare-lab-web")

	// Cut off after each command in turn, there is no root until the last.
	for n := range strings.Count(unit, "\nExecStart=") {
		if err := h.run(t, unit, n); err != nil {
			t.Fatal(err)
		}
		gone(t, "an interrupted run", root)
	}
	if _, err := os.Lstat(work); err != nil {
		t.Fatal("the interrupted run left nothing to clean up: the test shows nothing")
	}
	offline := filepath.Join(dir, "offline")
	if err := os.WriteFile(offline, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.run(t, unit, all); err == nil {
		t.Error("a failed pull was taken for success")
	}
	gone(t, "a failed run", root, work, state)
	_ = os.Remove(offline)
	// An older root's, there without it, is not kept.
	config := filepath.Join(machines, ".lab-web.image-config")
	write(t, config, "Cold\x00")
	if err := h.run(t, unit, all); err != nil {
		t.Fatal(err)
	}
	gone(t, "a whole run", work, state)
	if data, err := os.ReadFile(config); err != nil || string(data) != "Ccaddy\x00" { //nolint:gosec // in the test's directory
		t.Errorf("the image's configuration: %q, %v", data, err)
	}
	got := filepath.Join(root, "etc/lab")
	if data, err := os.ReadFile(got); err != nil || string(data) != "new" {
		t.Errorf("the root: %q, %v", data, err)
	}
	if info, err := os.Stat(root); err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("the root's mode: %v, %v", info, err)
	}

	// Its root is never touched again.
	if err := os.WriteFile(got, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.run(t, unit, all); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(got); string(data) != "mine" {
		t.Errorf("the root was made again: %q", data)
	}
}

func TestMountsFor(t *testing.T) {
	var x exporter
	got, _ := x.mountsFor(resource.Resource{Kind: resource.KindVM, Name: "web"},
		"/data/a", "", "/data/a", "/data/two words", "/data/100%", "/data/it's", `/data/"x"`, `/data/back\`, `/data/'"`, "/home/lab/a", "/rooted", "/root")
	want := "WantsMountsFor=/data/a\n" +
		"WantsMountsFor=\"/data/two words\"\n" +
		"WantsMountsFor=/data/100%%\n" +
		"WantsMountsFor=\"/data/it's\"\n" +
		"WantsMountsFor='/data/\"x\"'\n" +
		"WantsMountsFor=\"/data/back\\/\"\n" +
		"WantsMountsFor=/home/lab/a\nWantsMountsFor=/var/home/lab/a\n" +
		"WantsMountsFor=/rooted\n" +
		"WantsMountsFor=/root\nWantsMountsFor=/var/roothome\n"
	if got != want {
		t.Errorf("got\n%swant\n%s", got, want)
	}
	if len(x.warnings) != 1 {
		t.Errorf("warnings: %q", x.warnings)
	}
}

func TestOrigin(t *testing.T) {
	files := renderWith(t, Options{}, "[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.web]\nimage = \"localhost/a:1\"\ndata = \"1G\"\nnetworks = [\"lan\"]\n[container.db]\nimage = \"localhost/b:1\"\n")
	for path, content := range files {
		o, ok := ReadOrigin(content)
		if !ok || !o.Summed || o.Edited || o.Project != "lab" || !o.owns(path) {
			t.Errorf("%s: %+v, %v", path, o, ok)
		}
		if o, ok := ReadOrigin(content + "# mine\n"); !ok || !o.Edited {
			t.Errorf("%s: an edit was not seen", path)
		}
		_, rest, _ := strings.Cut(content, sumPrefix)
		_, rest, _ = strings.Cut(rest, "\n")
		old, _, _ := strings.Cut(content, "\n")
		if o, ok := ReadOrigin(old + "\n" + rest); !ok || o.Summed {
			t.Errorf("%s: without its checksum: %+v, %v", path, o, ok)
		}
		if o.owns(filepath.Join(UnitDir, "vmspawn-lab-other.service")) {
			t.Errorf("%s: owns another guest's unit", path)
		}
	}
	if _, ok := ReadOrigin("[Match]\nName=*\n"); ok {
		t.Error("took a file of the host's for an exported one")
	}
}

// oldHeader is content as an export that wrote the tool's name in its header
// sealed it.
func oldHeader(t *testing.T, content string) string {
	t.Helper()
	first, rest, _ := strings.Cut(content, "\n")
	_, rest, _ = strings.Cut(rest, "\n") // the checksum
	old, ok := strings.CutPrefix(first, "# Exported from ")
	if !ok {
		t.Fatalf("not a header: %q", first)
	}
	return seal("# Exported by spawnah from " + old + "\n" + rest)
}

func TestOriginHeaders(t *testing.T) {
	files := renderWith(t, Options{}, "[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.web]\nimage = \"localhost/a:1\"\ndata = \"1G\"\nnetworks = [\"lan\"]\n[container.db]\nimage = \"localhost/b:1\"\n")
	for path, content := range files {
		// Names such as a volume's are spawnah's to find again; text is not.
		for line := range strings.Lines(content) {
			if (strings.HasPrefix(line, "#") || strings.HasPrefix(line, "Description=")) && strings.Contains(line, "spawnah") {
				t.Errorf("%s names the tool: %q", path, line)
			}
		}
		want, _ := ReadOrigin(content)
		if want.Old {
			t.Errorf("%s: the new header read as the old one", path)
		}
		want.Old = true
		old := oldHeader(t, content)
		if !strings.HasPrefix(old, "# Exported by spawnah from ") {
			t.Fatalf("%s: %q", path, old)
		}
		if o, ok := ReadOrigin(old); !ok || o != want {
			t.Errorf("%s: the old header: %+v, %v; want %+v", path, o, ok, want)
		}
		if o, ok := ReadOrigin(old + "# mine\n"); !ok || !o.Edited {
			t.Errorf("%s: an edit under the old header was not seen", path)
		}
	}
	for _, s := range []string{
		"# Exported by somebody from vm web of project lab.\n[Unit]\n",
		"# Exported from vm web of project lab\n[Unit]\n",
		"[Unit]\n# Exported from vm web of project lab.\n",
	} {
		if o, ok := ReadOrigin(s); ok {
			t.Errorf("took %q for an exported file: %+v", s, o)
		}
	}
}
