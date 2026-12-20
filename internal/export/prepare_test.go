// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/resource"
)

func renderWith(t *testing.T, o Options, spec string) map[string]string {
	t.Helper()
	c, err := config.Parse("project = \"lab\"\n"+spec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := Render(resource.FromConfig(c), func(resource.Resource) bool { return true }, o)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		out[f.Path] = f.Content
	}
	return out
}

func TestPrepareVM(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "old.raw")
	uki := filepath.Join(t.TempDir(), "lab.efi")
	for path, data := range map[string]string{disk: "disk", uki: "MZ"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const run = "ExecStart=/usr/bin/spawnah internal vm-prepare --api 1 --dir /var/lib/vmspawn/lab-web "
	for _, tc := range []struct {
		name, spec string
		want, not  []string
	}{
		{
			name: "image",
			spec: `image = "quay.io/fedora/fedora-bootc:45"
disk = "20G"
data = "1G"
install = { filesystem = "ext4" }
`,
			want: []string{
				"ConditionPathExists=|!/var/lib/vmspawn/lab-web/disk.raw\n",
				"ConditionPathExists=|!/var/lib/storage/spawnah-lab-web.volume\nConditionPathExists=|!/var/lib/vmspawn/lab-web/data-disk\n",
				"Wants=network-online.target\nAfter=network-online.target\n",
				"Type=oneshot\nTimeoutStartSec=infinity\n",
				run + `--image quay.io/fedora/fedora-bootc:45 --size 21474836480 --install "{\"filesystem\":\"ext4\"}" --auth-file "/etc/lab 100%%/auth.json" --data /var/lib/storage/spawnah-lab-web.volume --data-size 1073741824` + "\n",
				`RequiresMountsFor="/etc/lab 100%%/auth.json"` + "\n",
			},
		},
		{
			name: "an image of this host's",
			spec: "image = \"localhost/lab:1\"\n",
			want: []string{run + "--image localhost/lab:1 "},
			not:  []string{"network-online"},
		},
		{
			name: "a disk file",
			spec: "disk_from = \"" + disk + "\"\n",
			want: []string{run + "--disk-from " + disk + " --size ", "RequiresMountsFor=" + disk + "\n"},
			not:  []string{"network-online", "--auth-file"},
		},
		{
			name: "a UKI",
			spec: "uki = \"" + uki + "\"\n",
			want: []string{"ConditionPathExists=|!/var/lib/vmspawn/lab-web/root\n", run + "--no-disk\n"},
			not:  []string{"network-online", "disk.raw"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := renderWith(t, Options{Bin: "/usr/bin/spawnah", AuthFile: "/etc/lab 100%/auth.json"}, "[vm.web]\n"+tc.spec)
			check(t, "unit", files[UnitDir+"/prepare-vmspawn-lab-web.service"], tc.want, tc.not)
			if tc.name == "a UKI" {
				check(t, "VM", files[UnitDir+"/vmspawn-lab-web.service"], []string{"RequiresMountsFor=" + uki + "\n"}, nil)
			}
		})
	}
}

func TestPrepareContainerAuth(t *testing.T) {
	const spec = "[container.web]\nimage = \"docker.io/library/caddy:2\"\n"
	unit := UnitDir + "/prepare-nspawn-lab-web.service"
	check(t, "plain", renderWith(t, Options{AuthFile: "/etc/lab/auth.json"}, spec)[unit],
		[]string{"podman pull --quiet --policy=newer --authfile=/etc/lab/auth.json -- docker.io/library/caddy:2\n", "Wants=network-online.target\n"},
		[]string{"systemd-creds"})
	check(t, "encrypted", renderWith(t, Options{AuthFile: "/etc/lab/auth.cred"}, spec)[unit],
		[]string{"RuntimeDirectory=prepare-nspawn-lab-web\nRuntimeDirectoryMode=0700\n",
			"systemd-creds decrypt --no-ask-password --name= /etc/lab/auth.cred /run/prepare-nspawn-lab-web/auth.json\n",
			"--authfile=/run/prepare-nspawn-lab-web/auth.json --"}, nil)
	check(t, "local", renderWith(t, Options{AuthFile: "/etc/lab/auth.json"}, "[container.web]\nimage = \"localhost/web:1\"\n")[unit],
		[]string{"podman create"}, []string{"podman pull", "network-online", "auth"})
}

// runUnit runs a oneshot's commands as systemd does, up to the n-th of its
// ExecStart= ones, which is where the host goes down.
func runUnit(t *testing.T, content, machines, podman string, n int) error {
	t.Helper()
	do := func(line string) error {
		line = strings.ReplaceAll(strings.ReplaceAll(line, MachinesDir, machines), "/usr/bin/podman", podman)
		argv := strings.Fields(strings.TrimPrefix(line, "-"))
		out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput() //nolint:gosec // the unit under test
		if err != nil {
			t.Logf("%s: %v: %s", line, err, out)
		}
		return err
	}
	_, made, _ := strings.Cut(content, "ConditionPathExists=!")
	made, _, _ = strings.Cut(made, "\n")
	if _, err := os.Lstat(strings.ReplaceAll(made, MachinesDir, machines)); err == nil {
		return nil
	}
	var failed error
	for _, key := range []string{"ExecStartPre=", "ExecStart=", "ExecStopPost="} {
		for _, line := range strings.Split(content, "\n") {
			line, ok := strings.CutPrefix(line, key)
			if !ok || failed != nil && key != "ExecStopPost=" {
				continue
			}
			if key == "ExecStart=" {
				if n == 0 {
					return nil
				}
				n--
			}
			if err := do(line); err != nil && key != "ExecStopPost=" {
				failed = err
			}
		}
	}
	return failed
}

func TestPrepareContainerRuns(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar")
	}
	dir := t.TempDir()
	machines, state := filepath.Join(dir, "machines"), filepath.Join(dir, "state")
	if err := os.MkdirAll(filepath.Join(dir, "image/etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "image/etc/lab"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Keeps the one container by its name, and exports the image directory.
	podman := filepath.Join(dir, "podman")
	script := `#!/bin/sh -e
cmd=$1
for last; do :; done
case $cmd in
pull) [ ! -e ` + dir + `/offline ] ;;
create) [ ! -e ` + state + ` ]; echo "$*" >` + state + ` ;;
export) [ "$last" = spawnah-prepare-lab-web ]; [ -e ` + state + ` ]; tar -cf "$3" -C ` + dir + `/image . ;;
rm) [ "$last" = spawnah-prepare-lab-web ]; rm -f ` + state + ` ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(podman, []byte(script), 0o755); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	unit := renderWith(t, Options{}, "[container.web]\nimage = \"docker.io/library/caddy:2\"\n")[UnitDir+"/prepare-nspawn-lab-web.service"]
	root, work := filepath.Join(machines, "lab-web"), filepath.Join(machines, ".prepare-lab-web")
	gone := func(what string, paths ...string) {
		t.Helper()
		for _, p := range paths {
			if _, err := os.Lstat(p); err == nil {
				t.Errorf("%s left %s", what, p)
			}
		}
	}

	// Cut off after each command in turn, there is no root until the last.
	starts := strings.Count(unit, "\nExecStart=")
	for n := range starts {
		if err := runUnit(t, unit, machines, podman, n); err != nil {
			t.Fatal(err)
		}
		gone("an interrupted run", root)
	}
	if _, err := os.Lstat(work); err != nil {
		t.Fatal("the interrupted run left nothing to clean up: the test shows nothing")
	}
	offline := filepath.Join(dir, "offline")
	if err := os.WriteFile(offline, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runUnit(t, unit, machines, podman, starts); err == nil {
		t.Error("a failed pull was taken for success")
	}
	gone("a failed run", root, work, state)
	_ = os.Remove(offline)
	if err := runUnit(t, unit, machines, podman, starts); err != nil {
		t.Fatal(err)
	}
	gone("a whole run", work, state)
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
	if err := runUnit(t, unit, machines, podman, starts); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(got); string(data) != "mine" {
		t.Errorf("the root was made again: %q", data)
	}
}

func TestMountsFor(t *testing.T) {
	var x exporter
	got := x.mountsFor(resource.Resource{Kind: resource.KindVM, Name: "web"},
		"/srv/a", "", "/srv/a", "/srv/two words", "/srv/100%", "/srv/it's", `/srv/"x"`, `/srv/back\`, `/srv/'"`)
	want := "RequiresMountsFor=/srv/a\n" +
		"RequiresMountsFor=\"/srv/two words\"\n" +
		"RequiresMountsFor=/srv/100%%\n" +
		"RequiresMountsFor=\"/srv/it's\"\n" +
		"RequiresMountsFor='/srv/\"x\"'\n" +
		"RequiresMountsFor=\"/srv/back\\/\"\n"
	if got != want {
		t.Errorf("got\n%swant\n%s", got, want)
	}
	if len(x.warnings) != 1 {
		t.Errorf("warnings: %q", x.warnings)
	}
}

func TestOrigin(t *testing.T) {
	files := renderWith(t, Options{}, "[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.web]\nimage = \"localhost/a:1\"\nnetworks = [\"lan\"]\n[container.db]\nimage = \"localhost/b:1\"\n")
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
