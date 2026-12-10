// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	iapi "github.com/defrostediceman/spawnah/internal/api"
	"github.com/defrostediceman/spawnah/internal/capture"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/varlink"
)

// apiCapture is the capture CaptureNetwork set up, for afterCapture to run.
type apiCapture struct {
	id      string
	src     capture.Source
	limits  capture.Limits
	release func()
}

func ceilingExceeded(what string, limit, requested int64) *varlink.Error {
	return apiError("CeilingExceeded", map[string]any{"resource": what, "limit": limit, "requested": requested})
}

func (s *apiServer) captureNetwork(ctx context.Context, c *varlink.Call) (any, error) {
	var p struct {
		Namespace  string `json:"namespace"`
		Network    string `json:"network"`
		Snaplen    *int   `json:"snaplen"`
		MaxSeconds *int64 `json:"max_seconds"`
		MaxBytes   *int64 `json:"max_bytes"`
	}
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	if !c.Upgrade {
		return nil, varlink.InvalidParameter("upgrade")
	}
	pc := s.pol.Capture
	if !pc.Allowed() {
		return nil, policyDenied("the client's policy has no [capture] table, so it may capture nothing")
	}
	l := capture.Limits{Snaplen: capture.MaxSnaplen, Duration: time.Duration(pc.MaxSeconds) * time.Second, Bytes: int64(pc.MaxBytes)} //nolint:gosec // a policy's size
	if p.Snaplen != nil {
		if *p.Snaplen < 1 || *p.Snaplen > capture.MaxSnaplen {
			return nil, varlink.InvalidParameter("snaplen")
		}
		l.Snaplen = *p.Snaplen
	}
	if p.MaxSeconds != nil {
		switch {
		case *p.MaxSeconds < 1:
			return nil, varlink.InvalidParameter("max_seconds")
		case *p.MaxSeconds > int64(pc.MaxSeconds):
			return nil, ceilingExceeded("capture_seconds", int64(pc.MaxSeconds), *p.MaxSeconds)
		}
		l.Duration = time.Duration(*p.MaxSeconds) * time.Second
	}
	if p.MaxBytes != nil {
		switch {
		case *p.MaxBytes < iapi.MinCaptureBytes:
			return nil, varlink.InvalidParameter("max_bytes")
		case *p.MaxBytes > l.Bytes:
			return nil, ceilingExceeded("capture_bytes", l.Bytes, *p.MaxBytes)
		}
		l.Bytes = *p.MaxBytes
	}

	project, rec, err := s.project(p.Namespace)
	if err != nil {
		return nil, err
	}
	id := "network." + p.Network
	if rec == nil {
		return nil, notFound(id)
	}
	existing, err := host.Discover(s.e.unitDir, project)
	if err != nil {
		return nil, err
	}
	var nw *host.Existing
	for i := range existing {
		if existing[i].ID() == id {
			nw = &existing[i]
		}
	}
	if nw == nil {
		return nil, notFound(id)
	}
	if st := s.e.systemd.State(ctx, nw.UnitName()); st != "active" {
		return nil, invalidSpec(id, fmt.Sprintf("%s is not up (it is %s)", id, st), "Apply or Start brings it up with what is on it")
	}
	release, err := s.captureSlot(pc.Slots())
	if err != nil {
		return nil, err
	}
	src, err := s.openOwn(project, p.Network)
	if err != nil {
		release()
		return nil, err
	}
	s.capture = &apiCapture{id: id, src: src, limits: l, release: release}
	return map[string]any{}, nil
}

// openOwn opens a network's bridge, and only its own: another network's may
// have the same name, as the name is a short hash. The label is read once the
// bridge is open, so that one put in its place meanwhile is not captured.
func (s *apiServer) openOwn(project, name string) (capture.Source, error) {
	bridge := resource.BridgeName(project, name)
	src, err := s.e.openCapture(bridge)
	if err != nil {
		return nil, err
	}
	owner, err := s.e.bridgeOwner(bridge)
	if err == nil && owner != resource.BridgeOwner(project, name) {
		err = fmt.Errorf("network.%s: %s is not labelled as this network's bridge", name, bridge)
	}
	if err != nil {
		_ = src.Close()
		return nil, err
	}
	return src, nil
}

// hostCaptures is how many captures may run together, all clients' counted:
// each may hold some 32 MiB, half of it the kernel's.
const hostCaptures = 16

// captureSlot takes one of the client's slots for a capture and one of the
// host's, which the process's end gives back however it ends: each caller is
// a process.
func (s *apiServer) captureSlot(slots int) (func(), error) {
	if s.e.lockDir == "" {
		return func() {}, nil
	}
	client, err := s.lockSlot("captures", ".capture-"+s.pol.Name, slots)
	if err != nil {
		return nil, err
	}
	all, err := s.lockSlot("host_captures", ".captures", hostCaptures)
	if err != nil {
		client()
		return nil, err
	}
	return func() { all(); client() }, nil
}

// lockSlot takes one of the slots of what, whose files start with prefix.
func (s *apiServer) lockSlot(what, prefix string, slots int) (func(), error) {
	if err := os.MkdirAll(s.e.lockDir, 0o700); err != nil {
		return nil, err
	}
	for i := range slots {
		name := filepath.Join(s.e.lockDir, fmt.Sprintf("%s-%d", prefix, i))
		f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a validated client name
		if err != nil {
			return nil, err
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // a descriptor fits an int
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		_ = f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, err
		}
	}
	return nil, ceilingExceeded(what, int64(slots), int64(slots)+1)
}

// afterCapture streams the capture to the caller once it has its reply,
// until a limit, or the caller hangs up.
func (s *apiServer) afterCapture(ctx context.Context, c *varlink.Call) error {
	cp := s.capture
	defer cp.release()
	defer cp.src.Close()
	caller := c.Upgraded()
	gone := make(chan struct{})
	go func() {
		// Nothing is read from the caller: its closing, or closing only the
		// side it sends on, is all it says.
		_, _ = io.Copy(io.Discard, caller)
		close(gone)
	}()
	fmt.Fprintf(s.e.stderr, "api: %s is capturing %s\n", s.pol.Name, cp.id)
	st, err := capture.Stream(ctx, cp.src, caller, cp.limits, gone)
	msg := fmt.Sprintf("api: %s captured %s: %d frames, %d bytes, %d dropped as the caller read too slowly, %d by the kernel; ended by %s",
		s.pol.Name, cp.id, st.Frames, st.Bytes, st.Dropped, st.Kernel, st.Ended)
	if err != nil {
		msg += fmt.Sprintf(" (%v)", err)
	}
	fmt.Fprintln(s.e.stderr, msg)
	return nil
}
