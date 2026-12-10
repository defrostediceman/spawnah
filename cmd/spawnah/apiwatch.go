// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/varlink"
)

// apiWatchEvery is how often Watch looks at the host.
var apiWatchEvery = 2 * time.Second

type apiEvent struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	State    string `json:"state"`
	Revision string `json:"revision"`
	Time     string `json:"time"`
}

// states is each of the namespace's resources' state now, and the revision.
// A resource's state is told again when its unit changes too.
func (s *apiServer) states(ctx context.Context, ns string) (map[string]host.Existing, map[string]string, string, error) {
	project, rec, err := s.project(ns)
	if err != nil || rec == nil {
		return nil, nil, "", err
	}
	existing, err := host.Discover(s.e.unitDir, project)
	if err != nil {
		return nil, nil, "", err
	}
	byID, states := map[string]host.Existing{}, map[string]string{}
	for _, x := range existing {
		byID[x.ID()] = x
		states[x.ID()] = s.e.systemd.State(ctx, x.UnitName()) + "\x00" + x.Hash + x.DiskHash + x.ImageDigest
	}
	return byID, states, apiRevision(existing), nil
}

func (s *apiServer) watch(ctx context.Context, c *varlink.Call) (any, error) {
	var p struct {
		Namespace string `json:"namespace"`
	}
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	if !c.More {
		return nil, &varlink.Error{Name: "org.varlink.service.ExpectedMore", Parameters: map[string]string{}}
	}
	if err := s.pol.CheckNamespace(p.Namespace); err != nil {
		return nil, policyDenied(err.Error())
	}
	gone := c.HangUp()
	tick := time.NewTicker(apiWatchEvery)
	defer tick.Stop()
	var was map[string]string
	var known map[string]host.Existing
	for {
		byID, now, revision, err := s.states(ctx, p.Namespace)
		if err != nil {
			// A unit removed as it was read, most likely: tried again next
			// time, as the connection is the caller's to end now.
			fmt.Fprintf(s.e.stderr, "api: watch: %v\n", err)
			now, byID = was, known
		}
		stamp := time.Now().UTC().Format(time.RFC3339)
		ids := make([]string, 0, len(now))
		for id := range now {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if st, ok := was[id]; was != nil && ok && st == now[id] {
				continue
			}
			x := byID[id]
			state, _, _ := strings.Cut(now[id], "\x00")
			if err := c.Send(map[string]any{"event": apiEvent{id, kindWord(id), x.Name, state, revision, stamp}}); err != nil {
				return nil, varlink.ErrHangUp
			}
		}
		for id, x := range known {
			if _, ok := now[id]; !ok {
				if err := c.Send(map[string]any{"event": apiEvent{id, kindWord(id), x.Name, "removed", revision, stamp}}); err != nil {
					return nil, varlink.ErrHangUp
				}
			}
		}
		if now == nil {
			now = map[string]string{}
		}
		was, known = now, byID
		select {
		case <-gone:
			return nil, varlink.ErrHangUp
		case <-ctx.Done():
			return nil, varlink.ErrHangUp
		case <-tick.C:
		}
	}
}

func (s *apiServer) attachConsole(ctx context.Context, c *varlink.Call) (any, error) {
	var p struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		ReadOnly  bool   `json:"read_only"`
	}
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	if !c.Upgrade {
		return nil, varlink.InvalidParameter("upgrade")
	}
	project, rec, err := s.project(p.Namespace)
	if err != nil {
		return nil, err
	}
	id := "vm." + p.Name
	if rec == nil {
		return nil, notFound(id)
	}
	existing, err := host.Discover(s.e.unitDir, project)
	if err != nil {
		return nil, err
	}
	found := false
	for _, x := range existing {
		found = found || x.ID() == id
	}
	if !found {
		return nil, notFound(id)
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", s.e.consoleSocket(resource.MachineName(project, p.Name)))
	if err != nil {
		return nil, invalidSpec(id, id+" is not running", "start it with Start")
	}
	s.console, s.readOnly = conn, p.ReadOnly
	return map[string]any{}, nil
}

// afterAttach carries the console, or the agent channel, both ways once the
// caller has its reply, until either end closes.
func (s *apiServer) afterAttach(_ context.Context, c *varlink.Call) error {
	conn := s.console
	defer conn.Close()
	if s.release != nil {
		defer s.release()
	}
	caller := c.Upgraded()
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(caller, conn)
		done <- struct{}{}
	}()
	go func() {
		to := io.Writer(conn)
		if s.readOnly {
			to = io.Discard
		}
		_, _ = io.Copy(to, caller)
		done <- struct{}{}
	}()
	// Either end closing ends both: a caller that hangs up cannot be told
	// from one that only stops sending.
	<-done
	return nil
}

// consoleSocket is where a VM's console is served.
func (e env) consoleSocket(machine string) string {
	if e.consoleDir != "" {
		return e.consoleDir + "/" + machine
	}
	return console.SocketPath(machine)
}
