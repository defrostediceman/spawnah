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
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// sshProxy is systemd's, which connects ssh to a VM's vsock address.
const sshProxy = "/usr/lib/systemd/systemd-ssh-proxy"

// vsockAddrRe is the address systemd-vmspawn registers a VM's SSH at.
var vsockAddrRe = regexp.MustCompile(`^vsock/[0-9]{1,10}$`)

// execVM runs a command in a running VM, or a shell, as root or the user -u
// gives, over SSH on the VM's vsock: systemd-vmspawn makes a key for each
// run of the VM, hands the guest its public half and registers the other
// with the machine, and a guest with systemd 256 or later listens for SSH
// there by itself.
//
// A guest that does not, such as one whose SELinux policy forbids it or one
// that has not booted, has its console attached for a shell, and a command
// typed at its console, if a root shell's prompt is waiting there: with no
// input, its output and errors together. --console attaches the console
// whatever the guest answers.
func (e env) execVM(ctx context.Context, cfg *config.Config, name string, argv []string, o execOpts) (int, error) {
	user, mode := o.user, o.mode
	machine := resource.MachineName(cfg.Project, name)
	if o.console {
		if len(argv) > 0 || user != "" || mode != console.Auto {
			return exitError, hint.New("--console attaches this terminal to the VM's console: it takes no command, -u, -i or -t",
				"run a command with: spawnah exec %s COMMAND", name)
		}
		return e.attach(cfg, name, o.escape)
	}
	out, err := e.run(ctx, "machinectl", "show", machine, "--property=State", "--property=SSHAddress", "--property=SSHPrivateKeyPath")
	props := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[k] = v
		}
	}
	if err != nil || props["State"] != "running" {
		return exitError, hint.New(fmt.Sprintf("%s is not running", machine), "start it with: spawnah up; see why it stopped with: spawnah status")
	}

	command := shellJoin(argv)
	if user != "" && user != "root" {
		uid, gid, ok := strings.Cut(user, ":")
		if !ok {
			gid = uid
		}
		if len(argv) == 0 {
			command = "exec /bin/sh -l"
		}
		command = "exec setpriv --reuid=" + uid + " --regid=" + gid + " --clear-groups -- /bin/sh -c " + shellJoin([]string{command})
	}

	addr, key := props["SSHAddress"], props["SSHPrivateKeyPath"]
	if vsockAddrRe.MatchString(addr) && sshKey(key) {
		opts := []string{
			// Root's own ssh settings have no say; the proxy for a vsock
			// address is systemd's, as its ssh_config.d would make it.
			"-F", "/dev/null",
			"-o", "ProxyCommand=" + sshProxy + " %h %p", "-o", "ProxyUseFdpass=yes",
			"-o", "IdentitiesOnly=yes", "-i", key,
			// The address is the VM's, on this host, and its host keys new
			// with each disk: there is nothing to check them against.
			"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
			"-o", "LogLevel=ERROR", "-o", "ConnectTimeout=5",
		}
		// Whether it answers, before anything is run there.
		probe := append(append([]string{}, opts...), "-o", "BatchMode=yes", "-T", "--", "root@"+addr, "true")
		if _, err := e.run(ctx, "ssh", probe...); err == nil {
			tty := "-T"
			switch {
			case mode == console.Terminal:
				tty = "-tt"
			case mode == console.Auto && isTerminal(os.Stdin):
				tty = "-t"
			}
			args := append(append([]string{"ssh"}, opts...), tty, "--", "root@"+addr)
			if command != "" {
				args = append(args, command)
			}
			environ := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
			if term := os.Getenv("TERM"); termRe.MatchString(term) {
				environ = append(environ, "TERM="+term)
			}
			return e.interact(args, environ, mode)
		}
	}

	noSSH := fmt.Sprintf("%s does not answer SSH on its vsock", machine)
	if len(argv) == 0 && (user == "" || user == "root") && mode != console.Pipes {
		fmt.Fprintf(e.stderr, "spawnah: %s; attaching to its console, which %s detaches from\n", noSSH, o.escape)
		return e.attach(cfg, name, o.escape)
	}
	if len(argv) == 0 || mode != console.Auto {
		return exitError, hint.New(noSSH+": -u with no command, -i and -t need it",
			"attach to its console with: spawnah exec %s; a command without -i or -t is typed at the console instead", name)
	}
	fmt.Fprintf(e.stderr, "spawnah: %s; typing the command at its console\n", noSSH)
	code, err := e.onConsole(ctx, console.SocketPath(machine), command, e.stdout)
	switch {
	case errors.Is(err, console.ErrNoPrompt):
		return exitError, hint.New(fmt.Sprintf("%s's console is not at a root shell's prompt", machine),
			"log in as root there, with: spawnah exec --console %s; or give the VM inject.console_autologin = true", name)
	case errors.Is(err, console.ErrConsoleBusy):
		return exitError, hint.New(fmt.Sprintf("another command is running on %s's console", machine), "run it again when that has ended")
	case err != nil:
		return exitError, err
	}
	return code, nil
}

// sshKey is whether path is a private key systemd-vmspawn made: a file of
// this user's, root, that only it can read, not a link to one.
func sshKey(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int64(st.Uid) == int64(os.Geteuid())
}

// runOnConsole types a command at a VM's console, giving it ten seconds to
// begin.
func runOnConsole(ctx context.Context, socket, command string, out io.Writer) (int, error) {
	return console.RunOnConsole(ctx, socket, command, out, 10*time.Second)
}

// shellJoin quotes each argument for a POSIX shell and joins them.
func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

func isTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS) //nolint:gosec // a descriptor fits an int
	return err == nil
}
