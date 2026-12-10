// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"

	"github.com/defrostediceman/spawnah/internal/config"
)

// PolicyDir holds one file per client.
const PolicyDir = "/etc/spawnah/api"

// Policy is what one client may do.
type Policy struct {
	// Name is the file's, less .toml.
	Name string  `toml:"-"`
	UID  *uint32 `toml:"uid"`
	// Namespaces is the prefix of the namespaces the client may use.
	Namespaces string `toml:"namespaces"`
	// ProjectPrefix starts the name of each project made for the client.
	ProjectPrefix string `toml:"project_prefix"`
	// Images are the repositories, each ending in "/", whose images the
	// client's VMs may use: spawnah installs an image by running it as root.
	Images []string `toml:"images"`
	// ImportDir is where ImportDisk reads from.
	ImportDir string   `toml:"import_dir"`
	Ceilings  Ceilings `toml:"ceilings"`
	// Capture lets the client capture its networks' traffic; without it,
	// it may not.
	Capture Capture `toml:"capture"`
}

// Capture bounds a client's captures of its networks.
type Capture struct {
	// MaxSeconds and MaxBytes bound each capture.
	MaxSeconds int         `toml:"max_seconds"`
	MaxBytes   config.Size `toml:"max_bytes"`
	// AtOnce is how many may run together, 1 if not given.
	AtOnce int `toml:"at_once"`
}

// MinCaptureBytes is pcap's own header: a capture of less has nothing.
const MinCaptureBytes = 24

// maxCaptureSeconds is a day.
const maxCaptureSeconds = 24 * 60 * 60

// maxCaptures is as many as the connections a user may hold.
const maxCaptures = 8

// Allowed reports whether the policy lets the client capture at all.
func (c Capture) Allowed() bool { return c.MaxSeconds > 0 }

// Slots is how many captures may run together.
func (c Capture) Slots() int { return max(c.AtOnce, 1) }

// Ceilings bound all of a client's namespaces together.
type Ceilings struct {
	VMs      int         `toml:"vms"`
	CPUs     int         `toml:"cpus"`
	Memory   config.Size `toml:"memory"`
	Disk     config.Size `toml:"disk"`
	Networks int         `toml:"networks"`
}

var (
	namespaceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	prefixRe    = regexp.MustCompile(`^[a-z]{1,4}$`)
	clientRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

// LoadPolicies reads every policy in dir. Each must be owner's, root in use,
// and writable by nobody else, as must dir.
func LoadPolicies(dir string, owner uint32) ([]Policy, error) {
	if err := ownedBy(dir, owner); err != nil {
		return nil, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.toml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	var out []Policy
	for _, path := range paths {
		if err := ownedBy(path, owner); err != nil {
			return nil, err
		}
		var p Policy
		md, err := toml.DecodeFile(path, &p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if keys := md.Undecoded(); len(keys) > 0 {
			return nil, fmt.Errorf("%s: unknown key %q", path, keys[0].String())
		}
		if md.IsDefined("capture") && p.Capture == (Capture{}) {
			return nil, fmt.Errorf("%s: capture: max_seconds and max_bytes are required", path)
		}
		p.Name = strings.TrimSuffix(filepath.Base(path), ".toml")
		if !clientRe.MatchString(p.Name) {
			return nil, fmt.Errorf("%s: name a client's file with a-z, 0-9, '_' and '-', starting with a letter or digit", path)
		}
		if err := p.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		for _, q := range out {
			switch {
			case *q.UID == *p.UID:
				return nil, fmt.Errorf("%s: uid %d has a policy already, %s", path, *p.UID, q.Name)
			case strings.HasPrefix(q.ProjectPrefix, p.ProjectPrefix) || strings.HasPrefix(p.ProjectPrefix, q.ProjectPrefix):
				return nil, fmt.Errorf("%s: project_prefix %q overlaps %s's %q", path, p.ProjectPrefix, q.Name, q.ProjectPrefix)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func (p *Policy) validate() error {
	var errs []error
	if p.UID == nil {
		errs = append(errs, errors.New("uid: required"))
	}
	if !prefixRe.MatchString(p.ProjectPrefix) {
		errs = append(errs, errors.New("project_prefix: 1 to 4 letters, a-z"))
	}
	if len(p.Images) == 0 {
		errs = append(errs, errors.New(`images: required, the repositories the client may use, such as "quay.io/fedora/"`))
	}
	for _, i := range p.Images {
		if !strings.HasSuffix(i, "/") || !imageRe.MatchString(i+"x") {
			errs = append(errs, fmt.Errorf("images: %q is not a registry, or a repository in one, ending in /", i))
		}
	}
	if p.ImportDir != "" && !filepath.IsAbs(p.ImportDir) {
		errs = append(errs, errors.New("import_dir: must be an absolute path"))
	}
	c := p.Ceilings
	if c.VMs <= 0 || c.CPUs <= 0 || c.Memory == 0 || c.Disk == 0 || c.Networks < 0 {
		errs = append(errs, errors.New("ceilings: vms, cpus, memory and disk are required, and networks may not be negative"))
	}
	if cp := p.Capture; cp != (Capture{}) {
		if cp.MaxSeconds < 1 || cp.MaxSeconds > maxCaptureSeconds {
			errs = append(errs, fmt.Errorf("capture: max_seconds is required, 1 to %d", maxCaptureSeconds))
		}
		if cp.MaxBytes < MinCaptureBytes || cp.MaxBytes > math.MaxInt64 {
			errs = append(errs, fmt.Errorf("capture: max_bytes is required, from %d", MinCaptureBytes))
		}
		if cp.AtOnce < 0 || cp.AtOnce > maxCaptures {
			errs = append(errs, fmt.Errorf("capture: at_once is 1 to %d if given", maxCaptures))
		}
	}
	return errors.Join(errs...)
}

func ownedBy(path string, owner uint32) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != owner || st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s: must be root's, and writable by nobody else", path)
	}
	return nil
}

// ForUID is the policy of the caller with that uid, if any.
func ForUID(policies []Policy, uid uint32) (Policy, bool) {
	i := slices.IndexFunc(policies, func(p Policy) bool { return *p.UID == uid })
	if i < 0 {
		return Policy{}, false
	}
	return policies[i], true
}

// AllowsImage reports whether the policy lets the client's VMs use ref.
func (p Policy) AllowsImage(ref string) bool {
	return slices.ContainsFunc(p.Images, func(prefix string) bool { return strings.HasPrefix(ref, prefix) })
}

// CheckNamespace refuses a namespace the policy does not give the client.
func (p Policy) CheckNamespace(ns string) error {
	if !namespaceRe.MatchString(ns) {
		return errors.New("a namespace is 1 to 64 of A-Z, a-z, 0-9, '.', '_' and '-', starting with a letter or digit")
	}
	if !strings.HasPrefix(ns, p.Namespaces) {
		return fmt.Errorf("namespace %q does not start with %q", ns, p.Namespaces)
	}
	return nil
}

// SpecError is a spec the API refuses.
type SpecError struct {
	// ID is the resource it is about, such as vm.r1, where there is one.
	ID      string
	Message string
	Hint    string
}

func (e *SpecError) Error() string { return e.Message }

// The keys a spec may have through the API: none names a host path or runs
// anything on the host. "*" is any name; "[]" is a list of tables.
var allowed = map[string][]string{
	"":             {"network", "vm"},
	"network":      {"*"},
	"network.*":    {"mode", "subnet", "isolate_guests", "default_route"},
	"vm":           {"*"},
	"vm.*":         {"image", "disk_import", "cpus", "memory", "disk", "networks", "autostart", "restart", "labels", "depends_on", "mac", "ip", "cards", "log_console", "agent_channel", "tpm", "secure_boot", "firmware", "ephemeral", "max_uptime", "healthy_status", "data", "install", "inject"},
	"vm.*.cards[]": {"network", "mac", "ip"},
	"vm.*.install": {"filesystem", "bootloader", "composefs", "kernel_args"},
	"vm.*.inject":  {"hostname", "root_ssh_keys", "console_autologin", "reboot_on_panic"},
	"vm.*.labels":  {"*"},
}

var (
	// A registry's image by name: no transport, such as oci-archive:, that
	// would have podman read a host path, and no image only root's podman has.
	imageRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+(:[0-9]{1,5})?/[a-z0-9]+([._/-][a-z0-9]+)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[a-f0-9]{64})?$`)
	sshKeyRe = regexp.MustCompile(`^(ssh-|ecdsa-|sk-)\S+ \S+`)
)

// Vet refuses a spec with a key that is not allowed through the API, an
// image that is not a registry's, or an SSH key that is not written out.
func Vet(spec map[string]any) error {
	return vet("", "", spec)
}

func vet(pattern, path string, v any) error {
	keys, listed := allowed[pattern]
	switch v := v.(type) {
	case nil:
		return &SpecError{ID: idOf(path), Message: fmt.Sprintf("%s: null; leave the key out instead", path)}
	case map[string]any:
		if !listed {
			return &SpecError{ID: idOf(path), Message: fmt.Sprintf("%s: not allowed through the API", path)}
		}
		for _, k := range sortedKeys(v) {
			sub, p := k, k
			if path != "" {
				p = path + "." + k
			}
			if slices.Contains(keys, "*") {
				sub = "*"
			} else if !slices.Contains(keys, k) {
				return &SpecError{ID: idOf(p), Message: fmt.Sprintf("%s: not allowed through the API", p),
					Hint: "a spec sent to the API may not name host paths, host bridges, credentials, containers or an auth_file"}
			}
			next := sub
			if pattern != "" {
				next = pattern + "." + sub
			}
			if err := vet(next, p, v[k]); err != nil {
				return err
			}
		}
	case []any:
		for i, e := range v {
			if _, table := e.(map[string]any); table {
				if err := vet(pattern+"[]", fmt.Sprintf("%s[%d]", path, i), e); err != nil {
					return err
				}
				continue
			}
			if err := vet(pattern, fmt.Sprintf("%s[%d]", path, i), e); err != nil {
				return err
			}
		}
	case string:
		switch {
		case strings.HasSuffix(pattern, ".image") && !imageRe.MatchString(v):
			return &SpecError{ID: idOf(path), Message: fmt.Sprintf("%s: %q is not an image in a registry", path, v),
				Hint: "name it in full, as quay.io/fedora/fedora-bootc:45"}
		case strings.HasSuffix(pattern, ".root_ssh_keys") && !sshKeyRe.MatchString(v):
			return &SpecError{ID: idOf(path), Message: fmt.Sprintf("%s: give the key itself, not a file", path)}
		}
	}
	return nil
}

func idOf(path string) string {
	parts := strings.SplitN(path, ".", 3)
	if len(parts) < 2 || (parts[0] != "vm" && parts[0] != "network") {
		return ""
	}
	return parts[0] + "." + parts[1]
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TOML is the spec as a spec file of project's.
func TOML(spec map[string]any, project string) (string, error) {
	m := map[string]any{}
	for k, v := range spec {
		m[k] = numbers(v)
	}
	m["project"] = project
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(m); err != nil {
		return "", err
	}
	return b.String(), nil
}

// numbers turns JSON's numbers into TOML's integers and floats.
func numbers(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = numbers(e)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = numbers(e)
		}
		return out
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		f, _ := v.Float64()
		return f
	}
	return v
}
