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
	"sync/atomic"
	"testing"
	"time"

	"github.com/defrostediceman/spawnah/api"
	iapi "github.com/defrostediceman/spawnah/internal/api"
	"github.com/defrostediceman/spawnah/internal/capture"
	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
	"github.com/defrostediceman/spawnah/internal/varlink"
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

[capture]
max_seconds = 60
max_bytes = "1M"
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

const apiSpec = `{"network": {"seg": {"mode": "switch"}, "lan": {"mode": "nat", "subnet": "10.77.0.0/24"}},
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

	r = f.call(1000, "Destroy", map[string]any{"namespace": "lab-a"})
	if errorOf(r) != "" || param(r, "complete") != true {
		t.Errorf("destroy: %v", r)
	}
	if _, err := os.Stat(filepath.Join(f.env.dataRoot, resource.ProjectDir("lb0"))); !os.IsNotExist(err) {
		t.Errorf("project left: %v", err)
	}
	if l := f.call(1000, "List", map[string]any{"namespace": "lab-a"}); param(l, "revision") != "" {
		t.Errorf("after destroy: %v", l)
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

func TestAPIAttachChannel(t *testing.T) {
	f := apiFixture(t)
	f.applied("lb0", "lab-a", strings.Replace(apiSpec, `"cpus": 2`, `"agent_channel": true, "cpus": 2`, 1))
	f.applied("lb1", "lab-b", apiSpec) // no channel
	f.env.consoleDir = t.TempDir()
	// attach calls AttachChannel and waits for its reply: send is the
	// caller's side, out what it has been sent.
	attach := func(namespace, name string) (send *io.PipeWriter, out func() string, done chan error) {
		t.Helper()
		in, w := io.Pipe()
		var mu sync.Mutex
		var b bytes.Buffer
		out = func() string { mu.Lock(); defer mu.Unlock(); return b.String() }
		done = make(chan error, 1)
		go func() {
			done <- f.env.apiService(f.env.apiServerFor(1000)).Serve(context.Background(), struct {
				io.Reader
				io.Writer
			}{in, &lockedWriter{mu: &mu, w: &b}})
		}()
		call, _ := json.Marshal(map[string]any{"method": "io.spawnah.Project.AttachChannel", "parameters": map[string]any{"namespace": namespace, "name": name}, "upgrade": true})
		_, _ = w.Write(append(call, 0))
		for i := 0; !strings.Contains(out(), "\x00") && i < 500; i++ {
			time.Sleep(10 * time.Millisecond)
		}
		return w, out, done
	}
	refused := func(namespace, name string, want ...string) {
		t.Helper()
		w, out, done := attach(namespace, name)
		_ = w.Close()
		<-done
		for _, s := range want {
			if !strings.Contains(out(), s) {
				t.Errorf("%s %s: %q, want %q", namespace, name, out(), s)
			}
		}
	}

	refused("lab-a", "r1", "InvalidSpec", "not running")
	refused("lab-a", "nope", "NotFound")
	refused("lab-c", "r1", "NotFound")
	refused("other", "r1", "PolicyDenied")
	refused("lab-b", "r1", "InvalidSpec", "no agent channel")
	if r := f.call(1000, "AttachChannel", map[string]any{"namespace": "lab-a", "name": "r1"}); r["error"] != "org.varlink.service.InvalidParameter" {
		t.Errorf("without upgrade: %v", r)
	}

	l, err := net.Listen("unix", filepath.Join(f.env.consoleDir, "lb0-r1.agent"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	guest := make(chan net.Conn)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			guest <- c
		}
	}()
	// Twice: a caller that has gone leaves the channel to the next.
	for range 2 {
		w, out, done := attach("lab-a", "r1")
		c := <-guest
		refused("lab-a", "r1", "ChannelBusy", "vm.r1")
		_, _ = c.Write([]byte("from the guest"))
		for i := 0; !strings.Contains(out(), "from the guest") && i < 500; i++ {
			time.Sleep(10 * time.Millisecond)
		}
		_, _ = w.Write([]byte("to the guest"))
		_ = w.Close()
		if err := <-done; err != nil || out() != "{\"parameters\":{}}\x00from the guest" {
			t.Fatalf("%v %q", err, out())
		}
		if got, _ := io.ReadAll(c); string(got) != "to the guest" {
			t.Errorf("the guest got %q", got)
		}
	}
}

// An attachment ends when either end goes, though the other reads nothing,
// and leaves the channel to the next caller.
func TestAPIAttachChannelHangUp(t *testing.T) {
	defer func(d time.Duration) { hangUpGrace = d }(hangUpGrace)
	hangUpGrace = 100 * time.Millisecond
	f := apiFixture(t)
	f.applied("lb0", "lab-a", strings.Replace(apiSpec, `"cpus": 2`, `"agent_channel": true, "cpus": 2`, 1))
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
	guests := listen(filepath.Join(f.env.consoleDir, "lb0-r1.agent"))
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
		call, _ := json.Marshal(map[string]any{"method": "io.spawnah.Project.AttachChannel", "parameters": map[string]any{"namespace": "lab-a", "name": "r1"}, "upgrade": true})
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
		// Nor is the next caller kept waiting for the watch on the sockets.
		if took := time.Since(ended) - hangUpGrace; took > 250*time.Millisecond {
			t.Errorf("%s: took %v", c.name, took)
		}
		stop()
		_ = conn.Close()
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

// fakeCapture gives frames of 60 bytes, until closed.
type fakeCapture struct {
	frames atomic.Int64
	closed atomic.Bool
}

func (f *fakeCapture) Read(buf []byte) (int, int, time.Time, error) {
	time.Sleep(time.Millisecond)
	if f.closed.Load() {
		return 0, 0, time.Time{}, errors.New("closed")
	}
	f.frames.Add(1)
	copy(buf, "frame between guests")
	return 60, 60, time.Now(), nil
}
func (f *fakeCapture) Drops() uint64 { return 0 }
func (f *fakeCapture) Close() error  { f.closed.Store(true); return nil }

func TestAPICaptureNetwork(t *testing.T) {
	f := apiFixture(t)
	f.env.lockDir = filepath.Join(f.dir, "locks")
	f.applied("lb0", "lab-a", apiSpec)
	var opened []string
	var src *fakeCapture
	owner, replaced := resource.BridgeOwner("lb0", "seg"), false
	f.env.openCapture = func(bridge string) (capture.Source, error) {
		opened = append(opened, bridge)
		if replaced {
			owner = resource.BridgeOwner("lb9", "other")
		}
		src = &fakeCapture{}
		return src, nil
	}
	f.env.bridgeOwner = func(string) (string, error) { return owner, nil }
	upgradeCall := func(params map[string]any) (string, error) {
		call, _ := json.Marshal(map[string]any{"method": "io.spawnah.Project.CaptureNetwork", "parameters": params, "upgrade": true})
		in, w := io.Pipe()
		var out bytes.Buffer
		var mu sync.Mutex
		done := make(chan error, 1)
		go func() {
			done <- f.env.apiService(f.env.apiServerFor(1000)).Serve(context.Background(), struct {
				io.Reader
				io.Writer
			}{in, &lockedWriter{mu: &mu, w: &out}})
		}()
		_, _ = w.Write(append(call, 0))
		// After an error the server waits for another call: hang up.
		for i := 0; i < 500; i++ {
			mu.Lock()
			got := out.String()
			mu.Unlock()
			if reply, _, ok := strings.Cut(got, "\x00"); ok {
				if strings.Contains(reply, `"error"`) {
					_ = w.Close()
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		err := <-done
		_ = w.Close()
		mu.Lock()
		defer mu.Unlock()
		return out.String(), err
	}

	// Until max_bytes: the reply, then pcap.
	out, err := upgradeCall(map[string]any{"namespace": "lab-a", "network": "seg", "max_bytes": 24 + 3*(16+60), "snaplen": 60})
	reply, pcap, _ := strings.Cut(out, "\x00")
	if err != nil || reply != `{"parameters":{}}` || len(pcap) != 24+3*(16+60) || !strings.Contains(pcap, "frame between guests") {
		t.Fatalf("%v %q, %d bytes of pcap", err, reply, len(pcap))
	}
	if len(opened) != 1 || opened[0] != resource.BridgeName("lb0", "seg") || !src.closed.Load() {
		t.Errorf("opened %v, closed %v", opened, src.closed.Load())
	}

	for _, c := range []struct {
		params map[string]any
		want   string
	}{
		{map[string]any{"namespace": "lab-a", "network": "nope"}, "NotFound"},
		{map[string]any{"namespace": "lab-b", "network": "seg"}, "NotFound"},
		{map[string]any{"namespace": "other", "network": "seg"}, "PolicyDenied"},
		{map[string]any{"namespace": "lab-a", "network": "seg", "max_seconds": 61}, "CeilingExceeded"},
		{map[string]any{"namespace": "lab-a", "network": "seg", "max_bytes": 2 << 20}, "CeilingExceeded"},
		{map[string]any{"namespace": "lab-a", "network": "seg", "max_bytes": 10}, "org.varlink.service.InvalidParameter"},
		{map[string]any{"namespace": "lab-a", "network": "seg", "snaplen": 0}, "org.varlink.service.InvalidParameter"},
	} {
		out, _ := upgradeCall(c.params)
		var r map[string]any
		reply, _, _ := strings.Cut(out, "\x00")
		if err := json.Unmarshal([]byte(reply), &r); err != nil || (errorOf(r) != c.want && r["error"] != c.want) {
			t.Errorf("%v: %q", c.params, out)
		}
	}
	if r := f.call(1000, "CaptureNetwork", map[string]any{"namespace": "lab-a", "network": "seg"}); r["error"] != "org.varlink.service.InvalidParameter" {
		t.Errorf("without upgrade: %v", r)
	}

	// A network that is not up.
	f.env.systemd.(*fakeState).stopped = map[string]bool{resource.UnitName("lb0", resource.KindNetwork, "seg"): true}
	if out, _ := upgradeCall(map[string]any{"namespace": "lab-a", "network": "seg"}); !strings.Contains(out, "InvalidSpec") || !strings.Contains(out, "not up") {
		t.Errorf("down: %q", out)
	}
	f.env.systemd.(*fakeState).stopped = nil

	// A bridge of the same name that is another network's, or nobody's.
	for _, owner = range []string{resource.BridgeOwner("lb9", "other"), ""} {
		if out, _ := upgradeCall(map[string]any{"namespace": "lab-a", "network": "seg", "max_bytes": 100}); !strings.Contains(out, "HostError") || strings.Contains(out, "lb9") || !src.closed.Load() {
			t.Errorf("bridge labelled %q: %q, closed %v", owner, out, src.closed.Load())
		}
	}
	// Its own when the capture was asked for, another's by when it opened.
	owner, replaced = resource.BridgeOwner("lb0", "seg"), true
	if out, _ := upgradeCall(map[string]any{"namespace": "lab-a", "network": "seg", "max_bytes": 100}); !strings.Contains(out, "HostError") || !src.closed.Load() {
		t.Errorf("bridge replaced: %q", out)
	}
	owner, replaced = resource.BridgeOwner("lb0", "seg"), false

	// One capture at a time, by default: a second waits for none.
	release, err := (&apiServer{e: f.env, pol: &iapi.Policy{Name: "lab"}}).captureSlot(1)
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := upgradeCall(map[string]any{"namespace": "lab-a", "network": "seg"}); !strings.Contains(out, "CeilingExceeded") || !strings.Contains(out, `"captures"`) {
		t.Errorf("second capture: %q", out)
	}
	release()
	if out, _ := upgradeCall(map[string]any{"namespace": "lab-a", "network": "seg", "max_bytes": 24}); strings.Contains(out, `"error"`) {
		t.Errorf("after the first ended: %q", out)
	}

	// A policy without [capture] allows none.
	if err := os.WriteFile(filepath.Join(f.env.policyDir, "lab.toml"), []byte(strings.Split(testPolicy, "[capture]")[0]), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, _ := upgradeCall(map[string]any{"namespace": "lab-a", "network": "seg"}); !strings.Contains(out, "PolicyDenied") {
		t.Errorf("no [capture]: %q", out)
	}
}

// A client's captures count against its own slots and the host's.
func TestAPICaptureSlots(t *testing.T) {
	e := apiFixture(t).env
	e.lockDir = filepath.Join(t.TempDir(), "locks")
	client := func(name string) *apiServer { return &apiServer{e: e, pol: &iapi.Policy{Name: name}} }
	take := func(name string, slots int) func() {
		t.Helper()
		release, err := client(name).captureSlot(slots)
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	refused := func(name string, slots int) {
		t.Helper()
		var ve *varlink.Error
		if _, err := client(name).captureSlot(slots); !errors.As(err, &ve) || !strings.HasSuffix(ve.Name, ".CeilingExceeded") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	first := take("a", 2)
	second := take("a", 2)
	refused("a", 2)
	b := take("b", 1) // another client's are its own
	first()
	first = take("a", 2)
	first()
	second()
	b()

	var all []func()
	for i := range hostCaptures {
		all = append(all, take(fmt.Sprintf("c%d", i), 1))
	}
	refused("one-more", 1)
	// It gave back the client's slot it had taken.
	all[0]()
	take("one-more", 1)()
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
