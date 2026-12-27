// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/image"
	"github.com/defrostediceman/spawnah/internal/plan"
	"github.com/defrostediceman/spawnah/internal/resource"
	"github.com/defrostediceman/spawnah/internal/unit"
)

// Problem is a reason to refuse a plan. ID is the resource it is with, and
// empty for one with the plan as a whole.
type Problem struct {
	ID  string
	Err error
}

func (p Problem) Error() string {
	if p.ID == "" {
		return p.Err.Error()
	}
	return p.ID + ": " + p.Err.Error()
}

func (p Problem) Unwrap() error { return p.Err }

// Skipped is a check that only root can make, and was not.
type Skipped struct {
	ID, What string
}

// Refused is a plan nothing of which was carried out.
type Refused struct{ Problems []Problem }

func (r *Refused) Error() string {
	if len(r.Problems) == 1 {
		return r.Problems[0].Error()
	}
	each := make([]string, len(r.Problems))
	for i, p := range r.Problems {
		each[i] = p.Error()
	}
	return fmt.Sprintf("%d problems, and nothing was changed: %s", len(each), strings.Join(each, "; "))
}

// Unwrap returns the one problem, for its hint. Of several, no hint is the
// plan's.
func (r *Refused) Unwrap() error {
	if len(r.Problems) == 1 {
		return r.Problems[0]
	}
	return nil
}

type checks struct {
	a        *Applier
	id       string
	problems []Problem
	skipped  []Skipped
}

func (c *checks) skip(what string) { c.skipped = append(c.skipped, Skipped{c.id, what}) }

// add notes what a check found wrong with what. Not being let look is not a
// problem of the plan's, unless it is root that is not.
func (c *checks) add(what string, err error) {
	switch {
	case err == nil:
	case c.a.Unprivileged && errors.Is(err, fs.ErrPermission):
		c.skip(what)
	default:
		c.problems = append(c.problems, Problem{c.id, err})
	}
}

// Check finds everything that can be found wrong with the actions before the
// first of them stops or removes anything. It changes nothing and runs no
// command of the spec's.
func (a *Applier) Check(ctx context.Context, actions []plan.Action) ([]Problem, []Skipped) {
	c := &checks{a: a}
	// A unit that is only written again uses nothing of what is checked.
	actions = slices.DeleteFunc(slices.Clone(actions), func(act plan.Action) bool { return act.UnitOnly })
	for _, act := range actions {
		if act.Desired == nil || act.Op == plan.Delete {
			continue
		}
		c.id = act.ID()
		switch act.Desired.Kind {
		case resource.KindNetwork:
			c.add("its bridge's name", a.bridgeFree(act.Desired))
		case resource.KindContainer:
			c.container(ctx, act.Desired.Container)
		case resource.KindVM:
			c.vm(ctx, act)
		}
	}
	c.ports(ctx, actions)
	return c.problems, c.skipped
}

func (c *checks) container(ctx context.Context, ct *resource.Container) {
	for _, b := range ct.Binds {
		host, _, _ := strings.Cut(b, ":")
		if _, err := os.Stat(host); err != nil {
			c.add("bind "+host, hint.Wrap(missing(err, fmt.Sprintf("binds: %s is not there", host)),
				"create it, owned by the user the program runs as in the container"))
		}
	}
	if hl := ct.HostLink; hl != nil && hl.Kind == "interface" {
		if why := nicInUse(hl.Parent); why != "" {
			c.add("interface "+hl.Parent, hint.New(fmt.Sprintf("interface %s: %s, and the container would take it from the host", hl.Parent, why),
				"give the container a macvlan or ipvlan on it instead, or a NIC the host does not use"))
		}
	}
	if ct.HostLink.DHCP() {
		if _, err := os.Stat(networkd); err != nil {
			c.add(networkd, hint.Wrap(missing(err, fmt.Sprintf("%s is not there, which asks for the address of a container with address = %q", networkd, config.AddressDHCP)),
				"install systemd-networkd, which the host itself need not run, or give the container a fixed address"))
		}
	} else if ct.OwnNetwork() && !ct.Isolated {
		if _, err := os.Stat(uplinkResolvConf); err != nil {
			c.add(uplinkResolvConf, hint.Wrap(missing(err, fmt.Sprintf("%s is not there, which a container with a network of its own takes its DNS servers from", uplinkResolvConf)),
				"run systemd-resolved on the host, or leave its networks out to share the host's network"))
		}
	}
	c.credentials(ctx, &resource.VM{Credentials: ct.Credentials})
	c.envFiles(ctx, ct.EnvFiles)
}

func (c *checks) vm(ctx context.Context, act plan.Action) {
	v := act.Desired.VM
	c.credentials(ctx, v)
	c.add("the data disk", c.a.checkData(act))
	if d := v.DiskImport; d != "" && (act.Op == plan.Create || act.Op == plan.Replace) {
		_, err := image.Find(c.a.path(c.a.CacheDir), d)
		c.add("the imported disk "+d, err)
	}
	var bridges []string
	for _, b := range append([]string{v.HostBridge}, nicBridges(v)...) {
		if b == "" || slices.Contains(bridges, b) {
			continue
		}
		bridges = append(bridges, b)
		c.add("bridge "+b, hint.Wrap(c.a.IsBridge(b),
			"bridge names a bridge the host already has; spawnah does not make it"))
	}
}

func nicBridges(v *resource.VM) []string {
	var out []string
	for _, n := range v.NICs {
		out = append(out, n.HostBridge)
	}
	return out
}

func (c *checks) credentials(ctx context.Context, v *resource.VM) {
	// What is there and encrypted is tried, too.
	encrypted := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(v.Credentials)) {
		path := v.Credentials[name]
		if err := plainFile(path, fmt.Sprintf("credential %q: %s is not a file that is there", name, path)); err != nil {
			c.add(fmt.Sprintf("credential %q", name), hint.Wrap(err, "create it, or take the credential out of the spec"))
		} else if resource.Encrypted(path) {
			encrypted[name] = path
		}
	}
	for _, name := range slices.Sorted(maps.Keys(v.Secrets)) {
		path := v.Secrets[name]
		if err := plainFile(path, fmt.Sprintf("secret %q: %s is not a file that is there", name, path)); err != nil {
			c.add(fmt.Sprintf("secret %q", name), hint.Wrap(err,
				"make it with: (umask 077; systemd-creds encrypt --name=%s --tpm2-pcrs= - %s)", name, path))
		} else {
			encrypted[name] = path
		}
	}
	c.decrypt(ctx, encrypted)
	c.files(v.Files)
	// A command that is not there fails the VM's every start; said here, it
	// is said before the VM that runs now is stopped. It is not run.
	for _, name := range slices.Sorted(maps.Keys(v.CredentialCommands)) {
		prog := v.CredentialCommands[name][0]
		what := fmt.Sprintf("the program of credential %q", name)
		msg := fmt.Sprintf("credential %q: %s is not a program that can be run", name, prog)
		info, err := os.Stat(prog)
		if err != nil {
			err = missing(err, msg)
		} else if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			err = errors.New(msg)
		}
		if err != nil {
			c.add(what, hint.Wrap(err, "check the path in inject.credential_commands"))
		} else if c.a.SafeProgram != nil {
			if err := c.a.SafeProgram(prog); err != nil {
				c.add(what, fmt.Errorf("credential %q: %w", name, err))
			}
		}
	}
}

// decrypt tries each encrypted file under the name it is for.
func (c *checks) decrypt(ctx context.Context, encrypted map[string]string) {
	for _, name := range slices.Sorted(maps.Keys(encrypted)) {
		what := fmt.Sprintf("that %s decrypts as %q", encrypted[name], name)
		if c.a.Decrypts == nil {
			continue
		}
		if c.a.Unprivileged {
			c.skip(what)
			continue
		}
		if err := c.a.Decrypts(ctx, name, encrypted[name]); err != nil {
			c.add(what, hint.Wrap(fmt.Errorf("%s does not decrypt as %q: %w", encrypted[name], name, err),
				"encrypt it on this host under that name: (umask 077; systemd-creds encrypt --name=%s --tpm2-pcrs= - %s)", name, encrypted[name]))
		}
	}
}

// envFiles never says what is in a file.
func (c *checks) envFiles(ctx context.Context, files map[string]string) {
	encrypted := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		path, what := files[name], "env_files."+name
		if err := plainFile(path, fmt.Sprintf("%s: %s is not a file that is there", what, path)); err != nil {
			c.add(what, hint.Wrap(err, "create it, or take the variable out of env_files"))
			continue
		}
		if resource.Encrypted(path) {
			encrypted[name] = path
			continue
		}
		content, err := os.ReadFile(path) //nolint:gosec // the spec names the file
		if err != nil {
			c.add(what, fmt.Errorf("%s: %w", what, err))
		} else if _, err := resource.EnvValue(name, content); err != nil {
			c.add(what, hint.New(fmt.Sprintf("%s: %s: %v", what, path, err),
				"write the variable's value alone in it, as text; a file of any kind goes in credentials"))
		}
	}
	c.decrypt(ctx, encrypted)
}

// files tries each of inject.files on its own, and then whether they fit.
func (c *checks) files(files map[string]string) {
	all := true
	for _, guest := range slices.Sorted(maps.Keys(files)) {
		if _, err := unit.TmpfilesLines(map[string]string{guest: files[guest]}); err != nil {
			c.add("inject.files "+guest, err)
			all = false
		}
	}
	if all && len(files) > 1 {
		_, err := unit.TmpfilesLines(files)
		c.add("inject.files", err)
	}
}

// missing is err, said as msg.
func missing(err error, msg string) error { return &said{msg: msg, err: err} }

type said struct {
	msg string
	err error
}

func (s *said) Error() string { return s.msg }
func (s *said) Unwrap() error { return s.err }

func plainFile(path, msg string) error {
	info, err := os.Stat(path)
	if err != nil {
		return missing(err, msg)
	}
	if !info.Mode().IsRegular() {
		return errors.New(msg)
	}
	return nil
}

func (a *Applier) checkData(act plan.Action) error {
	r := *act.Desired
	if r.VM.Data == 0 {
		return nil
	}
	path := a.path(resource.DataPath(r.Project, r.Name))
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		// Most likely unmounted storage: an empty disk made in its place would
		// be formatted and used by the guest.
		_, merr := os.Stat(a.path(resource.DataRecord(r.Project, r.Name)))
		if errors.Is(merr, fs.ErrPermission) {
			return merr
		}
		var had resource.VM
		if act.Existing != nil && json.Unmarshal([]byte(act.Existing.Spec), &had) != nil {
			had = resource.VM{}
		}
		if merr == nil || had.Data > 0 {
			return hint.Wrap(fmt.Errorf("the data disk %s is not there, and the VM had one", path),
				"if what holds it is not mounted, mount it; to give the VM a new, empty disk instead: (umask 077; truncate -s %d %s)", r.VM.Data, path)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return hint.Wrap(fmt.Errorf("%s is where the data disk goes and is not a plain file", path),
			"move it out of the way")
	}
	if have := uint64(info.Size()); have > r.VM.Data { //nolint:gosec // a file's size is not negative
		return hint.Wrap(fmt.Errorf("the data disk is %s and the spec asks for %s: a disk is never shrunk",
			config.Size(have), config.Size(r.VM.Data)),
			"set data to the size it has; or to start a new one, remove it and: (umask 077; truncate -s %d %s)", r.VM.Data, path)
	}
	return nil
}
