// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package convert

import (
	"bytes"
	"errors"
	"flag"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
	"github.com/defrostediceman/spawnah/internal/resource"
)

var update = flag.Bool("update", false, "write the golden files under testdata again")

// The inputs under testdata are two outputs of podman kube generate, of pods
// made for them and removed after, and a file for podman kube play, written
// by hand. Each converts to the spec and warnings beside it.
func TestGolden(t *testing.T) {
	inputs, err := filepath.Glob(filepath.Join("testdata", "*.yaml"))
	if err != nil || len(inputs) < 3 {
		t.Fatalf("inputs: %v %v", inputs, err)
	}
	for _, in := range inputs {
		t.Run(filepath.Base(in), func(t *testing.T) {
			data, err := os.ReadFile(in)
			if err != nil {
				t.Fatal(err)
			}
			res, err := Convert(data, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := config.Parse(string(res.TOML), "/"); err != nil {
				t.Fatalf("spawnah refuses the spec: %v\n%s", err, res.TOML)
			}
			warnings := []byte(strings.Join(res.Warnings, "\n") + "\n")
			base := strings.TrimSuffix(in, ".yaml")
			for file, got := range map[string][]byte{base + ".toml": res.TOML, base + ".warnings": warnings} {
				if *update {
					if err := os.WriteFile(file, got, 0o644); err != nil { //nolint:gosec // in the repository
						t.Fatal(err)
					}
					continue
				}
				want, err := os.ReadFile(file)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s is not what convert makes (%v); go test ./internal/convert -update writes it:\n%s", file, err, got)
				}
			}
			again, _ := Convert(data, Options{})
			if !bytes.Equal(again.TOML, res.TOML) || !slices.Equal(again.Warnings, res.Warnings) {
				t.Error("a second conversion differs from the first")
			}
		})
	}
}

// podYAML is a Pod of one container, NAME c in pod p, with the container's
// fields after its image, each line indented by four spaces.
func podYAML(container string, more ...string) string {
	return "apiVersion: v1\nkind: Pod\nmetadata:\n  name: p\nspec:\n  containers:\n  - name: c\n    image: docker.io/library/busybox:1\n" +
		indent(container, "    ") + strings.Join(more, "")
}

func indent(s, by string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString(by + l + "\n")
	}
	return b.String()
}

func convert(t *testing.T, in string, opts Options) (*config.Config, []string) {
	t.Helper()
	res, err := Convert([]byte(in), opts)
	if err != nil {
		t.Fatalf("%v\n%s", err, in)
	}
	if !bytes.HasPrefix(res.TOML, []byte(Header)) {
		t.Errorf("no header:\n%s", res.TOML)
	}
	c, err := config.Parse(string(res.TOML), "/")
	if err != nil {
		t.Fatalf("spawnah refuses the spec: %v\n%s", err, res.TOML)
	}
	return c, res.Warnings
}

func hasWarning(warnings []string, part string) bool {
	return slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, part) })
}

func TestContainer(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     config.Container
		warn     []string
		// none are warnings that must not be given.
		none []string
	}{
		{name: "command is the entrypoint", in: podYAML("command: [sh, -c, date]"),
			want: config.Container{Entrypoint: []string{"sh", "-c", "date"}}},
		{name: "args are the command", in: podYAML("args: [httpd, -f]"),
			want: config.Container{Command: []string{"httpd", "-f"}}, none: []string{"entrypoint"}},
		{name: "command and args", in: podYAML("command: [/bin/sh]\nargs: [-c, date]"),
			want: config.Container{Entrypoint: []string{"/bin/sh"}, Command: []string{"-c", "date"}}, none: []string{"args with no command"}},
		{name: "empty lists are none", in: podYAML("command: []\nargs: []"), want: config.Container{}},
		{name: "a line break", in: podYAML("command: [sh, -c]\nargs:\n- |\n  date\n  sleep 1"),
			want: config.Container{Entrypoint: []string{"sh", "-c"}}, warn: []string{"args: not converted: a word has a line break"}},
		{name: "an empty program", in: podYAML("command: [\"\"]\nargs: [\"\", x]"),
			warn: []string{"command: not converted: its first word is empty", "args: not converted: its first word is empty"}, none: []string{"line break"}},
		{name: "workingDir", in: podYAML("workingDir: /srv"), want: config.Container{Workdir: "/srv"}},
		{name: "workingDir with a space", in: podYAML("workingDir: /my dir"), warn: []string{`workingDir "/my dir": not converted`}},
		{name: "literal env", in: podYAML("env:\n- name: A\n  value: one\n- name: EMPTY\n  value: \"\""),
			want: config.Container{Env: map[string]string{"A": "one", "EMPTY": ""}}},
		{name: "env name spawnah refuses", in: podYAML("env:\n- name: a.b\n  value: x"), warn: []string{"env a.b: not converted"}},
		{name: "a secret-like literal", in: podYAML("env:\n- name: DB_PASSWORD\n  value: x"),
			want: config.Container{Env: map[string]string{"DB_PASSWORD": "x"}}, warn: []string{"env DB_PASSWORD: looks like a secret"}},
		{name: "secret-like names", in: podYAML("env:\n- {name: DB_PASS, value: x}\n- {name: SIGNING_KEY, value: x}\n- {name: KEY, value: x}\n- {name: BASIC_AUTH, value: x}\n- {name: AWS_CREDENTIALS, value: x}\n- {name: SENTRY_DSN, value: x}\n- {name: DB_CONN, value: x}\n- {name: KEYBOARD, value: x}"),
			want: config.Container{Env: map[string]string{"DB_PASS": "x", "SIGNING_KEY": "x", "KEY": "x", "BASIC_AUTH": "x", "AWS_CREDENTIALS": "x", "SENTRY_DSN": "x", "DB_CONN": "x", "KEYBOARD": "x"}},
			warn: []string{"env DB_PASS: looks like", "env SIGNING_KEY: looks like", "env KEY: looks like", "env BASIC_AUTH: looks like", "env AWS_CREDENTIALS: looks like", "env SENTRY_DSN: looks like", "env DB_CONN: looks like"},
			none: []string{"env KEYBOARD: looks like", "written by podman kube generate"}},
		{name: "$(VAR) in command and args", in: podYAML("command: [/bin/$(SHELL_NAME)]\nargs: [-c, \"echo $(GREETING) $$(GREETING) $$$$ $(NOPE) $(PW) $HOME $(\"]\nenv:\n- {name: SHELL_NAME, value: sh}\n- {name: GREETING, value: \"hi $(SHELL_NAME)\"}\n- name: PW\n  valueFrom:\n    secretKeyRef: {name: s, key: pw}"),
			want: config.Container{Entrypoint: []string{"/bin/sh"}, Command: []string{"-c", "echo hi $(SHELL_NAME) $(GREETING) $$ $(NOPE) $(PW) $HOME $("}, Env: map[string]string{"SHELL_NAME": "sh", "GREETING": "hi $(SHELL_NAME)"}},
			warn: []string{"args: $(NOPE) is left as it is written, as podman leaves it", "args: $(PW) is left as it is written, as it is the value of Secret s",
				"env GREETING: $(SHELL_NAME) is left as it is written, as podman kube play leaves it; Kubernetes would"},
			none: []string{"args: $(GREETING) is left", "args: $(SHELL_NAME) is left"}},
		{name: "$(VAR) of an envFrom secret", in: podYAML("args: [\"$(APP_TOKEN)\", \"$(OTHER)\"]\nenvFrom:\n- secretRef: {name: s}\n  prefix: APP_",
			"---\nkind: Secret\napiVersion: v1\nmetadata:\n  name: s\nstringData:\n  TOKEN: x\n"),
			want: config.Container{Command: []string{"$(APP_TOKEN)", "$(OTHER)"}},
			warn: []string{"args: $(APP_TOKEN) is left as it is written, as it is the value of Secret s", "args: $(OTHER) is left as it is written, as podman leaves it"}},
		{name: "$(VAR) of an envFrom secret not in the input", in: podYAML("args: [\"$(TOKEN)\"]\nenvFrom:\n- secretRef: {name: s}"),
			want: config.Container{Command: []string{"$(TOKEN)"}},
			warn: []string{"args: $(TOKEN) is left as it is written: the container has no such env variable, unless it is one of those of Secret s, not in the input"}},
		{name: "configMapKeyRef", in: podYAML("env:\n- name: LEVEL\n  valueFrom:\n    configMapKeyRef:\n      name: cfg\n      key: level",
			"---\nkind: ConfigMap\napiVersion: v1\nmetadata:\n  name: cfg\ndata:\n  level: info\n"),
			want: config.Container{Env: map[string]string{"LEVEL": "info"}}},
		{name: "configMapKeyRef without the key", in: podYAML("env:\n- name: LEVEL\n  valueFrom:\n    configMapKeyRef:\n      name: cfg\n      key: nope",
			"---\nkind: ConfigMap\napiVersion: v1\nmetadata:\n  name: cfg\ndata:\n  level: info\n"),
			warn: []string{"env LEVEL: ConfigMap cfg has no key nope"}},
		{name: "configMapKeyRef without the ConfigMap", in: podYAML("env:\n- name: LEVEL\n  valueFrom:\n    configMapKeyRef:\n      name: cfg\n      key: level"),
			warn: []string{"env LEVEL: ConfigMap cfg is not in the input"}},
		{name: "envFrom, env winning", in: podYAML("envFrom:\n- configMapRef:\n    name: cfg\n  prefix: APP_\nenv:\n- name: APP_B\n  value: mine",
			"---\nkind: ConfigMap\napiVersion: v1\nmetadata:\n  name: cfg\ndata:\n  A: \"1\"\n  B: two\n"),
			want: config.Container{Env: map[string]string{"APP_A": "1", "APP_B": "mine"}}},
		{name: "a ConfigMap value with a line break", in: podYAML("envFrom:\n- configMapRef:\n    name: cfg",
			"---\nkind: ConfigMap\napiVersion: v1\nmetadata:\n  name: cfg\ndata:\n  conf: |\n    a\n    b\n"),
			warn: []string{"env conf (ConfigMap cfg): not converted"}},
		{name: "secretKeyRef", in: podYAML("env:\n- name: PW\n  valueFrom:\n    secretKeyRef:\n      name: s\n      key: password",
			"---\nkind: Secret\napiVersion: v1\nmetadata:\n  name: s\nstringData:\n  password: hunter2\n"),
			warn: []string{"env PW: Secret s, key password: not converted, as a secret is never written into the spec; put each value in a file on the host, and name the file by the variable in the container's env_files"}, none: []string{"hunter2"}},
		{name: "envFrom secretRef", in: podYAML("envFrom:\n- secretRef:\n    name: s",
			"---\nkind: Secret\napiVersion: v1\nmetadata:\n  name: s\ndata:\n  b: eA==\n  a: eQ==\n"),
			warn: []string{"envFrom: Secret s, its keys a, b: not converted"}, none: []string{"eA=="}},
		{name: "fieldRef", in: podYAML("env:\n- name: IP\n  valueFrom:\n    fieldRef:\n      fieldPath: status.podIP"),
			warn: []string{"env IP: valueFrom fieldRef: not converted"}},
		{name: "runAsUser", in: podYAML("securityContext:\n  runAsUser: 1000"), want: config.Container{User: "1000"},
			warn: []string{"user 1000: nspawn looks the user up"}},
		{name: "runAsUser 0", in: podYAML("securityContext:\n  runAsUser: 0"), want: config.Container{User: "root"}, none: []string{"getent"}},
		{name: "the pod's runAsUser", in: podYAML("", "  securityContext:\n    runAsUser: 33\n    runAsGroup: 33\n"),
			want: config.Container{User: "33"}, warn: []string{"runAsGroup 33: not converted"}},
		{name: "the container's runAsUser over the pod's", in: podYAML("securityContext:\n  runAsUser: 7", "  securityContext:\n    runAsUser: 33\n"),
			want: config.Container{User: "7"}},
		{name: "capabilities", in: podYAML("securityContext:\n  capabilities:\n    add: [NET_ADMIN, CAP_NET_RAW, net_admin]\n    drop: [ALL]"),
			want: config.Container{Capabilities: []string{"CAP_NET_ADMIN", "CAP_NET_RAW"}}, warn: []string{"capabilities.drop ALL: not converted"}},
		{name: "a capability spawnah refuses", in: podYAML("securityContext:\n  capabilities:\n    add: [\"NET ADMIN\"]"),
			warn: []string{"capabilities.add NET ADMIN: not converted"}},
		{name: "privileged", in: podYAML("securityContext:\n  privileged: true\n  allowPrivilegeEscalation: false\n  readOnlyRootFilesystem: true"),
			warn: []string{"privileged: not converted", "securityContext.readOnlyRootFilesystem true: not converted", "securityContext.allowPrivilegeEscalation false: not converted: nspawn does not stop"}},
		{name: "defaults", in: podYAML("securityContext:\n  procMount: Default", "  setHostnameAsFQDN: false\n"), none: []string{"procMount", "setHostnameAsFQDN"}},
		{name: "not the defaults", in: podYAML("securityContext:\n  procMount: Unmasked", "  setHostnameAsFQDN: true\n"),
			warn: []string{"securityContext.procMount: not converted", "spec.setHostnameAsFQDN true: not converted"}},
		{name: "hardening set to false", in: podYAML("securityContext:\n  allowPrivilegeEscalation: false\nfrobnicate: false"),
			warn: []string{"securityContext.allowPrivilegeEscalation false: not converted", "frobnicate false: not converted"}},
		{name: "not privileged", in: podYAML("securityContext:\n  privileged: false"), none: []string{"privileged"}},
		{name: "limits", in: podYAML("resources:\n  limits:\n    memory: 512Mi\n    cpu: 500m\n  requests:\n    memory: 64Mi\n    cpu: 100m"),
			want: config.Container{Memory: 512 * config.MiB, CPUs: 0.5}, warn: []string{"resources.requests cpu, memory: ignored"}},
		{name: "decimal limits", in: podYAML("resources:\n  limits:\n    memory: 1G\n    cpu: 2"),
			want: config.Container{Memory: 1000000000, CPUs: 2}},
		{name: "fractional limits", in: podYAML("resources:\n  limits:\n    memory: 1.5Gi\n    cpu: \"0.25\""),
			want: config.Container{Memory: 1536 * config.MiB, CPUs: 0.25}},
		{name: "limits under spawnah's least", in: podYAML("resources:\n  limits:\n    memory: 1Mi\n    cpu: 1m"),
			want: config.Container{Memory: 16 * config.MiB, CPUs: 0.01},
			warn: []string{"resources.limits.memory 1Mi: is 16M", "resources.limits.cpu 1m: is 0.01"}},
		{name: "a huge limit", in: podYAML("resources:\n  limits:\n    memory: 9e30\n    cpu: 9e30"),
			want: config.Container{CPUs: 1024}, warn: []string{"resources.limits.memory 9e30: not converted: more than 4E", "resources.limits.cpu 9e30: is 1024"}},
		{name: "the largest limit taken", in: podYAML("resources:\n  limits:\n    memory: 3Ei"),
			want: config.Container{Memory: 3 << 60}},
		{name: "other limits", in: podYAML("resources:\n  limits:\n    ephemeral-storage: 1Gi\n    memory: lots"),
			warn: []string{"resources.limits.ephemeral-storage: not converted", `resources.limits.memory "lots": not converted`}},
		{name: "probes and hooks", in: podYAML("livenessProbe:\n  exec:\n    command: [true]\nreadinessProbe:\n  tcpSocket:\n    port: 80\nstartupProbe:\n  exec:\n    command: [true]\nlifecycle:\n  preStop:\n    exec:\n      command: [true]"),
			warn: []string{"container c: livenessProbe: not converted: spawnah runs no probes", "container c: readinessProbe: not converted", "container c: startupProbe: not converted", "container c: lifecycle: not converted: spawnah runs no hooks"}},
		{name: "imagePullPolicy", in: podYAML("imagePullPolicy: Always"), warn: []string{"container c: imagePullPolicy: not converted"}},
		{name: "tty", in: podYAML("tty: true\nstdin: true"), warn: []string{"tty true: not converted", "stdin true: not converted"}},
		{name: "explicit false and empty fields", in: podYAML("tty: false\nstdin: false\nresources: {}\nsecurityContext:\n  readOnlyRootFilesystem: false\n  runAsNonRoot: false\nterminationMessagePath: \"\"", "  hostPID: false\n  enableServiceLinks: false\n"),
			none: []string{"container c:", "pod p: spec."}},
		{name: "an unknown field", in: podYAML("frobnicate: yes"), warn: []string{"container c: frobnicate: not converted"}},
		{name: "a short image name", in: strings.Replace(podYAML(""), "docker.io/library/busybox:1", "nginx", 1),
			want: config.Container{Image: "nginx"}, warn: []string{"image nginx: a short name", "docker.io/library/nginx"}},
		{name: "localhost image", in: strings.Replace(podYAML(""), "docker.io/library/busybox:1", "localhost/mine:1", 1),
			want: config.Container{Image: "localhost/mine:1"}, none: []string{"short name"}},
		{name: "a registry with a port", in: strings.Replace(podYAML(""), "docker.io/library/busybox:1", "reg:5000/mine", 1),
			want: config.Container{Image: "reg:5000/mine"}, none: []string{"short name"}},
		{name: "a port below 1024", in: podYAML("ports:\n- containerPort: 80\n  hostPort: 80"),
			warn: []string{"port 80: on the host's network a container cannot listen on a port below 1024"}, none: []string{"hostPort"}},
		{name: "a hostPort of its own", in: podYAML("ports:\n- containerPort: 8080\n  hostPort: 9090\n  hostIP: 127.0.0.1"),
			warn: []string{"hostPort 9090: not converted: on the host's network it is reached on its own port, 8080", "hostIP 127.0.0.1: not converted"}, none: []string{"below 1024", "ports = ["}},
		{name: "a hostPort to publish", in: podYAML("ports:\n- containerPort: 53\n  hostPort: 5353\n  hostIP: 192.0.2.1\n  protocol: UDP"),
			warn: []string{`an ip there and ports = ["192.0.2.1:5353:53/udp"]`}},
		{name: "the host's network", in: podYAML(""), warn: []string{"pod p: its containers are on the host's network, as they shared the pod's"}},
		{name: "hostNetwork", in: podYAML("", "  hostNetwork: true\n"), warn: []string{"as they had with hostNetwork"}},
		{name: "init containers", in: podYAML("", "  initContainers:\n  - name: setup\n    image: docker.io/library/busybox:1\n"),
			warn: []string{"pod p: init container setup: not converted"}},
		{name: "host namespaces", in: podYAML("", "  hostPID: true\n  hostIPC: true\n  shareProcessNamespace: true\n"),
			warn: []string{"pod p: spec.hostPID true: not converted", "spec.hostIPC true: not converted", "spec.shareProcessNamespace true: not converted"}},
		{name: "the pod's other security", in: podYAML("", "  securityContext:\n    fsGroup: 2000\n"),
			warn: []string{"pod p: spec.securityContext.fsGroup: not converted"}},
		{name: "restart OnFailure", in: podYAML("", "  restartPolicy: OnFailure\n"), want: config.Container{Restart: "on-failure"}},
		{name: "restart Never", in: podYAML("", "  restartPolicy: Never\n"), want: config.Container{Restart: "never"}},
		{name: "restart Always", in: podYAML("", "  restartPolicy: Always\n"), want: config.Container{}},
		{name: "restart unknown", in: podYAML("", "  restartPolicy: Sometimes\n"), warn: []string{`restartPolicy "Sometimes": not converted`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, warnings := convert(t, tc.in, Options{})
			got, ok := c.Containers["c"]
			if !ok {
				t.Fatalf("no container c: %v", c.Containers)
			}
			if tc.want.Image == "" {
				tc.want.Image = "docker.io/library/busybox:1"
			}
			got.Labels = nil
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
			for _, w := range tc.warn {
				if !hasWarning(warnings, w) {
					t.Errorf("no warning with %q in:\n%s", w, strings.Join(warnings, "\n"))
				}
			}
			for _, w := range tc.none {
				if hasWarning(warnings, w) {
					t.Errorf("a warning with %q:\n%s", w, strings.Join(warnings, "\n"))
				}
			}
		})
	}
}

const volumesPod = `apiVersion: v1
kind: Pod
metadata:
  name: app
spec:
  containers:
  - name: web
    image: docker.io/library/nginx:1
    volumeMounts:
    - {name: html, mountPath: /usr/share/nginx/html, readOnly: true}
    - {name: shared, mountPath: /cache}
    - {name: data, mountPath: /data}
    - {name: logs, mountPath: /logs, subPath: web}
    - {name: tmp, mountPath: /tmp/x}
    - {name: conf, mountPath: /etc/conf}
    - {name: key, mountPath: /etc/key}
    - {name: gpu, mountPath: /dev/dri}
    - {name: made, mountPath: /made}
    - {name: nope, mountPath: /nope}
    - {name: nfs, mountPath: /nfs}
    - {name: mem, mountPath: /mem}
  - name: worker
    image: docker.io/library/busybox:1
    volumeMounts:
    - {name: shared, mountPath: /cache}
    - {name: data, mountPath: /data, readOnly: true}
    - {name: mem, mountPath: /mem}
  volumes:
  - {name: mem, emptyDir: {medium: Memory}}
  - {name: html, hostPath: {path: /srv/www, type: Directory}}
  - {name: shared, emptyDir: {}}
  - {name: data, persistentVolumeClaim: {claimName: app-data}}
  - {name: logs, hostPath: {path: /var/log/app}}
  - {name: tmp, emptyDir: {medium: Memory}}
  - {name: conf, configMap: {name: app-conf}}
  - {name: key, secret: {secretName: app-key}}
  - {name: gpu, hostPath: {path: /dev/dri/card0, type: CharDevice}}
  - {name: made, hostPath: {path: /srv/made, type: DirectoryOrCreate}}
  - {name: nfs, nfs: {server: nfs.example.org, path: /x}}
  - {name: idle, emptyDir: {}}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: app-data
spec:
  resources:
    requests:
      storage: 5Gi
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: spare
`

func TestVolumes(t *testing.T) {
	c, warnings := convert(t, volumesPod, Options{})
	want := map[string][]string{
		"web": {
			"/srv/www:/usr/share/nginx/html:ro",
			VolumeDir + "/app/app-shared:/cache",
			VolumeDir + "/app/app-data:/data",
			"/var/log/app/web:/logs",
			"/srv/made:/made",
			VolumeDir + "/app/app-mem:/mem",
		},
		"worker": {
			VolumeDir + "/app/app-shared:/cache",
			VolumeDir + "/app/app-data:/data:ro",
			VolumeDir + "/app/app-mem:/mem",
		},
	}
	for name, binds := range want {
		if got := c.Containers[name].Binds; !slices.Equal(got, binds) {
			t.Errorf("%s: binds %q, want %q", name, got, binds)
		}
	}
	for _, w := range []string{
		"pod app: volume data (podman volume or claim app-data): is the host directory " + VolumeDir + "/app/app-data",
		"It has no size, as the claim's 5Gi was",
		"/var/lib/containers/storage/volumes/app-data/_data",
		"podman volume inspect app-data",
		"pod app: volume shared: an emptyDir that web and worker share: is the host directory " + VolumeDir + "/app/app-shared",
		"pod app: volume mem: an emptyDir that web and worker share: is the host directory " + VolumeDir + "/app/app-mem",
		"It was in memory, and is on the host's disk now",
		"container web: volume tmp at /tmp/x: an emptyDir: not converted",
		"container web: volume conf at /etc/conf: ConfigMap app-conf's files: not converted",
		"container web: volume key at /etc/key: Secret app-key's files: not converted, as a secret is never written into the spec: put each in a file on the host, and name it in the container's credentials if it runs as root, or else in its env_files",
		"container web: volume gpu at /dev/dri: a device: not converted",
		"container web: volume made at /made: /srv/made is not made by spawnah",
		"container web: volume logs at /logs: subPath web: is the bind of /var/log/app/web",
		"container web: volume nope at /nope: the pod has no such volume",
		"container web: volume nfs at /nfs: a volume of a kind spawnah has no equivalent of",
		"pod app: volume nfs: nfs: not converted",
		"pod app: volume idle: no container mounts it",
		"persistentvolumeclaim spare: no container uses it",
	} {
		if !hasWarning(warnings, w) {
			t.Errorf("no warning with %q in:\n%s", w, strings.Join(warnings, "\n"))
		}
	}
	// Each directory is told of once.
	n := 0
	for _, w := range warnings {
		if strings.Contains(w, "is the host directory "+VolumeDir+"/app/app-data") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the claim's directory is told of %d times", n)
	}
}

func TestBindsSpawnahRefuses(t *testing.T) {
	in := podYAML("volumeMounts:\n- {name: a, mountPath: /proc/x}\n- {name: b, mountPath: /x}\n- {name: c, mountPath: /x}\n- {name: d, mountPath: /y, subPath: ../up}",
		"  volumes:\n  - {name: a, hostPath: {path: /a}}\n  - {name: b, hostPath: {path: /b}}\n  - {name: c, hostPath: {path: /c d}}\n  - {name: d, hostPath: {path: /d}}\n")
	c, warnings := convert(t, in, Options{})
	if got := c.Containers["c"].Binds; !slices.Equal(got, []string{"/b:/x"}) {
		t.Errorf("binds %q", got)
	}
	for _, w := range []string{"volume a at /proc/x: not converted: nspawn sets up", "volume c at /x: not converted: a bind takes full paths, of ASCII with no space or any of \" ' \\ % $ : ,", `volume d at /y: subPath "../up": leads outside`} {
		if !hasWarning(warnings, w) {
			t.Errorf("no warning with %q in:\n%s", w, strings.Join(warnings, "\n"))
		}
	}
}

func TestPortsShared(t *testing.T) {
	in := podYAML("ports:\n- containerPort: 8080", "  - name: d\n    image: docker.io/library/busybox:1\n    ports:\n    - containerPort: 8080\n    - containerPort: 8080\n      protocol: UDP\n")
	_, warnings := convert(t, in, Options{})
	if !hasWarning(warnings, "port 8080/TCP: c, d all listen on it") || hasWarning(warnings, "8080/UDP:") {
		t.Errorf("warnings:\n%s", strings.Join(warnings, "\n"))
	}
}

func TestProjectAndNames(t *testing.T) {
	in := strings.Replace(podYAML(""), "name: p\n", "name: My-App_2\n  annotations:\n    io.kubernetes.cri-o.SandboxID/c: abc\n    io.podman.annotations.autoremove/c: \"TRUE\"\n  labels:\n    app: web\n    app.kubernetes.io/name: web\n  namespace: lab\n", 1)
	in = strings.Replace(in, "- name: c\n", "- name: a-container-with-a-long-name\n", 1)
	c, warnings := convert(t, in, Options{})
	if c.Project != "myapp2" {
		t.Errorf("project %q", c.Project)
	}
	if len(c.Containers) != 1 {
		t.Fatalf("containers %v", c.Containers)
	}
	for name, ct := range c.Containers {
		if !config.ValidName(name) || !strings.HasPrefix(name, "a-container-with-") {
			t.Errorf("name %q", name)
		}
		if !reflect.DeepEqual(ct.Labels, map[string]string{"app": "web"}) {
			t.Errorf("labels %v", ct.Labels)
		}
	}
	for _, w := range []string{
		"the project is myapp2",
		"container a-container-with-a-long-name: is container.a-container-with-",
		"label app.kubernetes.io/name=web: not converted",
		"annotation io.podman.annotations.autoremove/c: not converted",
		"metadata.namespace: not converted",
	} {
		if !hasWarning(warnings, w) {
			t.Errorf("no warning with %q in:\n%s", w, strings.Join(warnings, "\n"))
		}
	}
	if hasWarning(warnings, "SandboxID") {
		t.Errorf("podman's SandboxID is warned of:\n%s", strings.Join(warnings, "\n"))
	}
	// The same input gives the same name.
	again, _ := convert(t, in, Options{})
	if !reflect.DeepEqual(slices.Sorted(maps.Keys(again.Containers)), slices.Sorted(maps.Keys(c.Containers))) {
		t.Error("the name changed")
	}

	c, _ = convert(t, podYAML(""), Options{Project: "lab"})
	if c.Project != "lab" {
		t.Errorf("--project: %q", c.Project)
	}
	for _, bad := range []string{"my-lab", "Lab", "images", "1lab"} {
		if _, err := Convert([]byte(podYAML("")), Options{Project: bad}); err == nil {
			t.Errorf("--project %q taken", bad)
		}
	}
}

func TestCleanName(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"web-nginx", "web-nginx"},
		{"Web_Pod-Nginx.Main", "web-pod-nginx-main"},
		{"9lives-cat", "c-9lives-cat"},
		{"pod--x-", "pod-x"},
		{"", "c"},
		{"-", "c"},
		{"0", "c-0"},
	} {
		if got := cleanName(tc.in); got != tc.want || !config.ValidName(got) {
			t.Errorf("%q: %q, want %q", tc.in, got, tc.want)
		}
	}
	long := cleanName("a-rather-long-pod-name-and-a-long-container")
	if len(long) > 24 || !config.ValidName(long) || long != cleanName("a-rather-long-pod-name-and-a-long-container") {
		t.Errorf("%q", long)
	}
	if long == cleanName("a-rather-long-pod-name-and-a-long-container2") {
		t.Error("two long names are one")
	}
}

// spawnah's machine and unit names start with the project, so a container of
// the pod whose name the project has goes by its own name; of another pod, or
// with another project, by POD-CONTAINER; and never POD-POD-NAME.
func TestContainerNames(t *testing.T) {
	two := func(pod, a, b string) string {
		return "apiVersion: v1\nkind: Pod\nmetadata:\n  name: " + pod + "\nspec:\n  containers:\n" +
			"  - name: " + a + "\n    image: docker.io/library/busybox:1\n" +
			"  - name: " + b + "\n    image: docker.io/library/busybox:1\n"
	}
	const generated = "# Created with podman-6.1.3\n"
	for _, tc := range []struct {
		name, in string
		opts     Options
		want     []string
		machines []string
	}{
		{"one pod", two("webdb", "web", "db"), Options{}, []string{"db", "web"}, []string{"webdb-db", "webdb-web"}},
		{"one generated pod", generated + two("webdb", "webdb-web", "webdb-db"), Options{}, []string{"db", "web"}, []string{"webdb-db", "webdb-web"}},
		{"one hand-written pod", two("web", "web-server", "db"), Options{}, []string{"db", "web-server"}, []string{"web-db", "web-web-server"}},
		{"a prefix that is all", generated + two("webdb", "webdb-", "db"), Options{}, []string{"db", "webdb"}, nil},
		{"stripped onto another", generated + two("webdb", "webdb-db", "db"), Options{}, nil, nil},
		{"another project", two("webdb", "web", "webdb-db"), Options{Project: "lab"}, []string{"webdb-db", "webdb-web"}, []string{"lab-webdb-db", "lab-webdb-web"}},
		{"several pods", generated + two("a", "a-web", "a-db") + "---\n" + two("b", "web", "b-db"), Options{}, []string{"b-db", "b-web", "db", "web"},
			[]string{"a-b-db", "a-b-web", "a-db", "a-web"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, warnings := convert(t, tc.in, tc.opts)
			got := slices.Sorted(maps.Keys(c.Containers))
			if tc.want != nil && !slices.Equal(got, tc.want) {
				t.Errorf("%q, want %q\n%s", got, tc.want, strings.Join(warnings, "\n"))
			}
			if len(got) != strings.Count(tc.in, "image:") {
				t.Errorf("%q: not one each", got)
			}
			// The names systemd and machined see.
			var machines []string
			for _, r := range resource.FromConfig(c) {
				if r.Kind == resource.KindContainer {
					machines = append(machines, resource.MachineName(c.Project, r.Name))
					if u := r.UnitName(); !strings.HasPrefix(u, "spawnah-"+c.Project+"-ct-"+r.Name) {
						t.Errorf("unit %q", u)
					}
				}
			}
			slices.Sort(machines)
			if tc.machines != nil && !slices.Equal(machines, tc.machines) {
				t.Errorf("machines %q, want %q", machines, tc.machines)
			}
			again, _ := convert(t, tc.in, tc.opts)
			if !slices.Equal(slices.Sorted(maps.Keys(again.Containers)), got) {
				t.Error("the names changed")
			}
		})
	}
}

func TestWorkloads(t *testing.T) {
	tmpl := func(kind, more string) string {
		return "apiVersion: apps/v1\nkind: " + kind + "\nmetadata:\n  name: w\n  labels:\n    tier: back\nspec:\n" + more +
			"  template:\n    metadata:\n      labels:\n        app: w\n    spec:\n      containers:\n      - name: c\n        image: docker.io/library/busybox:1\n"
	}
	for _, kind := range []string{"Deployment", "DaemonSet", "Job"} {
		c, warnings := convert(t, tmpl(kind, "  replicas: 3\n  strategy:\n    type: Recreate\n  selector:\n    matchLabels:\n      app: w\n"), Options{})
		ct, ok := c.Containers["c"]
		if !ok || c.Project != "w" {
			t.Fatalf("%s: %+v", kind, c)
		}
		if !reflect.DeepEqual(ct.Labels, map[string]string{"app": "w", "tier": "back"}) {
			t.Errorf("%s: labels %v", kind, ct.Labels)
		}
		who := strings.ToLower(kind) + " w"
		for _, w := range []string{who + ": replicas 3: one of each container", who + ": spec.strategy: not converted"} {
			if !hasWarning(warnings, w) {
				t.Errorf("%s: no warning with %q in:\n%s", kind, w, strings.Join(warnings, "\n"))
			}
		}
	}
}

func TestSeveralPods(t *testing.T) {
	in := podYAML("") + "---\n" + strings.Replace(podYAML(""), "name: p\n", "name: q\n", 1)
	c, warnings := convert(t, in, Options{})
	if c.Project != "p" || len(c.Containers) != 2 || c.Containers["q-c"].Image == "" {
		t.Errorf("%+v", c)
	}
	if !hasWarning(warnings, "2 pods are converted into one project, p") {
		t.Errorf("warnings:\n%s", strings.Join(warnings, "\n"))
	}
}

func TestOtherDocuments(t *testing.T) {
	in := "apiVersion: v1\nkind: Service\nmetadata:\n  name: web\n---\n" + podYAML("") +
		"---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: idle\ndata:\n  a: b\nbinaryData:\n  blob: AAAA\n" +
		"---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: spare\nstringData:\n  token: shh\n---\n"
	_, warnings := convert(t, in, Options{})
	for _, w := range []string{
		"service web: not converted: convert reads Pod",
		"configmap idle: no container uses it",
		"configmap idle: binaryData blob: not converted",
		"secret spare: no container uses it, keys token",
	} {
		if !hasWarning(warnings, w) {
			t.Errorf("no warning with %q in:\n%s", w, strings.Join(warnings, "\n"))
		}
	}
	if hasWarning(warnings, "shh") {
		t.Error("a secret's value is in a warning")
	}
}

func TestErrors(t *testing.T) {
	for name, in := range map[string]string{
		"empty":         "",
		"comments only": "# nothing\n---\n",
		"no pod":        "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n",
		"no containers": "apiVersion: v1\nkind: Pod\nmetadata:\n  name: x\nspec:\n  containers: []\n",
	} {
		if _, err := Convert([]byte(in), Options{}); !errors.Is(err, ErrNothing) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, in := range map[string]string{
		"not YAML":       "kind: Pod\n  spec: [\n",
		"a field's type": "apiVersion: v1\nkind: Pod\nmetadata:\n  name: x\nspec:\n  containers: yes\n",
	} {
		if _, err := Convert([]byte(in), Options{}); err == nil || errors.Is(err, ErrNothing) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestParseQuantity(t *testing.T) {
	for in, want := range map[string]float64{
		"1": 1, "500m": 0.5, "1.5": 1.5, "128Mi": 128 << 20, "1G": 1e9, "2k": 2000, "1e3": 1000, "1E": 1e18, ".5": 0.5, "100u": 1e-4, "5e-1": 0.5,
	} {
		if got, err := parseQuantity(in); err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "Mi", "1 Mi", "1MB", "abc", "1.2.3"} {
		if _, err := parseQuantity(in); err == nil {
			t.Errorf("%q taken", in)
		}
	}
}

// Input from podman kube generate may hold secrets as plain env values, and
// is told apart by its first lines or the sandbox IDs only it writes; kube
// play's own annotations, written by hand as often, do not count.
func TestGenerated(t *testing.T) {
	const warning = "written by podman kube generate, which writes the value of each secret"
	for name, in := range map[string]string{
		"its comment":    "# Save the output of this file and use kubectl create -f to import\n#\n# Created with podman-6.2.1\n" + podYAML("env:\n- {name: A, value: x}"),
		"a sandbox's ID": strings.Replace(podYAML("env:\n- {name: A, value: x}"), "  name: p\n", "  name: p\n  annotations:\n    io.kubernetes.cri-o.SandboxID/c: abc\n", 1),
	} {
		_, warnings := convert(t, in, Options{})
		n := 0
		for _, w := range warnings {
			if strings.Contains(w, warning) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: the warning is given %d times:\n%s", name, n, strings.Join(warnings, "\n"))
		}
	}
	for name, in := range map[string]string{
		"written by hand":      podYAML("env:\n- {name: A, value: x}"),
		"kube play's options":  strings.Replace(podYAML("env:\n- {name: A, value: x}"), "  name: p\n", "  name: p\n  annotations:\n    io.podman.annotations.autoremove/c: \"TRUE\"\n    bind-mount-options: /srv:z\n", 1),
		"no env value written": "# Created with podman-6.2.1\n" + podYAML(""),
	} {
		if _, warnings := convert(t, in, Options{}); hasWarning(warnings, warning) {
			t.Errorf("%s: warned", name)
		}
	}
}

func TestExpand(t *testing.T) {
	env := map[string]string{"A": "1", "EMPTY": ""}
	for in, want := range map[string]string{
		"":             "",
		"$(A)":         "1",
		"x$(A)y$(A)":   "x1y1",
		"$$(A)":        "$(A)",
		"$$$(A)":       "$1",
		"$(EMPTY)!":    "!",
		"$(B)":         "$(B)",
		"$(A":          "$(A",
		"$":            "$",
		"a$b":          "a$b",
		"$()":          "$()",
		"$(A)$(B)$(A)": "1$(B)1",
	} {
		if got, _ := expand(in, env); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if _, missing := expand("$(B) $(C) $(B) $(A)", env); !slices.Equal(missing, []string{"B", "C"}) {
		t.Errorf("missing %q", missing)
	}
}

// A claim X-Y and a shared emptyDir Y of pod X do not share a directory.
func TestVolumeDirsApart(t *testing.T) {
	in := podYAML("volumeMounts:\n- {name: y, mountPath: /y}\n- {name: claim, mountPath: /claim}",
		"  - name: d\n    image: docker.io/library/busybox:1\n    volumeMounts:\n    - {name: y, mountPath: /y}\n"+
			"  volumes:\n  - {name: y, emptyDir: {}}\n  - {name: claim, persistentVolumeClaim: {claimName: p-y}}\n")
	c, warnings := convert(t, in, Options{})
	binds := c.Containers["c"].Binds
	if len(binds) != 2 {
		t.Fatalf("binds %q", binds)
	}
	host := func(b string) string { return strings.Split(b, ":")[0] }
	if host(binds[0]) == host(binds[1]) {
		t.Errorf("one directory for both: %q", binds)
	}
	if host(binds[0]) != host(c.Containers["d"].Binds[0]) {
		t.Errorf("the emptyDir's containers do not share it: %q %q", binds, c.Containers["d"].Binds)
	}
	if !hasWarning(warnings, "is already that of emptyDir p/y") {
		t.Errorf("warnings:\n%s", strings.Join(warnings, "\n"))
	}
}

// Containers of one name, in one pod or two of one name, each get a name of
// their own.
func TestSameNames(t *testing.T) {
	two := podYAML("", "  - name: c\n    image: docker.io/library/busybox:1\n  - name: c\n    image: docker.io/library/busybox:1\n")
	in := two + "---\n" + two
	c, warnings := convert(t, in, Options{})
	if len(c.Containers) != 6 {
		t.Errorf("%d containers: %v\n%s", len(c.Containers), slices.Sorted(maps.Keys(c.Containers)), strings.Join(warnings, "\n"))
	}
	for name := range c.Containers {
		if !config.ValidName(name) {
			t.Errorf("%q", name)
		}
	}
	again, _ := convert(t, in, Options{})
	if !slices.Equal(slices.Sorted(maps.Keys(again.Containers)), slices.Sorted(maps.Keys(c.Containers))) {
		t.Error("the names changed")
	}
}

// A List's items are converted as documents of their own would be, and the
// warnings come with an error too.
func TestList(t *testing.T) {
	list := "apiVersion: v1\nkind: List\nitems:\n" + indent(podYAML("env:\n- name: A\n  valueFrom:\n    configMapKeyRef: {name: cfg, key: a}"), "  ")
	list = strings.Replace(list, "  apiVersion: v1\n", "- apiVersion: v1\n", 1) +
		"- apiVersion: v1\n  kind: ConfigMap\n  metadata:\n    name: cfg\n  data:\n    a: x\n"
	c, _ := convert(t, list, Options{})
	if c.Containers["c"].Env["A"] != "x" {
		t.Errorf("%+v", c.Containers)
	}
	pods := "apiVersion: v1\nkind: PodList\nitems:\n- metadata:\n    name: q\n  spec:\n    containers:\n    - name: c\n      image: docker.io/library/busybox:1\n"
	if c, _ := convert(t, pods, Options{}); c.Containers["c"].Image == "" {
		t.Errorf("PodList: %+v", c.Containers)
	}
	res, err := Convert([]byte("apiVersion: v1\nkind: List\nitems:\n- apiVersion: v1\n  kind: Service\n  metadata:\n    name: web\n"), Options{})
	if !errors.Is(err, ErrNothing) || !hasWarning(res.Warnings, "service web: not converted") {
		t.Errorf("%v %q", err, res.Warnings)
	}
	if _, err := Convert([]byte("kind: List\nitems:\n- kind: Pod\n  spec:\n    containers: yes\n"), Options{}); err == nil || !strings.Contains(err.Error(), "document 1, item 1:") {
		t.Errorf("%v", err)
	}
}

// podman kube generate writes a command as podman expanded it, and an env
// value as it is: neither is expanded again.
func TestGeneratedNotExpanded(t *testing.T) {
	in := "# Created with podman-6.1.3\n" + podYAML("args: [\"echo $(A) $$ x\"]\nenv:\n- {name: A, value: \"$(B)-b\"}\n- {name: B, value: y}")
	c, warnings := convert(t, in, Options{})
	ct := c.Containers["c"]
	if !slices.Equal(ct.Command, []string{"echo $(A) $$ x"}) || ct.Env["A"] != "$(B)-b" {
		t.Errorf("%+v", ct)
	}
	if hasWarning(warnings, "is left as it is written") {
		t.Errorf("warnings:\n%s", strings.Join(warnings, "\n"))
	}
}

// A pod or a container with no name is given one, and the spec is valid.
func TestNoNames(t *testing.T) {
	for _, in := range []string{
		"kind: Pod\nspec: {containers: [{image: 0}]}\n",
		"kind: Pod\nspec: {containers: [{image: 0}, {image: 0}]}\n---\nkind: Pod\nspec: {containers: [{image: 0}]}\n",
		"kind: Deployment\nspec: {template: {spec: {containers: [{name: \"\", image: x/y}]}}}\n",
	} {
		c, warnings := convert(t, in, Options{})
		if len(c.Containers) != strings.Count(in, "image:") {
			t.Errorf("%q: %v\n%s", in, c.Containers, strings.Join(warnings, "\n"))
		}
		if !hasWarning(warnings, "no name: is named") {
			t.Errorf("%q: warnings:\n%s", in, strings.Join(warnings, "\n"))
		}
	}
	c, warnings := convert(t, "kind: Pod\nspec: {containers: [{image: 0}]}\n", Options{})
	if c.Project != "pod" || c.Containers["container1"].Image != "0" ||
		!hasWarning(warnings, "document 1: a Pod with no name: is named pod") || !hasWarning(warnings, "the first container has no name: is named container1") {
		t.Errorf("%+v\n%s", c, strings.Join(warnings, "\n"))
	}
}

// Whatever it is given, convert never writes a spec spawnah refuses.
func FuzzConvert(f *testing.F) {
	inputs, _ := filepath.Glob(filepath.Join("testdata", "*.yaml"))
	for _, in := range inputs {
		data, err := os.ReadFile(in)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	for _, in := range []string{
		volumesPod,
		podYAML("command: [\"$(A)\"]\nenv:\n- {name: A, value: x}"),
		"kind: Pod\nspec: {containers: [{image: 0}]}\n",
		"kind: List\nitems: [{kind: Pod, metadata: {name: \"-\"}, spec: {containers: [{name: \"9\", image: a}]}}]\n",
	} {
		f.Add([]byte(in))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		res, err := Convert(data, Options{})
		if err != nil {
			if strings.Contains(err.Error(), "bug in convert") {
				t.Fatalf("%v\n%s", err, data)
			}
			return
		}
		if _, err := config.Parse(string(res.TOML), "/"); err != nil {
			t.Fatalf("spawnah refuses the spec: %v\n%s", err, data)
		}
	})
}

// podman's bind-mount-options annotation says what podman did to a bind's
// host path, which spawnah does not do.
func TestBindMountOptions(t *testing.T) {
	for value, want := range map[string]string{
		"/srv/a:z":        "the bind of /srv/a had :z, by which podman relabelled it for SELinux",
		"/srv/b:ro,Z,U":   "the bind of /srv/b had :U, by which podman gave it to the container's user",
		"/srv/c:ro,rbind": "",
	} {
		in := strings.Replace(podYAML(""), "  name: p\n", "  name: p\n  annotations:\n    bind-mount-options: "+value+"\n", 1)
		_, warnings := convert(t, in, Options{})
		if hasWarning(warnings, "annotation bind-mount-options") || want != "" && !hasWarning(warnings, want) || want == "" && hasWarning(warnings, "/srv/c") {
			t.Errorf("%s:\n%s", value, strings.Join(warnings, "\n"))
		}
	}
}

// A container renamed as another has its name is told of once, for that.
func TestRenamedOnce(t *testing.T) {
	in := podYAML("", "  - name: c\n    image: docker.io/library/busybox:1\n")
	_, warnings := convert(t, in, Options{})
	if !hasWarning(warnings, "has the name it would have had") || hasWarning(warnings, "is not a name spawnah takes") {
		t.Errorf("warnings:\n%s", strings.Join(warnings, "\n"))
	}
}

// ALL, which Kubernetes takes, is no capability nspawn takes by that name:
// it is said, not written as CAP_ALL, which would fail the container's start.
func TestCapabilityAll(t *testing.T) {
	c, warnings := convert(t, `kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: app
    image: docker.io/library/busybox:1
    securityContext:
      capabilities:
        add: [ALL, NET_ADMIN, NET_ADMN]
`, Options{})
	if got := c.Containers["app"].Capabilities; !slices.Equal(got, []string{"CAP_NET_ADMIN"}) {
		t.Errorf("capabilities = %q", got)
	}
	if !hasWarning(warnings, "capabilities.add ALL: not converted") || !hasWarning(warnings, "capabilities.add NET_ADMN: not converted") {
		t.Errorf("warnings: %q", warnings)
	}
}

// Each envFrom source and env entry replaces what came before it, as in
// Kubernetes: a later Secret's variables are not the earlier ConfigMap's, and
// a value convert refuses leaves no earlier one in its place.
func TestEnvLaterSourceWins(t *testing.T) {
	c, _ := convert(t, `apiVersion: v1
kind: ConfigMap
metadata: {name: cm}
data: {DB_HOST: placeholder, MODE: dev}
---
apiVersion: v1
kind: Secret
metadata: {name: s}
stringData: {DB_HOST: real}
---
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: app
    image: docker.io/library/busybox:1
    args: ["connect", "$(DB_HOST)"]
    envFrom:
    - configMapRef: {name: cm}
    - secretRef: {name: s}
    env:
    - {name: MODE, value: "prod\tx"}
`, Options{})
	ct := c.Containers["app"]
	if v, ok := ct.Env["DB_HOST"]; ok {
		t.Errorf("DB_HOST = %q, the ConfigMap's, which the later Secret replaces", v)
	}
	if strings.Contains(strings.Join(ct.Command, " "), "placeholder") {
		t.Errorf("command %q has the ConfigMap's value", ct.Command)
	}
	if v, ok := ct.Env["MODE"]; ok {
		t.Errorf("MODE = %q, the envFrom value the refused env entry replaces", v)
	}

	// A Secret not in the input may set any of the variables before it.
	_, warnings := convert(t, `apiVersion: v1
kind: ConfigMap
metadata: {name: cm}
data: {MODE: dev}
---
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: app
    image: docker.io/library/busybox:1
    envFrom:
    - configMapRef: {name: cm}
    - secretRef: {name: gone}
`, Options{})
	if !hasWarning(warnings, "envFrom Secret gone: not in the input; any of the variables before it") {
		t.Errorf("warnings: %q", warnings)
	}
}

// A ConfigMap that is not in the input, by envFrom or by key, replaces the
// value before it as one in the input would: the earlier value is not kept.
func TestEnvMissingConfigMapReplaces(t *testing.T) {
	c, warnings := convert(t, `kind: ConfigMap
metadata: {name: cm}
data: {DB_HOST: placeholder, MODE: dev}
---
kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: app
    image: docker.io/library/busybox:1
    command: [/bin/sh, -c, "echo $(DB_HOST) $(MODE) $(EXTRA)"]
    envFrom:
    - configMapRef: {name: cm}
    - secretRef: {name: hidden}
    - configMapRef: {name: gone}
    env:
    - name: DB_HOST
      valueFrom: {configMapKeyRef: {name: other, key: host}}
`, Options{})
	ct := c.Containers["app"]
	if _, ok := ct.Env["DB_HOST"]; ok {
		t.Errorf("DB_HOST kept the value before it: %q", ct.Env)
	}
	if strings.Contains(strings.Join(ct.Command, " "), "placeholder") {
		t.Errorf("command: %q", ct.Command)
	}
	if !hasWarning(warnings, "envFrom ConfigMap gone: any of the variables before it") || !hasWarning(warnings, "one of those of Secret hidden or ConfigMap gone") {
		t.Errorf("warnings: %q", warnings)
	}
}

// A path with a "/" at its end, which Kubernetes and podman take, is taken
// without it, not refused.
func TestTrailingSlashPaths(t *testing.T) {
	c, warnings := convert(t, `kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: app
    image: docker.io/library/nginx:1
    workingDir: /app/
    volumeMounts:
    - {name: html, mountPath: /usr/share/nginx/html/}
  volumes:
  - name: html
    hostPath: {path: /srv/www/, type: Directory}
`, Options{})
	ct := c.Containers["app"]
	if !slices.Equal(ct.Binds, []string{"/srv/www:/usr/share/nginx/html"}) || ct.Workdir != "/app" {
		t.Errorf("binds %q, workdir %q; warnings %q", ct.Binds, ct.Workdir, warnings)
	}
}

// A path with ".." in it is refused as it was, not resolved.
func TestDotDotPathRefused(t *testing.T) {
	c, warnings := convert(t, `kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: app
    image: docker.io/library/nginx:1
    volumeMounts:
    - {name: html, mountPath: /usr/share/nginx/html}
  volumes:
  - name: html
    hostPath: {path: /srv/www/../../etc, type: Directory}
`, Options{})
	if b := c.Containers["app"].Binds; len(b) != 0 || !hasWarning(warnings, "not converted: a bind takes full paths") {
		t.Errorf("binds %q; warnings %q", b, warnings)
	}
}

// An envFrom Secret with no keys loses nothing and is not warned of; one not
// in the input is said to be, as which variables it sets is not known.
func TestEnvFromSecretKeys(t *testing.T) {
	_, warnings := convert(t, `kind: Secret
metadata: {name: empty}
---
kind: Pod
metadata: {name: web}
spec:
  containers:
  - name: app
    image: docker.io/library/busybox:1
    envFrom:
    - secretRef: {name: empty}
    - secretRef: {name: gone}
`, Options{})
	if hasWarning(warnings, "Secret empty") {
		t.Errorf("a Secret with no keys is warned of: %q", warnings)
	}
	if !hasWarning(warnings, "Secret gone, not in the input, so its variables are not known: not converted") {
		t.Errorf("warnings: %q", warnings)
	}
}

// The header says the spec was converted, and to read the warnings, but
// names no tool.
func TestHeaderText(t *testing.T) {
	if strings.Contains(Header, "spawnah") || !strings.HasPrefix(Header, "# Converted from podman kube YAML.") || !strings.Contains(Header, "warnings") {
		t.Errorf("header:\n%s", Header)
	}
	for line := range strings.Lines(Header) {
		if !strings.HasPrefix(line, "# ") || len(line) > 80 {
			t.Errorf("not a short comment: %q", line)
		}
	}
}
