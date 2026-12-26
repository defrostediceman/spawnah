// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const templateSpec = `
project = "lab"

[network.ci]
subnet = "10.60.0.0/24"

[network.other]
subnet = "10.61.0.0/24"

[vm_template.runner]
image          = "quay.io/fedora/fedora-bootc:45"
cpus           = 4
memory         = "4G"
ephemeral      = true
healthy_status = "ready"
networks       = ["ci"]
labels         = { role = "ci", runner = "{name}" }
install        = { bootloader = "grub", kernel_args = ["console=hvc0", "x.name={name}"] }
inject.hostname = "{name}"
smbios         = { serial = "sn-{name}", manufacturer = "lab" }

[vm.runner1]
template = "runner"
ip       = "10.60.0.11"

[vm.runner2]
template = "runner"
ip       = "10.61.0.12"
memory   = "2G"
networks = ["other"]
labels   = { pool = "small" }
install  = { kernel_args = ["quiet"] }
smbios   = { serial = "own" }
`

// The same spec, each VM written out.
const writtenSpec = `
project = "lab"

[network.ci]
subnet = "10.60.0.0/24"

[network.other]
subnet = "10.61.0.0/24"

[vm.runner1]
image          = "quay.io/fedora/fedora-bootc:45"
cpus           = 4
memory         = "4G"
ephemeral      = true
healthy_status = "ready"
networks       = ["ci"]
ip             = "10.60.0.11"
labels         = { role = "ci", runner = "runner1" }
install        = { bootloader = "grub", kernel_args = ["console=hvc0", "x.name=runner1"] }
inject.hostname = "runner1"
smbios         = { serial = "sn-runner1", manufacturer = "lab" }

[vm.runner2]
image          = "quay.io/fedora/fedora-bootc:45"
cpus           = 4
memory         = "2G"
ephemeral      = true
healthy_status = "ready"
networks       = ["other"]
ip             = "10.61.0.12"
labels         = { role = "ci", runner = "runner2", pool = "small" }
install        = { bootloader = "grub", kernel_args = ["quiet"] }
inject.hostname = "runner2"
smbios         = { serial = "own", manufacturer = "lab" }
`

func TestTemplateIsTheSameAsWrittenOut(t *testing.T) {
	got, err := Parse(templateSpec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want, err := Parse(writtenSpec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("with a template:\n%+v\nwritten out:\n%+v", got.VMs, want.VMs)
	}
	if got.Templates != nil || got.VMs["runner1"].Template != "" {
		t.Error("the templates are left in the parsed spec")
	}
}

func TestTemplateOverrides(t *testing.T) {
	c, err := Parse(templateSpec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := c.VMs["runner1"], c.VMs["runner2"]
	if r1.Memory != 4*GiB || r2.Memory != 2*GiB {
		t.Errorf("memory = %v and %v: want the template's 4G, and runner2's own 2G", r1.Memory, r2.Memory)
	}
	if !slices.Equal(r2.Networks, []string{"other"}) {
		t.Errorf("runner2 networks = %v: a list is the VM's alone", r2.Networks)
	}
	if want := map[string]string{"role": "ci", "runner": "runner2", "pool": "small"}; !reflect.DeepEqual(r2.Labels, want) {
		t.Errorf("runner2 labels = %v: tables merge key by key", r2.Labels)
	}
	if r2.Install.Bootloader != "grub" || !slices.Equal(r2.Install.KernelArgs, []string{"quiet"}) {
		t.Errorf("runner2 install = %+v: want the template's bootloader & its own kernel_args", r2.Install)
	}
	if r1.Inject.Hostname != "runner1" || r1.SMBIOS.Serial != "sn-runner1" {
		t.Errorf("runner1: hostname %q, serial %q: want {name} filled in", r1.Inject.Hostname, r1.SMBIOS.Serial)
	}
}

func TestTemplateNotChanged(t *testing.T) {
	// One VM's merge must not reach into another's, or into the template.
	spec := `
project = "lab"
[vm_template.base]
image = "quay.io/fedora/fedora-bootc:45"
labels = { a = "1" }
[vm.one]
template = "base"
labels = { b = "2" }
[vm.two]
template = "base"
`
	c, err := Parse(spec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"a": "1"}; !reflect.DeepEqual(c.VMs["two"].Labels, want) {
		t.Errorf("two's labels = %v: one's own label reached it", c.VMs["two"].Labels)
	}
}

func TestTemplateInEnvironment(t *testing.T) {
	spec := `
project = "lab"
[vm_template.base]
image = "quay.io/fedora/fedora-bootc:45"
inject.hostname = "{name}"
[env.dev.vm.web]
template = "base"
`
	c, err := Parse(spec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	v, ok := c.VMs["dev-web"]
	if !ok || v.Image == "" {
		t.Fatalf("dev-web = %+v: want it made from the template", v)
	}
	if v.Inject.Hostname != "dev-web" {
		t.Errorf("hostname = %q: want the name the VM has in the project, dev-web", v.Inject.Hostname)
	}
}

func TestTemplateErrors(t *testing.T) {
	base := "project = \"lab\"\n"
	for _, tt := range []struct{ name, spec, want string }{
		{"no such template", `[vm.a]
template = "nope"`, `vm.a: template "nope": there is no vm_template.nope`},
		{"no such template in an environment", `[env.dev.vm.a]
template = "nope"`, `env.dev.vm.a: template "nope": there is no vm_template.nope`},
		{"nested", `[vm_template.a]
image = "x"
[vm_template.b]
template = "a"`, `vm_template.b: a template cannot use another`},
		{"bad name", `[vm_template.Big]
image = "x"`, `vm_template.Big: name must start`},
		{"unknown key in a template", `[vm_template.a]
imag = "x"
[vm.v]
template = "a"`, `unknown key "vm_template.a.imag"`},
		{"wrong type in a template", `[vm_template.a]
cpus = "four"`, `cpus`},
		{"bad value, written where it is", `[vm_template.a]
memory = "lots"`, `vm_template.a.memory`},
		{"wrong only in the VM, named by it", `[vm_template.a]
image = "quay.io/fedora/fedora-bootc:45"
healthy_status = "ready"
[vm.v]
template = "a"`, `vm.v: healthy_status`},
		{"template of the wrong type", `[vm.v]
template = 3`, `template`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(base+tt.spec, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want one containing %q", err, tt.want)
			}
		})
	}
}

func TestExpanded(t *testing.T) {
	out, err := Expanded(templateSpec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "template") || strings.Contains(out, NameToken) {
		t.Errorf("Expanded left templates in:\n%s", out)
	}
	got, err := Parse(out, t.TempDir())
	if err != nil {
		t.Fatalf("Expanded's output does not parse: %v\n%s", err, out)
	}
	want, err := Parse(templateSpec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Expanded's output parses to\n%+v\nnot\n%+v", got.VMs, want.VMs)
	}
	// A spec without templates comes out as the same spec.
	plain, err := Expanded(writtenSpec)
	if err != nil {
		t.Fatal(err)
	}
	got, err = Parse(plain, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := Parse(writtenSpec, t.TempDir()); !reflect.DeepEqual(got, want) {
		t.Error("Expanded changed a spec with no templates")
	}
}

// toml.Decode takes a key in any case, so a spec with templates may have any
// too, as long as a VM and its template have the same.
func TestTemplateKeysInAnyCase(t *testing.T) {
	c, err := Parse(`
project = "lab"
[VM_Template.t]
Image = "quay.io/fedora/fedora-bootc:45"
Memory = "4G"
cpus = 4
Inject = { Files = { "/etc/app" = "/srv/1", "/etc/Pool" = "/srv/1" } }
[Vm.a]
Template = "t"
Memory = "2G"
Inject = { Files = { "/etc/App" = "/srv/2", "/etc/pool" = "/srv/2" } }
[Env.dev.VM.b]
TEMPLATE = "t"
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	v := c.VMs["a"]
	if v.Memory != 2*GiB || v.CPUs != 4 || v.Image == "" || v.Template != "" {
		t.Errorf("a = memory %v, cpus %d, image %q, template %q: want the VM's memory and the template's other keys",
			v.Memory, v.CPUs, v.Image, v.Template)
	}
	// The files' names are the user's own, where case matters.
	want := map[string]string{"/etc/app": "/srv/1", "/etc/App": "/srv/2", "/etc/Pool": "/srv/1", "/etc/pool": "/srv/2"}
	if !reflect.DeepEqual(v.Inject.Files, want) {
		t.Errorf("a's files = %v, want %v", v.Inject.Files, want)
	}
	if v := c.VMs["dev-b"]; v.Memory != 4*GiB || v.CPUs != 4 {
		t.Errorf("dev-b = %+v: want the template's keys", v)
	}
}

func TestTemplateKeySpelledTwoWays(t *testing.T) {
	const head = "project = \"lab\"\n[vm_template.t]\nimage = \"quay.io/fedora/fedora-bootc:45\"\n"
	for spec, want := range map[string]string{
		"memory = \"4G\"\n[vm.a]\ntemplate = \"t\"\nMemory = \"2G\"\n":                     `"vm.a.Memory" and "vm.a.memory" are one key`,
		"[env.dev.vm.a]\ntemplate = \"t\"\nImage = \"x\"\n":                                `"env.dev.vm.a.Image" and "env.dev.vm.a.image" are one key`,
		"Inject.hostname = \"x\"\n[vm.a]\ntemplate = \"t\"\ninject.hostname = \"y\"\n":     `"vm.a.Inject" and "vm.a.inject" are one key`,
		"inject.hostname = \"x\"\n[vm.a]\ntemplate = \"t\"\ninject.\"hoſtname\" = \"y\"\n": `"vm.a.inject.hostname" and "vm.a.inject.hoſtname" are one key`,
		"Labels = { a = \"1\" }\n[vm.a]\ntemplate = \"t\"\nlabels = { b = \"2\" }\n":       `"vm.a.Labels" and "vm.a.labels" are one key`,
		"[vm.labels]\ntemplate = \"t\"\nImage = \"x\"\n":                                   `"vm.labels.Image" and "vm.labels.image" are one key`,
		"memory = \"4G\"\nMemory = \"2G\"\n[vm.a]\ntemplate = \"t\"\n":                     `"vm_template.t.Memory" and "vm_template.t.memory" are one key`,
		"[vm.a]\ntemplate = \"t\"\n[VM.b]\ntemplate = \"t\"\n":                             `"VM" and "vm" are one key`,
		"[vm.a]\ntemplate = \"t\"\ncards = [{ ip = \"x\", IP = \"y\" }]\n":                 `"vm.a.cards.IP" and "vm.a.cards.ip" are one key`,
		"[vm.a]\ntemplate = \"t\"\n[[vm.a.cards]]\nip = \"x\"\nIP = \"y\"\n":               `"vm.a.cards.IP" and "vm.a.cards.ip" are one key`,
	} {
		if _, err := Parse(head+spec, t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s\nerr = %v, want one containing %s", spec, err, want)
		}
	}
}

// Every table with names of the user's own is in freeNames, and no other.
func TestFreeNames(t *testing.T) {
	have := map[string]bool{}
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		for _, f := range reflect.VisibleFields(typ) {
			name := f.Tag.Get("toml")
			ft := f.Type
			if name == "" || name == "-" {
				continue
			}
			if ft.Kind() == reflect.Map {
				have[name] = true
				ft = ft.Elem()
			} else if slices.Contains(freeNames, name) && ft.Kind() == reflect.Struct {
				t.Errorf("%s in %s has keys of spawnah's", name, typ)
			}
			for ft.Kind() == reflect.Slice || ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				walk(ft)
			}
		}
	}
	walk(reflect.TypeFor[Config]())
	if got, want := slices.Sorted(maps.Keys(have)), slices.Sorted(slices.Values(freeNames)); !slices.Equal(got, want) {
		t.Errorf("the maps in Config are %q, and freeNames has %q", got, want)
	}
}
