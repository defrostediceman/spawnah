// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

const execUsage = "usage: spawnah exec [-f FILE] [-u USER] CONTAINER [COMMAND [ARG...]]"

// execUserRe is what -u takes: root, or a user and group number inside the
// container. A name would have to be looked up in the container's files.
var execUserRe = regexp.MustCompile(`^(root|[0-9]{1,10}(:[0-9]{1,10})?)$`)

// cmdExec runs a command in a running container, as podman exec does: in
// every one of its namespaces and in its cgroup, so that its memory limit
// holds and a stop ends it too, as the user its program runs as, in its
// program's directory and with its program's environment. With no command
// it runs a shell. It returns the command's own exit status.
func cmdExec(ctx context.Context, e env, cfg *config.Config, name, user string, argv []string) (int, error) {
	if _, ok := cfg.Containers[name]; !ok {
		return exitError, hint.New(fmt.Sprintf("no container %q in the spec", name), "the spec's containers are: %s", containerNames(cfg))
	}
	if user != "" && !execUserRe.MatchString(user) {
		return exitError, hint.New(fmt.Sprintf("-u %s: not root or a user number", user), "give root, a number such as 1000, or 1000:1000")
	}
	machine := resource.MachineName(cfg.Project, name)
	pid, err := e.containerProgram(ctx, machine)
	if err != nil {
		return exitError, err
	}
	if len(argv) == 0 {
		argv = []string{"/bin/sh"}
		if _, err := os.Lstat(filepath.Join(e.proc, pid, "root", "bin", "sh")); errors.Is(err, os.ErrNotExist) {
			return exitError, hint.New(fmt.Sprintf("container.%s's image has no /bin/sh", name),
				"name a command it has: spawnah exec %s COMMAND", name)
		}
	}
	environ, err := os.ReadFile(filepath.Join(e.proc, pid, "environ"))
	if err != nil {
		return exitError, fmt.Errorf("reading the environment of container.%s's program: %w", name, err)
	}
	vars := strings.Split(strings.TrimRight(string(environ), "\x00"), "\x00")
	// The terminal is this one, which the program's environment knows
	// nothing of.
	if term := os.Getenv("TERM"); term != "" && !slicesHasPrefix(vars, "TERM=") {
		vars = append(vars, "TERM="+term)
	}

	args := []string{"--target", pid, "--all", "--join-cgroup", "--wd"}
	switch user {
	case "":
		args = append(args, "--setuid=follow", "--setgid=follow")
	case "root":
		args = append(args, "--setuid=0", "--setgid=0")
	default:
		uid, gid, ok := strings.Cut(user, ":")
		if !ok {
			gid = uid
		}
		args = append(args, "--setuid="+uid, "--setgid="+gid)
	}
	return e.interact(append(append(args, "--"), argv...), vars)
}

// containerProgram is the process ID, on the host, of a running container's
// program: the one child of nspawn's init, which is the machine's leader.
func (e env) containerProgram(ctx context.Context, machine string) (string, error) {
	notRunning := hint.New(fmt.Sprintf("%s is not running", machine), "start it with: spawnah up; see why it stopped with: spawnah status")
	out, err := e.run(ctx, "machinectl", "show", machine, "--property=Leader", "--value")
	leader := strings.TrimSpace(string(out))
	if err != nil || leader == "" || leader == "0" {
		return "", notRunning
	}
	children, err := os.ReadFile(filepath.Join(e.proc, leader, "task", leader, "children"))
	if err != nil {
		return "", notRunning
	}
	fields := bytes.Fields(children)
	if len(fields) == 0 {
		// Between the program's end and the unit's: being restarted.
		return "", notRunning
	}
	return string(fields[0]), nil
}

// interactive runs nsenter on this terminal and returns its exit status.
// Ctrl-C reaches the command, as the terminal's foreground: spawnah, whose
// own signals only cancel what it was doing, waits for it.
func interactive(args, environ []string) (int, error) {
	cmd := exec.Command("nsenter", args...) //nolint:gosec // the arguments are spawnah's own and the user's command
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = environ
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil // as a shell would say
		}
		return exit.ExitCode(), nil
	}
	if err != nil {
		return exitError, hint.Wrap(err, "nsenter comes with util-linux")
	}
	return exitOK, nil
}

func containerNames(cfg *config.Config) string {
	names := make([]string, 0, len(cfg.Containers))
	for name := range cfg.Containers {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

func slicesHasPrefix(list []string, prefix string) bool {
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}
