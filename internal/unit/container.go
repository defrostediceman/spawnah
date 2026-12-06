// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package unit

import (
	"fmt"
	"strings"

	"github.com/defrostediceman/spawnah/internal/resource"
)

// containerService runs a container under systemd-nspawn, as systemd's own
// systemd-nspawn@.service does: in the unit's cgroup, which it is given to
// manage, and ready when nspawn says so.
//
// The root is mounted read-only and the container gets users of its own,
// mapped onto the root without changing a file in it. Writable binds are
// mapped likewise, so a host file of user N is user N's in the container.
// nspawn's own small init is PID 1 and the program PID 2: a program that is
// not an init system would otherwise ignore the signal to stop. SIGRTMIN+3
// has that init stop the program with SIGTERM and wait for it. The host's
// network is shared.
func containerService(r resource.Resource, o Options) string {
	ct := r.Container
	args := []string{"/usr/bin/systemd-nspawn", "--quiet", "--keep-unit", "--machine=" + ct.Machine,
		"--directory=" + ct.Root, "--read-only", "--private-users=pick", "--private-users-ownership=map",
		"--as-pid2", "--kill-signal=SIGRTMIN+3", "--resolv-conf=bind-host"}
	if ct.User != "" {
		args = append(args, "--uid="+ct.User)
	}
	if ct.Workdir != "" {
		args = append(args, "--chdir="+ct.Workdir)
	}
	for _, name := range sortedNames(ct.Env) {
		args = append(args, "--setenv="+name+"="+ct.Env[name])
	}
	for _, b := range ct.Binds {
		if pair, ok := strings.CutSuffix(b, ":ro"); ok {
			args = append(args, "--bind-ro="+pair)
		} else {
			args = append(args, "--bind="+b+":idmap")
		}
	}
	if len(ct.Capabilities) > 0 {
		args = append(args, "--capability="+strings.Join(ct.Capabilities, ","))
	}
	// Encrypted files are decrypted by systemd into the unit's credentials
	// directory, and passed on from there; plain ones are passed on as they
	// are. Either way the program reads them from $CREDENTIALS_DIRECTORY.
	var load string
	for _, name := range sortedNames(ct.Credentials) {
		from := ct.Credentials[name]
		if resource.Encrypted(from) {
			load += "LoadCredentialEncrypted=" + name + ":" + from + "\n"
			from = credsDir + "/" + name
		}
		args = append(args, "--load-credential="+name+":"+from)
	}
	args = append(append(args, "--"), ct.Command...)

	deps := "After=network-online.target\nWants=network-online.target\n"
	for _, after := range ct.After {
		deps += "After=" + after + "\n"
	}
	// Started again after a stop of its own, sooner at first and then less
	// often, up to every five minutes, for as long as it keeps stopping.
	restart := map[string]string{"": "always", "on-failure": "on-failure", "never": "no"}[ct.Restart] +
		"\nRestartSec=1\nRestartSteps=10\nRestartMaxDelaySec=300"
	var limits string
	if ct.Memory > 0 {
		limits += fmt.Sprintf("MemoryMax=%d\n", ct.Memory)
	}
	if ct.CPUQuota > 0 {
		limits += fmt.Sprintf("CPUQuota=%d%%\n", ct.CPUQuota)
	}
	return header + fmt.Sprintf(`[Unit]
Description=spawnah container %s/%s
%s
[Service]
Type=notify
Delegate=yes
KillMode=mixed
TimeoutStopSec=60
%s%sExecStart=%s
Restart=%s

[Install]
WantedBy=multi-user.target

%s`, r.Project, r.Name, deps, load, limits,
		strings.ReplaceAll(quoteArgs(args...), credsDir, "%d"), restart, metadata(r))
}
