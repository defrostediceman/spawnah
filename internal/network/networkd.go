// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// networkdWait is the most a guest's start is held up for systemd-udevd: far
// less than tap-attach waits for the VM's tap. A test shortens it.
var networkdWait = 5 * time.Second

// Networkd keeps systemd-networkd off the links spawnah makes. systemd's own
// file for every tap named vt-* has it take a new VM's off its bridge, and at
// each restart of networkd's every VM's, and make each a network of its own.
// It leaves alone a link that udev says another program manages. networkd is
// never asked to read files of its own again: if one had changed, it would set
// up all of the host's links anew.
type Networkd struct {
	// Dir is udevd's own, with the rules that last until the next boot and
	// what it found out about each link.
	Dir string
	// State holds a lock for each project.
	State string
	// Udevadm runs udevadm.
	Udevadm func(ctx context.Context, args ...string) error
}

// udevd reports whether udevd is there to be told. If not, networkd waits for
// it and takes no link. Only in a container, with /sys read-only, does it go
// ahead, and spawnah's networks are not for one.
func (n Networkd) udevd() bool {
	_, err := os.Stat(filepath.Join(n.Dir, "control"))
	return err == nil
}

// managed is what udev says of a link of spawnah's.
const managed = "ID_NET_MANAGED_BY"

// LeaveAlone tells udevd which links are the project's: those there are and
// those to come, for it to know of before they are made. It writes one file
// for them all, or removes it when there are none. links is asked under the
// lock, or guests that start together could put back an older list.
func (n Networkd) LeaveAlone(ctx context.Context, project string, links func() ([]string, error)) error {
	if !n.udevd() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, networkdWait)
	defer cancel()
	lock, err := n.lock(ctx, project)
	if err != nil {
		return err
	}
	defer lock.Close()
	names, err := links()
	if err != nil {
		return err
	}
	var want string
	if len(names) > 0 {
		want = "# The links of spawnah's project " + project + ", which spawnah sets up itself.\n"
		for _, name := range names {
			want += fmt.Sprintf("SUBSYSTEM==\"net\", KERNEL==%q, ENV{%s}=\"spawnah\"\n", name, managed)
		}
	}
	// After 80-net-setup-link.rules, in which systemd's 80-vm-vt.link says that
	// networkd manages every vt-*.
	path := filepath.Join(n.Dir, "rules.d", "81-spawnah-"+project+".rules")
	have, err := os.ReadFile(path) //nolint:gosec // a validated project name
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if want == string(have) {
		return nil
	}
	if err := n.write(path, want); err != nil || want == "" {
		return err
	}
	// udevd looks for new rules by itself, but at most every three seconds,
	// and the tap may be there sooner.
	if err := n.Udevadm(ctx, "control", "--reload"); err != nil {
		return fmt.Errorf("having systemd-udevd read %s: %w", path, err)
	}
	return nil
}

// LookAgain has udevd look again at those of the links that it does not know
// for spawnah's, as they were made before it was told.
func (n Networkd) LookAgain(ctx context.Context, links []string) error {
	var match []string
	for _, name := range links {
		link, err := net.InterfaceByName(name)
		if err != nil {
			continue // not there
		}
		known, _ := os.ReadFile(filepath.Join(n.Dir, "data", "n"+strconv.Itoa(link.Index))) //nolint:gosec // a number
		if !strings.Contains(string(known), "\nE:"+managed+"=spawnah\n") {
			match = append(match, "--sysname-match="+name)
		}
	}
	if len(match) == 0 || !n.udevd() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, networkdWait)
	defer cancel()
	return n.Udevadm(ctx, append([]string{"trigger", "--settle", "--subsystem-match=net"}, match...)...)
}

func (n Networkd) lock(ctx context.Context, project string) (*os.File, error) {
	if err := os.MkdirAll(n.State, 0o755); err != nil { //nolint:gosec // as the console sockets' directory
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(n.State, ".networkd-"+project+".lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a validated project name
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // a descriptor fits an int
		if err == nil {
			return f, nil
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("waiting for %s: %w", f.Name(), err)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// write replaces the file, or removes it when content is empty. Whatever the
// umask, all can read it, and the directory if that is not there yet, as they
// can udevd's other rules.
func (n Networkd) write(path, content string) error {
	if content == "" {
		return ignoreNotExist(os.Remove(path))
	}
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0o755); err == nil { //nolint:gosec // see above
		if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // see above
			return err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	// udevd reads only names that end in .rules.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil { //nolint:gosec // see above
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil { //nolint:gosec // see above
		return err
	}
	return os.Rename(tmp, path)
}

func ignoreNotExist(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
