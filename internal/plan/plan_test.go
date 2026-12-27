// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"bytes"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

func net(name, hash string) resource.Resource {
	return resource.Resource{Project: "lab", Kind: resource.KindNetwork, Name: name, Hash: hash}
}

func vm(name, hash, disk string) resource.Resource {
	return resource.Resource{Project: "lab", Kind: resource.KindVM, Name: name, Hash: hash, DiskHash: disk}
}

func have(r resource.Resource) host.Existing {
	return host.Existing{Project: r.Project, Kind: r.Kind, Name: r.Name, Hash: r.Hash, DiskHash: r.DiskHash, Active: true}
}

func summarise(actions []Action) string {
	var parts []string
	for _, a := range actions {
		parts = append(parts, symbols[a.Op]+a.ID())
	}
	return strings.Join(parts, " ")
}

func TestDiffNoChanges(t *testing.T) {
	d := []resource.Resource{net("lan", "a"), vm("web", "b", "c")}
	if got := Diff(d, []host.Existing{have(d[0]), have(d[1])}); len(got) != 0 {
		t.Errorf("want no actions, got %s", summarise(got))
	}
}

// A unit carrying a hash an earlier version gave the same spec is no change,
// and is not written again either.
func TestDiffSameAs(t *testing.T) {
	d := net("lan", "new")
	d.SameAs = []string{"old"}
	if got := Diff([]resource.Resource{d}, []host.Existing{have(net("lan", "old"))}); len(got) != 0 {
		t.Errorf("want no actions, got %s", summarise(got))
	}
	if got := summarise(Diff([]resource.Resource{d}, []host.Existing{have(net("lan", "other"))})); got != "~network.lan" {
		t.Errorf("got %q, want ~network.lan", got)
	}
	// A real change to a network written with containers on record names only
	// what changed.
	d.Network = &resource.Network{Mode: "nat", IsolateGuests: true}
	e := have(net("lan", "other"))
	old := *d.Network
	old.IsolateGuests, old.Containers = false, true
	e.Spec = (resource.Resource{Kind: resource.KindNetwork, Network: &old}).SpecJSON()
	if got := Diff([]resource.Resource{d}, []host.Existing{e}); len(got) != 1 || strings.Join(got[0].Changes, ",") != "isolate_guests" {
		t.Errorf("changes = %v, want only isolate_guests", got)
	}
	d.Network = &resource.Network{Mode: "nat", Block: []string{"host"}}
	if got := Diff([]resource.Resource{d}, []host.Existing{e}); len(got) != 1 || describe(got[0]) != "update: block (restarts the network and what is on it)" {
		t.Errorf("a changed block: %+v", got)
	}
}

// A network's unit that an older version wrote is written again without a
// restart, and one that is started is written again first. No guest's is.
func TestDiffDatedUnit(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[network.lan]\nsubnet = \"10.50.0.0/24\"\n[vm.web]\nimage = \"x\"\nnetworks = [\"lan\"]\n"+
		"[container.dns]\nimage = \"x\"\ncommand = [\"/bin/dns\"]\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	desired := resource.FromConfig(c)
	var now, old []host.Existing
	for _, r := range desired {
		if r.Container != nil {
			r.Container.Run = &resource.Run{Argv: []string{"/bin/dns"}}
		}
		e := have(r)
		e.Spec, e.Content = r.SpecJSON(), unit.Render(r, unit.Options{Bin: "/opt/spawnah"}).Content
		now = append(now, e)
		e.Content = strings.Replace(e.Content, "[Service]\n", "[Service]\nNice=1\n", 1)
		old = append(old, e)
	}
	if got := Diff(desired, now); len(got) != 0 {
		t.Errorf("want no actions, got %s", summarise(got))
	}
	got := Diff(desired, old)
	if len(got) != 1 || got[0].ID() != "network.lan" || got[0].Op != Update || !got[0].UnitOnly || got[0].Destructive() ||
		describe(got[0]) != "update: unit file (as this version of spawnah writes it, with no restart)" {
		t.Errorf("a unit of an older version: %+v", got)
	}
	i := slices.IndexFunc(old, func(e host.Existing) bool { return e.Kind == resource.KindNetwork })
	old[i].Disabled = true
	if got := Diff(desired, old); len(got) != 1 || got[0].Op != Start || got[0].UnitOnly ||
		describe(got[0]) != "enable (running, but kept from starting at boot); unit file (as this version of spawnah writes it, with no restart)" {
		t.Errorf("one kept from boot: %+v", got)
	}
	old[i].Active = false
	if got := Diff(desired, old); len(got) != 1 || !strings.HasPrefix(describe(got[0]), "start (stopped); unit file (") {
		t.Errorf("a stopped one: %+v", got)
	}
	old[i].Edited = true
	if got := Diff(desired, old); len(got) != 1 || got[0].Op != Update || got[0].UnitOnly {
		t.Errorf("one changed by hand: %+v", got)
	}
}

// So is a VM's of which the older version did not keep the data disk, one
// that is started by hand too, up or down, and neither is started for it.
func TestDiffDatedDataDisk(t *testing.T) {
	c, err := config.Parse("project = \"lab\"\n[vm.db]\nimage = \"x\"\ndata = \"1G\"\n[vm.hand]\nimage = \"x\"\ndata = \"1G\"\nautostart = false\n", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	desired := resource.FromConfig(c)
	var existing []host.Existing
	for _, r := range desired {
		e := have(r)
		e.Spec, e.Content = r.SpecJSON(), strings.Replace(unit.Render(r, unit.Options{Bin: "/opt/spawnah"}).Content, ",create=open", "", 1)
		existing = append(existing, e)
	}
	for _, down := range []bool{false, true} {
		existing[1].Active, existing[1].Disabled = !down, true
		got := Diff(desired, existing)
		if len(got) != 2 || !got[0].UnitOnly || !got[1].UnitOnly || got[0].Op != Update || got[1].Op != Update {
			t.Errorf("down %v: %+v", down, got)
		}
	}
	existing[0].Active = false
	if got := Diff(desired, existing); len(got) != 2 || got[0].Op != Start || !strings.HasPrefix(describe(got[0]), "start (stopped); unit file (") {
		t.Errorf("a stopped one: %+v", got)
	}
}

func TestDiffOpsAndOrder(t *testing.T) {
	desired := []resource.Resource{
		net("lan", "new"),             // hash changed -> update
		net("dmz", "x"),               // new -> create
		vm("web", "h2", "disk"),       // config changed, same disk -> update
		vm("db", "h2", "disk2"),       // disk changed -> replace
		vm("cache", "h", "d"),         // new -> create
		vm("same", "same", "samedsk"), // unchanged
	}
	existing := []host.Existing{
		have(net("lan", "old")),
		have(net("gone", "x")),
		have(vm("web", "h1", "disk")),
		have(vm("db", "h1", "disk1")),
		have(vm("old", "h", "d")),
		have(vm("same", "same", "samedsk")),
	}
	got := summarise(Diff(desired, existing))
	want := "-vm.old ~network.lan +network.dmz ~vm.web -/+vm.db +vm.cache -network.gone"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestDiffStartsStopped(t *testing.T) {
	d := []resource.Resource{net("lan", "a"), vm("web", "b", "c"), vm("db", "old", "c")}
	stopped := have(d[1])
	stopped.Active = false
	changed := have(vm("db", "new", "c"))
	changed.Active = false // an update restarts it anyway
	got := summarise(Diff(d, []host.Existing{have(d[0]), stopped, changed}))
	if want := ">vm.web ~vm.db"; got != want {
		t.Errorf("got %s; want %s", got, want)
	}
}

func TestDestroyAll(t *testing.T) {
	existing := []host.Existing{have(net("lan", "a")), have(vm("web", "b", "c"))}
	if got, want := summarise(DestroyAll(existing)), "-vm.web -network.lan"; got != want {
		t.Errorf("got %s; want %s", got, want)
	}
}

func TestDestructive(t *testing.T) {
	n, v := have(net("lan", "a")), have(vm("web", "b", "c"))
	d := vm("web", "b2", "c2")
	cases := []struct {
		a    Action
		want bool
	}{
		{Action{Op: Delete, Existing: &n}, false},
		{Action{Op: Delete, Existing: &v}, true},
		{Action{Op: Replace, Desired: &d, Existing: &v}, true},
		{Action{Op: Update, Desired: &d, Existing: &v}, false},
		{Action{Op: Create, Desired: &d}, false},
	}
	for _, c := range cases {
		if got := c.a.Destructive(); got != c.want {
			t.Errorf("%s%s: Destructive() = %v", symbols[c.a.Op], c.a.ID(), got)
		}
	}
}

func TestRender(t *testing.T) {
	var buf bytes.Buffer
	Render(&buf, nil)
	if !strings.Contains(buf.String(), "No changes") {
		t.Errorf("empty plan: %q", buf.String())
	}

	buf.Reset()
	d := []resource.Resource{net("lan", "a"), vm("web", "b", "c")}
	Render(&buf, Diff(d, nil))
	out := buf.String()
	for _, want := range []string{"+ network.lan  create", "+ vm.web       create", "Plan: 2 to create."} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestChanges(t *testing.T) {
	old := `{"machine":"lab-web","image":"os:1","cpus":1,"memory":1,"disk":10,"network":"lan","bridge":"sp-a","tpm":false,"secure_boot":false,"root_ssh_keys":["k1"]}`
	cases := map[string]struct {
		new  string
		want string
	}{
		"one setting":      {strings.Replace(old, `"memory":1`, `"memory":2`, 1), "memory"},
		"several, sorted":  {strings.NewReplacer(`"cpus":1`, `"cpus":4`, `"tpm":false`, `"tpm":true`).Replace(old), "cpus, tpm"},
		"list":             {strings.Replace(old, `["k1"]`, `["k1","k2"]`, 1), "root_ssh_keys"},
		"setting added":    {strings.Replace(old, `"tpm":false`, `"tpm":false,"hostname":"web"`, 1), "hostname"},
		"setting removed":  {strings.Replace(old, `,"root_ssh_keys":["k1"]`, ``, 1), "root_ssh_keys"},
		"derived only":     {strings.Replace(old, `"bridge":"sp-a"`, `"bridge":"sp-b"`, 1), ""},
		"network & bridge": {strings.NewReplacer(`"network":"lan"`, `"network":"dmz"`, `"sp-a"`, `"sp-b"`).Replace(old), "network"},
		"same":             {old, ""},
	}
	for name, c := range cases {
		if got := strings.Join(changes(c.new, old), ", "); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	if got := changes(old, ""); got != nil {
		t.Errorf("unit with no recorded spec: %v", got)
	}
}

func TestRenderSaysWhy(t *testing.T) {
	d := vm("web", "h2", "disk")
	e := have(vm("web", "h1", "disk"))
	var buf bytes.Buffer
	Render(&buf, []Action{{Op: Update, Desired: &d, Existing: &e, Changes: []string{"cpus", "memory"}}})
	if !strings.Contains(buf.String(), "update: cpus, memory (restarts the VM, disk kept)") {
		t.Errorf("got:\n%s", buf.String())
	}
	buf.Reset()
	Render(&buf, []Action{{Op: Update, Desired: &d, Existing: &e}})
	if !strings.Contains(buf.String(), "update: rendered differently by this version of spawnah") {
		t.Errorf("got:\n%s", buf.String())
	}
}

func TestChangesNameDefaultRoute(t *testing.T) {
	if got := changes(`{"no_default_route":true}`, `{}`); len(got) != 1 || got[0] != "default_route" {
		t.Errorf("changes = %v", got)
	}
}

func TestChangesNameTheSpecKey(t *testing.T) {
	got := changes(`{"host_bridge":"br1","mac":"x"}`, `{"host_bridge":"br0","mac":"x"}`)
	if len(got) != 1 || got[0] != "bridge" {
		t.Errorf("changes = %v", got)
	}
}

func TestMovedImageIsAReplace(t *testing.T) {
	d := []resource.Resource{net("lan", "a"), vm("web", "b", "c")}
	d[1].VM = &resource.VM{Image: "quay.io/example/os:1"}
	existing := []host.Existing{have(d[0]), have(d[1])}
	existing[1].ImageDigest = "sha256:old"

	for _, now := range []string{"", "sha256:old"} {
		d[1].ImageDigest = now
		if got := Diff(d, existing); len(got) != 0 {
			t.Errorf("digest %q: %v", now, summarise(got))
		}
	}
	d[1].ImageDigest = "sha256:new"
	got := Diff(d, existing)
	if len(got) != 1 || got[0].Op != Replace || !strings.Contains(describe(got[0]), "has moved, sha256:old to sha256:new)") ||
		got[0].ImageFrom != "sha256:old" || got[0].ImageTo != "sha256:new" {
		t.Errorf("moved: %v", summarise(got))
	}
	// A VM whose disk was built before digests were recorded is left alone.
	existing[1].ImageDigest = ""
	if got := Diff(d, existing); len(got) != 0 {
		t.Errorf("no recorded digest: %v", summarise(got))
	}
}

// A VM keeps its disk when it only has to grow, and when its image is now
// named by the digest the disk was built from. Anything else replaces it.
func TestDiskIsKept(t *testing.T) {
	built, other, index := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64), "sha256:"+strings.Repeat("c", 64)
	const tag = `image = "quay.io/example/os:1"`
	pin := func(digest string) string { return `image = "quay.io/example/os@` + digest + `"` }
	const kept = "image (pinned to what the disk was built from)"
	of := func(keys string) resource.Resource {
		t.Helper()
		c, err := config.Parse("project = \"lab\"\n[vm.web]\n"+keys+"\n", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return resource.FromConfig(c)[0]
	}
	file := `disk_from = "` + filepath.Join(t.TempDir(), "d.raw") + `"`
	if err := os.WriteFile(strings.Split(file, `"`)[1], nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, was, now string
		// digest is what the image was found to stand for, and recorded what
		// is on record, if not built.
		digest, recorded string
		noSpec           bool
		op               Op
		says             string
		asks             bool
	}{
		{name: "grows", was: tag, now: tag + "\ndisk = \"20G\"", op: Update, says: "disk (10G to 20G)"},
		{name: "grows with another change", was: tag, now: tag + "\ndisk = \"20G\"\ncpus = 2", op: Update, says: "cpus, disk (10G to 20G)"},
		{name: "shrinks", was: tag, now: tag + "\ndisk = \"8G\"", op: Replace, says: "disk"},
		{name: "grows, no spec on record", was: tag, now: tag + "\ndisk = \"20G\"", noSpec: true, op: Replace},
		{name: "grows, another filesystem", was: tag, now: tag + "\ndisk = \"20G\"\ninstall.filesystem = \"ext4\"", op: Replace, says: "disk, install"},
		{name: "grows, another image", was: tag, now: "image = \"quay.io/example/os:2\"\ndisk = \"20G\"", op: Replace, says: "disk, image"},
		{name: "grows, ephemeral", was: tag + "\nephemeral = true", now: tag + "\nephemeral = true\ndisk = \"20G\"", op: Replace, says: "disk"},
		{name: "a copy grows", was: file, now: file + "\ndisk = \"20G\"", op: Update, says: "disk (10G to 20G)"},
		{name: "an import grows", was: "disk_import = \"" + other + "\"", now: "disk_import = \"" + other + "\"\ndisk = \"20G\"", op: Update, says: "disk (10G to 20G)"},
		{name: "another import", was: "disk_import = \"" + other + "\"", now: "disk_import = \"" + index + "\"\ndisk = \"20G\"", op: Replace, says: "disk, disk_import"},
		{name: "pinned", was: tag, now: pin(built), op: Update, says: kept},
		{name: "pinned & grows", was: tag, now: pin(built) + "\ndisk = \"20G\"", op: Update, says: "disk (10G to 20G), " + kept},
		{name: "pinned to an index", was: tag, now: pin(index), digest: built, op: Update, says: kept},
		{name: "pinned to an index not looked up", was: tag, now: pin(index), op: Replace, says: "image", asks: true},
		{name: "pinned to another", was: tag, now: pin(index), digest: other, op: Replace, says: "image", asks: true},
		{name: "pinned, nothing on record", was: tag, now: pin(built), recorded: "none", op: Replace, says: "image"},
		{name: "pinned, another filesystem", was: tag, now: pin(built) + "\ninstall.filesystem = \"ext4\"", op: Replace, says: "image, install"},
		{name: "pinned from the start, now with a tag", was: pin(built), now: `image = "quay.io/example/os:1@` + built + `"`, recorded: "none", op: Update, says: kept},
		{name: "pinned from the start, now on a mirror", was: pin(built), now: `image = "mirror.example/os@` + built + `"`, recorded: "none", op: Update, says: kept},
		{name: "pinned to an index, now with a tag", was: pin(index), now: `image = "quay.io/example/os:1@` + index + `"`, op: Update, says: kept},
		{name: "pinned from the start, now to another", was: pin(built), now: pin(other), recorded: "none", op: Replace, says: "image"},
		{name: "pinned from the start, now a tag", was: pin(built), now: tag, recorded: "none", op: Replace, says: "image"},
		{name: "another tag of the same image", was: tag, now: `image = "quay.io/example/os:2"`, digest: built, op: Replace, says: "image"},
	} {
		was, now := of(c.was), of(c.now)
		now.ImageDigest = c.digest
		e := have(was)
		e.Spec, e.ImageDigest = was.SpecJSON(), built
		if c.noSpec {
			e.Spec = ""
		}
		if c.recorded == "none" {
			e.ImageDigest = ""
		}
		got := Diff([]resource.Resource{now}, []host.Existing{e})
		if len(got) != 1 || got[0].Op != c.op || strings.Join(got[0].Changes, ", ") != c.says {
			t.Errorf("%s: %+v", c.name, got)
		}
		if asks := AsksPin(&now, &e); asks != c.asks {
			t.Errorf("%s: asks for the digest: %v", c.name, asks)
		}
		if got := DiffReplacing([]resource.Resource{now}, []host.Existing{e}, []string{"web"}); len(got) != 1 || got[0].Op != Replace {
			t.Errorf("%s, with --replace: %+v", c.name, got)
		}
	}
}

// An ephemeral VM whose image moved gets a new disk put by, not a replace:
// it keeps nothing on its disk, so nothing has to stop.
func TestMovedImageOfEphemeralVMIsARefresh(t *testing.T) {
	job := vm("job", "h", "d")
	job.VM = &resource.VM{Image: "quay.io/example/os:1", Ephemeral: true}
	job.ImageDigest = "sha256:new"
	was := have(job)
	was.ImageDigest = "sha256:old"

	actions := Diff([]resource.Resource{job}, []host.Existing{was})
	if len(actions) != 1 || actions[0].Op != Refresh || actions[0].Destructive() {
		t.Fatalf("actions = %+v", actions)
	}
	var out strings.Builder
	Render(&out, actions)
	if !strings.Contains(out.String(), "^ vm.job  refresh: image (quay.io/example/os:1 has moved, sha256:old to sha256:new) (a new disk from its next start; nothing is stopped)") ||
		!strings.Contains(out.String(), "Plan: 1 to refresh.") {
		t.Errorf("plan:\n%s", out.String())
	}

	changed := was
	changed.Hash = "another"
	if actions := Diff([]resource.Resource{job}, []host.Existing{changed}); len(actions) != 1 || actions[0].Op != Replace || slices.Contains(actions[0].Changes, rebuildAsked) {
		t.Errorf("with another change too: %+v", actions)
	}
	kept := job
	kept.VM = &resource.VM{Image: "quay.io/example/os:1"}
	if actions := Diff([]resource.Resource{kept}, []host.Existing{was}); len(actions) != 1 || actions[0].Op != Replace || !slices.Contains(actions[0].Changes, rebuildAsked) {
		t.Errorf("a VM that keeps its disk: %+v", actions)
	}
}

// An ephemeral VM whose disk was built with nothing on record of its image
// is refreshed, which records it; any other VM is left alone.
func TestUnrecordedImageOfEphemeralVMIsARefresh(t *testing.T) {
	for _, ephemeral := range []bool{true, false} {
		vm := &resource.VM{Image: "x:1", Ephemeral: ephemeral}
		d := resource.Resource{Project: "lab", Kind: resource.KindVM, Name: "job", Hash: "h", DiskHash: "d", ImageDigest: "sha256:now", VM: vm}
		e := host.Existing{Project: "lab", Kind: resource.KindVM, Name: "job", Hash: "h", DiskHash: "d", Active: true}
		actions := Diff([]resource.Resource{d}, []host.Existing{e})
		if ephemeral && (len(actions) != 1 || actions[0].Op != Refresh || actions[0].Destructive()) {
			t.Errorf("ephemeral: %+v", actions)
		}
		if !ephemeral && len(actions) != 0 {
			t.Errorf("not ephemeral: %+v", actions)
		}
		// One that is stopped is started as ever, and not refreshed.
		e.Active = false
		if actions := Diff([]resource.Resource{d}, []host.Existing{e}); len(actions) != 1 || actions[0].Op != Start {
			t.Errorf("stopped, ephemeral %v: %+v", ephemeral, actions)
		}
	}
}

func TestDiffReplacing(t *testing.T) {
	d := []resource.Resource{net("lan", "a"), vm("web", "b", "c"), vm("db", "d", "e"), vm("new", "f", "g")}
	e := []host.Existing{have(d[0]), have(d[1]), have(d[2])}

	// One VM named: it alone is replaced, though nothing about it changed.
	actions := DiffReplacing(d, e, []string{"web", "new"})
	if got := summarise(actions); got != "-/+vm.web +vm.new" {
		t.Fatalf("plan = %q", got)
	}
	if !actions[0].Destructive() || len(actions[0].Changes) != 1 || actions[0].Changes[0] != Asked {
		t.Errorf("replace = %+v", actions[0])
	}
	if got := summarise(DiffReplacing(d, e, []string{"lan"})); got != "+vm.new" {
		t.Errorf("plan = %q", got)
	}
	e[1].Hash, e[2].Active = "old", false
	if got := summarise(DiffReplacing(d, e, []string{"web", "db"})); got != "-/+vm.web -/+vm.db +vm.new" {
		t.Errorf("plan = %q", got)
	}
}

// Replacing a VM that boots a UKI, and did before, loses no disk.
func TestReplaceDiskless(t *testing.T) {
	desired := &resource.Resource{Project: "lab", Kind: resource.KindVM, Name: "d", VM: &resource.VM{UKI: "/d.efi", Data: 1 << 30}}
	uki := Action{Op: Replace, Desired: desired, Existing: &host.Existing{Spec: `{"uki":"/d.efi"}`}}
	disk := Action{Op: Replace, Desired: desired, Existing: &host.Existing{Spec: `{"image":"x"}`}}
	if !uki.Diskless() || disk.Diskless() {
		t.Errorf("diskless: %v %v", uki.Diskless(), disk.Diskless())
	}
	if got := describe(uki); !strings.Contains(got, "TPM state and firmware variables made afresh") {
		t.Error(got)
	}
	if got := describe(disk); !strings.Contains(got, "DATA ON IT IS LOST") {
		t.Error(got)
	}
}

// A container whose image has moved and nothing else is an Update that a
// refresh may do; with any other change, or a unit changed by hand, it is not.
func TestDiffContainerImageOnly(t *testing.T) {
	want := resource.Resource{Project: "lab", Kind: resource.KindContainer, Name: "mirror", Hash: "a",
		ImageDigest: "sha256:new", Container: &resource.Container{Image: "example.org/zot:latest"}}
	ct := func(hash, digest string, edited bool) host.Existing {
		e := have(want)
		e.Hash, e.ImageDigest, e.Edited = hash, digest, edited
		return e
	}
	for _, tc := range []struct {
		name         string
		e            host.Existing
		update, only bool
	}{
		{"moved", ct("a", "sha256:old", false), true, true},
		{"not on record", ct("a", "", false), true, true},
		{"moved & changed", ct("b", "sha256:old", false), true, false},
		{"moved & edited", ct("a", "sha256:old", true), true, false},
		{"not moved", ct("a", "sha256:new", false), false, false},
	} {
		got := Diff([]resource.Resource{want}, []host.Existing{tc.e})
		switch {
		case !tc.update && len(got) != 0:
			t.Errorf("%s: want nothing, got %s", tc.name, summarise(got))
		case tc.update && (len(got) != 1 || got[0].Op != Update || got[0].ImageOnly != tc.only):
			t.Errorf("%s: got %s, want an update, image only %v", tc.name, summarise(got), tc.only)
		}
	}
}

// A network renamed in the spec keeps its subnet. Its new bridge cannot have
// that subnet while the old one has it, so the old network goes before the
// new one is made; one whose subnet nothing takes still goes last.
func TestDiffRenamedNetworkGoesFirst(t *testing.T) {
	spec := func(name, subnet string) *resource.Network {
		p := netip.MustParsePrefix(subnet)
		return &resource.Network{Bridge: resource.BridgeName("lab", name), Mode: "nat", Subnet: p, Gateway: p.Addr().Next()}
	}
	want := net("wan", "h")
	want.Network = spec("wan", "10.50.0.0/24")
	renamed := net("lan", "h")
	renamed.Network = spec("lan", "10.50.0.0/24")
	other := net("dmz", "h")
	other.Network = spec("dmz", "10.60.0.0/24")
	var existing []host.Existing
	for _, r := range []resource.Resource{renamed, other} {
		e := have(r)
		e.Spec = r.SpecJSON()
		existing = append(existing, e)
	}
	if got := summarise(Diff([]resource.Resource{want}, existing)); got != "-network.lan +network.wan -network.dmz" {
		t.Errorf("got %s", got)
	}
}

// New ports are published with no restart, and up starts a guest that is not
// running, which one on its way up counts as. With any other change the guest
// restarts.
func TestDiffPorts(t *testing.T) {
	guest := func(hash, ports string, manual bool) resource.Resource {
		ct := &resource.Container{Image: "x", Manual: manual}
		if ports != "" {
			ct.Ports = []string{ports}
		}
		return resource.Resource{Project: "lab", Kind: resource.KindContainer, Name: "web", Hash: hash, Container: ct}
	}
	for _, tc := range []struct {
		name                     string
		want, was                resource.Resource
		stopped, disabled, moved bool
		only, enables, starts    bool
	}{
		{name: "added", want: guest("a", "80:80", false), was: guest("a", "", false), only: true},
		{name: "changed", want: guest("a", "80:80", false), was: guest("a", "81:80", false), only: true},
		{name: "removed", want: guest("a", "", false), was: guest("a", "80:80", false), only: true},
		{name: "stopped", want: guest("a", "80:80", false), was: guest("a", "", false), stopped: true, only: true, starts: true},
		{name: "stopped by down", want: guest("a", "80:80", false), was: guest("a", "", false), stopped: true, disabled: true, only: true, starts: true},
		{name: "kept from boot", want: guest("a", "80:80", false), was: guest("a", "", false), disabled: true, only: true, enables: true},
		{name: "by hand", want: guest("a", "80:80", true), was: guest("a", "", true), stopped: true, disabled: true, only: true},
		{name: "with another change", want: guest("b", "80:80", false), was: guest("a", "", false)},
		{name: "with a moved image", want: guest("a", "80:80", false), was: guest("a", "", false), moved: true},
	} {
		e := have(tc.was)
		e.Active, e.Disabled, e.Spec = !tc.stopped, tc.disabled, tc.was.SpecJSON()
		if tc.moved {
			tc.want.ImageDigest, e.ImageDigest = "sha256:new", "sha256:old"
		}
		got := Diff([]resource.Resource{tc.want}, []host.Existing{e})
		if len(got) != 1 || got[0].Op != Update || got[0].PortsOnly != tc.only || got[0].ImageOnly || !slices.Contains(got[0].Changes, "ports") {
			t.Errorf("%s: got %+v", tc.name, got)
			continue
		}
		if s := describe(got[0]); strings.Contains(s, "(nothing is restarted") != tc.only || strings.Contains(s, "is enabled") != tc.enables || got[0].Enables() != tc.enables ||
			strings.Contains(s, "is started") != tc.starts || got[0].Starts() != tc.starts {
			t.Errorf("%s: %s", tc.name, s)
		}
	}
	same := guest("a", "80:80", false)
	e := have(same)
	e.Active, e.Spec = true, same.SpecJSON()
	if got := Diff([]resource.Resource{same}, []host.Existing{e}); len(got) != 0 {
		t.Errorf("the same ports: %+v", got)
	}
}
