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
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/console"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/host"
	"github.com/defrostediceman/spawnah/internal/resource"
)

const execUsage = "usage: spawnah exec [-f FILE] [-u USER] [-it] NAME [COMMAND [ARG...]]; NAME as the spec or spawnah ps names it"

// installedTarget is the project of a VM or container that is installed on
// the host, found by its name as spawnah ps shows it: NAME, vm.NAME,
// container.NAME, or any of those after PROJECT/. The spec it gives knows
// only the project and that one name, which is all exec needs.
func installedTarget(e env, arg string) (*config.Config, string, error) {
	project, id, scoped := strings.Cut(arg, "/")
	if !scoped {
		project, id = "", arg
	}
	xs, err := host.DiscoverGuests(e.unitDir)
	if err != nil {
		return nil, "", err
	}
	var found []host.Existing
	var all []string
	for _, x := range xs {
		// Only names a spec could give: no other project's machine can be
		// made of them, as a-b's c would be a's b-c.
		if x.Kind != resource.KindVM && x.Kind != resource.KindContainer || !config.ValidProject(x.Project) || !config.ValidName(x.Name) {
			continue
		}
		all = append(all, x.Project+"/"+x.ID())
		if (project == "" || x.Project == project) && (id == x.Name || id == x.ID()) {
			found = append(found, x)
		}
	}
	sort.Strings(all)
	switch len(found) {
	case 0:
		if len(all) == 0 {
			return nil, "", hint.New(fmt.Sprintf("no spec here, and no VM or container is installed for %q", arg), "name the spec file with -f FILE")
		}
		return nil, "", hint.New(fmt.Sprintf("no spec here, and no VM or container %q is installed", arg),
			"name one as spawnah ps does: %s; or the spec with -f FILE", strings.Join(all, ", "))
	case 1:
	default:
		var names []string
		for _, x := range found {
			names = append(names, x.Project+"/"+x.ID())
		}
		sort.Strings(names)
		return nil, "", hint.New(fmt.Sprintf("%q is installed more than once", arg), "name the one meant: %s", strings.Join(names, ", "))
	}
	x := found[0]
	cfg := &config.Config{Project: x.Project}
	if x.Kind == resource.KindVM {
		cfg.VMs = map[string]config.VM{x.Name: {}}
	} else {
		cfg.Containers = map[string]config.Container{x.Name: {}}
	}
	return cfg, x.Name, nil
}

// execUserRe is what -u takes: root, or a user and group number inside the
// container.
var execUserRe = regexp.MustCompile(`^(root|[0-9]{1,10}(:[0-9]{1,10})?)$`)

// termRe is a TERM value safe to put in a shell command unquoted.
var termRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)

// cmdExec runs a command in a running container, as podman exec does: in all
// its namespaces and its cgroup, as its program's user, directory and
// environment.
func cmdExec(ctx context.Context, e env, cfg *config.Config, name string, argv []string, o execOpts) (int, error) {
	user, mode := o.user, o.mode
	if user != "" && !execUserRe.MatchString(user) {
		return exitError, hint.New(fmt.Sprintf("-u %s: not root or a user number", user), "give root, a number such as 1000, or 1000:1000")
	}
	// As ps names them: vm.NAME or container.NAME, after PROJECT/ when it
	// is the spec's.
	if bare, ok := strings.CutPrefix(name, cfg.Project+"/"); ok {
		name = bare
	}
	if bare, ok := strings.CutPrefix(name, "vm."); ok {
		if _, isVM := cfg.VMs[bare]; isVM {
			name = bare
		}
	} else if bare, ok := strings.CutPrefix(name, "container."); ok {
		if _, isCt := cfg.Containers[bare]; isCt {
			name = bare
		}
	}
	if _, ok := cfg.VMs[name]; ok {
		return e.execVM(ctx, cfg, name, argv, o)
	}
	if o.console {
		return exitError, hint.New("--console is for a VM: a container has no console", "run a shell in it with: spawnah exec -it %s", name)
	}
	if _, ok := cfg.Containers[name]; !ok {
		return exitError, hint.New(fmt.Sprintf("no VM or container %q in the spec", name), "the spec's containers are: %s; its VMs: %s",
			containerNames(cfg), strings.Join(vmNames(cfg), ", "))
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
		if term := os.Getenv("TERM"); termRe.MatchString(term) {
			argv = []string{"/bin/sh", "-c", "TERM=" + term + " exec /bin/sh"}
		}
	}
	// nsenter gets only PATH: the container's environment (LD_PRELOAD, say)
	// would run with it as host root. --env applies it once inside, in
	// place of nsenter's own, unless the program has written over it, as
	// nginx and postgres do with their process titles: inside it would be
	// no environment at all, without even a PATH to find sh by.
	args := []string{"--target", pid, "--all", "--join-cgroup", "--wd"}
	environ := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	if e.hasPath(pid) {
		args = append(args, "--env")
	} else {
		environ = []string{"PATH=" + containerPath}
	}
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
	// Looked up again: a PID freed since could now be a host process.
	if again, err := e.containerProgram(ctx, cfg.Project, name); err != nil || again != pid {
		return exitError, hint.New(fmt.Sprintf("%s's program changed while exec was starting", machine), "run it again")
	}
	return e.interact(append(append([]string{"nsenter"}, args...), append([]string{"--"}, argv...)...), environ, mode)
}

// containerPath is a container's PATH when its program's is lost: nspawn's
// default.
const containerPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// hasPath reports whether a process's environment, as /proc shows it now,
// still has a PATH in it that can be used: one cut short by what was written
// over it, or empty, finds nothing.
func (e env) hasPath(pid string) bool {
	environ, err := os.ReadFile(filepath.Join(e.proc, pid, "environ")) //nolint:gosec // a number
	if err != nil {
		return false
	}
	for _, v := range bytes.Split(environ, []byte{0}) {
		if p, ok := bytes.CutPrefix(v, []byte("PATH=")); ok {
			return len(p) > 0 && !slices.ContainsFunc(bytes.Split(p, []byte(":")), func(d []byte) bool {
				return !bytes.HasPrefix(d, []byte("/"))
			})
		}
	}
	return false
}

// containerProgram is the process ID, on the host, of a running container's
// program: the one child of nspawn's init, which is the machine's leader.
func (e env) containerProgram(ctx context.Context, project, name string) (string, error) {
	notRunning := containerNotRunning(project, name)
	leader, err := e.containerLeader(ctx, project, name)
	if err != nil {
		return "", err
	}
	children, err := os.ReadFile(filepath.Join(e.proc, strconv.Itoa(leader), "task", strconv.Itoa(leader), "children")) //nolint:gosec // numbers only
	if err != nil {
		return "", notRunning
	}
	fields := bytes.Fields(children)
	if len(fields) == 0 {
		// Between the program's end and the unit's: being restarted.
		return "", notRunning
	}
	n, err := strconv.Atoi(string(fields[0]))
	if err != nil || n <= 0 {
		return "", notRunning
	}
	status, err := os.ReadFile(filepath.Join(e.proc, strconv.Itoa(n), "status"))
	if err != nil || !bytes.Contains(append([]byte("\n"), status...), []byte("\nPPid:\t"+strconv.Itoa(leader)+"\n")) {
		return "", notRunning
	}
	if _, ok := e.unitCgroup(n, project, name); !ok {
		return "", notRunning
	}
	return strconv.Itoa(n), nil
}

// containerLeader is the process ID, on the host, of a running container's
// init, nspawn's, which is PID 1 in it.
func (e env) containerLeader(ctx context.Context, project, name string) (int, error) {
	out, err := e.run(ctx, "machinectl", "show", resource.MachineName(project, name), "--property=Leader", "--value")
	// Numbers, and nothing else, before they go into a path.
	n, perr := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || perr != nil || n <= 0 {
		return 0, containerNotRunning(project, name)
	}
	return n, nil
}

func containerNotRunning(project, name string) error {
	return hint.New(fmt.Sprintf("%s is not running", resource.MachineName(project, name)),
		"start it with: spawnah up; see why it stopped with: spawnah status")
}

func (e env) unitCgroup(pid int, project, name string) (string, bool) {
	cgroup, err := os.ReadFile(filepath.Join(e.proc, strconv.Itoa(pid), "cgroup")) //nolint:gosec // a number
	if err != nil {
		return "", false
	}
	unitName := "/" + resource.UnitName(project, resource.KindContainer, name)
	for _, line := range strings.Split(string(cgroup), "\n") {
		path, ok := strings.CutPrefix(line, "0::")
		if ok && path == filepath.Clean(path) && strings.HasPrefix(path, "/") &&
			(strings.Contains(path, unitName+"/") || strings.HasSuffix(path, unitName)) {
			return path, true
		}
	}
	return "", false
}

// interactive dumps no core: nsenter holds the container's environment.
func interactive(argv, environ []string, mode console.Mode) (int, error) {
	_ = unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{})
	code, err := console.Run(argv, environ, os.Stdin, os.Stdout, mode)
	if errors.Is(err, exec.ErrNotFound) {
		return exitError, hint.Wrap(err, "nsenter comes with util-linux")
	}
	return code, err
}

type execOpts struct {
	user    string
	mode    console.Mode
	console bool
	escape  string
}

// podmanFlags splits -it and -ti before the container's name; what follows it
// is the command's.
func podmanFlags(args []string) []string {
	out := make([]string, 0, len(args)+1)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-it" || a == "-ti":
			out = append(out, "-i", "-t")
			continue
		case a == "-f" || a == "-u" || a == "--f" || a == "--u" || a == "-escape" || a == "--escape":
			out = append(out, a)
			if i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		case a == "--" || !strings.HasPrefix(a, "-"):
			return append(out, args[i:]...)
		}
		out = append(out, a)
	}
	return out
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
