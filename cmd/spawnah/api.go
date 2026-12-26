// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math"
	"math/bits"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/api"
	iapi "github.com/defrostediceman/spawnah/internal/api"
	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/varlink"
)

const (
	apiInterface = "io.spawnah.Project"
	apiVersion   = 2
	apiSocket    = "/run/spawnah/" + apiInterface
	apiUnit      = "spawnah-api"
	// apiRecordFile, beside a project's data, says which client's namespace
	// the project is, and holds the spec last applied to it and the spec each
	// resource was last made from.
	apiRecordFile = "api.json"
)

// apiRunDir holds the socket. What spawnah keeps in it is 0700 itself, so it
// is opened for callers that are not root.
var apiRunDir = filepath.Dir(apiSocket)

// apiCapabilities are what this build serves of the interface.
var apiCapabilities = []string{"switch", "cards", "disk_import", "ephemeral", "console"}

type apiRecord struct {
	Client    string          `json:"client"`
	Namespace string          `json:"namespace"`
	Spec      json.RawMessage `json:"spec"`
	// Made is the spec each resource was last made from, by id: Spec is
	// written before an Apply runs, and kept if it fails.
	Made map[string]json.RawMessage `json:"made"`
}

// madeFrom is the spec each resource was last made from, by id. A record
// written before that was kept has only the spec last applied.
func (r *apiRecord) madeFrom() map[string]json.RawMessage {
	if r == nil {
		return map[string]json.RawMessage{}
	}
	if r.Made != nil {
		return maps.Clone(r.Made)
	}
	return specByID(r.Spec)
}

// specByID is a spec's resources, by id.
func specByID(raw json.RawMessage) map[string]json.RawMessage {
	var spec map[string]map[string]json.RawMessage
	_ = json.Unmarshal(raw, &spec)
	out := map[string]json.RawMessage{}
	for kind, named := range spec {
		for name, own := range named {
			out[kind+"."+name] = own
		}
	}
	return out
}

type apiAction struct {
	ID        string   `json:"id"`
	Kind      string   `json:"kind"`
	Name      string   `json:"name"`
	Op        string   `json:"op"`
	Changes   []string `json:"changes"`
	LosesData bool     `json:"loses_data"`
}

// apiResource is inspect's output less host paths and the project.
type apiResource struct {
	ID           string          `json:"id"`
	Kind         string          `json:"kind"`
	Name         string          `json:"name"`
	Unit         string          `json:"unit"`
	Machine      string          `json:"machine"`
	State        string          `json:"state"`
	Restarts     *int            `json:"restarts"`
	Address      string          `json:"address"`
	MAC          string          `json:"mac"`
	Subnet       string          `json:"subnet"`
	Bridge       string          `json:"bridge"`
	Notes        []string        `json:"notes"`
	StartsAtBoot bool            `json:"starts_at_boot"`
	Edited       bool            `json:"edited"`
	ImageDigest  string          `json:"image_digest"`
	Cards        []inspectCard   `json:"cards"`
	Spec         json.RawMessage `json:"spec"`
}

func apiError(name string, params any) *varlink.Error {
	return &varlink.Error{Name: apiInterface + "." + name, Parameters: params}
}

func policyDenied(reason string) *varlink.Error {
	return apiError("PolicyDenied", map[string]string{"reason": reason})
}

func invalidSpec(id, message, hintText string) *varlink.Error {
	p := map[string]any{"message": message, "hint": hintText}
	if id != "" {
		p["id"] = id
	}
	return apiError("InvalidSpec", p)
}

var specIDRe = regexp.MustCompile(`^(vm|network|container)\.[a-z][a-z0-9-]*`)

func specInvalid(err error) *varlink.Error {
	var se *iapi.SpecError
	if errors.As(err, &se) {
		return invalidSpec(se.ID, se.Message, se.Hint)
	}
	msg := err.Error()
	return invalidSpec(specIDRe.FindString(msg), msg, hint.Of(err))
}

// apiServer answers one caller.
type apiServer struct {
	e   env
	pol *iapi.Policy
	// uid, gid and groups are the caller's.
	uid, gid uint32
	groups   []int
	// console is the VM's console that AttachConsole connected to.
	console  net.Conn
	readOnly bool
	// denied says why a caller with no policy is refused.
	denied string
}

// apiIdle is how long a connection may wait between calls; apiIdleDenied,
// one with no policy.
const (
	apiIdle       = 5 * time.Minute
	apiIdleDenied = 10 * time.Second
)

func (e env) apiService(s *apiServer) *varlink.Service {
	m := func(f func(context.Context, *varlink.Call) (any, error)) varlink.Method {
		return func(ctx context.Context, c *varlink.Call) (any, error) {
			if s.pol == nil {
				err := policyDenied(s.denied)
				err.Final = true
				return nil, err
			}
			out, err := f(ctx, c)
			var verr *varlink.Error
			if err != nil && !errors.As(err, &verr) && !errors.Is(err, varlink.ErrHangUp) {
				// What went wrong on the host is the host's to read.
				fmt.Fprintf(e.stderr, "api: %s: %v\n", c.Method, err)
				return nil, apiError("HostError", map[string]string{})
			}
			return out, err
		}
	}
	methods := map[string]varlink.Method{
		"GetInfo": func(context.Context, *varlink.Call) (any, error) {
			return map[string]any{"api_version": apiVersion, "capabilities": apiCapabilities}, nil
		},
		"Plan":          m(s.plan),
		"List":          m(s.list),
		"Get":           m(s.get),
		"Apply":         m(s.apply),
		"Start":         m(s.startStop("start")),
		"Stop":          m(s.startStop("stop")),
		"Restart":       m(s.startStop("restart")),
		"Reset":         m(s.reset),
		"Destroy":       m(s.destroy),
		"ImportDisk":    m(s.importDisk),
		"Watch":         m(s.watch),
		"AttachConsole": m(s.attachConsole),
	}
	svc := &varlink.Service{
		Vendor: "spawnah", Product: "spawnah", Version: version, URL: "https://github.com/defrostediceman/spawnah",
		Interface: apiInterface, Description: api.IDL, Methods: methods, Idle: apiIdle,
		After: map[string]func(context.Context, *varlink.Call) error{apiInterface + ".AttachConsole": s.afterAttach},
	}
	if s.pol == nil {
		svc.Idle, svc.Lifetime = apiIdleDenied, apiIdleDenied
	}
	return svc
}

// internalAPI serves the caller on standard input: the socket's unit starts
// one for each connection.
func internalAPI(e env, fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	conn, err := net.FileConn(os.Stdin)
	if err != nil {
		return err
	}
	defer conn.Close()
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("standard input is not a unix socket")
	}
	uid, gid, groups, err := peer(uc)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	s := e.apiServerFor(uid)
	s.gid, s.groups = gid, groups
	return e.apiService(s).Serve(ctx, uc)
}

func peer(c *net.UnixConn) (uid, gid uint32, groups []int, err error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, 0, nil, err
	}
	var cred *unix.Ucred
	var cerr, gerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) //nolint:gosec // a descriptor fits an int
		groups, gerr = peerGroups(fd)
	}); err != nil {
		return 0, 0, nil, err
	}
	if err := errors.Join(cerr, gerr); err != nil {
		return 0, 0, nil, err
	}
	return cred.Uid, cred.Gid, groups, nil
}

func (e env) apiServerFor(uid uint32) *apiServer {
	s := &apiServer{e: e, uid: uid, gid: uid}
	policies, err := iapi.LoadPolicies(e.policyDir, e.policyOwner)
	if err != nil {
		fmt.Fprintf(e.stderr, "api: %v\n", err)
		s.denied = "the host's API policies could not be read"
		return s
	}
	p, ok := iapi.ForUID(policies, uid)
	if !ok {
		s.denied = fmt.Sprintf("uid %d has no policy", uid)
		return s
	}
	s.pol = &p
	return s
}

// apiProjects are the client's projects, by namespace.
func (s *apiServer) apiProjects() (map[string]string, map[string]apiRecord, error) {
	dir := filepath.Join(s.e.dataRoot, resource.DataDir)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	byNS, records := map[string]string{}, map[string]apiRecord{}
	for _, d := range entries {
		if !d.IsDir() || !strings.HasPrefix(d.Name(), s.pol.ProjectPrefix) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, d.Name(), apiRecordFile)) //nolint:gosec // beneath spawnah's own directory
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		var r apiRecord
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", d.Name(), err)
		}
		if r.Client == s.pol.Name {
			byNS[r.Namespace] = d.Name()
			records[d.Name()] = r
		}
	}
	return byNS, records, nil
}

// project is the namespace's project, or the name it would be given, and
// its record if it has one.
func (s *apiServer) project(ns string) (string, *apiRecord, error) {
	if err := s.pol.CheckNamespace(ns); err != nil {
		return "", nil, policyDenied(err.Error())
	}
	byNS, records, err := s.apiProjects()
	if err != nil {
		return "", nil, err
	}
	if p, ok := byNS[ns]; ok {
		r := records[p]
		return p, &r, nil
	}
	for n := int64(0); ; n++ {
		p := s.pol.ProjectPrefix + strconv.FormatInt(n, 36)
		_, err := os.Stat(filepath.Join(s.e.dataRoot, resource.ProjectDir(p)))
		if err == nil {
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", nil, fmt.Errorf("check project %s: %w", p, err)
		}
		if units, _ := filepath.Glob(filepath.Join(s.e.unitDir, fmt.Sprintf("spawnah-%s-*.service", p))); len(units) > 0 {
			continue
		}
		return p, nil, nil
	}
}

// apiRevision describes what is on the host: "" for nothing.
func apiRevision(existing []host.Existing) string {
	if len(existing) == 0 {
		return ""
	}
	lines := make([]string, 0, len(existing))
	for _, x := range existing {
		lines = append(lines, strings.Join([]string{x.ID(), x.Hash, x.DiskHash, x.ImageDigest}, "\x00"))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:16])
}

// config is the spec as the project's, once vetted and held to the policy.
func (s *apiServer) config(raw json.RawMessage, project string) (*config.Config, map[string]any, error) {
	cfg, spec, err := parseSpec(raw, project)
	if err != nil {
		return nil, nil, err
	}
	for _, name := range vmNames(cfg) {
		if err := s.allowed(cfg, name); err != nil {
			return nil, nil, err
		}
	}
	return cfg, spec, nil
}

// recorded is the spec a namespace was last applied with, as the project's.
// It is not held to the policy again, so what was made under a policy root
// has since narrowed can still be read, started and stopped.
func recorded(rec *apiRecord, project string) *config.Config {
	cfg, _, err := parseSpec(rec.Spec, project)
	if err != nil {
		return &config.Config{Project: project}
	}
	return cfg
}

// allowed says whether the policy lets the VM be made as the spec says.
func (s *apiServer) allowed(cfg *config.Config, name string) error {
	v := cfg.VMs[name]
	if v.Image != "" && !s.pol.AllowsImage(v.Image) {
		return invalidSpec("vm."+name, fmt.Sprintf("vm.%s.image: %s is not among the images this client may use", name, v.Image),
			"the host's policy for this client allows images from: "+strings.Join(s.pol.Images, ", "))
	}
	if v.DiskImport != "" {
		return s.checkImport(name, v.DiskImport)
	}
	return nil
}

// parseSpec is the spec as the project's, once vetted.
func parseSpec(raw json.RawMessage, project string) (*config.Config, map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var spec map[string]any
	if err := dec.Decode(&spec); err != nil || spec == nil {
		return nil, nil, invalidSpec("", "spec: not a JSON object", "")
	}
	if err := iapi.Vet(spec); err != nil {
		return nil, nil, specInvalid(err)
	}
	data, err := iapi.TOML(spec, project)
	if err != nil {
		return nil, nil, invalidSpec("", err.Error(), "")
	}
	// No base directory: nothing the API allows names a file.
	cfg, err := config.Parse(data, "/nonexistent")
	if err != nil {
		return nil, nil, specInvalid(err)
	}
	return cfg, spec, nil
}

type specParams struct {
	Namespace        string          `json:"namespace"`
	Spec             json.RawMessage `json:"spec"`
	ExpectedRevision *string         `json:"expected_revision"`
}

// planned is the plan for a namespace's spec, checked against the policy and
// the expected revision.
func (s *apiServer) planned(ctx context.Context, p specParams) (project string, cfg *config.Config, actions []plan.Action, revision string, unchecked int, err error) {
	project, _, err = s.project(p.Namespace)
	if err != nil {
		return
	}
	cfg, _, err = s.config(p.Spec, project)
	if err != nil {
		return
	}
	existing, err := discover(ctx, s.e, project)
	if err != nil {
		return
	}
	revision = apiRevision(existing)
	if p.ExpectedRevision != nil && *p.ExpectedRevision != revision {
		err = apiError("RevisionConflict", map[string]string{"current": revision})
		return
	}
	var desired []resource.Resource
	desired, unchecked = s.e.resolved(ctx, cfg, existing, resource.KindVM)
	actions = plan.DiffReplacing(desired, existing, nil)
	// A disk made afresh is as large as the spec says, whatever it was.
	afresh := map[string]bool{}
	for _, a := range actions {
		afresh[a.ID()] = a.Op == plan.Create || a.Op == plan.Replace
	}
	if err = s.ceilings(ctx, project, desired, existing, afresh); err != nil {
		return
	}
	if check := s.e.vmspawnCheck(ctx, actions); check != nil {
		for _, a := range actions {
			if a.Desired != nil && a.Desired.VM != nil {
				if cerr := check(a.Desired.VM); cerr != nil {
					err = invalidSpec(a.ID(), cerr.Error(), hint.Of(cerr))
					return
				}
			}
		}
	}
	return
}

const (
	useVMs = iota
	useCPUs
	useMemory
	useDisk
	useNetworks
	useData // counted with useDisk, but a replace that fails leaves it grown
)

// apiUsage is what a client's VMs and networks take of each.
type apiUsage [useData + 1]uint64

// plus stops at the largest number rather than wrap, so no spec can come out
// under a ceiling.
func plus(a, b uint64) uint64 {
	if sum, carry := bits.Add64(a, b, 0); carry == 0 {
		return sum
	}
	return math.MaxUint64
}

func usageOf(r resource.Resource) (u apiUsage) {
	switch {
	case r.Kind == resource.KindNetwork:
		u[useNetworks] = 1
	case r.Kind == resource.KindVM && r.VM != nil:
		u = apiUsage{useVMs: 1, useCPUs: uint64(max(r.VM.CPUs, 0)), useMemory: r.VM.Memory, useDisk: r.VM.Disk, useData: r.VM.Data}
	}
	return u
}

func ceilingExceeded(name string, limit, requested uint64, hintText string) *varlink.Error {
	// Varlink's int is 64 bits, signed.
	return apiError("CeilingExceeded", map[string]any{"resource": name,
		"limit": min(limit, math.MaxInt64), "requested": min(requested, math.MaxInt64), "hint": hintText})
}

// ceilings refuses a spec that, with the client's other namespaces as they
// are, would take more than the policy allows. existing is the project as it
// is, and afresh are the IDs of the VMs that are given a new disk.
//
// A VM whose replace or update fails is put back as it was, and the rest are
// still made: while something takes more of a resource, a VM that exists counts
// as the larger of what it has of it and what is asked.
func (s *apiServer) ceilings(ctx context.Context, project string, desired []resource.Resource, existing []host.Existing, afresh map[string]bool) error {
	// A VM's disk is as large as its import, if that is larger, or as its file:
	// an Apply that failed may have grown it for a unit that was taken back.
	var serr error
	atLeast := func(size *uint64, path string) {
		info, err := os.Stat(filepath.Join(s.e.dataRoot, path))
		if err == nil {
			*size = max(*size, uint64(info.Size())) //nolint:gosec // a size is never negative
		} else if !errors.Is(err, os.ErrNotExist) {
			serr = errors.Join(serr, err)
		}
	}
	counted := func(project string, r resource.Resource, afresh bool) resource.Resource {
		if r.VM == nil {
			return r
		}
		v := *r.VM
		if v.DiskImport != "" {
			n, err := s.importSize(ctx, v.DiskImport)
			serr = errors.Join(serr, err)
			v.Disk = max(v.Disk, n)
		}
		if !afresh {
			atLeast(&v.Disk, filepath.Join(resource.VMDir(project, r.Name), "disk.raw"))
		}
		// Kept whatever becomes of the disk, and by a spec that dropped it.
		atLeast(&v.Data, resource.DataPath(project, r.Name))
		r.VM = &v
		return r
	}
	has := map[string]apiUsage{}
	for _, x := range existing {
		has[x.ID()] = usageOf(counted(project, asMade(x), false))
	}
	// If every change is done, and if those that give room up fail.
	var asked, putBack apiUsage
	var grows [useData + 1]bool
	for _, r := range desired {
		had := has[r.ID()]
		for i, n := range usageOf(counted(project, r, afresh[r.ID()])) {
			asked[i] = plus(asked[i], n)
			grows[i] = grows[i] || n > had[i]
			putBack[i] = plus(putBack[i], max(n, had[i]))
		}
	}
	_, records, err := s.apiProjects()
	if err != nil {
		return err
	}
	for other := range records {
		if other == project {
			continue
		}
		existing, err := discover(ctx, s.e, other)
		if err != nil {
			return err
		}
		for _, x := range existing {
			for i, n := range usageOf(counted(other, asMade(x), false)) {
				asked[i], putBack[i] = plus(asked[i], n), plus(putBack[i], n)
			}
		}
	}
	if serr != nil {
		return serr
	}
	asked[useDisk], putBack[useDisk] = plus(asked[useDisk], asked[useData]), plus(putBack[useDisk], putBack[useData])
	grows[useDisk] = grows[useDisk] || grows[useData]
	c := s.pol.Ceilings
	for i, check := range []struct {
		name  string
		limit uint64
	}{
		useVMs:      {"vms", uint64(max(c.VMs, 0))},
		useCPUs:     {"cpus", uint64(max(c.CPUs, 0))},
		useMemory:   {"memory", uint64(c.Memory)},
		useDisk:     {"disk", uint64(c.Disk)},
		useNetworks: {"networks", uint64(max(c.Networks, 0))},
	} {
		if asked[i] > check.limit {
			return ceilingExceeded(check.name, check.limit, asked[i], "")
		}
		if grows[i] && putBack[i] > check.limit {
			return ceilingExceeded(check.name, check.limit, putBack[i],
				"a VM being changed counts as what it has now, which it gets back if the change fails: apply that change first, and what takes its room in a second Apply")
		}
	}
	return nil
}

// asMade is what an existing resource takes, as its unit was made.
func asMade(x host.Existing) resource.Resource {
	r := resource.Resource{Kind: x.Kind, Name: x.Name}
	if x.Kind == resource.KindVM {
		r.VM = &resource.VM{}
		_ = json.Unmarshal([]byte(x.Spec), r.VM)
	}
	return r
}

func toAPIActions(actions []plan.Action) []apiAction {
	out := []apiAction{}
	for _, a := range actions {
		name := ""
		if a.Desired != nil {
			name = a.Desired.Name
		} else if a.Existing != nil {
			name = a.Existing.Name
		}
		changes := a.Changes
		if changes == nil {
			changes = []string{}
		}
		out = append(out, apiAction{a.ID(), kindWord(a.ID()), name, a.Op.String(), changes, a.Destructive()})
	}
	return out
}

func (s *apiServer) plan(ctx context.Context, c *varlink.Call) (any, error) {
	var p specParams
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	_, _, actions, revision, unchecked, err := s.planned(ctx, p)
	if err != nil {
		return nil, err
	}
	return map[string]any{"actions": toAPIActions(actions), "revision": revision, "unchecked_images": unchecked}, nil
}

// resources is the namespace's project as it is on the host.
func (s *apiServer) resources(ctx context.Context, ns string) (out []apiResource, revision string, complete bool, err error) {
	project, rec, err := s.project(ns)
	if err != nil || rec == nil {
		return []apiResource{}, "", true, err
	}
	existing, err := discover(ctx, s.e, project)
	if err != nil {
		return nil, "", false, err
	}
	made := rec.madeFrom()
	cfg := recorded(rec, project)
	// A unit an older spawnah wrote is still of the spec last applied.
	complete = !slices.ContainsFunc(plan.DiffReplacing(resource.FromConfig(cfg), existing, nil), func(a plan.Action) bool { return !a.UnitOnly })
	rows := s.e.statusRows(ctx, cfg)
	out = []apiResource{}
	for _, x := range existing {
		info := s.e.inspectOne(cfg, x, rows)
		r := apiResource{
			ID: info.ID, Kind: kindWord(info.ID), Name: info.Name, Unit: info.Unit, Machine: info.Machine,
			State: info.State, Restarts: info.Restarts, Address: info.Address, MAC: info.MAC,
			Subnet: info.Subnet, Bridge: info.Bridge, Notes: info.Notes, StartsAtBoot: info.StartsAtBoot,
			Edited: info.Edited, ImageDigest: info.ImageDigest, Cards: info.Cards, Spec: json.RawMessage("{}"),
		}
		if r.Cards == nil {
			r.Cards = []inspectCard{}
		}
		if own, ok := made[r.ID]; ok {
			r.Spec = own
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b apiResource) int { return strings.Compare(a.ID, b.ID) })
	return out, apiRevision(existing), complete, nil
}

func (s *apiServer) list(ctx context.Context, c *varlink.Call) (any, error) {
	var p struct {
		Namespace string `json:"namespace"`
	}
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	out, revision, complete, err := s.resources(ctx, p.Namespace)
	if err != nil {
		return nil, err
	}
	return map[string]any{"resources": out, "revision": revision, "complete": complete}, nil
}

func (s *apiServer) get(ctx context.Context, c *varlink.Call) (any, error) {
	var p struct {
		Namespace string `json:"namespace"`
		ID        string `json:"id"`
	}
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	out, _, _, err := s.resources(ctx, p.Namespace)
	if err != nil {
		return nil, err
	}
	for _, r := range out {
		if r.ID == p.ID {
			return map[string]any{"resource": r}, nil
		}
	}
	return nil, apiError("NotFound", map[string]string{"id": p.ID})
}

const apiSocketUnit = `[Unit]
Description=Local project API

[Socket]
ListenStream=` + apiSocket + `
DirectoryMode=0755
SocketMode=0666
RemoveOnStop=yes
Accept=yes
MaxConnections=64
MaxConnectionsPerSource=8

[Install]
WantedBy=sockets.target
`

const apiServiceUnit = `[Unit]
Description=Local project API, for one caller

[Service]
ExecStart=%s internal api
StandardInput=socket
StandardOutput=journal
StandardError=journal
`

// cmdAPI turns the local API on or off.
func cmdAPI(e env, args []string) int {
	apiUsageText := "usage: spawnah api enable|disable"
	if len(args) != 1 || (args[0] != "enable" && args[0] != "disable") {
		return e.fail(hint.New("api takes enable or disable", "%s", apiUsageText))
	}
	if !e.root {
		return e.fail(hint.New("api must be run as root", "run it with sudo"))
	}
	ctx := context.Background()
	socket := filepath.Join(e.unitDir, apiUnit+".socket")
	service := filepath.Join(e.unitDir, apiUnit+"@.service")
	if args[0] == "disable" {
		// Stop fails when the unit is gone already; what matters is that
		// nothing listens after it.
		_ = e.systemd.Stop(ctx, apiUnit+".socket")
		if st := e.systemd.State(ctx, apiUnit+".socket"); st == "active" || st == "activating" || st == "deactivating" {
			return e.fail(hint.New(fmt.Sprintf("%s.socket did not stop (it is %s); nothing was changed", apiUnit, st),
				"see why with: journalctl -e -u %s.socket, then run spawnah api disable again", apiUnit))
		}
		_ = e.systemd.Disable(ctx, apiUnit+".socket")
		for _, f := range []string{socket, service} {
			if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				return e.fail(err)
			}
		}
		if err := e.systemd.DaemonReload(ctx); err != nil {
			return e.fail(err)
		}
		// One an older unit left behind, without RemoveOnStop: a client
		// would be refused at it, and take the API for on but broken.
		listen := filepath.Join(apiRunDir, apiInterface)
		if st, err := os.Lstat(listen); err == nil && st.Mode()&os.ModeSocket != 0 {
			if err := os.Remove(listen); err != nil {
				return e.fail(err)
			}
		}
		fmt.Fprintln(e.stdout, "The API is off.")
		return exitOK
	}
	if e.checkBin != nil {
		if err := e.checkBin(e.bin); err != nil {
			return e.fail(err)
		}
	}
	if err := os.MkdirAll(apiRunDir, 0o755); err != nil { //nolint:gosec // callers reach the socket through it
		return e.fail(err)
	}
	if err := os.Chmod(apiRunDir, 0o755); err != nil { //nolint:gosec // callers reach the socket through it
		return e.fail(err)
	}
	for path, content := range map[string]string{socket: apiSocketUnit, service: fmt.Sprintf(apiServiceUnit, e.bin)} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil { //nolint:gosec // a unit file, read by systemd
			return e.fail(err)
		}
	}
	if err := e.systemd.DaemonReload(ctx); err != nil {
		return e.fail(err)
	}
	if err := e.systemd.Enable(ctx, apiUnit+".socket"); err != nil {
		return e.fail(err)
	}
	// Restart, not start: a socket already listening is bound again, with
	// the unit as now written, and its path is made again if it was lost.
	if err := e.systemd.Restart(ctx, apiUnit+".socket"); err != nil {
		return e.fail(err)
	}
	fmt.Fprintf(e.stdout, "The API listens on %s. Each client needs a policy in %s.\n", apiSocket, iapi.PolicyDir)
	return exitOK
}
