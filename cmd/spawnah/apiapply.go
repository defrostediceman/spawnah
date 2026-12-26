// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/defrostediceman/spawnah/internal/apply"
	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/varlink"
)

type resourceError struct {
	ID      string `json:"id"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

// hostPathRe is an absolute path of the host's, which a caller is told only
// the last part of.
// It starts a word, so an image's name or a URL is left whole.
var hostPathRe = regexp.MustCompile(`(^|[\s"'(=])((?:/[A-Za-z0-9._@+-]+){2,})`)

func withoutPaths(s string) string {
	return hostPathRe.ReplaceAllStringFunc(s, func(m string) string {
		at := strings.Index(m, "/")
		return m[:at] + filepath.Base(m[at:])
	})
}

func toResourceErrors(failed []failure) []resourceError {
	out := []resourceError{}
	for _, f := range failed {
		out = append(out, resourceError{f.id, withoutPaths(f.err.Error()), withoutPaths(hint.Of(f.err))})
	}
	return out
}

// locked runs f with the namespace's project, found or chosen under the
// client's lock, so that a client's namespaces change one at a time and are
// checked against its ceilings as they are, and under the project's, against
// spawnah's own commands. A caller waits its turn: it cannot tell busy from
// failed.
func (s *apiServer) locked(ctx context.Context, ns string, f func(project string, rec *apiRecord) (any, error)) (any, error) {
	if err := s.pol.CheckNamespace(ns); err != nil {
		return nil, policyDenied(err.Error())
	}
	lock := func(name string) (func(), error) {
		if s.e.lockDir == "" {
			return func() {}, nil
		}
		if err := os.MkdirAll(s.e.lockDir, 0o700); err != nil {
			return nil, err
		}
		l, err := os.OpenFile(filepath.Join(s.e.lockDir, ".lock-"+name), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a validated name
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // a descriptor fits an int
			_ = l.Close()
			return nil, err
		}
		return func() { _ = l.Close() }, nil
	}
	unlock, err := lock("api-" + s.pol.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	project, rec, err := s.project(ns)
	if err != nil {
		return nil, err
	}
	unlockProject, err := lock(project)
	if err != nil {
		return nil, err
	}
	defer unlockProject()
	defer s.e.besideNetworkd(ctx, project)
	return f(project, rec)
}

// writeRecord notes the namespace's project, the spec applied to it and the
// spec each resource was made from.
func (s *apiServer) writeRecord(project, ns string, spec json.RawMessage, made map[string]json.RawMessage) error {
	dir := filepath.Join(s.e.dataRoot, resource.ProjectDir(project))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(apiRecord{Client: s.pol.Name, Namespace: ns, Spec: spec, Made: made})
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+apiRecordFile)
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, apiRecordFile))
}

// run applies actions, and says which failed. A plan refused before
// anything was done has a failure for each thing it was refused for.
func (s *apiServer) run(ctx context.Context, cfg *config.Config, actions []plan.Action) []failure {
	var failed []failure
	e := s.e
	e.failed = func(id string, err error) { failed = append(failed, failure{id, err}) }
	err := e.applyLocked(ctx, cfg, actions, e.vmspawnCheck(ctx, actions))
	var refused *apply.Refused
	if errors.As(err, &refused) {
		for _, p := range refused.Problems {
			failed = append(failed, failure{p.ID, p.Err})
		}
	} else if err != nil && len(failed) == 0 {
		failed = append(failed, failure{specIDRe.FindString(err.Error()), err})
	}
	e.dropSuperseded(superseded(actions))
	return failed
}

func (s *apiServer) apply(ctx context.Context, c *varlink.Call) (any, error) {
	var p struct {
		specParams
		AllowDataLoss bool `json:"allow_data_loss"`
	}
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	if p.ExpectedRevision == nil {
		return nil, varlink.InvalidParameter("expected_revision")
	}
	return s.locked(ctx, p.Namespace, func(project string, rec *apiRecord) (any, error) {
		_, cfg, actions, revision, _, err := s.planned(ctx, p.specParams)
		if err != nil {
			return nil, err
		}
		existing, err := discover(ctx, s.e, project)
		if err != nil {
			return nil, err
		}
		if len(cfg.VMs)+len(cfg.Networks)+len(cfg.Containers) == 0 && len(existing) > 0 {
			return nil, invalidSpec("", fmt.Sprintf("the spec has nothing in it, but the namespace has %d resources; nothing was changed", len(existing)),
				"Destroy removes them")
		}
		if losing := destructive(actions); len(losing) > 0 && !p.AllowDataLoss {
			return nil, apiError("DataLossRefused", map[string]any{"ids": losing})
		}
		if len(actions) > 0 && s.e.checkBin != nil {
			if err := s.e.checkBin(s.e.bin); err != nil {
				return nil, err
			}
		}
		// Nothing to make for a namespace not yet made: nothing to note.
		noted := rec != nil || len(actions) > 0
		made := rec.madeFrom()
		if noted {
			if err := s.writeRecord(project, p.Namespace, p.Spec, made); err != nil {
				return nil, err
			}
		}
		failed := s.run(ctx, cfg, actions)
		after := existing
		if len(actions) > 0 {
			if after, err = discover(ctx, s.e, project); err != nil {
				return nil, err
			}
			revision = apiRevision(after)
		}
		if noted {
			if err := s.noteMade(project, p.Namespace, cfg, p.Spec, made, after, failed); err != nil {
				return nil, err
			}
		}
		return map[string]any{
			"actions": toAPIActions(actions), "errors": toResourceErrors(failed),
			"revision": revision, "complete": len(failed) == 0,
		}, nil
	})
}

// noteMade notes what each resource was made from after an Apply: what is
// on the host as the spec says, and did not fail, was made from it; the rest
// from what it was before, if it is there.
func (s *apiServer) noteMade(project, ns string, cfg *config.Config, spec json.RawMessage, made map[string]json.RawMessage, after []host.Existing, failed []failure) error {
	left := map[string]bool{}
	for _, a := range plan.DiffReplacing(resource.FromConfig(cfg), after, nil) {
		left[a.ID()] = true
	}
	for _, f := range failed {
		left[f.id] = true
	}
	sent := specByID(spec)
	kept := map[string]json.RawMessage{}
	for _, x := range after {
		id := x.ID()
		if own, ok := sent[id]; ok && !left[id] {
			kept[id] = own
		} else if own, ok := made[id]; ok {
			kept[id] = own
		}
	}
	return s.writeRecord(project, ns, spec, kept)
}

// forgetGone drops from the record what a Destroy that did not finish took
// away, so a resource made again by that id is not said to be made from the
// spec of the one before it.
func (s *apiServer) forgetGone(ctx context.Context, project, ns string, rec *apiRecord) error {
	after, err := discover(ctx, s.e, project)
	if err != nil {
		return err
	}
	old := rec.madeFrom()
	kept := map[string]json.RawMessage{}
	for _, x := range after {
		if own, ok := old[x.ID()]; ok {
			kept[x.ID()] = own
		}
	}
	return s.writeRecord(project, ns, rec.Spec, kept)
}

func destructive(actions []plan.Action) []string {
	var out []string
	for _, a := range actions {
		if a.Destructive() {
			out = append(out, a.ID())
		}
	}
	return out
}

// made is the namespace's spec and what is on the host, for a namespace
// that has been applied to; cfg is nil for one that has not.
func (s *apiServer) made(ctx context.Context, project string, rec *apiRecord) (*config.Config, []host.Existing, error) {
	if rec == nil {
		return nil, nil, nil
	}
	existing, err := discover(ctx, s.e, project)
	return recorded(rec, project), existing, err
}

func notFound(id string) *varlink.Error { return apiError("NotFound", map[string]string{"id": id}) }

func (s *apiServer) startStop(verb string) varlink.Method {
	return func(ctx context.Context, c *varlink.Call) (any, error) {
		var p struct {
			Namespace string   `json:"namespace"`
			Names     []string `json:"names"`
		}
		if err := c.Decode(&p); err != nil {
			return nil, err
		}
		if len(p.Names) == 0 {
			return nil, invalidSpec("", "names: give the VMs to "+verb, "")
		}
		return s.locked(ctx, p.Namespace, func(project string, rec *apiRecord) (any, error) {
			cfg, existing, err := s.made(ctx, project, rec)
			if err != nil {
				return nil, err
			}
			var picked []host.Existing
			manual := map[string]bool{}
			for _, name := range p.Names {
				if cfg == nil {
					return nil, notFound("vm." + name)
				}
				kind, starts, ok := specKind(cfg, name)
				i := slices.IndexFunc(existing, func(x host.Existing) bool { return x.Kind == kind && x.Name == name })
				if !ok || i < 0 {
					return nil, notFound("vm." + name)
				}
				if !slices.ContainsFunc(picked, func(x host.Existing) bool { return x.ID() == existing[i].ID() }) {
					picked = append(picked, existing[i])
				}
				manual[existing[i].ID()] = !starts
			}
			return map[string]any{"errors": toResourceErrors(s.e.startStopEach(ctx, cfg, verb, picked, manual, existing))}, nil
		})
	}
}

func (s *apiServer) reset(ctx context.Context, c *varlink.Call) (any, error) {
	var p struct {
		Namespace     string `json:"namespace"`
		Name          string `json:"name"`
		AllowDataLoss bool   `json:"allow_data_loss"`
	}
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	id := "vm." + p.Name
	return s.locked(ctx, p.Namespace, func(project string, rec *apiRecord) (any, error) {
		cfg, existing, err := s.made(ctx, project, rec)
		if err != nil {
			return nil, err
		}
		if cfg == nil || !slices.ContainsFunc(existing, func(x host.Existing) bool { return x.ID() == id }) {
			return nil, notFound(id)
		}
		if _, ok := cfg.VMs[p.Name]; !ok {
			return nil, notFound(id)
		}
		if !p.AllowDataLoss {
			return nil, apiError("DataLossRefused", map[string]any{"ids": []string{id}})
		}
		// Reset makes the VM again: what it is made from is held to the
		// policy as it is now, not as it was when the VM was first made.
		if err := s.allowed(cfg, p.Name); err != nil {
			return nil, err
		}
		desired, _ := s.e.resolved(ctx, cfg, existing, resource.KindVM)
		// The VM is made as the spec says, which an Apply that failed may
		// have left asking for more than it has: it is held to the ceilings,
		// beside the rest of the namespace as it is.
		held := []resource.Resource{}
		for _, x := range existing {
			if x.ID() != id {
				held = append(held, asMade(x))
			}
		}
		for _, r := range desired {
			if r.ID() == id {
				held = append(held, r)
			}
		}
		if err := s.ceilings(ctx, project, held, existing, map[string]bool{id: true}); err != nil {
			return nil, err
		}
		var actions []plan.Action
		for _, a := range plan.DiffReplacing(desired, existing, []string{p.Name}) {
			if a.ID() == id {
				actions = append(actions, a)
			}
		}
		if failed := s.run(ctx, cfg, actions); len(failed) > 0 {
			return nil, failed[0].err
		}
		made := rec.madeFrom()
		if own, ok := specByID(rec.Spec)[id]; ok {
			made[id] = own
		}
		if err := s.writeRecord(project, p.Namespace, rec.Spec, made); err != nil {
			return nil, err
		}
		return map[string]any{}, nil
	})
}

func (s *apiServer) destroy(ctx context.Context, c *varlink.Call) (any, error) {
	var p struct {
		Namespace     string `json:"namespace"`
		AllowDataLoss bool   `json:"allow_data_loss"`
	}
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	return s.locked(ctx, p.Namespace, func(project string, rec *apiRecord) (any, error) {
		cfg, existing, err := s.made(ctx, project, rec)
		if err != nil {
			return nil, err
		}
		if cfg == nil {
			return map[string]any{"errors": []resourceError{}, "complete": true}, nil
		}
		actions := plan.DestroyAll(existing)
		a := s.e.applier(cfg)
		left, err := leftDataDisks(a, project, actions)
		if err != nil {
			return nil, err
		}
		losing := destructive(actions)
		// A data disk whose VM is gone is named as that VM.
		prefix := resource.DataVolume(project, "")
		for _, v := range left {
			losing = append(losing, "vm."+strings.TrimSuffix(strings.TrimPrefix(filepath.Base(v), prefix), ".volume"))
		}
		if len(losing) > 0 && !p.AllowDataLoss {
			return nil, apiError("DataLossRefused", map[string]any{"ids": losing})
		}
		failed := s.run(ctx, cfg, actions)
		if len(failed) == 0 {
			if err := a.CleanProject(project, left); err != nil {
				return nil, err
			}
		} else if err := s.forgetGone(ctx, project, p.Namespace, rec); err != nil {
			return nil, err
		}
		return map[string]any{"errors": toResourceErrors(failed), "complete": len(failed) == 0}, nil
	})
}
