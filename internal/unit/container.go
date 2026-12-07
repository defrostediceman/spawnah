// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package unit

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/defrostediceman/spawnah/internal/ctnet"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// containerService runs a container under systemd-nspawn, as systemd's own
// systemd-nspawn@.service does: in the unit's cgroup, which it is given to
// manage, and ready when nspawn says so.
//
// The image's unpacked files are the lower layer of the container's root,
// with a layer over them that goes with the container: it can write
// anywhere, as under podman, and only what is in a bind outlasts it. The
// unpacked image is never written, so containers of one image share it. The
// container gets users of its own, mapped onto the image's files without
// changing one. Writable binds are mapped likewise, so a host file of user N
// is user N's in the container. nspawn's own small init is PID 1 and the
// program PID 2: a program that is not an init system would otherwise ignore
// the signal to stop. SIGRTMIN+3 has that init stop the program with SIGTERM
// and wait for it. With no network of its own it shares the host's.
//
// r.Container.Run must be set: it is what the unit runs.
func containerService(r resource.Resource, o Options) string {
	ct, run := r.Container, r.Container.Run
	args := []string{"/usr/bin/systemd-nspawn", "--quiet", "--keep-unit", "--machine=" + ct.Machine,
		"--directory=" + run.Root, "--volatile=overlay", "--private-users=pick", "--private-users-ownership=map",
		"--as-pid2", "--kill-signal=SIGRTMIN+3"}
	// One on networks of its own has an address on each and none of the
	// host's, so the host's stub resolver, at 127.0.0.53, is not one it can
	// reach: it is given the servers the host's resolver uses, which are the
	// ones the networks' DHCP servers give out too.
	// The namespace is taken away after every stop, whatever the unit now
	// says: the unit an update writes is read before the stop that comes
	// with it, and one that has lost its networks must still lose its
	// namespace. Down copes with one that is not there.
	netPre, netPost := "", "ExecStopPost="+quoteArgs(o.Bin, "internal", "ct-net-down", "--netns", ct.Netns())+"\n"
	if ct.OwnNetwork() {
		netArgs := []string{"--netns", ct.Netns()}
		for i, n := range ct.NICs {
			link := ctnet.Link{Kind: ctnet.KindNetwork, Tap: n.Tap, MAC: n.MAC, Bridge: n.Bridge}
			if i == 0 && ct.IP != "" {
				link.IP, _ = netip.ParseAddr(ct.IP)
			}
			netArgs = append(netArgs, "--link", link.String())
		}
		if hl := ct.HostLink; hl != nil {
			link := ctnet.Link{Kind: hl.Kind, Tap: hl.Tap, MAC: hl.MAC}
			if hl.Kind == ctnet.KindBridge {
				link.Bridge = hl.Parent
			} else {
				link.Parent = hl.Parent
			}
			link.Address, _ = netip.ParsePrefix(hl.Address)
			if hl.Gateway != "" {
				link.Gateway, _ = netip.ParseAddr(hl.Gateway)
			}
			netArgs = append(netArgs, "--link", link.String())
		}
		netPre = "ExecStartPre=" + quoteArgs(append([]string{o.Bin, "internal", "ct-net-up"}, netArgs...)...) + "\n"
		args = append(args, "--network-namespace-path="+ctnet.Path(ct.Netns()))
		if ct.Isolated {
			// Without one, a lookup fails at once rather than waiting on a
			// server it cannot reach.
			args = append(args, "--resolv-conf=off")
		} else {
			args = append(args, "--resolv-conf=copy-uplink")
		}
	} else {
		args = append(args, "--resolv-conf=copy-host")
	}
	if run.User != "" && run.User != "root" {
		args = append(args, "--uid="+run.User)
	}
	// As podman: / where nothing says otherwise. nspawn would start a user
	// other than root in its home directory.
	dir := run.Dir
	if dir == "" {
		dir = "/"
	}
	args = append(args, "--chdir="+dir)
	for _, name := range sortedNames(run.Env) {
		args = append(args, "--setenv="+name+"="+run.Env[name])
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
	args = append(append(args, "--"), run.Argv...)

	deps := "After=network-online.target\nWants=network-online.target\n"
	for _, n := range ct.NICs {
		netUnit := resource.UnitName(r.Project, resource.KindNetwork, n.Network)
		deps += fmt.Sprintf("Requires=%s\nAfter=%s\n", netUnit, netUnit)
	}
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
%s%s%sExecStart=%s
ExecStartPost=-%s
%sRestart=%s

[Install]
WantedBy=multi-user.target

%s`, r.Project, r.Name, deps, load, limits, netPre,
		strings.ReplaceAll(quoteArgs(args...), credsDir, "%d"),
		quoteArgs(o.Bin, "internal", "ct-ready", "--project", r.Project, "--name", r.Name)+" --main-pid ${MAINPID}", netPost, restart, metadata(r))
}
