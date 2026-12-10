// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/varlink"
)

// apiImportsDir, in the disk store, notes which client imported which disk.
const apiImportsDir = "api-imports"

func (s *apiServer) importMark(digest string) string {
	return filepath.Join(s.e.cacheDir, apiImportsDir, s.pol.Name, strings.TrimPrefix(digest, "sha256:"))
}

// imported reports whether this client imported the disk, and it is still
// in the store.
func (s *apiServer) imported(digest string) bool {
	if _, err := os.Stat(s.importMark(digest)); err != nil {
		return false
	}
	_, err := image.Find(s.e.cacheDir, digest)
	return err == nil
}

func importRefused(err error) *varlink.Error {
	msg := err.Error()
	if errors.Is(err, os.ErrPermission) {
		msg = "the caller may not read it"
	}
	return apiError("ImportRefused", map[string]string{"message": withoutPaths(msg), "hint": withoutPaths(hint.Of(err))})
}

// openAsCaller opens name beneath dir with the caller's own uid, gid and
// groups, so the kernel says whether the caller may read it. The thread that
// did so is never used again.
func openAsCaller(uid, gid uint32, groups []int, dir, name string) (*os.File, os.FileInfo, error) {
	type opened struct {
		f    *os.File
		info os.FileInfo
		err  error
	}
	done := make(chan opened, 1)
	go func() {
		runtime.LockOSThread()
		var o opened
		o.err = asUserGroups(int(uid), int(gid), groups, func() error {
			var err error
			o.f, o.info, err = image.OpenBeneath(dir, name)
			return err
		})
		done <- o
	}()
	o := <-done
	return o.f, o.info, o.err
}

func (s *apiServer) importDisk(ctx context.Context, c *varlink.Call) (any, error) {
	var p struct {
		Name           string  `json:"name"`
		ExpectedDigest *string `json:"expected_digest"`
		ExpectedSize   *int64  `json:"expected_size"`
	}
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	if s.pol.ImportDir == "" {
		return nil, policyDenied("this client's policy has no import_dir")
	}
	if p.Name == "" || filepath.IsAbs(p.Name) {
		return nil, importRefused(errors.New("name: a path beneath the import directory"))
	}
	want, size := "", int64(-1)
	if p.ExpectedDigest != nil {
		want = *p.ExpectedDigest
	}
	if p.ExpectedSize != nil {
		if *p.ExpectedSize < 0 {
			return nil, varlink.InvalidParameter("expected_size")
		}
		size = *p.ExpectedSize
	}
	in, info, err := openAsCaller(s.uid, s.gid, s.groups, s.pol.ImportDir, p.Name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, apiError("NotFound", map[string]string{"id": p.Name})
	case err != nil:
		return nil, importRefused(err)
	}
	defer in.Close()
	if limit := uint64(s.pol.Ceilings.Disk); uint64(info.Size()) > limit { //nolint:gosec // a size is not negative
		return nil, apiError("CeilingExceeded", map[string]any{"resource": "disk", "limit": limit, "requested": info.Size()})
	}
	unlock, err := image.Lock(s.e.cacheDir, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	got, err := image.ImportFile(s.e.cacheDir, in, info, p.Name, want, size, func(path, format string) error {
		if err := checkFormat(ctx, s.e.run, path, format); err != nil {
			return errors.New(strings.ReplaceAll(err.Error(), path, p.Name))
		}
		// What the guest gets is the disk's virtual size, which a qcow2's
		// own size says nothing of.
		virtual, err := virtualSize(ctx, s.e.run, path, format)
		if err != nil {
			return err
		}
		if limit := uint64(s.pol.Ceilings.Disk); virtual > limit {
			return apiError("CeilingExceeded", map[string]any{"resource": "disk", "limit": min(limit, math.MaxInt64), "requested": min(virtual, math.MaxInt64)})
		}
		return nil
	})
	var verr *varlink.Error
	if errors.As(err, &verr) {
		return nil, verr
	}
	if err != nil {
		return nil, importRefused(err)
	}
	// One stored already was checked against its importer's ceiling.
	virtual, err := virtualSize(ctx, s.e.run, got.Path, got.Format)
	if err != nil {
		return nil, err
	}
	if limit := uint64(s.pol.Ceilings.Disk); virtual > limit {
		return nil, apiError("CeilingExceeded", map[string]any{"resource": "disk", "limit": min(limit, math.MaxInt64), "requested": min(virtual, math.MaxInt64)})
	}
	mark := s.importMark(got.Digest)
	if err := os.MkdirAll(filepath.Dir(mark), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		return nil, err
	}
	return map[string]any{"digest": got.Digest, "size": got.Size, "format": got.Format}, nil
}

// virtualSize is the size of the disk a guest sees in the file.
func virtualSize(ctx context.Context, run image.Runner, path, format string) (uint64, error) {
	if format == "raw" {
		st, err := os.Stat(path)
		if err != nil {
			return 0, err
		}
		return uint64(st.Size()), nil //nolint:gosec // a size is not negative
	}
	ctx, cancel := context.WithTimeout(ctx, qemuInfoTimeout)
	defer cancel()
	out, err := run(ctx, "qemu-img", "info", "--output=json", "-f", format, path)
	if err != nil {
		return 0, err
	}
	var i struct {
		Size uint64 `json:"virtual-size"`
	}
	if err := json.Unmarshal(out, &i); err != nil {
		return 0, fmt.Errorf("qemu-img info: %w", err)
	}
	return i.Size, nil
}

// importSize is the virtual size of an import in the store, 0 if it is
// gone.
func (s *apiServer) importSize(ctx context.Context, digest string) (uint64, error) {
	got, err := image.Find(s.e.cacheDir, digest)
	if err != nil {
		return 0, nil
	}
	return virtualSize(ctx, s.e.run, got.Path, got.Format)
}

// peerGroups is the caller's supplementary groups, as its process has them.
func peerGroups(fd uintptr) ([]int, error) {
	buf := make([]uint32, 256)
	for {
		n := uint32(len(buf) * 4) //nolint:gosec // small
		_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, fd, unix.SOL_SOCKET, unix.SO_PEERGROUPS,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)), 0) //nolint:gosec // getsockopt writes into the buffer and length it is given
		if errno == unix.ERANGE {
			buf = make([]uint32, n/4+1)
			continue
		}
		if errno != 0 {
			return nil, errno
		}
		out := make([]int, 0, n/4)
		for _, g := range buf[:n/4] {
			out = append(out, int(g))
		}
		return out, nil
	}
}

// checkImport refuses a disk_import this client did not import.
func (s *apiServer) checkImport(vm, digest string) error {
	if s.imported(digest) {
		return nil
	}
	return invalidSpec("vm."+vm, fmt.Sprintf("vm.%s.disk_import: %s was not imported by this client, or is gone", vm, digest),
		"import it with ImportDisk")
}
