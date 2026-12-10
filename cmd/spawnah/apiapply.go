// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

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

func toResourceErrors(failed []failure) []resourceError {
	out := []resourceError{}
	for _, f := range failed {
		out = append(out, resourceError{f.id, f.err.Error(), hint.Of(f.err)})
	}
	return out
}

// locked holds the client's lock, so that its namespaces are changed one at
// a time and checked against its ceilings as they are, and the project's,
// against spawnah's own commands.
func (s *apiServer) locked(project string, f func() (any, error)) (any, error) {
	if s.e.lockDir == "" {
		return f()
	}
	if err := os.MkdirAll(s.e.lockDir, 0o700); err != nil {
		return nil, err
	}
	for _, name := range []string{"api-" + s.pol.Name, project} {
		// Waits its turn, as a caller cannot tell busy from failed.
		l, err := os.OpenFile(filepath.Join(s.e.lockDir, ".lock-"+name), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a validated name
		if err != nil {
			return nil, err
		}
		defer l.Close()
		if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // a descriptor fits an int
			return nil, err
		}
	}
	return f()
}

// writeRecord notes the namespace's project and the spec applied to it.
func (s *apiServer) writeRecord(project, ns string, spec json.RawMessage) error {
	dir := filepath.Join(s.e.dataRoot, resource.ProjectDir(project))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(apiRecord{Client: s.pol.Name, Namespace: ns, Spec: spec})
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
// anything was done is one failure.
func (s *apiServer) run(ctx context.Context, cfg *config.Config, actions []plan.Action) []failure {
	var failed []failure
	e := s.e
	e.failed = func(id string, err error) { failed = append(failed, failure{id, err}) }
	if err := e.applyLocked(ctx, cfg, actions, e.vmspawnCheck(ctx, actions)); err != nil && len(failed) == 0 {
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
	project, _, err := s.project(p.Namespace)
	if err != nil {
		return nil, err
	}
	return s.locked(project, func() (any, error) {
		project, cfg, actions, revision, _, err := s.planned(ctx, p.specParams)
		if err != nil {
			return nil, err
		}
		existing, err := discover(ctx, s.e, project)
		if err != nil {
			return nil, err
		}
		if len(cfg.VMs)+len(cfg.Networks) == 0 && len(existing) > 0 {
			return nil, invalidSpec("", fmt.Sprintf("the spec has nothing in it, but the namespace has %d resources; nothing was changed", len(existing)),
				"Destroy removes them")
		}
		var losing []string
		for _, a := range actions {
			if a.Destructive() {
				losing = append(losing, a.ID())
			}
		}
		if len(losing) > 0 && !p.AllowDataLoss {
			return nil, apiError("DataLossRefused", map[string]any{"ids": losing})
		}
		if len(actions) > 0 && s.e.checkBin != nil {
			if err := s.e.checkBin(s.e.bin); err != nil {
				return nil, err
			}
		}
		if err := s.writeRecord(project, p.Namespace, p.Spec); err != nil {
			return nil, err
		}
		failed := s.run(ctx, cfg, actions)
		after, err := discover(ctx, s.e, project)
		if err != nil {
			return nil, err
		}
		if len(actions) > 0 {
			revision = apiRevision(after)
		}
		return map[string]any{
			"actions": toAPIActions(actions), "errors": toResourceErrors(failed),
			"revision": revision, "complete": len(failed) == 0,
		}, nil
	})
}

// made is the namespace's project, its spec and what is on the host, for a
// namespace that has been applied to.
func (s *apiServer) made(ctx context.Context, ns string) (string, *config.Config, []host.Existing, error) {
	project, rec, err := s.project(ns)
	if err != nil {
		return "", nil, nil, err
	}
	if rec == nil {
		return project, nil, nil, nil
	}
	cfg, _, err := s.config(rec.Spec, project)
	if err != nil {
		cfg = &config.Config{Project: project}
	}
	existing, err := discover(ctx, s.e, project)
	return project, cfg, existing, err
}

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
			return nil, invalidSpec("", "names: give the VMs and containers to "+verb, "")
		}
		project, cfg, existing, err := s.made(ctx, p.Namespace)
		if err != nil {
			return nil, err
		}
		if cfg == nil {
			return nil, apiError("NotFound", map[string]string{"id": "vm." + p.Names[0]})
		}
		var picked []host.Existing
		manual := map[string]bool{}
		for _, name := range p.Names {
			kind, starts, ok := specKind(cfg, name)
			i := slices.IndexFunc(existing, func(x host.Existing) bool { return x.Kind == kind && x.Name == name })
			if !ok || i < 0 {
				return nil, apiError("NotFound", map[string]string{"id": "vm." + name})
			}
			if !slices.ContainsFunc(picked, func(x host.Existing) bool { return x.ID() == existing[i].ID() }) {
				picked = append(picked, existing[i])
			}
			manual[existing[i].ID()] = !starts
		}
		return s.locked(project, func() (any, error) {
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
	project, cfg, existing, err := s.made(ctx, p.Namespace)
	if err != nil {
		return nil, err
	}
	if _, ok := cfg.VMs[p.Name]; cfg == nil || !ok || !slices.ContainsFunc(existing, func(x host.Existing) bool { return x.ID() == id }) {
		return nil, apiError("NotFound", map[string]string{"id": id})
	}
	if !p.AllowDataLoss {
		return nil, apiError("DataLossRefused", map[string]any{"ids": []string{id}})
	}
	return s.locked(project, func() (any, error) {
		desired, _ := s.e.resolved(ctx, cfg, resource.KindVM)
		var actions []plan.Action
		for _, a := range plan.DiffReplacing(desired, existing, []string{p.Name}) {
			if a.ID() == id {
				actions = append(actions, a)
			}
		}
		if failed := s.run(ctx, cfg, actions); len(failed) > 0 {
			return nil, failed[0].err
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
	project, cfg, existing, err := s.made(ctx, p.Namespace)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return map[string]any{"errors": []resourceError{}, "complete": true}, nil
	}
	actions := plan.DestroyAll(existing)
	var losing []string
	for _, a := range actions {
		if a.Destructive() {
			losing = append(losing, a.ID())
		}
	}
	if len(losing) > 0 && !p.AllowDataLoss {
		return nil, apiError("DataLossRefused", map[string]any{"ids": losing})
	}
	return s.locked(project, func() (any, error) {
		failed := s.run(ctx, cfg, actions)
		if len(failed) == 0 {
			if err := s.e.applier(cfg).CleanProject(project); err != nil {
				return nil, err
			}
		}
		return map[string]any{"errors": toResourceErrors(failed), "complete": len(failed) == 0}, nil
	})
}
