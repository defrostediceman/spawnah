// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package convert turns podman's kube YAML, as podman kube generate writes it
// and podman kube play takes it, into a spawnah spec. It reads only what it
// is given: nothing of the host, podman or the network.
package convert

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v3"

	"github.com/defrostediceman/spawnah/internal/config"
)

// VolumeDir is where the host directory of a podman volume, a
// PersistentVolumeClaim or a shared emptyDir is put: VolumeDir/PROJECT/NAME.
// It is outside spawnah's own /var/lib/spawnah, which destroy removes.
const VolumeDir = "/var/lib/spawnah-volumes"

// Header starts every spec convert writes.
const Header = `# Converted from podman kube YAML. Read the warnings printed with it: what
# has no equivalent is not here, and some of what is here behaves otherwise.
`

// Options are a conversion's choices.
type Options struct {
	// Project is the spec's project; empty is the first pod's name.
	Project string
}

// Result is a converted spec and what the user must know of it. Convert
// gives the warnings it has even with an error.
type Result struct {
	TOML     []byte
	Warnings []string
}

// ErrNothing is returned for input with no pod in it.
var ErrNothing = errors.New("nothing to convert: no Pod, Deployment, DaemonSet or Job with a container")

// spec and container are the spec as it is written: in this order, with
// what is unset left out.
type spec struct {
	Project    string               `toml:"project"`
	Containers map[string]container `toml:"container"`
}

type container struct {
	Image        string            `toml:"image"`
	Entrypoint   []string          `toml:"entrypoint,omitempty"`
	Command      []string          `toml:"command,omitempty"`
	Workdir      string            `toml:"workdir,omitempty"`
	User         string            `toml:"user,omitempty"`
	Env          map[string]string `toml:"env,omitempty"`
	Binds        []string          `toml:"binds,omitempty"`
	Capabilities []string          `toml:"capabilities,omitempty"`
	Memory       string            `toml:"memory,omitempty"`
	CPUs         float64           `toml:"cpus,omitzero"`
	Restart      string            `toml:"restart,omitempty"`
	Labels       map[string]string `toml:"labels,omitempty"`
}

// pod is a pod of the input, a Deployment's, DaemonSet's or Job's template
// included.
type pod struct {
	// who names it in warnings, such as "pod web" or "deployment web".
	who  string
	name string
	meta meta
	spec podSpec
}

type converter struct {
	project    string
	warnings   []string
	configMaps map[string]map[string]string
	// secrets are the keys of each Secret.
	secrets map[string][]string
	claims  map[string]string
	used    map[string]bool
	out     map[string]container
	// volumes are the host directories given out, each to what it is for,
	// such as "claim data" or "emptyDir web/cache".
	volumes map[string]string
	// ports are the containers listening on each port of the host, such as
	// 80/TCP.
	ports map[string][]string
	// generated is whether podman kube generate wrote the input, and
	// literals whether a container has an env value written in it.
	generated, literals bool
	// projectPod is the name of the pod the project is named after, if it
	// is.
	projectPod string
}

func (c *converter) warn(who, format string, args ...any) {
	c.warnings = append(c.warnings, who+": "+fmt.Sprintf(format, args...))
}

// Convert reads podman kube YAML, one or more documents, and writes the spec
// of its pods. Warnings say what is not converted, or behaves otherwise. An
// error is returned only for input that cannot be read or has no pod.
func Convert(data []byte, opts Options) (Result, error) {
	objs, err := decode(data)
	if err != nil {
		return Result{}, err
	}
	c := &converter{
		configMaps: map[string]map[string]string{},
		secrets:    map[string][]string{},
		claims:     map[string]string{},
		used:       map[string]bool{},
		out:        map[string]container{},
		volumes:    map[string]string{},
		ports:      map[string][]string{},
	}
	c.generated = bytes.HasPrefix(data, []byte(generatedBy)) || bytes.Contains(data, []byte("\n"+generatedBy))
	for _, o := range objs {
		for k := range o.Metadata.Annotations {
			c.generated = c.generated || podmanAnnotation(k)
		}
	}
	var pods []pod
	for _, o := range objs {
		p, err := c.object(o)
		if err != nil {
			return Result{Warnings: c.warnings}, fmt.Errorf("%s: %w", o.where, err)
		}
		pods = append(pods, p...)
	}
	for _, p := range pods {
		for k := range p.meta.Annotations {
			c.generated = c.generated || podmanAnnotation(k)
		}
	}
	if !slices.ContainsFunc(pods, func(p pod) bool { return len(p.spec.Containers) > 0 }) {
		return Result{Warnings: c.warnings}, ErrNothing
	}
	if err := c.setProject(opts.Project, pods); err != nil {
		return Result{Warnings: c.warnings}, err
	}
	if len(pods) > 1 {
		c.warn("input", "%d pods are converted into one project, %s, side by side", len(pods), c.project)
	}
	names := map[string]string{}
	for _, p := range pods {
		c.pod(p, names)
	}
	for _, port := range slices.Sorted(maps.Keys(c.ports)) {
		if who := c.ports[port]; len(who) > 1 {
			c.warn("input", "port %s: %s all listen on it, and on the host's network only one of them can", port, strings.Join(who, ", "))
		}
	}
	c.unused()
	if c.generated && c.literals {
		c.warn("input", "written by podman kube generate, which writes the value of each secret a container had as a plain env value: "+
			"any env value in the spec may be a secret, in plain text. Move each one to a file that env_files names, or to a credential if the container runs as root, or keep the spec where only root reads it")
	}

	var b bytes.Buffer
	b.WriteString(Header)
	b.WriteString("\n")
	var body bytes.Buffer
	enc := toml.NewEncoder(&body)
	enc.Indent = ""
	if err := enc.Encode(spec{Project: c.project, Containers: c.out}); err != nil {
		return Result{Warnings: c.warnings}, err
	}
	// The encoder heads the containers with a table of their own, which
	// says nothing, and puts no line between tables. A string it writes
	// has no line break in it, so each one that starts with "[" is a table.
	out := bytes.Replace(body.Bytes(), []byte("\n\n[container]\n"), []byte("\n"), 1)
	b.Write(bytes.ReplaceAll(bytes.TrimLeft(out, "\n"), []byte("\n["), []byte("\n\n[")))
	// What is written must be a spec spawnah takes.
	if _, err := config.Parse(b.String(), "/"); err != nil {
		return Result{Warnings: c.warnings}, fmt.Errorf("the spec convert made is not valid, which is a bug in convert: %w", err)
	}
	return Result{TOML: b.Bytes(), Warnings: c.warnings}, nil
}

// generatedBy starts a line of what podman kube generate writes.
const generatedBy = "# Created with podman-"

// podmanAnnotation is whether an annotation is one only podman kube generate
// writes. Its io.podman.annotations and bind-mount-options are podman kube
// play's own options too, written by hand as often.
func podmanAnnotation(k string) bool {
	return strings.HasPrefix(k, "io.kubernetes.cri-o.SandboxID/")
}

func decode(data []byte) ([]object, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var objs []object
	for i := 1; ; i++ {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("document %d: %w", i, err)
		}
		if len(n.Content) == 0 || n.Content[0].Tag == "!!null" {
			continue
		}
		more, err := unwrap(&n, "", fmt.Sprintf("document %d", i))
		if err != nil {
			return nil, err
		}
		objs = append(objs, more...)
	}
	return objs, nil
}

// unwrap is the object n holds or, for a List, such as kubectl and podman
// write for several objects, or a PodList, the objects it holds. kind is a
// typed list's, for its items that do not say theirs.
func unwrap(n *yaml.Node, kind, where string) ([]object, error) {
	var o object
	if err := n.Decode(&o); err != nil {
		return nil, fmt.Errorf("%s: %w", where, err)
	}
	o.where = where
	if o.Kind == "" {
		o.Kind = kind
	}
	if !strings.HasSuffix(o.Kind, "List") {
		return []object{o}, nil
	}
	var objs []object
	for i := range o.Items {
		more, err := unwrap(&o.Items[i], strings.TrimSuffix(o.Kind, "List"), fmt.Sprintf("%s, item %d", where, i+1))
		if err != nil {
			return nil, err
		}
		objs = append(objs, more...)
	}
	return objs, nil
}

// object takes in one document: the pods it holds, and the ConfigMaps,
// Secrets and claims they may use.
func (c *converter) object(o object) ([]pod, error) {
	kind := strings.ToLower(o.Kind)
	who := kind + " " + o.Metadata.Name
	if o.Kind == "" {
		who = "document"
	}
	// A pod with no name is given its kind's, so that its project and its
	// containers have one.
	switch o.Kind {
	case "Pod", "Deployment", "DaemonSet", "Job":
		if o.Metadata.Name == "" {
			o.Metadata.Name = kind
			c.warn(o.where, "a %s with no name: is named %s", o.Kind, kind)
			who = kind + " " + kind
		}
	}
	switch o.Kind {
	case "ConfigMap":
		data := map[string]string{}
		for k, v := range o.Data {
			data[k] = v
		}
		c.configMaps[o.Metadata.Name] = data
		if len(o.BinaryData) > 0 {
			c.warn(who, "binaryData %s: not converted: binary values cannot be environment variables", strings.Join(slices.Sorted(maps.Keys(o.BinaryData)), ", "))
		}
		return nil, nil
	case "Secret":
		var keys []string
		for k := range o.Data {
			keys = append(keys, k)
		}
		for k := range o.StringData {
			if !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		c.secrets[o.Metadata.Name] = keys
		return nil, nil
	case "PersistentVolumeClaim":
		var s pvcSpec
		if err := o.Spec.Decode(&s); err != nil && !o.Spec.IsZero() {
			return nil, fmt.Errorf("%s: %w", who, err)
		}
		c.claims[o.Metadata.Name] = s.Resources.Requests["storage"]
		return nil, nil
	case "Pod":
		var s podSpec
		if err := o.Spec.Decode(&s); err != nil {
			return nil, fmt.Errorf("%s: %w", who, err)
		}
		c.extra(who, "", o.Rest)
		return []pod{{who: who, name: o.Metadata.Name, meta: o.Metadata, spec: s}}, nil
	case "Deployment", "DaemonSet", "Job":
		var s workloadSpec
		if err := o.Spec.Decode(&s); err != nil {
			return nil, fmt.Errorf("%s: %w", who, err)
		}
		c.extra(who, "", o.Rest)
		c.metaExtra(who, o.Metadata)
		if s.Replicas != nil && *s.Replicas > 1 {
			c.warn(who, "replicas %d: one of each container is converted, as podman kube play runs one", *s.Replicas)
		}
		c.extra(who, "spec.", s.Rest)
		c.extra(who, "spec.template.", s.Template.Rest)
		m := s.Template.Metadata
		// The workload's own labels are the pod's too, under its template's.
		labels := map[string]string{}
		for k, v := range o.Metadata.Labels {
			labels[k] = v
		}
		for k, v := range m.Labels {
			labels[k] = v
		}
		m.Labels, m.Name = labels, o.Metadata.Name
		return []pod{{who: who, name: o.Metadata.Name, meta: m, spec: s.Template.Spec}}, nil
	}
	if o.Kind == "" {
		c.warn(who, "no kind: not converted")
	} else {
		c.warn(who, "not converted: convert reads Pod, Deployment, DaemonSet, Job, ConfigMap, Secret and PersistentVolumeClaim")
	}
	return nil, nil
}

// setProject is the project's name: the one given, or the first pod's made
// into one.
func (c *converter) setProject(given string, pods []pod) error {
	if given != "" {
		if !config.ValidProject(given) || given == "images" {
			return fmt.Errorf("--project %q: a-z and 0-9, starting with a letter, at most 24 characters, and not \"images\"", given)
		}
		c.project = given
		return nil
	}
	c.projectPod = pods[0].name
	name := pods[0].name
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	p := b.String()
	if p == "" || p[0] < 'a' {
		p = "pod" + p
	}
	if len(p) > 24 {
		p = p[:24]
	}
	if p == "images" {
		p = "imagespod"
	}
	if p != name {
		c.warn(pods[0].who, "the project is %s, as a project's name has only a-z and 0-9; --project names another", p)
	}
	c.project = p
	return nil
}

// wantedName is the name a container of pod p would have, before it is made
// into one spawnah takes. spawnah's machine is PROJECT-NAME, so in the pod
// whose name the project has, it is the container's own; in another pod, or
// with --project, POD-CONTAINER, as podman kube play names it. podman kube
// generate writes a container podman kube play made as POD-CONTAINER
// already: that pod's name is never put there twice.
func (c *converter) wantedName(p pod, name string) string {
	prefix := strings.ToLower(p.name) + "-"
	has := strings.HasPrefix(strings.ToLower(name), prefix) && len(name) > len(prefix)
	if p.name == c.projectPod {
		if has && c.generated {
			return name[len(prefix):]
		}
		return name
	}
	if has {
		return name
	}
	return p.name + "-" + name
}

func ordinal(n int) string {
	if n <= 10 {
		return []string{"", "first", "second", "third", "fourth", "fifth", "sixth", "seventh", "eighth", "ninth", "tenth"}[n]
	}
	return strconv.Itoa(n) + "th"
}

// cleanName is whole made into a name spawnah takes. One that had to be
// shortened ends in a hash of the whole, so it is the same every time.
func cleanName(whole string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(whole) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteRune('-')
			dash = true
		}
	}
	n := strings.Trim(b.String(), "-")
	if n == "" || n[0] < 'a' {
		n = strings.TrimRight("c-"+n, "-")
	}
	if len(n) > 24 {
		sum := sha256.Sum256([]byte(whole))
		n = strings.TrimRight(n[:17], "-") + "-" + hex.EncodeToString(sum[:3])
	}
	return n
}

func (c *converter) pod(p pod, names map[string]string) {
	c.metaExtra(p.who, p.meta)
	s := p.spec
	c.extra(p.who, "spec.", s.Rest)
	c.extra(p.who, "spec.securityContext.", s.SecurityContext.Rest)
	for _, ic := range s.InitContainers {
		c.warn(p.who, "init container %s: not converted: spawnah runs no init containers; run it by hand before the first start, or as a container of its own", ic.Name)
	}
	restart := ""
	switch s.RestartPolicy {
	case "":
	case "Always":
		restart = "always"
	case "OnFailure":
		restart = "on-failure"
	case "Never":
		restart = "never"
	default:
		c.warn(p.who, "restartPolicy %q: not converted; want Always, OnFailure or Never", s.RestartPolicy)
	}
	var labels map[string]string
	for _, k := range slices.Sorted(maps.Keys(p.meta.Labels)) {
		if v := p.meta.Labels[k]; config.ValidLabel(k, v) {
			if labels == nil {
				labels = map[string]string{}
			}
			labels[k] = v
		} else {
			c.warn(p.who, "label %s=%s: not converted: a spawnah label's key is a-z, 0-9, \"_\", \".\" and \"-\", and its value 1 to 63 of those and A-Z", k, v)
		}
	}
	vols := map[string]volume{}
	users := map[string][]string{}
	for _, v := range s.Volumes {
		vols[v.Name] = v
	}
	for _, ct := range s.Containers {
		for _, m := range ct.VolumeMounts {
			if !slices.Contains(users[m.Name], ct.Name) {
				users[m.Name] = append(users[m.Name], ct.Name)
			}
		}
	}
	for _, v := range s.Volumes {
		if len(users[v.Name]) == 0 {
			c.warn(p.who, "volume %s: no container mounts it; not converted", v.Name)
		}
		c.volumeExtra(p.who, v)
	}
	if len(s.Containers) > 0 {
		how := "shared the pod's"
		if s.HostNetwork {
			how = "had with hostNetwork"
		}
		c.warn(p.who, "its containers are on the host's network, as they %s, with no networks: localhost still reaches one from another, and every port they listen on is reachable from the host, and from wherever can reach the host", how)
	}
	for i, kc := range s.Containers {
		if kc.Name == "" {
			kc.Name = fmt.Sprintf("container%d", i+1)
			c.warn(p.who, "the %s container has no name: is named %s", ordinal(i+1), kc.Name)
		}
		want := c.wantedName(p, kc.Name)
		name := cleanName(want)
		if prev, ok := names[name]; ok {
			// A name of its own, ending in a hash of what it is and how many
			// tries it took, so two containers of one name get two.
			base := name
			for i := 0; names[name] != ""; i++ {
				sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", p.who, kc.Name, i)))
				name = strings.TrimRight(base[:min(len(base), 15)], "-") + "-" + hex.EncodeToString(sum[:4])
			}
			c.warn(p.who, "container %s: is container.%s, as %s has the name it would have had", kc.Name, name, prev)
		} else if name != want {
			c.warn(p.who, "container %s: is container.%s, as %s is not a name spawnah takes", kc.Name, name, want)
		}
		names[name] = p.who + "/" + kc.Name
		ct, ok := c.container(p, kc, name, vols, users)
		if !ok {
			continue
		}
		ct.Restart = restart
		if labels != nil {
			ct.Labels = map[string]string{}
			for k, v := range labels {
				ct.Labels[k] = v
			}
		}
		c.out[name] = ct
	}
}

func (c *converter) metaExtra(who string, m meta) {
	c.extra(who, "metadata.", m.Rest)
	for _, k := range slices.Sorted(maps.Keys(m.Annotations)) {
		// podman's record of the pod it made the container in.
		if strings.HasPrefix(k, "io.kubernetes.cri-o.SandboxID/") {
			continue
		}
		if strings.HasPrefix(k, "bind-mount-options") {
			c.bindOptions(who, m.Annotations[k])
			continue
		}
		c.warn(who, "annotation %s: not converted, as spawnah has no equivalent", k)
	}
}

// bindOptions warns of what podman did to a bind's host path, as
// bind-mount-options records it: HOST:OPTION,OPTION. Options that change only
// the mount, such as ro, say nothing: the bind has what spawnah takes.
func (c *converter) bindOptions(who, value string) {
	i := strings.LastIndex(value, ":")
	if i < 0 {
		return
	}
	host, opts := value[:i], strings.Split(value[i+1:], ",")
	for _, o := range opts {
		switch o {
		case "z", "Z":
			c.warn(who, "the bind of %s had :%s, by which podman relabelled it for SELinux: spawnah relabels nothing, so it must have a label the container may use already", host, o)
		case "U":
			c.warn(who, "the bind of %s had :U, by which podman gave it to the container's user: spawnah chowns nothing, so give it to that user", host)
		}
	}
}

// reasons say why a field is left out, where there is more to say than that
// spawnah has no equivalent.
var reasons = map[string]string{
	"hostPID":   "a container has processes of its own only",
	"hostIPC":   "a container has IPC of its own only",
	"hostUsers": "a container's users are always mapped onto an unprivileged range of the host's",
	"allowPrivilegeEscalation": "nspawn does not stop a container's programs from gaining privileges, by setuid or file capabilities, " +
		"within what the container has",
	"readOnlyRootFilesystem": "a container can always write over its image, into a layer of its own in memory",
	"livenessProbe":          "spawnah runs no probes; restart says when a container that stops is started again",
	"readinessProbe":         "spawnah runs no probes",
	"startupProbe":           "spawnah runs no probes",
	"lifecycle":              "spawnah runs no hooks",
	"imagePullPolicy": "spawnah pulls an image it does not have, and looks a tag up again at each plan, up and refresh; " +
		"an image that has moved restarts the container",
	"stdin":         "the program has no terminal; spawnah exec -it gives one",
	"tty":           "the program has no terminal; spawnah exec -it gives one",
	"volumeDevices": "devices are not passed into containers yet",
	"dnsPolicy":     "a container on the host's network uses the host's DNS",
	"dnsConfig":     "a container on the host's network uses the host's DNS",
	"hostAliases":   "a container on the host's network has the host's /etc/hosts",
	"hostname":      "a container's hostname is its machine's name",
}

// extra warns of each field convert does not read: none has an equivalent.
// An empty one, or one with a value a spawnah container has anyway, such as
// false for tty, says nothing, and is left out silently.
func (c *converter) extra(who, prefix string, rest map[string]any) {
	for _, k := range slices.Sorted(maps.Keys(rest)) {
		v := rest[k]
		if d, ok := metDefaults[k]; ok && d == v || empty(v) {
			continue
		}
		at := prefix + k
		if b, ok := v.(bool); ok {
			at += " " + strconv.FormatBool(b)
		}
		if r, ok := reasons[k]; ok {
			c.warn(who, "%s: not converted: %s", at, r)
		} else {
			c.warn(who, "%s: not converted, as spawnah has no equivalent", at)
		}
	}
}

// metDefaults are the values of fields that a spawnah container has anyway:
// Kubernetes' defaults, which say nothing.
var metDefaults = map[string]any{
	"stdin": false, "stdinOnce": false, "tty": false,
	"hostPID": false, "hostIPC": false, "shareProcessNamespace": false,
	// A container's users are always its own, mapped onto the host's.
	"hostUsers": false,
	// It can write over the image, into a layer of its own.
	"readOnlyRootFilesystem": false,
	"runAsNonRoot":           false,
	// It has no service account and no services' variables.
	"automountServiceAccountToken": false, "enableServiceLinks": false,
	// Its hostname is its machine's name, not a domain's.
	"setHostnameAsFQDN": false,
	// Its /proc is masked as a container's is.
	"procMount": "Default",
}

func empty(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return false
}

func (c *converter) volumeExtra(who string, v volume) {
	at := "volume " + v.Name + ": "
	c.extra(who, at, v.Rest)
	if v.HostPath != nil {
		c.extra(who, at+"hostPath.", v.HostPath.Rest)
	}
	if v.PersistentVolumeClaim != nil {
		c.extra(who, at+"persistentVolumeClaim.", v.PersistentVolumeClaim.Rest)
	}
	if v.EmptyDir != nil {
		c.extra(who, at+"emptyDir.", v.EmptyDir.Rest)
		if v.EmptyDir.SizeLimit != "" {
			c.warn(who, "volume %s: emptyDir.sizeLimit: not converted: spawnah limits no directory's size", v.Name)
		}
	}
}

// container converts one container. ok is false for one that cannot be
// converted at all.
func (c *converter) container(p pod, kc kubeContainer, name string, vols map[string]volume, users map[string][]string) (ct container, ok bool) {
	who := p.who + ", container " + kc.Name
	switch {
	case kc.Image == "":
		c.warn(who, "no image: not converted")
		return ct, false
	case strings.ContainsAny(kc.Image, " \t\n") || strings.HasPrefix(kc.Image, "-"):
		c.warn(who, "image %q: not an image reference; not converted", kc.Image)
		return ct, false
	}
	ct.Image = kc.Image
	if shortName(kc.Image) {
		c.warn(who, "image %s: a short name, which podman on the host resolves through its registries.conf; write it in full, such as docker.io/library/%s", kc.Image, kc.Image)
	}
	c.extra(who, "", kc.Rest)

	var unknown map[string]string
	ct.Env, unknown = c.env(who, kc)
	// Kubernetes' command is the entrypoint, and drops the image's command
	// as spawnah's entrypoint does; its args are the command. An empty list
	// is the same as none in both. $(NAME) in either is the container's env
	// variable's value, as podman kube play has it; podman kube generate
	// writes them as podman expanded them, so they are not expanded again.
	if !c.generated {
		kc.Command = c.expandAll(who, "command", kc.Command, ct.Env, unknown)
		kc.Args = c.expandAll(who, "args", kc.Args, ct.Env, unknown)
	}
	if len(kc.Command) > 0 {
		if why := badWords(kc.Command); why == "" {
			ct.Entrypoint = kc.Command
		} else {
			c.warn(who, "command: not converted: %s", why)
		}
	}
	if len(kc.Args) > 0 {
		if why := badWords(kc.Args); why == "" {
			ct.Command = kc.Args
		} else {
			c.warn(who, "args: not converted: %s", why)
		}
	}
	if kc.WorkingDir != "" {
		if wd := cleanAbs(kc.WorkingDir); config.ValidBindPath(wd) {
			ct.Workdir = wd
		} else {
			c.warn(who, "workingDir %q: not converted: spawnah takes a full path, of ASCII with no space or any of %s", kc.WorkingDir, refused)
		}
	}
	c.user(who, p.spec.SecurityContext, kc.SecurityContext, &ct)
	ct.Capabilities = c.capabilities(who, kc.SecurityContext)
	c.resources(who, kc.Resources, &ct)
	c.portWarnings(who, name, kc.Ports)
	ct.Binds = c.binds(p, who, kc, vols, users)
	return ct, true
}

// shortName is whether an image is named without its registry, as nginx.
func shortName(image string) bool {
	first, _, found := strings.Cut(image, "/")
	return !found || !strings.ContainsAny(first, ".:") && first != "localhost"
}

// badWords says what spawnah refuses in a command's words, or is "".
func badWords(args []string) string {
	for _, a := range args {
		if !config.ValidArg(a) {
			return "a word has a line break or another control character, which a unit file cannot hold; write it on one line"
		}
	}
	if args[0] == "" {
		return "its first word is empty, and spawnah takes no empty program, nor an empty first argument after the image's entrypoint"
	}
	return ""
}

// secretLike are parts of the names of variables whose values are likely
// secret: PASS for PASSWORD and PASSWD, CONN for a connection string, DSN
// for a database's.
var secretLike = []string{"PASS", "SECRET", "TOKEN", "_KEY", "AUTH", "CREDENTIAL", "DSN", "CONN"}

// looksSecret is whether an env variable's name is one a secret is likely to
// have.
func looksSecret(name string) bool {
	n := strings.ToUpper(name)
	if n == "KEY" || strings.HasPrefix(n, "KEY_") {
		return true
	}
	return slices.ContainsFunc(secretLike, func(s string) bool { return strings.Contains(n, s) })
}

// env is a container's environment, and the names of the variables it has
// whose values convert does not know, with what each is.
func (c *converter) env(who string, kc kubeContainer) (map[string]string, map[string]string) {
	env, unknown := map[string]string{}, map[string]string{}
	// Each source replaces what came before it, whether or not its value
	// can be converted: a value refused leaves no earlier one in its place.
	set := func(name, value, from string) {
		delete(unknown, name)
		if !config.ValidEnv(name, value) {
			c.warn(who, "env %s%s: not converted: a name is letters, digits and \"_\", and a value has no line break or other control character", name, from)
			delete(env, name)
			unknown[name] = "a value convert refused"
			return
		}
		env[name] = value
	}
	// envFrom first: env's own entries win, as in Kubernetes.
	for _, ef := range kc.EnvFrom {
		c.extra(who, "envFrom: ", ef.Rest)
		switch {
		case ef.ConfigMapRef != nil:
			cm, ok := c.configMaps[ef.ConfigMapRef.Name]
			c.used["ConfigMap/"+ef.ConfigMapRef.Name] = true
			if !ok {
				c.warn(who, "envFrom ConfigMap %s: not in the input; its variables are not converted", ef.ConfigMapRef.Name)
				if len(env) > 0 {
					c.warn(who, "envFrom ConfigMap %s: any of the variables before it that it sets would take its value, not the one converted", ef.ConfigMapRef.Name)
				}
				unknown["*"] = orList(unknown["*"], "ConfigMap "+ef.ConfigMapRef.Name)
				continue
			}
			for _, k := range slices.Sorted(maps.Keys(cm)) {
				set(ef.Prefix+k, cm[k], " (ConfigMap "+ef.ConfigMapRef.Name+")")
			}
		case ef.SecretRef != nil:
			name := ef.SecretRef.Name
			c.used["Secret/"+name] = true
			c.secretWarning(who, "envFrom", name, "")
			keys, known := c.secrets[name]
			for _, k := range keys {
				delete(env, ef.Prefix+k)
				unknown[ef.Prefix+k] = "the value of Secret " + name + ", which is not converted"
			}
			if !known {
				if len(env) > 0 {
					c.warn(who, "envFrom Secret %s: not in the input; any of the variables before it that it sets would take its value, not the one converted", name)
				}
				unknown["*"] = orList(unknown["*"], "Secret "+name)
			}
		}
	}
	for _, e := range kc.Env {
		c.extra(who, "env "+e.Name+": ", e.Rest)
		if e.ValueFrom == nil {
			// podman kube play does not expand $(NAME) in a value, as
			// Kubernetes does: it is written as it is.
			if !c.generated {
				if _, missing := expand(e.Value, nil); len(missing) > 0 {
					c.warn(who, "env %s: $(%s) is left as it is written, as podman kube play leaves it; Kubernetes would put the value of the variable before it there",
						e.Name, strings.Join(missing, "), $("))
				}
			}
			set(e.Name, e.Value, "")
			c.literals = c.literals || e.Value != ""
			continue
		}
		vf := e.ValueFrom
		switch {
		case vf.ConfigMapKeyRef != nil:
			r := vf.ConfigMapKeyRef
			c.used["ConfigMap/"+r.Name] = true
			cm, ok := c.configMaps[r.Name]
			value, has := cm[r.Key]
			switch {
			case !ok:
				c.warn(who, "env %s: ConfigMap %s is not in the input; not converted", e.Name, r.Name)
				delete(env, e.Name)
				unknown[e.Name] = "the value of ConfigMap " + r.Name + ", which is not in the input"
			case !has:
				c.warn(who, "env %s: ConfigMap %s has no key %s; not converted", e.Name, r.Name, r.Key)
				delete(env, e.Name)
				unknown[e.Name] = "a key ConfigMap " + r.Name + " does not have"
			default:
				set(e.Name, value, " (ConfigMap "+r.Name+")")
			}
		case vf.SecretKeyRef != nil:
			c.used["Secret/"+vf.SecretKeyRef.Name] = true
			c.secretWarning(who, "env "+e.Name, vf.SecretKeyRef.Name, vf.SecretKeyRef.Key)
			delete(env, e.Name)
			unknown[e.Name] = "the value of Secret " + vf.SecretKeyRef.Name + ", which is not converted"
		default:
			c.warn(who, "env %s: valueFrom %s: not converted, as spawnah has no equivalent", e.Name, strings.Join(slices.Sorted(maps.Keys(vf.Rest)), ", "))
			delete(env, e.Name)
			unknown[e.Name] = "a valueFrom that is not converted"
		}
	}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if looksSecret(name) {
			c.warn(who, "env %s: looks like a secret, and is in the spec as it was in the YAML, in plain text; env_files keeps it out: put the value in a file on the host and write env_files = { %s = \"/path/of/the/file\" } in its place", name, name)
		}
	}
	if len(env) == 0 {
		return nil, unknown
	}
	return env, unknown
}

// expandAll is expand for each word of a command, warning of what it could
// not expand.
func (c *converter) expandAll(who, at string, args []string, env, unknown map[string]string) []string {
	var out []string
	for _, a := range args {
		x, missing := expand(a, env)
		c.unexpanded(who, at, missing, unknown)
		out = append(out, x)
	}
	return out
}

func (c *converter) unexpanded(who, at string, missing []string, unknown map[string]string) {
	for _, name := range missing {
		why, ok := unknown[name]
		switch {
		case ok:
			c.warn(who, "%s: $(%s) is left as it is written, as it is %s: write the value in by hand", at, name, why)
		case unknown["*"] != "":
			c.warn(who, "%s: $(%s) is left as it is written: the container has no such env variable, unless it is one of those of %s, not in the input and not converted",
				at, name, unknown["*"])
		default:
			c.warn(who, "%s: $(%s) is left as it is written, as podman leaves it, as the container has no such env variable", at, name)
		}
	}
}

// expand replaces each $(NAME) in s with the value of env variable NAME, and
// $$ with $, as podman kube play does in a command and its args. A $(NAME) of a variable
// that is not in env is left as it is, and named in missing.
func expand(s string, env map[string]string) (string, []string) {
	var b strings.Builder
	var missing []string
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch next := s[i+1]; next {
		case '$':
			b.WriteByte('$')
			i++
		case '(':
			end := strings.IndexByte(s[i+2:], ')')
			if end < 0 {
				b.WriteString("$(")
				i++
				continue
			}
			name := s[i+2 : i+2+end]
			if v, ok := env[name]; ok {
				b.WriteString(v)
			} else {
				b.WriteString("$(" + name + ")")
				if !slices.Contains(missing, name) {
					missing = append(missing, name)
				}
			}
			i += 2 + end
		default:
			b.WriteByte('$')
			b.WriteByte(next)
			i++
		}
	}
	return b.String(), missing
}

func (c *converter) secretWarning(who, at, secret, key string) {
	what := "key " + key
	if key == "" {
		keys, ok := c.secrets[secret]
		switch {
		case !ok:
			what = "not in the input, so its variables are not known"
		case len(keys) == 0:
			// Nothing in it, so nothing is lost.
			return
		default:
			what = "its keys " + strings.Join(keys, ", ")
		}
	}
	c.warn(who, "%s: Secret %s, %s: not converted, as a secret is never written into the spec; put each value in a file on the host, and name the file by the variable in the container's env_files", at, secret, what)
}

func (c *converter) user(who string, ps podSecurity, sc security, ct *container) {
	uid, gid := ps.RunAsUser, ps.RunAsGroup
	if sc.RunAsUser != nil {
		uid = sc.RunAsUser
	}
	if sc.RunAsGroup != nil {
		gid = sc.RunAsGroup
	}
	if uid != nil {
		switch {
		case *uid == 0:
			ct.User = "root"
		case *uid > 0 && config.ValidUser(strconv.FormatInt(*uid, 10)):
			ct.User = strconv.FormatInt(*uid, 10)
			c.warn(who, "user %s: nspawn looks the user up with the image's own getent, so it must be in the image's /etc/passwd, and the image must have getent", ct.User)
		default:
			c.warn(who, "runAsUser %d: not converted: not a user's number", *uid)
		}
	}
	if gid != nil {
		c.warn(who, "runAsGroup %d: not converted: spawnah takes a user only, whose group is the one the image's /etc/passwd gives it", *gid)
	}
}

func (c *converter) capabilities(who string, sc security) []string {
	c.extra(who, "securityContext.", sc.Rest)
	c.extra(who, "securityContext.capabilities.", sc.Capabilities.Rest)
	if sc.Privileged != nil && *sc.Privileged {
		c.warn(who, "privileged: not converted: a spawnah container is never privileged; give it the capabilities it needs")
	}
	if len(sc.Capabilities.Drop) > 0 {
		c.warn(who, "capabilities.drop %s: not converted: a container has nspawn's own set and those added, and none can be taken away", strings.Join(sc.Capabilities.Drop, ", "))
	}
	var caps []string
	for _, a := range sc.Capabilities.Add {
		if strings.EqualFold(a, "ALL") {
			c.warn(who, "capabilities.add ALL: not converted: a spawnah container is given capabilities by name; list the ones it needs")
			continue
		}
		cp := strings.ToUpper(a)
		if !strings.HasPrefix(cp, "CAP_") {
			cp = "CAP_" + cp
		}
		switch {
		case !config.ValidCapability(cp):
			c.warn(who, "capabilities.add %s: not converted: not a capability's name", a)
		case !slices.Contains(caps, cp):
			caps = append(caps, cp)
		}
	}
	return caps
}

func (c *converter) resources(who string, r resources, ct *container) {
	c.extra(who, "resources.", r.Rest)
	if len(r.Requests) > 0 {
		c.warn(who, "resources.requests %s: ignored: spawnah sets limits only", strings.Join(slices.Sorted(maps.Keys(r.Requests)), ", "))
	}
	for _, k := range slices.Sorted(maps.Keys(r.Limits)) {
		v := r.Limits[k]
		switch k {
		case "memory":
			n, err := parseQuantity(v)
			if err != nil || n <= 0 {
				c.warn(who, "resources.limits.memory %q: not converted: not a quantity", v)
				continue
			}
			// Past this a float has no integer that it is.
			if n >= 1<<62 {
				c.warn(who, "resources.limits.memory %s: not converted: more than 4E, which no host has", v)
				continue
			}
			size := config.Size(n)
			if n != float64(size) {
				size++
			}
			if size < 16*config.MiB {
				c.warn(who, "resources.limits.memory %s: is 16M, the least spawnah allows", v)
				size = 16 * config.MiB
			}
			ct.Memory = size.String()
		case "cpu":
			n, err := parseQuantity(v)
			if err != nil || n <= 0 {
				c.warn(who, "resources.limits.cpu %q: not converted: not a quantity", v)
				continue
			}
			switch {
			case n < 0.01:
				c.warn(who, "resources.limits.cpu %s: is 0.01, the least spawnah allows", v)
				n = 0.01
			case n > 1024:
				c.warn(who, "resources.limits.cpu %s: is 1024, the most spawnah allows", v)
				n = 1024
			}
			ct.CPUs = n
		default:
			c.warn(who, "resources.limits.%s: not converted: spawnah limits memory and cpu only", k)
		}
	}
}

func (c *converter) portWarnings(who, name string, ports []port) {
	for _, p := range ports {
		c.extra(who, fmt.Sprintf("port %d: ", p.ContainerPort), p.Rest)
		if p.ContainerPort <= 0 {
			continue
		}
		if p.ContainerPort < 1024 {
			c.warn(who, "port %d: on the host's network a container cannot listen on a port below 1024; have it listen on another, or give it a network of the spec's, and there ports to be reached on from outside", p.ContainerPort)
		}
		if p.HostPort != 0 && p.HostPort != p.ContainerPort {
			c.warn(who, "hostPort %d: not converted: on the host's network it is reached on its own port, %d%s", p.HostPort, p.ContainerPort, publishing(p))
		}
		if p.HostIP != "" {
			c.warn(who, "port %d: hostIP %s: not converted: it listens on what its program chooses", p.ContainerPort, p.HostIP)
		}
		proto := strings.ToUpper(p.Protocol)
		if proto == "" {
			proto = "TCP"
		}
		key := fmt.Sprintf("%d/%s", p.ContainerPort, proto)
		if !slices.Contains(c.ports[key], name) {
			c.ports[key] = append(c.ports[key], name)
		}
	}
}

// publishing says what publishes a hostPort, if spawnah can.
func publishing(p port) string {
	proto, addr := strings.ToLower(p.Protocol), ""
	if proto == "" {
		proto = "tcp"
	}
	if p.HostIP != "" {
		addr = p.HostIP + ":"
	}
	spec, err := config.ParsePort(fmt.Sprintf("%s%d:%d/%s", addr, p.HostPort, p.ContainerPort, proto))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("; to have it on %d, give it a nat network of the spec's, an ip there and ports = [%q]", p.HostPort, spec)
}

// cleanAbs is a full path as Kubernetes and podman take it, with a "/" at
// its end or "//" in it: as spawnah takes it, without. Any other, one with
// "." or ".." in it too, which Kubernetes refuses and a symlink would make
// mean something else, is as it is, to be refused.
func cleanAbs(p string) string {
	if !strings.HasPrefix(p, "/") || slices.ContainsFunc(strings.Split(p, "/"), func(e string) bool { return e == "." || e == ".." }) {
		return p
	}
	return path.Clean(p)
}

// binds turns a container's volume mounts into binds of the host's paths.
func (c *converter) binds(p pod, who string, kc kubeContainer, vols map[string]volume, users map[string][]string) []string {
	var binds, targets []string
	for _, m := range kc.VolumeMounts {
		at := "volume " + m.Name + " at " + m.MountPath
		c.extra(who, at+": ", m.Rest)
		v, ok := vols[m.Name]
		if !ok {
			c.warn(who, "%s: the pod has no such volume; not converted", at)
			continue
		}
		host, ro := "", m.ReadOnly
		switch {
		case v.HostPath != nil:
			switch v.HostPath.Type {
			case "CharDevice", "BlockDevice":
				c.warn(who, "%s: a device: not converted, as devices are not passed into containers yet", at)
				continue
			case "DirectoryOrCreate", "FileOrCreate":
				c.warn(who, "%s: %s is not made by spawnah: make it on the host", at, v.HostPath.Path)
			}
			host = cleanAbs(v.HostPath.Path)
		case v.PersistentVolumeClaim != nil:
			cl := v.PersistentVolumeClaim.ClaimName
			c.used["PersistentVolumeClaim/"+cl] = true
			ro = ro || v.PersistentVolumeClaim.ReadOnly
			if !safeName(cl) {
				c.warn(who, "%s: claim %q is not a name a directory can have; not converted", at, cl)
				continue
			}
			var first bool
			host, first = c.volumeDir(p.who, cl, "claim "+cl)
			if first {
				size := ""
				if s := c.claims[cl]; s != "" {
					size = " It has no size, as the claim's " + s + " was."
				}
				c.warn(p.who, "volume %s (podman volume or claim %s): is the host directory %s, which spawnah does not make: make it, and give it to the user the container runs as.%s "+
					"podman kept the volume's data in /var/lib/containers/storage/volumes/%s/_data as root, or under ~/.local/share/containers/storage/volumes/ as a user, as \"podman volume inspect %s\" says: "+
					"copying it there, its owners kept, is yours to do. A file of user N on the host is user N's in the container, and a rootless podman's files are another number on the host",
					m.Name, cl, host, size, cl, cl)
			}
		case v.EmptyDir != nil:
			if len(users[m.Name]) < 2 {
				c.warn(who, "%s: an emptyDir: not converted, as what the container writes there goes into its own layer, in memory, which goes when it stops; the directory is there only if the image has it", at)
				continue
			}
			var first bool
			host, first = c.volumeDir(p.who, cleanName(p.name+"-"+m.Name), "emptyDir "+p.name+"/"+m.Name)
			if first {
				memory := ""
				if v.EmptyDir.Medium == "Memory" {
					memory = ". It was in memory, and is on the host's disk now: make it a tmpfs on the host if it must stay in memory"
				}
				c.warn(p.who, "volume %s: an emptyDir that %s share: is the host directory %s, which spawnah does not make: make it, and give it to the user the containers run as. Unlike an emptyDir, it keeps what is in it when they stop%s",
					m.Name, strings.Join(users[m.Name], " and "), host, memory)
			}
		case v.ConfigMap != nil:
			c.used["ConfigMap/"+v.ConfigMap.Name] = true
			c.warn(who, "%s: ConfigMap %s's files: not converted: put them in files on the host and bind them", at, v.ConfigMap.Name)
			continue
		case v.Secret != nil:
			c.used["Secret/"+v.Secret.SecretName] = true
			c.warn(who, "%s: Secret %s's files: not converted, as a secret is never written into the spec: put each in a file on the host, and name it in the container's credentials if it runs as root, or else in its env_files", at, v.Secret.SecretName)
			continue
		default:
			c.warn(who, "%s: a volume of a kind spawnah has no equivalent of; not converted", at)
			continue
		}
		if m.SubPath != "" {
			sub := path.Clean(m.SubPath)
			if path.IsAbs(sub) || sub == ".." || strings.HasPrefix(sub, "../") {
				c.warn(who, "%s: subPath %q: leads outside the volume; not converted", at, m.SubPath)
				continue
			}
			host = path.Join(host, sub)
			c.warn(who, "%s: subPath %s: is the bind of %s, which must be there", at, m.SubPath, host)
		}
		target := cleanAbs(m.MountPath)
		switch {
		case !config.ValidBindPath(host) || !config.ValidBindPath(target):
			c.warn(who, "%s: not converted: a bind takes full paths, of ASCII with no space or any of %s", at, refused)
			continue
		case target == "/" || slices.ContainsFunc([]string{"/proc", "/sys", "/dev"}, func(d string) bool {
			return target == d || strings.HasPrefix(target, d+"/")
		}):
			c.warn(who, "%s: not converted: nspawn sets up /, /proc, /sys and /dev itself", at)
			continue
		case slices.Contains(targets, target):
			c.warn(who, "%s: not converted: %s is mounted on already", at, target)
			continue
		}
		targets = append(targets, target)
		b := host + ":" + target
		if ro {
			b += ":ro"
		}
		binds = append(binds, b)
	}
	return binds
}

// volumeDir is the host directory VolumeDir/PROJECT/NAME for what owner
// says, and whether it is given out for the first time. Where another owner
// has that directory, as a claim X-Y and a shared emptyDir Y of pod X would,
// the name ends in a hash of the owner's.
func (c *converter) volumeDir(who, name, owner string) (string, bool) {
	dir := path.Join(VolumeDir, c.project, name)
	for i := 0; ; i++ {
		had, taken := c.volumes[dir]
		if !taken {
			c.volumes[dir] = owner
			if i > 0 {
				c.warn(who, "%s: is the host directory %s, as %s is already that of %s", owner, dir, path.Join(VolumeDir, c.project, name), c.volumes[path.Join(VolumeDir, c.project, name)])
			}
			return dir, true
		}
		if had == owner {
			return dir, false
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%d", owner, i)))
		dir = path.Join(VolumeDir, c.project, name+"-"+hex.EncodeToString(sum[:4]))
	}
}

// refused are the characters, but for spaces, control characters and
// those beyond ASCII, that a bind's paths may not have.
const refused = `" ' \ % $ : ,`

// safeName is whether a claim's name can be a directory's.
func safeName(s string) bool {
	return s != "" && s != "." && s != ".." && config.ValidBindPath("/"+s)
}

// unused warns of the ConfigMaps, Secrets and claims no container used.
func (c *converter) unused() {
	for _, n := range slices.Sorted(maps.Keys(c.configMaps)) {
		if !c.used["ConfigMap/"+n] {
			c.warn("configmap "+n, "no container uses it; not converted")
		}
	}
	for _, n := range slices.Sorted(maps.Keys(c.secrets)) {
		if !c.used["Secret/"+n] {
			keys := ""
			if k := c.secrets[n]; len(k) > 0 {
				keys = ", keys " + strings.Join(k, ", ")
			}
			c.warn("secret "+n, "no container uses it%s; not converted, as a secret is never written into the spec", keys)
		}
	}
	for _, n := range slices.Sorted(maps.Keys(c.claims)) {
		if !c.used["PersistentVolumeClaim/"+n] {
			c.warn("persistentvolumeclaim "+n, "no container uses it; not converted")
		}
	}
}

// orList is list with one more source of env variables named in it.
func orList(list, source string) string {
	if list == "" {
		return source
	}
	return list + " or " + source
}
