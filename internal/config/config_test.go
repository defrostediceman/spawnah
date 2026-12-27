// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeKeyForTests test@example"

func TestParseSize(t *testing.T) {
	good := map[string]Size{"512M": 512 * MiB, "4G": 4 * GiB, "1T": TiB, "1024": 1024, "8k": 8 * KiB}
	for in, want := range good {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "G", "4GB", "-1G", "1.5G", "99999999999T"} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q): want error", in)
		}
	}
	if s := (4 * GiB).String(); s != "4G" {
		t.Errorf("String() = %q", s)
	}
}

func TestParseValid(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "id.pub"), []byte(testKey+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Parse(`
project = "lab"

[network.lan]
subnet = "10.50.0.0/24"

[vm.web]
image = "quay.io/fedora/fedora-bootc:45"
memory = "4G"
networks = ["lan"]
tpm = true

[vm.web.inject]
hostname = "web"
root_ssh_keys = ["id.pub", "`+testKey+`"]
`, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Networks["lan"].Mode; got != ModeNAT {
		t.Errorf("default mode = %q", got)
	}
	v := c.VMs["web"]
	if v.CPUs != 1 || v.Memory != 4*GiB || v.Disk != 10*GiB {
		t.Errorf("defaults: cpus=%d memory=%s disk=%s", v.CPUs, v.Memory, v.Disk)
	}
	if len(v.Inject.RootSSHKeys) != 2 || v.Inject.RootSSHKeys[0] != testKey {
		t.Errorf("keys = %q", v.Inject.RootSSHKeys)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]struct{ toml, want string }{
		"unknown key":            {`project="lab"` + "\n" + `bogus = 1`, `unknown key "bogus"`},
		"bad project":            {`project="Lab"`, "project"},
		"bad mac":                {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.a]\nimage=\"x\"\nnetworks=[\"a\"]\nmac=\"nope\"", "want six bytes"},
		"group mac":              {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.a]\nimage=\"x\"\nnetworks=[\"a\"]\nmac=\"01:00:5e:00:00:01\"", "group address"},
		"mac, no network":        {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nmac=\"52:54:00:00:00:01\"", "on no network"},
		"ip outside":             {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.a]\nimage=\"x\"\nnetworks=[\"a\"]\nip=\"10.0.1.5\"", "outside network a"},
		"ip is gateway":          {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.a]\nimage=\"x\"\nnetworks=[\"a\"]\nip=\"10.0.0.1\"", "host's address"},
		"ip is broadcast":        {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.a]\nimage=\"x\"\nnetworks=[\"a\"]\nip=\"10.0.0.255\"", "broadcast"},
		"ip v6":                  {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.a]\nimage=\"x\"\nnetworks=[\"a\"]\nip=\"fd00::5\"", "not an IPv4 address"},
		"ip, no network":         {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nip=\"10.0.0.5\"", "on no network"},
		"ip twice":               {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.a]\nimage=\"x\"\nnetworks=[\"a\"]\nip=\"10.0.0.5\"\n[vm.b]\nimage=\"x\"\nnetworks=[\"a\"]\nip=\"10.0.0.5\"", "also vm.a's"},
		"mac twice":              {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.a]\nimage=\"x\"\nnetworks=[\"a\"]\nmac=\"52:54:00:00:00:01\"\n[vm.b]\nimage=\"x\"\nnetworks=[\"a\"]\nmac=\"52:54:00:00:00:01\"", "also vm.a's"},
		"zero mac":               {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.a]\nimage=\"x\"\nnetworks=[\"a\"]\nmac=\"00:00:00:00:00:00\"", "not an address a card can have"},
		"dashed project":         {`project="lab-b"`, "only a-z and 0-9"},
		"name ends in a dash":    {`project="lab"` + "\n[vm.web-]\nimage=\"x\"", "must not end with"},
		"cache name":             {`project="images"`, "reserved"},
		"option as image":        {`project="lab"` + "\n[vm.a]\nimage=\"--root=/x\"", "not an image reference"},
		"bad mode":               {`project="lab"` + "\n[network.a]\nmode=\"bridge\"\nsubnet=\"10.0.0.0/24\"", "mode"},
		"host bits":              {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.5/24\"", "host bits set"},
		"ipv6":                   {`project="lab"` + "\n[network.a]\nsubnet=\"fd00::/64\"", "only IPv4"},
		"overlap":                {`project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/16\"\n[network.b]\nsubnet=\"10.0.5.0/24\"", "overlap"},
		"no image":               {`project="lab"` + "\n[vm.a]\ncpus=1", "image is required"},
		"missing network":        {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nnetworks=[\"nope\"]", "not a defined network"},
		"17 networks":            {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nnetworks=[\"a\",\"b\",\"c\",\"d\",\"e\",\"f\",\"g\",\"h\",\"i\",\"j\",\"k\",\"l\",\"m\",\"n\",\"o\",\"p\",\"q\"]", "at most 16 of the spec's networks"},
		"small disk":             {`project="lab"` + "\n[vm.a]\nimage=\"x\"\ndisk=\"1G\"", "at least 4G"},
		"bad size":               {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nmemory=\"lots\"", "invalid size"},
		"missing key":            {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject]\nroot_ssh_keys=[\"nope.pub\"]", "nope.pub"},
		"unknown upgrade":        {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nupgrade=\"never\"", "want guest or rebuild"},
		"upgrade, no image":      {`project="lab"` + "\n[vm.a]\ndisk_import=\"sha256:" + strings.Repeat("a", 64) + "\"\nupgrade=\"guest\"", "made from an image"},
		"guest, ephemeral":       {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nephemeral=true\nupgrade=\"guest\"", "an ephemeral VM keeps nothing"},
		"long ephemeral":         {`project="buildfarm2026"` + "\n[vm.runner-almalinux-10-x86]\nimage=\"x\"\nephemeral=true", "an ephemeral VM allows 32"},
		"uptime, not ephemeral":  {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nmax_uptime=\"7h\"", "ephemeral = true"},
		"short uptime":           {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nephemeral=true\nmax_uptime=\"30s\"", "at least 1m"},
		"no uptime":              {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nephemeral=true\nmax_uptime=\"0s\"", "invalid time"},
		"healthy, not ephemeral": {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nhealthy_status=\"ok\"", "ephemeral = true"},
		"healthy, two lines":     {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nephemeral=true\nhealthy_status=\"a\\nb\"", "printable ASCII"},
		"bad uptime":             {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nephemeral=true\nmax_uptime=\"soon\"", "invalid time"},
		"small data":             {`project="lab"` + "\n[vm.a]\nimage=\"x\"\ndata=\"1M\"", "at least 64M"},
		"ragged data":            {`project="lab"` + "\n[vm.a]\nimage=\"x\"\ndata=\"67108865\"", "512-byte sectors"},
		"huge data":              {`project="lab"` + "\n[vm.a]\nimage=\"x\"\ndata=\"8388608T\"", "more than a disk can be"},
		"empty command":          {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credential_commands]\nt=[]", "needs a command"},
		"relative command":       {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credential_commands]\nt=[\"mint\"]", "full path"},
		"dotted command":         {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credential_commands]\nt=[\"/opt/tools/../mint\"]", "full path"},
		"command twice":          {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credentials]\nt=\"/etc/hostname\"\n[vm.a.inject.credential_commands]\nt=[\"/bin/true\"]", "in inject.credentials too"},
		"command own name":       {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credential_commands]\n\"system.hostname\"=[\"/bin/true\"]", "spawnah sets this one itself"},
		"bad bridge":             {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nbridge=\"br 0\"", "not an interface name"},
		"own bridge":             {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nbridge=\"sp-0123456789\"", "spawnah's own networks"},
		"ip on host bridge":      {`project="lab"` + "\n[vm.a]\nimage=\"x\"\nbridge=\"br0\"\nip=\"10.0.0.5\"", "gives out no addresses"},
		"bad filesystem":         {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.install]\nfilesystem=\"zfs\"", "want xfs, ext4 or btrfs"},
		"bad bootloader":         {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.install]\nbootloader=\"lilo\"", "want grub or systemd"},
		"split kernel arg":       {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.install]\nkernel_args=[\"a b\"]", "one argument each"},
		"env name":               {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credential_commands]\nt=[\"/bin/true\"]\n[vm.a.inject.credential_env]\n\"A-B\"=\"x\"", "not a variable's name"},
		"env digit name":         {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credential_commands]\nt=[\"/bin/true\"]\n[vm.a.inject.credential_env]\n\"1A\"=\"x\"", "not a variable's name"},
		"env control":            {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credential_commands]\nt=[\"/bin/true\"]\n[vm.a.inject.credential_env]\nA=\"x\\ty\"", "control character"},
		"env for nothing":        {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credential_env]\nHOME=\"/root\"", "no inject.credential_commands"},
		"secret unused":          {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.secrets]\nt=\"/etc/t.cred\"", "no inject.credential_commands to read it"},
		"secret twice":           {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.secrets]\nt=\"/etc/t.cred\"\n[vm.a.inject.credential_commands]\nt=[\"/bin/true\"]", "is the name of a credential of the VM too"},
		"secret space":           {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.secrets]\nt=\"/etc/a b.cred\"\n[vm.a.inject.credential_commands]\nu=[\"/bin/true\"]", "must not contain a space"},
		"secret percent":         {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.secrets]\nt=\"/etc/%H.cred\"\n[vm.a.inject.credential_commands]\nu=[\"/bin/true\"]", "must not contain a space"},
		"bad hostname":           {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject]\nhostname=\"Bad_Host\"", "not a valid hostname"},
		"credential name":        {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credentials]\n\"a:b\"=\"/etc/hostname\"", "a name uses only"},
		"own credential":         {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credentials]\n\"system.hostname\"=\"/etc/hostname\"", "from inject.hostname"},
		"credential control":     {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credentials]\ntoken=\"/etc/host\\tname\"", "control character"},
		"credential dot name":    {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credentials]\n\".a\"=\"/etc/hostname\"", "does not start with"},
		"vmm credential":         {`project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credentials]\n\"vmm.notify_socket\"=\"/etc/hostname\"", "systemd-vmspawn sets this one itself"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(tc.toml, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v; want containing %q", err, tc.want)
			}
		})
	}
}

func TestParseReportsAllErrors(t *testing.T) {
	_, err := Parse(`project="lab"`+"\n[vm.a]\ndisk=\"1G\"\n[vm.b]\nimage=\"x\"\ncpus=-1", t.TempDir())
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"vm.a: image is required", "vm.a: disk", "vm.b: cpus"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestMachineNameLength(t *testing.T) {
	long := `project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.database1]\nimage=\"x\"\n"
	// Without a network there is no tap to name, so the length is free.
	if _, err := Parse(long, t.TempDir()); err != nil {
		t.Errorf("no network: %v", err)
	}
	// Nor with one: a first card whose tap name would not fit gets a sum.
	if _, err := Parse(long+"networks=[\"a\"]\n", t.TempDir()); err != nil {
		t.Errorf("network: %v", err)
	}
	full := `project="staging"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[vm.database-replica-west-1]\nimage=\"x\"\nnetworks=[\"a\"]\n"
	if _, err := Parse(full, t.TempDir()); err != nil {
		t.Errorf("24-character VM name: %v", err)
	}
}

func TestAuthFile(t *testing.T) {
	// The file need not be there: only a pull needs it.
	c, err := Parse(`project="lab"`+"\nauth_file=\"auth.json\"\n", ".")
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if c.AuthFile != filepath.Join(wd, "auth.json") {
		t.Errorf("auth_file = %q", c.AuthFile)
	}
}

func TestCredentialPaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Parse(`project="lab"`+"\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credentials]\n\"runner.token\"=\"token\"\n", dir)
	if err != nil {
		t.Fatal(err)
	}
	// Relative to the spec, and never the file's content.
	if got := c.VMs["a"].Inject.Credentials["runner.token"]; got != filepath.Join(dir, "token") {
		t.Errorf("path = %q", got)
	}
}

func TestCredentialPathThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "token"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	spec := `project="lab"` + "\n[vm.a]\nimage=\"x\"\n[vm.a.inject.credentials]\nk=\"token\"\n"
	a, err := Parse(spec, dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse(spec, link)
	if err != nil {
		t.Fatal(err)
	}
	if pa, pb := a.VMs["a"].Inject.Credentials["k"], b.VMs["a"].Inject.Credentials["k"]; pa != pb {
		t.Errorf("paths differ: %q and %q", pa, pb)
	}
}

func TestHostBridgeMAC(t *testing.T) {
	spec := `project="lab"` + "\n[vm.a]\nimage=\"x\"\nbridge=\"br0\"\nip=\"10.0.0.5\"\n"
	_, err := Parse(spec, t.TempDir())
	if err == nil || strings.Count(err.Error(), "ip") != 1 {
		t.Errorf("want one error about ip: %v", err)
	}

	mac := func(id string) string {
		t.Helper()
		old := hostID
		hostID = func() string { return id }
		defer func() { hostID = old }()
		c, err := Parse(`project="lab"`+"\n[network.n]\nsubnet=\"10.0.0.0/24\"\n[vm.a]\nimage=\"x\"\nbridge=\"br0\"\n[vm.b]\nimage=\"x\"\nnetworks=[\"n\"]\n", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return c.VMs["a"].MAC + " " + c.VMs["b"].MAC
	}
	one, two := mac(" on host-1"), mac(" on host-2")
	a1, b1, _ := strings.Cut(one, " ")
	a2, b2, _ := strings.Cut(two, " ")
	// On the host's network two hosts must differ; on spawnah's own the
	// address is the same anywhere, as it was before.
	if a1 == a2 || b1 != b2 {
		t.Errorf("host 1: %s, host 2: %s", one, two)
	}
}

func TestSecureBootVars(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("keys.fd", "one")
	spec := func(rest string) string {
		return `project="lab"` + "\n[vm.a]\nimage=\"x\"\n" + rest
	}
	c, err := Parse(spec("secure_boot=true\nsecure_boot_vars=\"keys.fd\"\n"), dir)
	if err != nil {
		t.Fatal(err)
	}
	first := c.VMs["a"]
	if first.SecureBootVars != filepath.Join(dir, "keys.fd") || len(first.SecureBootVarsSum) != 16 {
		t.Errorf("vars = %q, sum = %q", first.SecureBootVars, first.SecureBootVarsSum)
	}
	// Other keys in the same file are another sum.
	write("keys.fd", "two")
	if c, err = Parse(spec("secure_boot=true\nsecure_boot_vars=\"keys.fd\"\n"), dir); err != nil {
		t.Fatal(err)
	}
	if c.VMs["a"].SecureBootVarsSum == first.SecureBootVarsSum {
		t.Error("the sum did not change with the file's content")
	}

	write("empty.fd", "")
	for name, tc := range map[string]struct{ rest, want string }{
		"without secure boot": {"secure_boot_vars=\"keys.fd\"\n", "is for a VM with secure_boot = true"},
		"missing":             {"secure_boot=true\nsecure_boot_vars=\"none.fd\"\n", "no such file"},
		"empty":               {"secure_boot=true\nsecure_boot_vars=\"empty.fd\"\n", "not a file of firmware variables"},
		"a directory":         {"secure_boot=true\nsecure_boot_vars=\".\"\n", "not a file of firmware variables"},
		"a space":             {"secure_boot=true\nsecure_boot_vars=\"my keys.fd\"\n", "no spaces or quotes"},
	} {
		if _, err := Parse(spec(tc.rest), dir); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want %q", name, err, tc.want)
		}
	}
}

func TestNetworkModes(t *testing.T) {
	for _, mode := range []string{ModeNAT, ModeRouted, ModeIsolated} {
		c, err := Parse("project=\"lab\"\n[network.lan]\nsubnet=\"10.9.0.0/24\"\nmode=\""+mode+"\"\n", ".")
		if err != nil || c.Networks["lan"].Mode != mode {
			t.Errorf("mode %s: %v", mode, err)
		}
	}
	_, err := Parse("project=\"lab\"\n[network.lan]\nsubnet=\"10.9.0.0/24\"\nmode=\"open\"\n", ".")
	if err == nil || !strings.Contains(err.Error(), `want "nat", "routed", "isolated" or "switch"`) {
		t.Errorf("err = %v", err)
	}
}

// Switches have no subnet, so two may carry the same guest addresses, and
// spawnah reserves none on them.
func TestSwitchNetworks(t *testing.T) {
	head := "project=\"lab\"\n[network.left]\nmode=\"switch\"\n[network.right]\nmode=\"switch\"\n[network.lan]\nsubnet=\"10.1.0.0/24\"\n"
	c, err := Parse(head+"[vm.r]\nimage=\"x\"\nnetworks=[\"left\",\"right\",\"lan\"]\nmac=\"02:00:00:00:00:07\"\n"+
		"[container.c]\nimage=\"x\"\nnetworks=[\"right\"]\n", ".")
	if err != nil {
		t.Fatal(err)
	}
	if n := c.Networks["left"]; n.Mode != ModeSwitch || n.Prefix.IsValid() {
		t.Errorf("left: %+v", n)
	}
	for name, rest := range map[string]struct{ spec, want string }{
		"subnet":    {"[network.s]\nmode=\"switch\"\nsubnet=\"10.2.0.0/24\"\n", "subnet: a switch has none"},
		"apart":     {"[network.s]\nmode=\"switch\"\nisolate_guests=true\n", "isolate_guests: a switch"},
		"route":     {"[network.s]\nmode=\"switch\"\ndefault_route=false\n", "default_route: a switch"},
		"isolated":  {"[network.s]\nmode=\"isolated\"\nsubnet=\"10.3.0.0/24\"\ndefault_route=false\n", "default_route: an isolated"},
		"no route":  {"[network.s]\nsubnet=\"10.3.0.0/24\"\ndefault_route=false\n", ""},
		"vm ip":     {"[vm.r]\nimage=\"x\"\nnetworks=[\"left\"]\nip=\"10.1.0.5\"\n", "left is a switch"},
		"ct ip":     {"[container.c]\nimage=\"x\"\nnetworks=[\"left\"]\nip=\"10.1.0.5\"\n", "left is a switch"},
		"lan ip ok": {"[vm.r]\nimage=\"x\"\nnetworks=[\"lan\",\"left\"]\nip=\"10.1.0.5\"\n", ""},
	} {
		_, err := Parse(head+rest.spec, ".")
		if rest.want == "" && err != nil || rest.want != "" && (err == nil || !strings.Contains(err.Error(), rest.want)) {
			t.Errorf("%s: err = %v; want %q", name, err, rest.want)
		}
	}
}

func TestDependsOn(t *testing.T) {
	spec := func(a, b, c string) string {
		return "project=\"lab\"\n[vm.a]\nimage=\"x\"\ndepends_on=[" + a + "]\n[vm.b]\nimage=\"x\"\ndepends_on=[" + b + "]\n[vm.c]\nimage=\"x\"\ndepends_on=[" + c + "]\n"
	}
	c, err := Parse(spec(`"c","b"`, `"c"`, ``), ".")
	if err != nil || strings.Join(c.VMs["a"].DependsOn, ",") != "b,c" {
		t.Errorf("depends_on = %v, %v", c.VMs["a"].DependsOn, err)
	}
	for name, tc := range map[string]struct{ a, b, c, want string }{
		"itself":  {`"a"`, ``, ``, "vm.a: depends_on names itself"},
		"unknown": {`"d"`, ``, ``, `vm.a: depends_on "d": the spec has no VM or container of that name`},
		"twice":   {`"b","b"`, ``, ``, `vm.a: depends_on names "b" twice`},
		"a pair":  {`"b"`, `"a"`, ``, "depends_on: a -> b -> a wait for each other"},
		"a ring":  {``, `"c"`, `"b"`, "depends_on: b -> c -> b wait for each other"},
	} {
		if _, err := Parse(spec(tc.a, tc.b, tc.c), "."); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want %q", name, err, tc.want)
		}
	}
}

func TestFirmware(t *testing.T) {
	spec := func(rest string) string { return "project=\"lab\"\n[vm.a]\nimage=\"x\"\n" + rest }
	for in, want := range map[string]string{"": "", "firmware=\"uefi\"\n": "", "firmware=\"bios\"\n": "bios"} {
		c, err := Parse(spec(in), ".")
		if err != nil || c.VMs["a"].Firmware != want {
			t.Errorf("%q: firmware = %q, %v; want %q", in, c.VMs["a"].Firmware, err, want)
		}
	}
	for in, want := range map[string]string{
		"firmware=\"seabios\"\n":                                      "want uefi or bios",
		"display=\"spice\"\n":                                         "want vnc, or leave it out",
		"firmware=\"bios\"\nsecure_boot=true\n":                       "has no Secure Boot",
		"firmware=\"bios\"\nsecure_boot_vars=\"x\"\n":                 "is not for a VM with firmware",
		"firmware=\"bios\"\n[vm.a.install]\nbootloader=\"systemd\"\n": "boots under UEFI only",
	} {
		if _, err := Parse(spec(in), "."); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v; want %q", in, err, want)
		}
	}
}

func TestCards(t *testing.T) {
	spec := `project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[network.b]\nsubnet=\"10.1.0.0/24\"\n" +
		"[vm.one]\nimage=\"x\"\nnetworks=[\"a\"]\n" +
		"[vm.two]\nimage=\"x\"\nnetworks=[\"b\",\"a\"]\nbridge=\"br0\"\nip=\"10.1.0.9\"\nmac=\"52:54:00:00:00:01\"\n"
	c, err := Parse(spec, ".")
	if err != nil {
		t.Fatal(err)
	}
	one, two := c.VMs["one"], c.VMs["two"]
	if len(one.ExtraMACs) != 0 {
		t.Errorf("a VM with one card has extra addresses: %v", one.ExtraMACs)
	}
	// The spec's networks as listed, then the host's bridge; mac and ip are
	// the first one's, and the others get addresses of their own.
	if got := two.NetCards(); len(got) != 3 || got[0].Network != "b" || got[1].Network != "a" || got[2].Bridge != "br0" ||
		got[0].MAC != two.MAC || got[0].IP != "10.1.0.9" || got[1].MAC != two.ExtraMACs[0] || got[2].IP != "" {
		t.Errorf("cards = %+v", got)
	}
	if two.MAC != "52:54:00:00:00:01" || len(two.ExtraMACs) != 2 || two.ExtraMACs[0] == two.ExtraMACs[1] ||
		slices.Contains(two.ExtraMACs, two.MAC) || slices.Contains(two.ExtraMACs, one.MAC) {
		t.Errorf("mac %s, extra %v", two.MAC, two.ExtraMACs)
	}
	again, err := Parse(spec, ".")
	if err != nil || !slices.Equal(again.VMs["two"].ExtraMACs, two.ExtraMACs) {
		t.Errorf("the derived addresses are not the same every time: %v, %v", again.VMs["two"].ExtraMACs, err)
	}
	// The address is for the first network, and has to be on it.
	_, err = Parse(strings.Replace(spec, "10.1.0.9", "10.0.0.9", 1), ".")
	if err == nil || !strings.Contains(err.Error(), "outside network b") {
		t.Errorf("err = %v", err)
	}
}

// Cards in any order, several of the host's bridges among them, each with an
// address of its own.
func TestCardList(t *testing.T) {
	old := hostID
	hostID = func() string { return " on host-1" }
	defer func() { hostID = old }()
	nets := `project="lab"` + "\n[network.a]\nsubnet=\"10.0.0.0/24\"\n[network.b]\nsubnet=\"10.1.0.0/24\"\n"
	spec := nets + "[vm.v]\nimage=\"x\"\n" +
		"[[vm.v.cards]]\nbridge=\"br0\"\nmac=\"52:54:00:65:86:61\"\n" +
		"[[vm.v.cards]]\nnetwork=\"a\"\nip=\"10.0.0.9\"\n" +
		"[[vm.v.cards]]\nbridge=\"br1.22\"\n" +
		"[[vm.v.cards]]\nnetwork=\"b\"\nmac=\"52:54:00:65:86:62\"\nip=\"10.1.0.7\"\n"
	c, err := Parse(spec, ".")
	if err != nil {
		t.Fatal(err)
	}
	got := c.VMs["v"].NetCards()
	if len(got) != 4 || got[0].Bridge != "br0" || got[0].MAC != "52:54:00:65:86:61" || got[1].Network != "a" || got[1].IP != "10.0.0.9" ||
		got[2].Bridge != "br1.22" || got[3].MAC != "52:54:00:65:86:62" || got[3].IP != "10.1.0.7" {
		t.Fatalf("cards = %+v", got)
	}
	for i, card := range got {
		if card.MAC == "" || slices.ContainsFunc(got[:i], func(o Card) bool { return o.MAC == card.MAC }) {
			t.Errorf("card %d has no address of its own: %+v", i, got)
		}
	}

	// Cards that say what networks and bridge said give the same addresses,
	// so a spec moved from one to the other changes nothing.
	// The first card's address is salted with the host when the VM is on a
	// bridge of the host's at all, with bridge or with cards.
	for _, rest := range []string{"", "bridge=\"br0\"\n"} {
		before, err := Parse(nets+"[vm.v]\nimage=\"x\"\nnetworks=[\"a\",\"b\"]\nip=\"10.0.0.9\"\n"+rest, ".")
		if err != nil {
			t.Fatal(err)
		}
		cards := "[[vm.v.cards]]\nnetwork=\"a\"\nip=\"10.0.0.9\"\n[[vm.v.cards]]\nnetwork=\"b\"\n"
		if rest != "" {
			cards += "[[vm.v.cards]]\nbridge=\"br0\"\n"
		}
		moved, err := Parse(nets+"[vm.v]\nimage=\"x\"\n"+cards, ".")
		if err != nil {
			t.Fatal(err)
		}
		if a, b := before.VMs["v"].NetCards(), moved.VMs["v"].NetCards(); !slices.Equal(a, b) {
			t.Errorf("%q: networks gave %+v, cards %+v", rest, a, b)
		}
		salted := before.VMs["v"].MAC != deriveMAC("lab", "v", "")
		if salted != (rest != "") {
			t.Errorf("%q: first address salted %v", rest, salted)
		}
	}

	// A derived address that clashes says to give that card another.
	clash := nets + "[vm.a]\nimage=\"x\"\n[[vm.a.cards]]\nnetwork=\"a\"\nmac=\"" + deriveMAC("lab", "z", "") + "\"\n" +
		"[vm.z]\nimage=\"x\"\n[[vm.z.cards]]\nnetwork=\"b\"\n"
	if _, err := Parse(clash, "."); err == nil || !strings.Contains(err.Error(), "vm.z: the address derived for one of its cards") {
		t.Errorf("derived clash: %v", err)
	}

	for in, want := range map[string]string{
		"networks=[\"a\"]\n[[vm.v.cards]]\nnetwork=\"b\"\n":                                                                      "use one or the other",
		"[[vm.v.cards]]\nnetwork=\"a\"\nbridge=\"br0\"\n":                                                                        "give network or bridge, one of them",
		"[[vm.v.cards]]\nmac=\"52:54:00:00:00:01\"\n":                                                                            "give network or bridge, one of them",
		"[[vm.v.cards]]\nnetwork=\"c\"\n":                                                                                        `"c" is not a defined network`,
		"[[vm.v.cards]]\nnetwork=\"a\"\n[[vm.v.cards]]\nnetwork=\"a\"\n":                                                         `"a" listed twice`,
		"[[vm.v.cards]]\nbridge=\"br0\"\n[[vm.v.cards]]\nbridge=\"br0\"\n":                                                       `bridge "br0" listed twice`,
		"[[vm.v.cards]]\nbridge=\"sp-x\"\n":                                                                                      "spawnah's own networks",
		"[[vm.v.cards]]\nbridge=\"br0\"\nip=\"10.0.0.9\"\n":                                                                      "no addresses on a bridge of the host's",
		"[[vm.v.cards]]\nnetwork=\"b\"\nip=\"10.0.0.9\"\n":                                                                       "outside network b",
		"[[vm.v.cards]]\nbridge=\"br0\"\nmac=\"01:00:00:00:00:01\"\n":                                                            "is a group address",
		"[[vm.v.cards]]\nbridge=\"br0\"\nmac=\"52:54:00:00:00:01\"\n[[vm.v.cards]]\nbridge=\"br1\"\nmac=\"52:54:00:00:00:01\"\n": "is also vm.v's",
		strings.Repeat("[[vm.v.cards]]\nnetwork=\"a\"\n", 21):                                                                    "at most 20",
	} {
		if _, err := Parse(nets+"[vm.v]\nimage=\"x\"\n"+in, "."); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v; want %q", in, err, want)
		}
	}
	// One VM's card may not have another's address, on any card.
	two := nets + "[vm.v]\nimage=\"x\"\n[[vm.v.cards]]\nnetwork=\"a\"\nip=\"10.0.0.9\"\n" +
		"[vm.w]\nimage=\"x\"\n[[vm.w.cards]]\nbridge=\"br0\"\n[[vm.w.cards]]\nnetwork=\"a\"\nip=\"10.0.0.9\"\n"
	if _, err := Parse(two, "."); err == nil || !strings.Contains(err.Error(), "ip 10.0.0.9 is also vm.v's") {
		t.Errorf("err = %v", err)
	}
}

func TestAutostartAndLabels(t *testing.T) {
	c, err := Parse(`project="lab"`+"\n[vm.a]\nimage=\"x\"\n[vm.b]\nimage=\"x\"\nautostart=false\n[vm.b.labels]\nrole=\"ci\"\ntier=\"Low_1.0\"\n", ".")
	if err != nil {
		t.Fatal(err)
	}
	a, b := c.VMs["a"], c.VMs["b"]
	if !a.Starts() || b.Starts() {
		t.Errorf("starts: a %v, b %v", a.Starts(), b.Starts())
	}
	if !b.Matches([]string{"role=ci"}) || !b.Matches([]string{"role=ci", "tier=Low_1.0"}) || b.Matches([]string{"role=ci", "tier=high"}) ||
		a.Matches([]string{"role=ci"}) || !a.Matches(nil) {
		t.Error("labels picked out the wrong VMs")
	}
	for in, want := range map[string]string{
		"[vm.a.labels]\nRole=\"ci\"\n":    "a key starts with a letter",
		"[vm.a.labels]\nrole=\"c i\"\n":   "a value is 1 to 63",
		"[vm.a.labels]\nrole=\"\"\n":      "a value is 1 to 63",
		"[vm.a.labels]\n\"a=b\"=\"ci\"\n": "a key starts with a letter",
	} {
		if _, err := Parse(`project="lab"`+"\n[vm.a]\nimage=\"x\"\n"+in, "."); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v; want %q", in, err, want)
		}
	}
}

func TestDiskFrom(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "old.qcow2"), []byte("disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Parse(`project="lab"`+"\n[vm.a]\ndisk_from=\"old.qcow2\"\n", dir)
	if err != nil || c.VMs["a"].DiskFrom != filepath.Join(dir, "old.qcow2") || c.VMs["a"].Image != "" {
		t.Fatalf("disk_from = %q, %v", c.VMs["a"].DiskFrom, err)
	}
	for in, want := range map[string]string{
		"":                                       "image is required, or disk_from",
		"disk_from=\"none.qcow2\"\n":             "no such file",
		"disk_from=\".\"\n":                      "not a disk file",
		"disk_from=\"old.qcow2\"\nimage=\"x\"\n": "not both",
		"disk_from=\"old.qcow2\"\n[vm.a.install]\nfilesystem=\"ext4\"\n": "has no image",
	} {
		if _, err := Parse(`project="lab"`+"\n[vm.a]\n"+in, dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v; want %q", in, err, want)
		}
	}
}

func TestDiskImport(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	c, err := Parse(`project="lab"`+"\n[vm.a]\ndisk_import=\""+digest+"\"\n", t.TempDir())
	if err != nil || c.VMs["a"].DiskImport != digest {
		t.Fatalf("disk_import = %q, %v", c.VMs["a"].DiskImport, err)
	}
	for in, want := range map[string]string{
		"disk_import=\"sha256:abc\"\n":                                          "64 lower-case hex",
		"disk_import=\"" + strings.ToUpper(digest) + "\"\n":                     "64 lower-case hex",
		"disk_import=\"" + digest + "\"\nimage=\"x\"\n":                         "one of image, disk_from and disk_import",
		"disk_import=\"" + digest + "\"\ndisk_from=\"/x\"\n":                    "one of image, disk_from and disk_import",
		"disk_import=\"" + digest + "\"\n[vm.a.install]\nfilesystem=\"ext4\"\n": "has no image",
	} {
		if _, err := Parse(`project="lab"`+"\n[vm.a]\n"+in, t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v; want %q", in, err, want)
		}
	}
}

// inject.files: guest paths are checked, host paths made absolute and never
// read here.
func TestInjectFiles(t *testing.T) {
	dir := t.TempDir()
	head := "project=\"lab\"\n[vm.a]\nimage=\"x\"\n[vm.a.inject]\n"
	c, err := Parse(head+`files = { "/etc/motd" = "motd", "/etc/app/app.conf" = "/nowhere/app.conf" }`+"\n", dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.VMs["a"].Inject.Files; got["/etc/motd"] != filepath.Join(dir, "motd") || got["/etc/app/app.conf"] != "/nowhere/app.conf" {
		t.Errorf("files = %v", got)
	}
	for _, c := range []struct{ toml, want string }{
		{`files = { "etc/motd" = "motd" }`, "a full path in the guest"},
		{`files = { "/etc/../motd" = "motd" }`, "a full path in the guest"},
		{`files = { "/etc/my motd" = "motd" }`, "a full path in the guest"},
		{`files = { "/etc/%h" = "motd" }`, "a full path in the guest"},
		{`files = { "/" = "motd" }`, "a full path in the guest"},
		{`files = { "/etc/motd" = "" }`, "needs the path of a file"},
		{`files = { "/etc/app" = "a", "/etc/app/b" = "b" }`, `"/etc/app/b" is inside "/etc/app"`},
		{`files = { "/etc/motd" = "motd" }` + "\n[vm.a.inject.credentials]\n\"tmpfiles.extra\" = \"motd\"", "has tmpfiles.extra too"},
		{`files = { "/etc/motd" = "motd" }` + "\n[vm.a.inject.credential_commands]\n\"tmpfiles.extra\" = [\"/bin/true\"]", "has tmpfiles.extra too"},
	} {
		if _, err := Parse(head+c.toml+"\n", dir); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.toml, err)
		}
	}
}

// A VM may boot a UKI in place of a disk; what only a disk has is refused
// with it, and a new UKI is a new sum.
func TestUKI(t *testing.T) {
	dir := t.TempDir()
	uki := filepath.Join(dir, "appliance.efi")
	if err := os.WriteFile(uki, []byte("MZ one"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Parse("project=\"lab\"\n[vm.d]\nuki=\"appliance.efi\"\nconsole=\"serial\"\ndata=\"1G\"\n", dir)
	if err != nil {
		t.Fatal(err)
	}
	v := c.VMs["d"]
	if v.UKI != uki || len(v.UKISum) != 64 || v.Disk != 0 || v.Console != "serial" {
		t.Errorf("%+v", v)
	}
	first := v.UKISum
	if err := os.WriteFile(uki, []byte("MZ two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := Parse("project=\"lab\"\n[vm.d]\nuki=\"appliance.efi\"\n", dir); err != nil || c.VMs["d"].UKISum == first {
		t.Errorf("new UKI, same sum: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "not.efi"), []byte("#!/bin/sh"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := func(rest string) string { return "project=\"lab\"\n[vm.d]\n" + rest }
	for in, want := range map[string]string{
		"uki=\"appliance.efi\"\nimage=\"x\"\n":                        "not with image, disk_from or disk_import",
		"uki=\"appliance.efi\"\ndisk=\"10G\"\n":                       "disk: is not for a VM with uki",
		"uki=\"appliance.efi\"\nephemeral=true\n":                     "ephemeral: is not for a VM with uki",
		"uki=\"appliance.efi\"\nfirmware=\"bios\"\n":                  `firmware = "bios": is not for a VM with uki`,
		"uki=\"appliance.efi\"\n[vm.d.install]\nfilesystem=\"xfs\"\n": "install: is not for a VM with uki",
		"uki=\"not.efi\"\n":                                           "not an EFI program",
		"uki=\"gone.efi\"\n":                                          "no such file",
		"image=\"x\"\nconsole=\"vga\"\n":                              "want virtio or serial",
	} {
		if _, err := Parse(spec(in), dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
	if c, err := Parse(spec("image=\"x\"\nconsole=\"virtio\"\n"), dir); err != nil || c.VMs["d"].Console != "" {
		t.Errorf("console virtio: %v", err)
	}
}

// Each environment's VMs and networks become the project's, named after the
// environment, and find the environment's own networks and VMs first.
func TestEnvs(t *testing.T) {
	c, err := Parse(`project = "lab"
[network.link]
mode = "switch"
[env.staging.network.lan]
subnet = "10.70.0.0/24"
[env.staging.vm.db]
image = "x"
[env.staging.vm.web]
image = "x"
networks = ["lan", "link"]
depends_on = ["db"]
[env.prod.network.lan]
subnet = "10.71.0.0/24"
[env.prod.vm.web]
image = "x"
networks = ["lan", "link"]
labels = { tier = "front" }
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(c.Networks)), []string{"link", "prod-lan", "staging-lan"}) ||
		!slices.Equal(slices.Sorted(maps.Keys(c.VMs)), []string{"prod-web", "staging-db", "staging-web"}) {
		t.Fatalf("networks %v, vms %v", slices.Sorted(maps.Keys(c.Networks)), slices.Sorted(maps.Keys(c.VMs)))
	}
	web := c.VMs["staging-web"]
	if !slices.Equal(web.Networks, []string{"staging-lan", "link"}) || !slices.Equal(web.DependsOn, []string{"staging-db"}) ||
		web.Labels["env"] != "staging" {
		t.Errorf("staging-web: %+v", web)
	}
	if p := c.VMs["prod-web"]; !slices.Equal(p.Networks, []string{"prod-lan", "link"}) || p.Labels["env"] != "prod" || p.Labels["tier"] != "front" ||
		!p.Matches([]string{"env=prod"}) || p.Matches([]string{"env=staging"}) {
		t.Errorf("prod-web: %+v", p)
	}
	for in, want := range map[string]string{
		"[vm.staging-db]\nimage = \"x\"\n[env.staging.vm.db]\nimage = \"x\"\n":         "is the project's vm.staging-db, as vm.staging-db is",
		"[network.a-lan]\nmode = \"switch\"\n[env.a.network.lan]\nmode = \"switch\"\n": "is the project's network.a-lan, as network.a-lan is",
		"[env.staging.vm.database-replica-west-1]\nimage = \"x\"\n":                    "names together, \"staging-database-replica-west-1\"",
		"[env.Staging.vm.db]\nimage = \"x\"\n":                                         "env.Staging: name must start",
		"[env.staging.vm.db]\nimage = \"x\"\nlabels = { env = \"prod\" }\n":            "labelled with its name",
		"[env.a.vm.b-c]\nimage = \"x\"\n[env.a-b.vm.c]\nimage = \"x\"\n":               "env.a-b.vm.c: is the project's vm.a-b-c, as env.a.vm.b-c is",
		"[env.staging.container.c]\nimage = \"x\"\n":                                   "unknown key",
	} {
		if _, err := Parse("project = \"lab\"\n"+in, t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
}

// What a machine says it is: values that would end a quote or an option on
// their way to QEMU are refused.
func TestSMBIOS(t *testing.T) {
	spec := func(rest string) string { return "project=\"lab\"\n[vm.a]\nimage=\"x\"\n[vm.a.smbios]\n" + rest }
	c, err := Parse(spec("manufacturer=\"Example Ltd.\"\nserial=\"A-1\"\n"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := c.VMs["a"].SMBIOS; got != (SMBIOS{Manufacturer: "Example Ltd.", Serial: "A-1"}) {
		t.Errorf("%+v", got)
	}
	for _, bad := range []string{`a,uuid=b`, `a'b`, `a\"b`, `a\\b`, `a\nb`, `é`, ` a`, strings.Repeat("a", 65)} {
		if _, err := Parse(spec("serial=\""+bad+"\"\n"), t.TempDir()); err == nil || !strings.Contains(err.Error(), "smbios.serial") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := Parse(spec("uuid=\"x\"\n"), t.TempDir()); err == nil {
		t.Error("an unknown field is accepted")
	}
}

// A spec for another host is read the same wherever it is read, and names
// files that are not here.
func TestLoadPortable(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"real", "spec"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("real", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "spec/lab.toml")
	if err := os.WriteFile(path, []byte(`project = "lab"
auth_file = "auth.json"
[vm.a]
disk_from = "/srv/old.img"
bridge = "br0"
secure_boot = true
secure_boot_vars = "/srv/vars.fd"
inject = { credentials = { key = "`+dir+`/link/key" } }
[vm.b]
uki = "lab.efi"
[container.c]
image = "localhost/c:1"
macvlan = "eth1"
address = "192.168.1.50/24"
binds = ["site:/srv", "/srv/data:/data:ro"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := hostID
	defer func() { hostID = old }()
	read := func(id string) (*Config, map[string][]Note) {
		hostID = func() string { return id }
		c, notes, err := LoadPortable(path, "")
		if err != nil {
			t.Fatal(err)
		}
		return c, notes
	}
	c, notes := read(" on one")
	again, _ := read(" on two")
	a := c.VMs["a"]
	if a.DiskFrom != "/srv/old.img" || a.SecureBootVars != "/srv/vars.fd" || a.Inject.Credentials["key"] != dir+"/link/key" {
		t.Errorf("vm.a: %+v", a)
	}
	if got := c.VMs["b"].UKI; got != dir+"/spec/lab.efi" {
		t.Errorf("uki %s", got)
	}
	if a.MAC == "" || a.MAC != again.VMs["a"].MAC || c.Containers["c"].HostMAC != again.Containers["c"].HostMAC {
		t.Error("an address depends on the host that reads the spec")
	}
	for who, want := range map[string][]string{
		"auth_file":   {"auth.json is " + dir + "/spec/auth.json on the host"},
		"vm.a":        {"its address on bridge br0 is " + a.MAC},
		"vm.b":        {"lab.efi is "},
		"container.c": {"site is ", "its address on macvlan eth1 is "},
	} {
		if len(notes[who]) != len(want) {
			t.Errorf("%s: notes %+v", who, notes[who])
			continue
		}
		for i, w := range want {
			if !strings.HasPrefix(notes[who][i].Text, w) {
				t.Errorf("%s: note %+v, want %q", who, notes[who][i], w)
			}
		}
	}
	if _, err := Load(path); err == nil {
		t.Error("Load took files that are not there")
	}
}

// Paths for the other host start from the directory given; files read here do
// not, and none needs a home directory.
func TestLoadPortableBaseDir(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("SUDO_USER", "")
	dir := t.TempDir()
	for name, data := range map[string]string{"key.pub": testKey + "\n", "lab.toml": `project = "lab"
auth_file = "auth.json"
[vm.a]
disk_from = "old.img"
[vm.a.inject]
root_ssh_keys = ["key.pub"]
credentials = { key = "secrets/key" }
files = { "/etc/motd" = "~/motd" }
[container.c]
image = "localhost/c:1"
binds = ["data:/data", "../shared:/shared:ro", "~/x:/x"]
`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c, notes, err := LoadPortable(filepath.Join(dir, "lab.toml"), "/etc/lab")
	if err != nil {
		t.Fatal(err)
	}
	a := c.VMs["a"]
	if c.AuthFile != "/etc/lab/auth.json" || a.DiskFrom != "/etc/lab/old.img" || a.Inject.Credentials["key"] != "/etc/lab/secrets/key" ||
		!slices.Equal(a.Inject.RootSSHKeys, []string{testKey}) {
		t.Errorf("auth_file %s, vm.a: %+v", c.AuthFile, a)
	}
	if got := c.Containers["c"].Binds; !slices.Equal(got[:2], []string{"/etc/lab/data:/data", "/etc/shared:/shared:ro"}) {
		t.Errorf("binds: %q", got)
	}
	if n := notes["container.c"]; len(notes) != 1 || len(n) != 1 || n[0].Path != "~/x" || !n[0].Unknown {
		t.Errorf("notes: %+v", notes)
	}
}

// Who upgrades a VM: the guest, unless the spec says otherwise or the VM keeps
// no disk or has no image.
func TestGuestUpgrades(t *testing.T) {
	for keys, want := range map[string]bool{
		`image = "x"`:                                              true,
		"image = \"x\"\nupgrade = \"guest\"":                       true,
		"image = \"x\"\nupgrade = \"rebuild\"":                     false,
		"image = \"x\"\nephemeral = true":                          false,
		"image = \"x\"\nephemeral = true\nupgrade = \"rebuild\"":   false,
		"disk_import = \"sha256:" + strings.Repeat("a", 64) + "\"": false,
	} {
		c, err := Parse("project = \"lab\"\n[vm.a]\n"+keys+"\n", t.TempDir())
		if err != nil {
			t.Fatalf("%s: %v", keys, err)
		}
		if got := c.VMs["a"].GuestUpgrades(); got != want {
			t.Errorf("%s: %v", keys, got)
		}
	}
}
