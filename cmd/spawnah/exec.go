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
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

const execUsage = "usage: spawnah exec [-f FILE] [-u USER] CONTAINER [COMMAND [ARG...]]"

// execUserRe is what -u takes: root, or a user and group number inside the
// container. A name would have to be looked up in the container's files.
var execUserRe = regexp.MustCompile(`^(root|[0-9]{1,10}(:[0-9]{1,10})?)$`)

// termRe is a terminal's name that goes into a shell command as it is.
var termRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)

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
	pid, err := e.containerProgram(ctx, cfg.Project, name)
	if err != nil {
		return exitError, err
	}
	if len(argv) == 0 {
		// An image with none, such as a distroless one, gets nsenter's own
		// word for it: "failed to execute /bin/sh".
		argv = []string{"/bin/sh"}
		// The terminal is this one, which the program's environment knows
		// nothing of. Its name goes in by way of the shell, being only
		// letters and the like: see below for why not by nsenter's.
		if term := os.Getenv("TERM"); termRe.MatchString(term) {
			argv = []string{"/bin/sh", "-c", "TERM=" + term + " exec /bin/sh"}
		}
	}
	// nsenter takes the program's environment itself, once in the
	// container, with --env. The program sets it, and so the container,
	// which must have no say in how nsenter runs on the host as root: with
	// LD_PRELOAD, for one, it would. nsenter is given only a PATH.
	args := []string{"--target", pid, "--all", "--join-cgroup", "--wd", "--env"}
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
	// nsenter finds the program by its number. One that has ended since it
	// was looked up may have left the number to a process of the host's,
	// whose namespaces nsenter would then enter: it is looked up again just
	// before. That leaves a moment, not a window.
	if again, err := e.containerProgram(ctx, cfg.Project, name); err != nil || again != pid {
		return exitError, hint.New(fmt.Sprintf("%s's program changed while exec was starting", machine), "run it again")
	}
	return e.interact(append(append([]string{"nsenter"}, args...), append([]string{"--"}, argv...)...),
		[]string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"})
}

// containerProgram is the process ID, on the host, of a running container's
// program: the one child of nspawn's init, which is the machine's leader.
func (e env) containerProgram(ctx context.Context, project, name string) (string, error) {
	machine := resource.MachineName(project, name)
	notRunning := hint.New(fmt.Sprintf("%s is not running", machine), "start it with: spawnah up; see why it stopped with: spawnah status")
	out, err := e.run(ctx, "machinectl", "show", machine, "--property=Leader", "--value")
	// Numbers, and nothing else, before they go into a path.
	n, perr := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || perr != nil || n <= 0 {
		return "", notRunning
	}
	leader := strconv.Itoa(n)
	children, err := os.ReadFile(filepath.Join(e.proc, leader, "task", leader, "children"))
	if err != nil {
		return "", notRunning
	}
	fields := bytes.Fields(children)
	if len(fields) == 0 {
		// Between the program's end and the unit's: being restarted.
		return "", notRunning
	}
	n, err = strconv.Atoi(string(fields[0]))
	if err != nil || n <= 0 {
		return "", notRunning
	}
	pid := strconv.Itoa(n)
	// And it is still that child, in the container's unit.
	status, err := os.ReadFile(filepath.Join(e.proc, pid, "status"))
	if err != nil || !bytes.Contains(append([]byte("\n"), status...), []byte("\nPPid:\t"+leader+"\n")) {
		return "", notRunning
	}
	cgroup, err := os.ReadFile(filepath.Join(e.proc, pid, "cgroup"))
	if err != nil || !bytes.Contains(cgroup, []byte("/"+resource.UnitName(project, resource.KindContainer, name)+"/")) &&
		!bytes.HasSuffix(bytes.TrimSpace(cgroup), []byte("/"+resource.UnitName(project, resource.KindContainer, name))) {
		return "", notRunning
	}
	return pid, nil
}

// interactive runs a command for the one at this terminal, without handing
// it the terminal: see console.Run. No core is dumped: nsenter passes on a
// crash of what it ran by crashing too, and it has the container's
// environment in its memory.
func interactive(argv, environ []string) (int, error) {
	_ = unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{})
	code, err := console.Run(argv, environ, os.Stdin, os.Stdout)
	if errors.Is(err, exec.ErrNotFound) {
		return exitError, hint.Wrap(err, "nsenter comes with util-linux")
	}
	return code, err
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
