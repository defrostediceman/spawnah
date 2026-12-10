// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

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
func openAsCaller(uid, gid uint32, dir, name string) (*os.File, os.FileInfo, error) {
	type opened struct {
		f    *os.File
		info os.FileInfo
		err  error
	}
	done := make(chan opened, 1)
	go func() {
		runtime.LockOSThread()
		var groups []int
		if u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10)); err == nil {
			ids, _ := u.GroupIds()
			for _, id := range ids {
				if g, err := strconv.Atoi(id); err == nil {
					groups = append(groups, g)
				}
			}
		}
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
	in, info, err := openAsCaller(s.uid, s.gid, s.pol.ImportDir, p.Name)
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
		return nil
	})
	if err != nil {
		return nil, importRefused(err)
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

// checkImport refuses a disk_import this client did not import.
func (s *apiServer) checkImport(vm, digest string) error {
	if s.imported(digest) {
		return nil
	}
	return invalidSpec("vm."+vm, fmt.Sprintf("vm.%s.disk_import: %s was not imported by this client, or is gone", vm, digest),
		"import it with ImportDisk")
}
