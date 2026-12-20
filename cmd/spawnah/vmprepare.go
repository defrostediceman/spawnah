// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/export"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// internalVMPrepare makes what a VM needs before its first start, each part
// only if it is not there: its disk, or the empty root of one that boots a
// UKI, and its data disk. It never changes one that is there.
//
// Units people keep call it, so its arguments stay as they are: one that
// changes meaning takes a new --api.
func internalVMPrepare(e env, fs *flag.FlagSet, args []string) error {
	var v resource.VM
	var opts image.Options
	api := fs.Int("api", 0, "version of these arguments")
	dir := fs.String("dir", "", "the VM's directory, which holds its disk.raw")
	fs.StringVar(&v.Image, "image", "", "bootc image to build the disk from")
	fs.StringVar(&v.DiskFrom, "disk-from", "", "raw or qcow2 file to copy the disk from")
	fs.StringVar(&v.DiskImport, "disk-import", "", "digest of the imported disk to copy")
	noDisk := fs.Bool("no-disk", false, "the VM boots a UKI: make its empty root")
	fs.Uint64Var(&v.Disk, "size", 0, "the disk's size in bytes")
	fs.Func("install", "bootc install options, as JSON", func(s string) error {
		dec := json.NewDecoder(bytes.NewBufferString(s))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&opts); err != nil {
			return err
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return errors.New("more than one value")
		}
		return nil
	})
	authFile := fs.String("auth-file", "", "registry login file")
	data := fs.String("data", "", "the data disk's file")
	dataSize := fs.Uint64("data-size", 0, "the data disk's size in bytes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *api != export.PrepareAPI {
		return hint.New(fmt.Sprintf("--api %d: this spawnah knows %d", *api, export.PrepareAPI),
			"install the spawnah that wrote the unit, or export the spec again with this one")
	}
	sources := 0
	for _, given := range []bool{v.Image != "", v.DiskFrom != "", v.DiskImport != "", *noDisk} {
		if given {
			sources++
		}
	}
	switch {
	case fs.NArg() != 0:
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case !filepath.IsAbs(*dir):
		return errors.New("--dir: want a full path")
	case sources != 1:
		return errors.New("want one of --image, --disk-from, --disk-import and --no-disk")
	case v.Image != "" && v.Disk == 0:
		return errors.New("--image needs --size")
	case (*data != "") != (*dataSize > 0) || *data != "" && !filepath.IsAbs(*data):
		return errors.New("--data, a full path, and --data-size go together")
	}
	if opts.Filesystem != "" || opts.Bootloader != "" || opts.Composefs || len(opts.KernelArgs) > 0 {
		v.Install = &resource.Install{Filesystem: opts.Filesystem, Bootloader: opts.Bootloader,
			Composefs: opts.Composefs, KernelArgs: opts.KernelArgs}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	vmDir := filepath.Join(e.dataRoot, *dir)
	if *data != "" {
		if err := e.prepareData(vmDir, filepath.Join(e.dataRoot, *data), *dataSize); err != nil {
			return err
		}
	}
	if *noDisk {
		return os.MkdirAll(unit.UKIRoot(vmDir), 0o700)
	}
	// Whatever is there is the VM's, a link to a disk that is not there
	// included.
	if _, err := os.Lstat(filepath.Join(vmDir, "disk.raw")); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return e.prepareDisk(ctx, &v, vmDir, *authFile)
}

func (e env) prepareDisk(ctx context.Context, v *resource.VM, dir, authFile string) error {
	// One at a time: VMs of the same image, started together, would each
	// build its disk.
	alone, err := waitLock(ctx, filepath.Join(e.cacheDir, ".prepare"))
	if err != nil {
		return err
	}
	defer alone()
	// What a killed run left, unless something else is at work in the cache.
	if unlock, err := image.Lock(e.cacheDir, true); err == nil {
		_, err = image.Leftovers(e.cacheDir)
		unlock()
		if err != nil {
			return err
		}
	} else if !errors.Is(err, image.ErrBusy) {
		return err
	}
	unlock, err := image.Lock(e.cacheDir, false)
	if err != nil {
		return err
	}
	defer unlock()

	cfg := &config.Config{AuthFile: authFile}
	if resource.Encrypted(authFile) && v.Image != "" {
		plain, cleanup, err := e.decryptAuthFile(ctx, authFile)
		if err != nil {
			return fmt.Errorf("auth_file %s could not be decrypted: %w", authFile, err)
		}
		defer cleanup()
		e.authPlain = plain
	}
	_, err = e.applier(cfg).MakeDisk(ctx, v, dir, false)
	return err
}

// prepareData makes an empty data disk, once. A note beside the VM's disk
// says that it had one: should the file go, what holds it is most likely not
// mounted, and the guest would take an empty one for its own.
func (e env) prepareData(dir, path string, size uint64) error {
	note := filepath.Join(dir, export.DataNote)
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err != nil {
		if _, nerr := os.Lstat(note); nerr == nil {
			return hint.New(fmt.Sprintf("the data disk %s is not there, and the VM had one", path),
				"if what holds it is not mounted, mount it; to give the VM a new, empty disk instead, remove %s", note)
		}
		if size > 1<<62 {
			return fmt.Errorf("--data-size %d is too large", size)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := writeAtomic(path, nil, 0o600, int64(size)); err != nil { //nolint:gosec // checked above
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(note, nil, 0o600)
}

// writeAtomic puts a file in place whole, as size bytes at least.
func writeAtomic(path string, content []byte, mode os.FileMode, size int64) error {
	// One name, so that the next run clears what a killed one left.
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode) //nolint:gosec // beside a path of spawnah's own
	if err != nil {
		return err
	}
	defer os.Remove(tmp) // gone once renamed
	_, err = f.Write(content)
	if err == nil && size > int64(len(content)) {
		err = f.Truncate(size)
	}
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// waitLock takes the lock file, waiting for it as long as ctx lasts.
func waitLock(ctx context.Context, path string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // in spawnah's own directory
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // a descriptor fits an int
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
