// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/defrostediceman/spawnah/api"
	iapi "github.com/defrostediceman/spawnah/internal/api"
	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

const testPolicy = `uid = 1000
namespaces = "lab-"
project_prefix = "lb"
images = ["quay.io/fedora/", "quay.io/a/"]

[ceilings]
vms = 2
cpus = 8
memory = "8G"
disk = "100G"
networks = 2
`

type rw struct {
	in  io.Reader
	out bytes.Buffer
}

func (p *rw) Read(b []byte) (int, error)  { return p.in.Read(b) }
func (p *rw) Write(b []byte) (int, error) { return p.out.Write(b) }

func apiFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.env.policyDir = filepath.Join(f.dir, "policies")
	f.env.policyOwner = uint32(os.Getuid()) //nolint:gosec // a uid fits
	if err := os.Mkdir(f.env.policyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.env.policyDir, "lab.toml"), []byte(testPolicy), 0o644); err != nil {
		t.Fatal(err)
	}
	f.env.digest = nil
	return f
}

// call sends one call as uid and returns its reply.
func (f *fixture) call(uid uint32, method string, params any) map[string]any {
	f.t.Helper()
	data, err := json.Marshal(map[string]any{"method": "io.spawnah.Project." + method, "parameters": params})
	if err != nil {
		f.t.Fatal(err)
	}
	p := &rw{in: bytes.NewReader(append(data, 0))}
	if err := f.env.apiService(f.env.apiServerFor(uid)).Serve(context.Background(), p); err != nil {
		f.t.Fatalf("%s: %v", method, err)
	}
	var reply map[string]any
	if err := json.Unmarshal(bytes.TrimSuffix(p.out.Bytes(), []byte{0}), &reply); err != nil {
		f.t.Fatalf("%s: %v: %q", method, err, p.out.String())
	}
	return reply
}

func errorOf(reply map[string]any) string {
	name, _ := reply["error"].(string)
	return strings.TrimPrefix(name, "io.spawnah.Project.")
}

func param(reply map[string]any, key string) any {
	p, _ := reply["parameters"].(map[string]any)
	return p[key]
}

const apiSpec = `{"network": {"seg": {"mode": "switch"}, "lan": {"mode": "nat", "subnet": "10.77.0.0/24", "block": ["private", "host"]}},
	"vm": {"r1": {"image": "quay.io/fedora/fedora-bootc:45", "cpus": 2, "memory": "2G",
		"cards": [{"network": "lan", "ip": "10.77.0.10"}, {"network": "seg", "mac": "52:54:00:00:00:01"}]}}}`

func TestAPIPlan(t *testing.T) {
	f := apiFixture(t)
	spec := json.RawMessage(apiSpec)

	r := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": spec})
	if errorOf(r) != "" || param(r, "revision") != "" || len(param(r, "actions").([]any)) != 3 {
		t.Fatalf("plan: %v", r)
	}
	first := param(r, "actions").([]any)[0].(map[string]any)
	if first["op"] != "create" || first["kind"] != "network" || first["changes"] == nil {
		t.Errorf("action %v", first)
	}

	if r := f.call(1001, "Plan", map[string]any{"namespace": "lab-a", "spec": spec}); errorOf(r) != "PolicyDenied" ||
		!strings.Contains(param(r, "reason").(string), "uid 1001 has no policy") {
		t.Errorf("no policy: %v", r)
	}
	if r := f.call(1000, "Plan", map[string]any{"namespace": "other", "spec": spec}); errorOf(r) != "PolicyDenied" {
		t.Errorf("namespace: %v", r)
	}
	if r := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": spec, "expected_revision": "x"}); errorOf(r) != "RevisionConflict" || param(r, "current") != "" {
		t.Errorf("revision: %v", r)
	}
	if r := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": spec, "bogus": 1}); r["error"] != "org.varlink.service.InvalidParameter" {
		t.Errorf("unknown parameter: %v", r)
	}

	for _, c := range []struct{ spec, id, says string }{
		{`{"vm": {"r1": {"disk_from": "/etc/shadow"}}}`, "vm.r1", "vm.r1.disk_from: not allowed"},
		{`{"vm": {"r1": {"image": "quay.io/a/b:1", "smbios": {"serial": "x"}}}}`, "vm.r1", "vm.r1.smbios: not allowed"},
		{`{"network": {"n": {"subnet": "10.9.0.0/24"}}, "vm": {"r1": {"image": "quay.io/a/b:1", "networks": ["n"], "ip": "10.9.0.9", "ports": ["80:80"]}}}`, "vm.r1", "vm.r1.ports: not allowed"},
		{`{"network": {"n": {"subnet": "10.9.0.0/24", "block": ["/etc/shadow"]}}}`, "network.n", "network.n: block: \"/etc/shadow\": want an IPv4 network"},
		{`{"vm": {"r1": {"image": "x", "cards": [{"bridge": "br0"}]}}}`, "vm.r1", "vm.r1.cards[0].bridge: not allowed"},
		{`{"vm": {"r1": {"image": "quay.io/a/b:1", "inject": {"credentials": {"a": "/etc/shadow"}}}}}`, "vm.r1", "inject.credentials: not allowed"},
		{`{"vm": {"r1": {"image": "oci-archive:/root/x.tar"}}}`, "vm.r1", "not an image in a registry"},
		{`{"vm": {"r1": {"image": "localhost/secret:1"}}}`, "vm.r1", "not an image in a registry"},
		{`{"vm": {"r1": {"image": "quay.io/a/b:1", "inject": {"root_ssh_keys": ["/root/.ssh/id.pub"]}}}}`, "vm.r1", "the key itself"},
		{`{"container": {"c": {}}}`, "", "container: not allowed"},
		{`{"project": "other"}`, "", "project: not allowed"},
		{`{"vm": {"r1": {"image": "quay.io/a/b:1", "cpus": "two"}}}`, "", "cpus"},
		{`{"vm": {"r1": {"image": "quay.io/a/b:1", "networks": ["nope"]}}}`, "vm.r1", "nope"},
		{`[1]`, "", "not a JSON object"},
		{`{"vm": {"r1": {"image": "docker.io/evil/root:1"}}}`, "vm.r1", "not among the images this client may use"},
		{`{"vm": {"r1": {"image": "quay.io/fedora.evil/x:1"}}}`, "vm.r1", "not among the images"},
		{`{"vm": {"r1": {"image": "quay.io/a/b:1", "labels": {"k": null}}}}`, "vm.r1", "null"},
	} {
		r := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": json.RawMessage(c.spec)})
		msg, _ := param(r, "message").(string)
		id, _ := param(r, "id").(string)
		if errorOf(r) != "InvalidSpec" || id != c.id || !strings.Contains(msg, c.says) {
			t.Errorf("%s: %v", c.spec, r)
		}
	}

	// Sums that would wrap round are as large as can be.
	wrap := `{"vm": {"a": {"image": "quay.io/a/b:1", "memory": "8388608T"}, "b": {"image": "quay.io/a/b:1", "memory": "8388608T"}}}`
	if r := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": json.RawMessage(wrap)}); errorOf(r) != "CeilingExceeded" || param(r, "resource") != "memory" {
		t.Errorf("wrapped memory: %v", r)
	}
	if r := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": spec, "allow_data_loss": true}); r["error"] != "org.varlink.service.InvalidParameter" {
		t.Errorf("plan's allow_data_loss: %v", r)
	}

	big := `{"vm": {"a": {"image": "quay.io/a/b:1", "memory": "6G"}, "b": {"image": "quay.io/a/b:1", "memory": "6G"}}}`
	if r := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": json.RawMessage(big)}); errorOf(r) != "CeilingExceeded" ||
		param(r, "resource") != "memory" || param(r, "requested") != float64(12<<30) || param(r, "limit") != float64(8<<30) {
		t.Errorf("ceiling: %v", r)
	}
}

func TestAPIProjectStatError(t *testing.T) {
	f := apiFixture(t)
	dir := filepath.Join(f.env.dataRoot, resource.DataDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("lb0", filepath.Join(dir, "lb0")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.env.apiServerFor(1000).project("lab-a"); err == nil || !strings.Contains(err.Error(), "check project lb0") {
		t.Errorf("stat loop: %v", err)
	}
}

// applied makes the host look as an Apply of spec to namespace would leave it.
func (f *fixture) applied(project, namespace, spec string) {
	f.t.Helper()
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(spec))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		f.t.Fatal(err)
	}
	data, err := iapi.TOML(m, project)
	if err != nil {
		f.t.Fatal(err)
	}
	c, err := config.Parse(data, "/nonexistent")
	if err != nil {
		f.t.Fatal(err)
	}
	for _, r := range resource.FromConfig(c) {
		file := unit.Render(r, unit.Options{Bin: "/usr/local/bin/spawnah", UnitDir: f.env.unitDir})
		if err := os.WriteFile(file.Path, []byte(file.Content), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	dir := filepath.Join(f.env.dataRoot, resource.ProjectDir(project))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	rec, _ := json.Marshal(apiRecord{Client: "lab", Namespace: namespace, Spec: json.RawMessage(spec)})
	if err := os.WriteFile(filepath.Join(dir, apiRecordFile), rec, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func TestAPIList(t *testing.T) {
	f := apiFixture(t)
	if r := f.call(1000, "List", map[string]any{"namespace": "lab-a"}); errorOf(r) != "" || param(r, "revision") != "" ||
		param(r, "complete") != true || len(param(r, "resources").([]any)) != 0 {
		t.Fatalf("empty: %v", r)
	}
	f.applied("lb0", "lab-a", apiSpec)

	r := f.call(1000, "List", map[string]any{"namespace": "lab-a"})
	rev, _ := param(r, "revision").(string)
	res, _ := param(r, "resources").([]any)
	if errorOf(r) != "" || rev == "" || param(r, "complete") != true || len(res) != 3 {
		t.Fatalf("list: %v", r)
	}
	vm := res[2].(map[string]any)
	cards, _ := vm["cards"].([]any)
	if vm["id"] != "vm.r1" || vm["kind"] != "vm" || vm["machine"] != "lb0-r1" || len(cards) != 2 ||
		vm["spec"].(map[string]any)["cpus"] != float64(2) {
		t.Errorf("vm %v", vm)
	}
	for _, k := range []string{"unit_file", "disk", "base", "root", "project"} {
		if _, ok := vm[k]; ok {
			t.Errorf("%s given", k)
		}
	}

	// The same spec plans nothing, at the same revision; another namespace
	// gets another project.
	p := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": json.RawMessage(apiSpec), "expected_revision": rev})
	if errorOf(p) != "" || param(p, "revision") != rev || len(param(p, "actions").([]any)) != 0 {
		t.Errorf("plan again: %v", p)
	}
	if g := f.call(1000, "Get", map[string]any{"namespace": "lab-a", "id": "network.seg"}); errorOf(g) != "" ||
		param(g, "resource").(map[string]any)["bridge"] == "" {
		t.Errorf("get: %v", g)
	}
	if g := f.call(1000, "Get", map[string]any{"namespace": "lab-a", "id": "vm.nope"}); errorOf(g) != "NotFound" {
		t.Errorf("get missing: %v", g)
	}
	// The other namespace counts against the ceilings: two VMs at most.
	two := `{"vm": {"a": {"image": "quay.io/a/b:1"}, "b": {"image": "quay.io/a/b:1"}}}`
	if r := f.call(1000, "Plan", map[string]any{"namespace": "lab-b", "spec": json.RawMessage(two)}); errorOf(r) != "CeilingExceeded" || param(r, "resource") != "vms" {
		t.Errorf("ceiling across namespaces: %v", r)
	}

	// A spec half applied is not complete.
	f.applied("lb0", "lab-a", `{"network": {"seg": {"mode": "switch"}}}`)
	rec, _ := json.Marshal(apiRecord{Client: "lab", Namespace: "lab-a", Spec: json.RawMessage(apiSpec)})
	if err := os.WriteFile(filepath.Join(f.env.dataRoot, resource.ProjectDir("lb0"), apiRecordFile), rec, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.env.unitDir, "spawnah-lb0-vm-r1.service")); err != nil {
		t.Fatal(err)
	}
	if r := f.call(1000, "List", map[string]any{"namespace": "lab-a"}); param(r, "complete") != false || param(r, "revision") == rev {
		t.Errorf("half: %v", r)
	}
}

// An Apply refused before anything was done says each reason, by resource.
func TestAPIApplySaysEveryProblem(t *testing.T) {
	f := apiFixture(t)
	f.env.root = true
	vm := `{"image": "quay.io/fedora/fedora-bootc:45", "data": "64M"}`
	for _, name := range []string{"r1", "r2"} {
		path := filepath.Join(f.env.dataRoot, resource.DataPath("lb0", name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, nil, 0o600), os.Truncate(path, 128<<20)); err != nil {
			t.Fatal(err)
		}
	}
	r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "expected_revision": "",
		"spec": json.RawMessage(`{"network": {"seg": {"mode": "switch"}}, "vm": {"r1": ` + vm + `, "r2": ` + vm + `}}`)})
	errs, _ := param(r, "errors").([]any)
	if errorOf(r) != "" || param(r, "complete") != false || len(errs) != 2 {
		t.Fatalf("apply: %v", r)
	}
	for i, id := range []string{"vm.r1", "vm.r2"} {
		if e := errs[i].(map[string]any); e["id"] != id || !strings.HasPrefix(e["message"].(string), "the data disk is 128M") || e["hint"] == "" {
			t.Errorf("%s: %v", id, e)
		}
	}
	if units, _ := os.ReadDir(f.env.unitDir); len(units) != 0 {
		t.Errorf("%d units written", len(units))
	}
}

// A client's VM whose tag has moved is left to upgrade itself, as in a spec
// file, unless it asks for the rebuild, which loses data.
func TestAPIUpgrade(t *testing.T) {
	f := apiFixture(t)
	f.applied("lb0", "lab-a", apiSpec)
	c, err := config.Parse("project = \"lb0\"\n[vm.r1]\nimage = \"quay.io/fedora/fedora-bootc:45\"\n", "/nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	r := resource.FromConfig(c)[0]
	r.ImageDigest = "sha256:old"
	file := unit.Render(r, unit.Options{Bin: "/usr/local/bin/spawnah", UnitDir: f.env.unitDir})
	if err := os.WriteFile(file.Path, []byte(file.Content), 0o644); err != nil {
		t.Fatal(err)
	}
	f.env.digest = func(context.Context, string, string) (string, error) { return "sha256:new", nil }
	for upgrade, want := range map[string]int{"": 0, `, "upgrade": "guest"`: 0, `, "upgrade": "rebuild"`: 1} {
		spec := `{"network": {"seg": {"mode": "switch"}, "lan": {"mode": "nat", "subnet": "10.77.0.0/24", "block": ["private", "host"]}},
			"vm": {"r1": {"image": "quay.io/fedora/fedora-bootc:45"` + upgrade + `}}}`
		p := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": json.RawMessage(spec)})
		actions, _ := param(p, "actions").([]any)
		if errorOf(p) != "" || len(actions) != want || want == 1 && actions[0].(map[string]any)["loses_data"] != true {
			t.Errorf("%q: %v", upgrade, p)
		}
	}
}

func TestAPIPolicies(t *testing.T) {
	dir := t.TempDir()
	owner := uint32(os.Getuid()) //nolint:gosec // a uid fits
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.toml", testPolicy)
	if _, err := iapi.LoadPolicies(dir, owner+1); err == nil {
		t.Error("another's policies read")
	}
	write("b.toml", strings.Replace(testPolicy, `"lb"`, `"l"`, 1))
	if _, err := iapi.LoadPolicies(dir, owner); err == nil || !strings.Contains(err.Error(), "uid 1000 has a policy already") {
		t.Errorf("same uid: %v", err)
	}
	write("b.toml", strings.Replace(strings.Replace(testPolicy, `"lb"`, `"l"`, 1), "1000", "1001", 1))
	if _, err := iapi.LoadPolicies(dir, owner); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Errorf("overlap: %v", err)
	}
	write("b.toml", "uid = 1001\nproject_prefix = \"x\"\nimages = [\"quay.io/a\"]\n")
	if _, err := iapi.LoadPolicies(dir, owner); err == nil || !strings.Contains(err.Error(), "ceilings") || !strings.Contains(err.Error(), "ending in /") {
		t.Errorf("no ceilings: %v", err)
	}
	if err := os.Chmod(filepath.Join(dir, "a.toml"), 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := iapi.LoadPolicies(dir, owner); err == nil || !strings.Contains(err.Error(), "writable by nobody else") {
		t.Errorf("writable: %v", err)
	}
}

func TestAPIEnable(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	old := apiRunDir
	t.Cleanup(func() { apiRunDir = old })
	apiRunDir = filepath.Join(f.dir, "run")
	if err := os.Mkdir(apiRunDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if code := run(f.env, []string{"api", "enable"}); code != exitOK {
		t.Fatalf("enable: %s", f.out)
	}
	if st, err := os.Stat(apiRunDir); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("run dir: %v %v", err, st.Mode())
	}
	data, err := os.ReadFile(filepath.Join(f.env.unitDir, "spawnah-api@.service"))
	if err != nil || !strings.Contains(string(data), "ExecStart=/usr/local/bin/spawnah internal api") {
		t.Errorf("%v\n%s", err, data)
	}
	unitText, err := os.ReadFile(filepath.Join(f.env.unitDir, "spawnah-api.socket"))
	if err != nil || !strings.Contains(string(unitText), "RemoveOnStop=yes") {
		t.Errorf("socket unit: %v\n%s", err, unitText)
	}
	sd := f.env.systemd.(*fakeState)
	if !slices.Contains(sd.calls, "restart spawnah-api.socket") {
		t.Errorf("enable did not restart the socket: %v", sd.calls)
	}
	// What systemd leaves behind without RemoveOnStop.
	l, err := net.Listen("unix", filepath.Join(apiRunDir, apiInterface))
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = l.Close()
	// A socket unit that does not stop keeps its path, and its unit files.
	if code := run(f.env, []string{"api", "disable"}); code != exitError || !strings.Contains(f.out.String(), "did not stop") {
		t.Errorf("disable with the socket still active: %d\n%s", code, f.out)
	}
	if _, err := os.Lstat(filepath.Join(apiRunDir, apiInterface)); err != nil {
		t.Errorf("the socket of an active unit was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.env.unitDir, "spawnah-api.socket")); err != nil {
		t.Errorf("unit removed though it did not stop: %v", err)
	}
	sd.stopped = map[string]bool{"spawnah-api.socket": true}
	if code := run(f.env, []string{"api", "disable"}); code != exitOK {
		t.Fatalf("disable: %s", f.out)
	}
	if _, err := os.Stat(filepath.Join(f.env.unitDir, "spawnah-api.socket")); !os.IsNotExist(err) {
		t.Errorf("socket unit left: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(apiRunDir, apiInterface)); !os.IsNotExist(err) {
		t.Errorf("socket left: %v", err)
	}
	// Anything else at that path, a link to a socket included, is not
	// disable's to remove.
	target := filepath.Join(f.dir, "s")
	l, err = net.Listen("unix", target)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.Symlink(target, filepath.Join(apiRunDir, apiInterface)); err != nil {
		t.Fatal(err)
	}
	if code := run(f.env, []string{"api", "disable"}); code != exitOK {
		t.Fatalf("disable again: %s", f.out)
	}
	if _, err := os.Lstat(filepath.Join(apiRunDir, apiInterface)); err != nil {
		t.Errorf("a link was removed: %v", err)
	}
	if err := os.Remove(filepath.Join(apiRunDir, apiInterface)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiRunDir, apiInterface), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := run(f.env, []string{"api", "disable"}); code != exitOK {
		t.Fatalf("disable a third time: %s", f.out)
	}
	if _, err := os.Lstat(filepath.Join(apiRunDir, apiInterface)); err != nil {
		t.Errorf("a file that is not a socket was removed: %v", err)
	}
}

// A command fails at once while another changes the project; a caller of the
// API waits for it to finish.
func TestAPIWaitsItsTurn(t *testing.T) {
	f := apiFixture(t)
	f.env.root = true
	f.env.lockDir = filepath.Join(f.dir, "locks")
	unlock, err := lockProject(f.env.lockDir, "lb0", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockProject(f.env.lockDir, "lb0", false); !errors.Is(err, image.ErrBusy) {
		t.Errorf("a second command: %v", err)
	}
	answer := make(chan map[string]any, 1)
	go func() {
		defer close(answer)
		answer <- f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "expected_revision": "",
			"spec": json.RawMessage(`{"network": {"left": {"mode": "switch"}}}`)})
	}()
	select {
	case r := <-answer:
		t.Fatalf("it did not wait: %v", r)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	if r := <-answer; errorOf(r) != "" || param(r, "complete") != true {
		t.Errorf("after the other finished: %v", r)
	}
}

func TestAPIApply(t *testing.T) {
	f := apiFixture(t)
	f.env.root = true
	f.env.lockDir = filepath.Join(f.dir, "locks")
	nets := json.RawMessage(`{"network": {"left": {"mode": "switch"}, "right": {"mode": "switch"}}}`)

	if r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": nets}); r["error"] != "org.varlink.service.InvalidParameter" {
		t.Fatalf("no revision: %v", r)
	}
	if r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": nets, "expected_revision": "x"}); errorOf(r) != "RevisionConflict" {
		t.Fatalf("stale revision: %v", r)
	}
	r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": nets, "expected_revision": ""})
	rev, _ := param(r, "revision").(string)
	if errorOf(r) != "" || param(r, "complete") != true || rev == "" || len(param(r, "actions").([]any)) != 2 || len(param(r, "errors").([]any)) != 0 {
		t.Fatalf("apply: %v", r)
	}
	if _, err := os.Stat(filepath.Join(f.env.unitDir, "spawnah-lb0-net-left.service")); err != nil {
		t.Errorf("unit: %v", err)
	}
	if l := f.call(1000, "List", map[string]any{"namespace": "lab-a"}); param(l, "revision") != rev || param(l, "complete") != true {
		t.Errorf("list: %v", l)
	}
	// A unit an older spawnah wrote is still of that spec, and what writes it
	// again is planned.
	f.dateNetwork("spawnah-lb0-net-left.service")
	if l := f.call(1000, "List", map[string]any{"namespace": "lab-a"}); param(l, "revision") != rev || param(l, "complete") != true {
		t.Errorf("list, of an older version's unit: %v", l)
	}
	if r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": nets, "expected_revision": rev}); param(r, "revision") != rev || len(param(r, "actions").([]any)) != 1 {
		t.Errorf("an older version's unit: %v", r)
	}
	// The same again changes nothing; a retry with the old revision is a
	// conflict.
	if r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": nets, "expected_revision": rev}); param(r, "revision") != rev || len(param(r, "actions").([]any)) != 0 {
		t.Errorf("again: %v", r)
	}
	if r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": nets, "expected_revision": ""}); errorOf(r) != "RevisionConflict" || param(r, "current") != rev {
		t.Errorf("old revision: %v", r)
	}
	if r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": json.RawMessage(`{}`), "expected_revision": rev}); errorOf(r) != "InvalidSpec" {
		t.Errorf("empty: %v", r)
	}
	one := json.RawMessage(`{"network": {"left": {"mode": "switch"}}}`)
	r = f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": one, "expected_revision": rev})
	if errorOf(r) != "" || param(r, "revision") == rev || param(r, "complete") != true {
		t.Errorf("shrink: %v", r)
	}
	if _, err := os.Stat(filepath.Join(f.env.unitDir, "spawnah-lb0-net-right.service")); !os.IsNotExist(err) {
		t.Errorf("right left behind: %v", err)
	}

	// A data disk whose VM is gone is lost too, and named as that VM.
	gone := filepath.Join(f.env.dataRoot, resource.DataPath("lb0", "old"))
	if err := os.MkdirAll(filepath.Dir(gone), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gone, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	r = f.call(1000, "Destroy", map[string]any{"namespace": "lab-a"})
	if ids, _ := param(r, "ids").([]any); errorOf(r) != "DataLossRefused" || len(ids) != 1 || ids[0] != "vm.old" {
		t.Errorf("destroy with a data disk left: %v", r)
	}
	if _, err := os.Stat(gone); err != nil {
		t.Fatalf("removed when refused: %v", err)
	}
	r = f.call(1000, "Destroy", map[string]any{"namespace": "lab-a", "allow_data_loss": true})
	if errorOf(r) != "" || param(r, "complete") != true {
		t.Errorf("destroy: %v", r)
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("data disk left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.env.dataRoot, resource.ProjectDir("lb0"))); !os.IsNotExist(err) {
		t.Errorf("project left: %v", err)
	}
	if l := f.call(1000, "List", map[string]any{"namespace": "lab-a"}); param(l, "revision") != "" {
		t.Errorf("after destroy: %v", l)
	}
}

// A VM given its new disk but not started has moved off the old one all the
// same, and the API, unlike up, does not keep that for it.
func TestAPIDropsTheDiskOfAFailedStart(t *testing.T) {
	f := apiFixture(t)
	f.env.root = true
	f.env.cacheDir = filepath.Join(f.dir, "images")
	now := "sha256:" + strings.Repeat("a", 64)
	f.env.digest = func(context.Context, string, string) (string, error) { return now, nil }
	f.env.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "image" {
			return []byte(now + " id-" + now[7:19] + "\n"), nil
		}
		return nil, nil
	}
	apply := func() (complete any, cached []string) {
		t.Helper()
		rev := param(f.call(1000, "List", map[string]any{"namespace": "lab-a"}), "revision")
		r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "expected_revision": rev, "allow_data_loss": true,
			"spec": json.RawMessage(`{"vm": {"r1": {"image": "quay.io/a/b:1", "ephemeral": true}}}`)})
		cached, _ = filepath.Glob(filepath.Join(f.env.cacheDir, "*.raw"))
		if errorOf(r) != "" || len(cached) != 1 {
			t.Fatalf("cached disks %q: %v", cached, r)
		}
		return param(r, "complete"), cached
	}
	complete, old := apply()
	if complete != true {
		t.Fatal("the VM was not made")
	}
	now = "sha256:" + strings.Repeat("b", 64)
	const service = "spawnah-lb0-vm-r1.service"
	sd := f.env.systemd.(*fakeState)
	sd.stopped, sd.failOn = map[string]bool{service: true}, "start "+service
	if complete, left := apply(); complete != false || left[0] == old[0] {
		t.Errorf("complete %v, cached disk %s, was %s", complete, left[0], old[0])
	}
}

func TestAPILifecycle(t *testing.T) {
	f := apiFixture(t)
	f.env.root = true
	f.applied("lb0", "lab-a", apiSpec)
	sd := f.env.systemd.(*fakeState)

	if r := f.call(1000, "Destroy", map[string]any{"namespace": "lab-a"}); errorOf(r) != "DataLossRefused" || len(param(r, "ids").([]any)) != 1 {
		t.Errorf("destroy: %v", r)
	}
	if r := f.call(1000, "Reset", map[string]any{"namespace": "lab-a", "name": "r1"}); errorOf(r) != "DataLossRefused" {
		t.Errorf("reset: %v", r)
	}
	if r := f.call(1000, "Reset", map[string]any{"namespace": "lab-new", "name": "r1", "allow_data_loss": true}); errorOf(r) != "NotFound" {
		t.Errorf("reset in a namespace never applied: %v", r)
	}
	for in, want := range map[string]string{
		"truncate -s 4G /var/lib/storage/spawnah-lb0-r1.volume: permission denied": "truncate -s 4G spawnah-lb0-r1.volume: permission denied",
		`open "/var/lib/spawnah/lb0/api.json"`:                                     `open "api.json"`,
		"/run/spawnah/x/console: gone":                                             "console: gone",
		"pull quay.io/fedora/fedora-bootc:42: not found":                           "pull quay.io/fedora/fedora-bootc:42: not found",
		`Get "https://quay.io/v2/fedora/manifests/42": EOF`:                        `Get "https://quay.io/v2/fedora/manifests/42": EOF`,
	} {
		if got := withoutPaths(in); got != want {
			t.Errorf("paths: %q, not %q", got, want)
		}
	}
	if r := f.call(1000, "Reset", map[string]any{"namespace": "lab-a", "name": "nope", "allow_data_loss": true}); errorOf(r) != "NotFound" {
		t.Errorf("reset missing: %v", r)
	}
	if r := f.call(1000, "Start", map[string]any{"namespace": "lab-a", "names": []string{}}); errorOf(r) != "InvalidSpec" {
		t.Errorf("start none: %v", r)
	}
	if r := f.call(1000, "Start", map[string]any{"namespace": "lab-a", "names": []string{"nope"}}); errorOf(r) != "NotFound" {
		t.Errorf("start missing: %v", r)
	}
	if r := f.call(1000, "Start", map[string]any{"namespace": "lab-b", "names": []string{"r1"}}); errorOf(r) != "NotFound" {
		t.Errorf("start in another namespace: %v", r)
	}
	sd.calls = nil
	if r := f.call(1000, "Stop", map[string]any{"namespace": "lab-a", "names": []string{"r1"}}); errorOf(r) != "" || len(param(r, "errors").([]any)) != 0 ||
		!slices.Contains(sd.calls, "stop spawnah-lb0-vm-r1.service") {
		t.Errorf("stop: %v %v", r, sd.calls)
	}
}

func TestAPIImportDisk(t *testing.T) {
	f := apiFixture(t)
	me := uint32(os.Getuid()) //nolint:gosec // a uid fits
	imports := filepath.Join(f.dir, "imports")
	policy := strings.Replace(testPolicy, "uid = 1000", fmt.Sprintf("uid = %d\nimport_dir = %q", me, imports), 1)
	if err := os.WriteFile(filepath.Join(f.env.policyDir, "lab.toml"), []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}
	f.env.cacheDir = filepath.Join(f.dir, "cache")
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "qemu-img" {
			return []byte(`{"format": "raw"}`), nil
		}
		return nil, fmt.Errorf("%s: not here", name)
	}
	if err := os.MkdirAll(filepath.Join(imports, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(imports, "sub", "r1.raw")
	if err := os.WriteFile(disk, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	r := f.call(me, "ImportDisk", map[string]any{"name": "sub/r1.raw", "expected_size": 4096})
	digest, _ := param(r, "digest").(string)
	if errorOf(r) != "" || !strings.HasPrefix(digest, "sha256:") || param(r, "format") != "raw" || param(r, "size") != float64(4096) {
		t.Fatalf("import: %v", r)
	}
	if r := f.call(me, "ImportDisk", map[string]any{"name": "sub/r1.raw", "expected_digest": digest}); param(r, "digest") != digest {
		t.Errorf("again: %v", r)
	}

	outside := filepath.Join(f.dir, "secret.raw")
	if err := os.WriteFile(outside, make([]byte, 512), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(imports, "link.raw")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(disk, filepath.Join(imports, "hard.raw")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"../secret.raw": "ImportRefused",
		outside:         "ImportRefused",
		"link.raw":      "ImportRefused",
		"hard.raw":      "ImportRefused",
		"sub":           "ImportRefused",
		"nope.raw":      "NotFound",
	} {
		if r := f.call(me, "ImportDisk", map[string]any{"name": name}); errorOf(r) != want {
			t.Errorf("%s: %v", name, r)
		}
	}
	if r := f.call(me, "ImportDisk", map[string]any{"name": "sub/r1.raw", "expected_digest": "sha256:" + strings.Repeat("0", 64)}); errorOf(r) != "ImportRefused" {
		t.Errorf("wrong digest: %v", r)
	}

	// A VM may name it; a digest another client imported, or none did, is
	// refused.
	spec := func(d string) json.RawMessage {
		return json.RawMessage(`{"vm": {"r1": {"disk_import": "` + d + `", "firmware": "bios"}}}`)
	}
	if r := f.call(me, "Plan", map[string]any{"namespace": "lab-a", "spec": spec(digest)}); errorOf(r) != "" {
		t.Errorf("plan: %v", r)
	}
	if err := os.Remove(filepath.Join(f.env.cacheDir, apiImportsDir, "lab", strings.TrimPrefix(digest, "sha256:"))); err != nil {
		t.Fatal(err)
	}
	if r := f.call(me, "Plan", map[string]any{"namespace": "lab-a", "spec": spec(digest)}); errorOf(r) != "InvalidSpec" {
		t.Errorf("not this client's: %v", r)
	}
}

func TestAPIWatch(t *testing.T) {
	f := apiFixture(t)
	f.applied("lb0", "lab-a", apiSpec)
	call, _ := json.Marshal(map[string]any{"method": "io.spawnah.Project.Watch", "parameters": map[string]any{"namespace": "lab-a"}, "more": true})
	p := &rw{in: bytes.NewReader(append(call, 0))}
	if err := f.env.apiService(f.env.apiServerFor(1000)).Serve(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	replies := strings.Split(strings.TrimSuffix(p.out.String(), "\x00"), "\x00")
	if len(replies) != 3 {
		t.Fatalf("%q", replies)
	}
	var first struct {
		Parameters struct{ Event apiEvent } `json:"parameters"`
		Continues  bool                     `json:"continues"`
	}
	if err := json.Unmarshal([]byte(replies[0]), &first); err != nil || !first.Continues || first.Parameters.Event.ID != "network.lan" ||
		first.Parameters.Event.State != "active" || first.Parameters.Event.Revision == "" {
		t.Errorf("%v %q", err, replies[0])
	}
	if r := f.call(1000, "Watch", map[string]any{"namespace": "lab-a"}); r["error"] != "org.varlink.service.ExpectedMore" {
		t.Errorf("without more: %v", r)
	}
}

func TestAPIAttachConsole(t *testing.T) {
	f := apiFixture(t)
	f.applied("lb0", "lab-a", apiSpec)
	f.env.consoleDir = t.TempDir()
	l, err := net.Listen("unix", filepath.Join(f.env.consoleDir, "lb0-r1"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	typed := make(chan string, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		_, _ = c.Write([]byte("login: "))
		b, _ := io.ReadAll(c)
		typed <- string(b)
	}()
	in, w := io.Pipe()
	p := &rw{in: in}
	var mu sync.Mutex
	out := func() string { mu.Lock(); defer mu.Unlock(); return p.out.String() }
	lw := &lockedWriter{mu: &mu, w: &p.out}
	done := make(chan error, 1)
	go func() {
		done <- f.env.apiService(f.env.apiServerFor(1000)).Serve(context.Background(), struct {
			io.Reader
			io.Writer
		}{in, lw})
	}()
	call, _ := json.Marshal(map[string]any{"method": "io.spawnah.Project.AttachConsole", "parameters": map[string]any{"namespace": "lab-a", "name": "r1"}, "upgrade": true})
	_, _ = w.Write(append(call, 0))
	for i := 0; !strings.Contains(out(), "login: ") && i < 200; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	_, _ = w.Write([]byte("root\n"))
	_ = w.Close()
	if err := <-done; err != nil || !strings.HasPrefix(out(), "{\"parameters\":{}}\x00login: ") {
		t.Fatalf("%v %q", err, out())
	}
	if got := <-typed; got != "root\n" {
		t.Errorf("typed %q", got)
	}
	if r := f.call(1000, "AttachConsole", map[string]any{"namespace": "lab-a", "name": "nope"}); r["error"] != "org.varlink.service.InvalidParameter" {
		t.Errorf("without upgrade: %v", r)
	}
}

// A console ends when either end goes, though the other reads nothing.
func TestAPIAttachConsoleHangUp(t *testing.T) {
	defer func(d time.Duration) { hangUpGrace = d }(hangUpGrace)
	hangUpGrace = 100 * time.Millisecond
	f := apiFixture(t)
	f.applied("lb0", "lab-a", apiSpec)
	f.env.consoleDir = t.TempDir()
	listen := func(path string) net.Listener {
		t.Helper()
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	guests := listen(filepath.Join(f.env.consoleDir, "lb0-r1"))
	callers := listen(filepath.Join(t.TempDir(), "api"))
	accept := func(l net.Listener) net.Conn {
		t.Helper()
		_ = l.(*net.UnixListener).SetDeadline(time.Now().Add(5 * time.Second))
		c, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	// fill sends small messages until no more fits.
	fill := func(c net.Conn) {
		t.Helper()
		for range 100000 {
			_ = c.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
			if _, err := c.Write([]byte("hello\n")); err != nil {
				return
			}
		}
		t.Fatal("it never filled")
	}
	for _, c := range []struct {
		name string
		end  func(caller, guest net.Conn, stop func())
	}{
		{"caller goes, guest not reading", func(caller, _ net.Conn, _ func()) { fill(caller); _ = caller.Close() }},
		{"caller stops sending, guest not reading", func(caller, _ net.Conn, _ func()) { fill(caller); _ = caller.(*net.UnixConn).CloseWrite() }},
		{"guest goes, caller not reading", func(_, guest net.Conn, _ func()) { fill(guest); _ = guest.Close() }},
		{"the service is stopped", func(_, _ net.Conn, stop func()) { stop() }},
	} {
		caller, err := net.Dial("unix", callers.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = caller.Close() })
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan error, 1)
		conn := accept(callers)
		go func() { done <- f.env.apiService(f.env.apiServerFor(1000)).Serve(ctx, conn.(*net.UnixConn)) }()
		call, _ := json.Marshal(map[string]any{"method": "io.spawnah.Project.AttachConsole", "parameters": map[string]any{"namespace": "lab-a", "name": "r1"}, "upgrade": true})
		_, _ = caller.Write(append(call, 0))
		reply := make([]byte, 17)
		_ = caller.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(caller, reply); err != nil || string(reply) != "{\"parameters\":{}}" {
			t.Fatalf("%s: %v %q", c.name, err, reply)
		}
		guest := accept(guests)
		select {
		case <-done:
			t.Fatalf("%s: ended before it should", c.name)
		case <-time.After(50 * time.Millisecond):
		}
		c.end(caller, guest, stop)
		ended := time.Now()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: still attached", c.name)
		}
		_ = conn.Close()
		// Nor does the watch on the sockets hold it up, or the close.
		if took := time.Since(ended) - hangUpGrace; took > 250*time.Millisecond {
			t.Errorf("%s: took %v", c.name, took)
		}
		stop()
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

// The IDL and the server have the same methods.
func TestAPIMethodsMatchIDL(t *testing.T) {
	f := apiFixture(t)
	var idl []string
	for _, m := range regexp.MustCompile(`(?m)^method (\w+)`).FindAllStringSubmatch(api.IDL, -1) {
		idl = append(idl, m[1])
	}
	served := slices.Collect(maps.Keys(f.env.apiService(f.env.apiServerFor(1000)).Methods))
	slices.Sort(idl)
	slices.Sort(served)
	if !slices.Equal(idl, served) {
		t.Errorf("IDL %v\nserved %v", idl, served)
	}
}

// Reset makes a VM as its namespace's spec says, which an Apply that failed
// may have left asking for more than the VM has: it is held to the ceilings
// as Apply is.
func TestAPIResetHeldToCeilings(t *testing.T) {
	f := apiFixture(t)
	f.env.root = true
	vm := func(memory string) string {
		return `{"vm": {"r1": {"image": "quay.io/fedora/fedora-bootc:45", "memory": "` + memory + `"}}}`
	}
	f.applied("lb0", "lab-a", vm("2G"))
	rec, _ := json.Marshal(apiRecord{Client: "lab", Namespace: "lab-a", Spec: json.RawMessage(vm("6G"))})
	if err := os.WriteFile(filepath.Join(f.env.dataRoot, resource.ProjectDir("lb0"), apiRecordFile), rec, 0o600); err != nil {
		t.Fatal(err)
	}
	f.applied("lb1", "lab-b", vm("4G"))
	unitFile := filepath.Join(f.env.unitDir, "spawnah-lb0-vm-r1.service")
	before, err := os.ReadFile(unitFile)
	if err != nil {
		t.Fatal(err)
	}
	var ran []string
	f.env.run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		ran = append(ran, name)
		return nil, fmt.Errorf("%s: not here", name)
	}
	sd := f.env.systemd.(*fakeState)
	sd.calls = nil
	r := f.call(1000, "Reset", map[string]any{"namespace": "lab-a", "name": "r1", "allow_data_loss": true})
	if errorOf(r) != "CeilingExceeded" || param(r, "resource") != "memory" || param(r, "requested") != float64(10<<30) {
		t.Errorf("reset over the ceiling: %v", r)
	}
	if after, err := os.ReadFile(unitFile); err != nil || !bytes.Equal(after, before) || len(sd.calls)+len(ran) != 0 {
		t.Errorf("reset ran: %v %v %v", err, sd.calls, ran)
	}
}

// A growth that failed leaves a disk larger than its unit says: the ceilings
// count what the files are, of the root and the data disk, in every namespace.
func TestAPICeilingsCountTheFiles(t *testing.T) {
	f := apiFixture(t)
	f.env.root = true
	if err := os.WriteFile(filepath.Join(f.env.policyDir, "lab.toml"), []byte(strings.Replace(testPolicy, "vms = 2", "vms = 3", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	vms := func(r1, r2 string) json.RawMessage {
		return json.RawMessage(`{"vm": {"r1": {"image": "quay.io/a/b:1", ` + r1 + `}, "r2": {"image": "quay.io/a/b:1", ` + r2 + `}}}`)
	}
	const small = `"disk": "10G"`
	f.applied("lb0", "lab-a", string(vms(small, small)))
	size := func(path string, gib int64) {
		t.Helper()
		path = filepath.Join(f.env.dataRoot, path)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, nil, 0o600), os.Truncate(path, gib<<30)); err != nil {
			t.Fatal(err)
		}
	}
	disk := func(name string) string { return filepath.Join(resource.VMDir("lb0", name), "disk.raw") }
	size(disk("r1"), 10)
	size(disk("r2"), 10)
	apply := func(spec json.RawMessage, loss bool) map[string]any {
		t.Helper()
		rev := param(f.call(1000, "List", map[string]any{"namespace": "lab-a"}), "revision")
		return f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "expected_revision": rev, "spec": spec, "allow_data_loss": loss})
	}
	exceeds := func(what string, r map[string]any, gib int64) {
		t.Helper()
		if errorOf(r) != "CeilingExceeded" || param(r, "resource") != "disk" || param(r, "requested") != float64(gib<<30) {
			t.Errorf("%s: %v", what, r)
		}
	}

	sd := f.env.systemd.(*fakeState)
	sd.failOn = "restart spawnah-lb0-vm-r1.service"
	if r := apply(vms(`"disk": "90G"`, small), false); errorOf(r) != "" || param(r, "complete") != false {
		t.Fatalf("the growth that fails: %v", r)
	}
	if info, err := os.Stat(filepath.Join(f.env.dataRoot, disk("r1"))); err != nil || info.Size() != 90<<30 {
		t.Fatalf("r1's disk: %v, %v", info, err)
	}
	sd.failOn = ""
	exceeds("the other VM grown beside it", apply(vms(small, `"disk": "90G"`), false), 180)
	// As it was is still within them, and so is a smaller disk made afresh.
	if r := apply(vms(small, small), false); errorOf(r) != "" || param(r, "complete") != true {
		t.Errorf("as it was: %v", r)
	}
	if r := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": vms(`"disk": "8G"`, small)}); errorOf(r) != "" {
		t.Errorf("replaced by a smaller one: %v", r)
	}
	// Not while something else grows: the old disk may be put back.
	exceeds("the other VM grown as it is replaced", f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": vms(`"disk": "8G"`, `"disk": "85G"`)}), 175)
	exceeds("its data disk made as it is replaced", f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": vms(`"disk": "8G", "data": "70G"`, small)}), 170)
	exceeds("another namespace", f.call(1000, "Plan", map[string]any{"namespace": "lab-b", "spec": json.RawMessage(`{"vm": {"a": {"image": "quay.io/a/b:1"}}}`)}), 110)

	// A data disk counts as its file is, though the spec no longer has it and
	// the VM is given a new disk.
	size(disk("r1"), 10)
	size(resource.DataPath("lb0", "r1"), 85)
	exceeds("a data disk that was dropped", apply(vms(small, small), false), 105)
	exceeds("a data disk of a VM replaced", apply(vms(`"disk": "8G"`, small), true), 103)
}

// A client can have a replace fail at will, by naming an image that is not
// there, and the VM is then as it was: its room is not given to another VM in
// the same Apply, only in the next.
func TestAPICeilingsCountAFailedReplace(t *testing.T) {
	const nope = "quay.io/a/nope:1"
	vm := func(image, cpus, memory, disk string) string {
		return fmt.Sprintf(`{"image": %q, "cpus": %s, "memory": %q, "disk": %q}`, image, cpus, memory, disk)
	}
	for _, c := range []struct {
		resource  string
		big       string
		requested float64
	}{
		{"disk", vm("quay.io/a/b:1", "1", "1G", "90G"), 180 << 30},
		{"memory", vm("quay.io/a/b:1", "1", "6G", "4G"), 12 << 30},
		{"cpus", vm("quay.io/a/b:1", "6", "1G", "4G"), 12},
	} {
		t.Run(c.resource, func(t *testing.T) {
			f := apiFixture(t)
			f.env.root = true
			f.env.cacheDir = filepath.Join(f.dir, "images")
			f.env.run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
				return nil, fmt.Errorf("%s: no such image", name)
			}
			disk := filepath.Join(f.env.dataRoot, resource.VMDir("lb0", "r1"), "disk.raw")
			made := func(r1 string, gib int64) {
				t.Helper()
				f.applied("lb0", "lab-a", `{"vm": {"r1": `+r1+`}}`)
				if err := errors.Join(os.MkdirAll(filepath.Dir(disk), 0o755), os.WriteFile(disk, nil, 0o600), os.Truncate(disk, gib<<30)); err != nil {
					t.Fatal(err)
				}
			}
			size := int64(4)
			if c.resource == "disk" {
				size = 90
			}
			made(c.big, size)
			call := func(method, spec string) map[string]any {
				t.Helper()
				p := map[string]any{"namespace": "lab-a", "spec": json.RawMessage(spec)}
				if method == "Apply" {
					p["expected_revision"] = param(f.call(1000, "List", map[string]any{"namespace": "lab-a"}), "revision")
					p["allow_data_loss"] = true
				}
				return f.call(1000, method, p)
			}
			small := vm(nope, "1", "1G", "4G")
			swap := `{"vm": {"r1": ` + small + `, "r2": ` + c.big + `}}`
			refused := func(what string) {
				t.Helper()
				r := call("Apply", swap)
				says, _ := param(r, "hint").(string)
				if errorOf(r) != "CeilingExceeded" || param(r, "resource") != c.resource || param(r, "requested") != c.requested ||
					!strings.Contains(says, "in a second Apply") {
					t.Errorf("%s: %v", what, r)
				}
				if units, _ := filepath.Glob(filepath.Join(f.env.unitDir, "*-vm-*")); len(units) != 1 {
					t.Errorf("%s: units %q", what, units)
				}
			}

			refused("replaced as another is made")
			// Alone it may be tried, and fails.
			if r := call("Apply", `{"vm": {"r1": `+small+`}}`); errorOf(r) != "" || param(r, "complete") != false {
				t.Fatalf("replaced alone: %v", r)
			}
			if info, err := os.Stat(disk); err != nil || info.Size() != size<<30 {
				t.Errorf("its old disk: %v, %v", info, err)
			}
			refused("after a replace that failed")
			// Once it is done, there is room.
			made(small, 4)
			if r := call("Plan", swap); errorOf(r) != "" {
				t.Errorf("after the replace: %v", r)
			}
			// What the spec asks for by itself has no second step.
			r := call("Plan", `{"vm": {"r1": `+c.big+`, "r2": `+c.big+`}}`)
			if errorOf(r) != "CeilingExceeded" || param(r, "requested") != c.requested || param(r, "hint") != "" {
				t.Errorf("two large ones: %v", r)
			}
		})
	}
}

// An update whose start fails is put back too, with the memory and processors
// the VM had.
func TestAPICeilingsCountAFailedUpdate(t *testing.T) {
	vm := func(cpus, gib int) string {
		return fmt.Sprintf(`{"image": "quay.io/a/b:1", "cpus": %d, "memory": "%dG", "disk": "4G"}`, cpus, gib)
	}
	for _, c := range []struct {
		resource         string
		big, less, small string
		requested        float64
	}{
		{"memory", vm(1, 5), vm(1, 2), vm(1, 1), 10 << 30},
		{"cpus", vm(5, 1), vm(2, 1), vm(1, 1), 10},
	} {
		t.Run(c.resource, func(t *testing.T) {
			f := apiFixture(t)
			f.env.root = true
			vms := func(r1, r2 string) string { return `{"vm": {"r1": ` + r1 + `, "r2": ` + r2 + `}}` }
			f.applied("lb0", "lab-a", vms(c.big, c.small))
			for _, name := range []string{"r1", "r2"} {
				disk := filepath.Join(f.env.dataRoot, resource.VMDir("lb0", name), "disk.raw")
				if err := errors.Join(os.MkdirAll(filepath.Dir(disk), 0o755), os.WriteFile(disk, nil, 0o600), os.Truncate(disk, 4<<30)); err != nil {
					t.Fatal(err)
				}
			}
			sd := f.env.systemd.(*fakeState)
			apply := func(spec string) map[string]any {
				t.Helper()
				sd.calls = nil
				return f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": json.RawMessage(spec), "allow_data_loss": false,
					"expected_revision": param(f.call(1000, "List", map[string]any{"namespace": "lab-a"}), "revision")})
			}
			refused := func(what string) {
				t.Helper()
				r := apply(vms(c.small, c.big))
				says, _ := param(r, "hint").(string)
				if errorOf(r) != "CeilingExceeded" || param(r, "resource") != c.resource || param(r, "requested") != c.requested ||
					!strings.Contains(says, "being changed") || !strings.Contains(says, "in a second Apply") || len(sd.calls) != 0 {
					t.Errorf("%s: %v %v", what, r, sd.calls)
				}
			}
			refused("one smaller as another grows")
			// Alone it may be tried, and fails.
			sd.failOn = "restart spawnah-lb0-vm-r1.service"
			if r := apply(vms(c.small, c.small)); errorOf(r) != "" || param(r, "complete") != false {
				t.Fatalf("smaller alone: %v", r)
			}
			refused("after an update that failed")
			// The two at once are taken where they fit whatever fails.
			sd.failOn = ""
			if r := apply(vms(c.small, c.less)); errorOf(r) != "" || param(r, "complete") != true {
				t.Errorf("room for both: %v", r)
			}
			if r := apply(vms(c.small, c.big)); errorOf(r) != "" || param(r, "complete") != true {
				t.Errorf("after the update: %v", r)
			}
		})
	}
}

// A namespace made under a policy since narrowed is still read and worked as
// it was made; Reset, which makes a VM again, is held to the policy as it is.
func TestAPINarrowedPolicy(t *testing.T) {
	f := apiFixture(t)
	f.env.root = true
	f.applied("lb0", "lab-a", apiSpec)
	narrowed := strings.Replace(testPolicy, `images = ["quay.io/fedora/", "quay.io/a/"]`, `images = ["quay.io/a/"]`, 1)
	if err := os.WriteFile(filepath.Join(f.env.policyDir, "lab.toml"), []byte(narrowed), 0o644); err != nil {
		t.Fatal(err)
	}
	r := f.call(1000, "List", map[string]any{"namespace": "lab-a"})
	if res, _ := param(r, "resources").([]any); errorOf(r) != "" || param(r, "complete") != true || len(res) != 3 {
		t.Errorf("list: %v", r)
	}
	sd := f.env.systemd.(*fakeState)
	sd.calls = nil
	if r := f.call(1000, "Stop", map[string]any{"namespace": "lab-a", "names": []string{"r1"}}); errorOf(r) != "" ||
		!slices.Contains(sd.calls, "stop spawnah-lb0-vm-r1.service") {
		t.Errorf("stop: %v %v", r, sd.calls)
	}
	r = f.call(1000, "Reset", map[string]any{"namespace": "lab-a", "name": "r1", "allow_data_loss": true})
	if msg, _ := param(r, "message").(string); errorOf(r) != "InvalidSpec" || param(r, "id") != "vm.r1" ||
		!strings.Contains(msg, "not among the images this client may use") {
		t.Errorf("reset of an image no longer allowed: %v", r)
	}
	// A new spec is held to the policy as it is.
	if r := f.call(1000, "Plan", map[string]any{"namespace": "lab-a", "spec": json.RawMessage(apiSpec)}); errorOf(r) != "InvalidSpec" {
		t.Errorf("plan: %v", r)
	}
}

// A resource's spec is the one it was last made from: an Apply that is
// refused leaves it as it was, though the record holds the spec sent.
func TestAPISpecMadeFrom(t *testing.T) {
	f := apiFixture(t)
	f.env.root = true
	f.env.lockDir = filepath.Join(f.dir, "locks")
	vm := func(cpus int, data string) string {
		return fmt.Sprintf(`{"vm": {"r1": {"image": "quay.io/fedora/fedora-bootc:45", "cpus": %d, "data": %q}}}`, cpus, data)
	}
	f.applied("lb0", "lab-a", vm(2, "1G"))
	disk := filepath.Join(f.env.dataRoot, resource.DataPath("lb0", "r1"))
	if err := os.MkdirAll(filepath.Dir(disk), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(disk, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(disk, 1<<30); err != nil {
		t.Fatal(err)
	}
	cpus := func() any {
		t.Helper()
		g := f.call(1000, "Get", map[string]any{"namespace": "lab-a", "id": "vm.r1"})
		res, _ := param(g, "resource").(map[string]any)
		spec, _ := res["spec"].(map[string]any)
		return spec["cpus"]
	}
	// A record from before made specs were kept reads as it did.
	if got := cpus(); got != float64(2) {
		t.Fatalf("old record: cpus %v", got)
	}
	l := f.call(1000, "List", map[string]any{"namespace": "lab-a"})
	r := f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": json.RawMessage(vm(4, "512M")),
		"expected_revision": param(l, "revision"), "allow_data_loss": true})
	if errs, _ := param(r, "errors").([]any); errorOf(r) != "" || param(r, "complete") != false || len(errs) != 1 ||
		!strings.Contains(fmt.Sprint(errs[0]), "never shrunk") {
		t.Fatalf("apply: %v", r)
	}
	if got := cpus(); got != float64(2) {
		t.Errorf("after a refused apply: cpus %v", got)
	}
	if l := f.call(1000, "List", map[string]any{"namespace": "lab-a"}); param(l, "complete") != false {
		t.Errorf("list: %v", l)
	}
	// What an Apply makes, and what needed nothing done, is made from its
	// spec.
	l = f.call(1000, "List", map[string]any{"namespace": "lab-a"})
	both := `{"network": {"seg": {"mode": "switch"}}, ` + strings.TrimPrefix(vm(2, "1G"), "{")
	r = f.call(1000, "Apply", map[string]any{"namespace": "lab-a", "spec": json.RawMessage(both), "expected_revision": param(l, "revision")})
	if errorOf(r) != "" || param(r, "complete") != true {
		t.Fatalf("apply: %v", r)
	}
	g := f.call(1000, "Get", map[string]any{"namespace": "lab-a", "id": "network.seg"})
	if res, _ := param(g, "resource").(map[string]any); fmt.Sprint(res["spec"]) != "map[mode:switch]" || cpus() != float64(2) {
		t.Errorf("network made: %v", g)
	}
}

// A Destroy that does not finish forgets what it took away: the VM made
// again by its id is not said to be made from the spec of the one before.
func TestAPIPartialDestroyForgetsWhatWent(t *testing.T) {
	f := apiFixture(t)
	f.env.root = true
	f.env.lockDir = filepath.Join(f.dir, "locks")
	f.applied("lb0", "lab-a", apiSpec)
	sd := f.env.systemd.(*fakeState)
	sd.failOn = "stop spawnah-lb0-net-lan.service"
	r := f.call(1000, "Destroy", map[string]any{"namespace": "lab-a", "allow_data_loss": true})
	if errorOf(r) != "" || param(r, "complete") != false {
		t.Fatalf("destroy: %v", r)
	}
	if _, err := os.Stat(filepath.Join(f.env.unitDir, "spawnah-lb0-vm-r1.service")); !os.IsNotExist(err) {
		t.Fatalf("r1 is still there: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(f.env.dataRoot, resource.ProjectDir("lb0"), apiRecordFile))
	if err != nil {
		t.Fatal(err)
	}
	var rec apiRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	made := rec.madeFrom()
	if _, ok := made["vm.r1"]; ok {
		t.Errorf("r1 went, but the record says what it was made from: %s", data)
	}
	if _, ok := made["network.lan"]; !ok {
		t.Errorf("lan is still there, but the record forgot it: %s", data)
	}
}
