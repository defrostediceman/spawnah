// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package unit

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/ctnet"
	"github.com/defrostediceman/spawnah/internal/resource"
)

// containerService runs a container as systemd-nspawn@.service does: in a
// delegated cgroup, ready when nspawn says. nspawn's init is PID 1, else a
// program that is no init would ignore the stop signal.
func containerService(r resource.Resource, o Options) string {
	ct, run := r.Container, r.Container.Run
	args := []string{"/usr/bin/systemd-nspawn", "--quiet", "--keep-unit", "--machine=" + ct.Machine,
		"--directory=" + run.Root, "--volatile=overlay", "--private-users=pick", "--private-users-ownership=map",
		"--as-pid2", "--kill-signal=SIGRTMIN+3",
		// Any kind of socket, said outright: systemd is to allow fewer by default.
		"--restrict-address-families="}
	// The host's stub resolver is unreachable from a container's own networks,
	// so it gets the upstream servers. Only a container that has a namespace
	// of its own has one taken away at the stop.
	netPre, netPost := "", ""
	if ct.OwnNetwork() {
		netPost = "ExecStopPost=" + quoteArgs(o.Bin, "internal", "ct-net-down", "--netns", ct.Netns()) + "\n"
		netArgs := []string{"--netns", ct.Netns()}
		for i, n := range ct.NICs {
			link := ctnet.Link{Kind: ctnet.KindNetwork, Tap: n.Tap, MAC: n.MAC, Bridge: n.Bridge}
			if n.Switch {
				link.Kind = ctnet.KindSwitch
			}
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
			if link.DHCP = hl.DHCP(); !link.DHCP {
				link.Address, _ = netip.ParsePrefix(hl.Address)
			}
			if hl.Gateway != "" {
				link.Gateway, _ = netip.ParseAddr(hl.Gateway)
			}
			netArgs = append(netArgs, "--link", link.String())
		}
		netPre = "ExecStartPre=" + quoteArgs(append([]string{o.Bin, "internal", "ct-net-up"}, netArgs...)...) + "\n"
		args = append(args, "--network-namespace-path="+ctnet.Path(ct.Netns()))
		switch {
		case ct.HostLink.DHCP():
			// ct-net-up may wait for a bridge, its spanning tree and then a
			// lease: longer than a unit may take to start by default.
			netPre = "TimeoutStartSec=150\n" + netPre
			// The lease's servers, in a file that follows it as it changes.
			args = append(args, "--resolv-conf=off")
			if !slices.ContainsFunc(ct.Binds, func(b string) bool { return strings.HasSuffix(strings.TrimSuffix(b, ":ro"), ":/etc/resolv.conf") }) {
				args = append(args, "--bind-ro="+ctnet.ResolvConf(ct.Netns())+":/etc/resolv.conf")
			}
		case ct.Isolated:
			// Without one, a lookup fails at once rather than waiting on a
			// server it cannot reach.
			args = append(args, "--resolv-conf=off")
		default:
			args = append(args, "--resolv-conf=copy-uplink")
		}
	} else {
		args = append(args, "--resolv-conf=copy-host")
	}
	if run.User != "" && run.User != "root" {
		args = append(args, "--uid="+run.User)
	}
	dir := run.Dir
	if dir == "" {
		dir = "/"
	}
	args = append(args, "--chdir="+dir)
	for _, name := range slices.Sorted(maps.Keys(run.Env)) {
		args = append(args, "--setenv="+name+"="+run.Env[name])
	}
	for _, name := range slices.Sorted(maps.Keys(ct.EnvFiles)) {
		args = append(args, "--setenv="+name)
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
	// systemd decrypts encrypted files into the credentials directory; plain
	// ones are passed as they are.
	var load string
	for _, name := range slices.Sorted(maps.Keys(ct.Credentials)) {
		from := ct.Credentials[name]
		if resource.Encrypted(from) {
			load += "LoadCredentialEncrypted=" + name + ":" + from + "\n"
			from = credsDir + "/" + name
		}
		args = append(args, "--load-credential="+name+":"+from)
	}
	args = append(append(args, "--"), run.Argv...)
	// ct-run becomes nspawn, with the values in its environment: a command
	// line, or a unit, would show them to every user of the host.
	if len(ct.EnvFiles) > 0 {
		wrap := []string{o.Bin, "internal", "ct-run"}
		for _, name := range slices.Sorted(maps.Keys(ct.EnvFiles)) {
			from := ct.EnvFiles[name]
			setting := "LoadCredential="
			if resource.Encrypted(from) {
				setting = "LoadCredentialEncrypted="
			}
			load += setting + name + ":" + from + "\n"
			wrap = append(wrap, "--env", name)
		}
		args = append(append(wrap, "--"), args...)
	}

	deps := "After=network-online.target\nWants=network-online.target\n"
	for _, n := range ct.NICs {
		netUnit := resource.UnitName(r.Project, resource.KindNetwork, n.Network)
		deps += fmt.Sprintf("Requires=%s\nAfter=%s\n", netUnit, netUnit)
	}
	for _, after := range ct.After {
		deps += "After=" + after + "\n"
	}
	var reads []string
	for _, b := range ct.Binds {
		from, _, _ := strings.Cut(b, ":")
		reads = append(reads, from)
	}
	for _, files := range []map[string]string{ct.Credentials, ct.EnvFiles} {
		for _, from := range files {
			reads = append(reads, from)
		}
	}
	wants, mounts := mountsFor(o, resource.UnitName(r.Project, r.Kind, r.Name), reads...)
	deps += wants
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
	// A killed nspawn leaves mounts behind that its next start would refuse.
	cleanup := quoteArgs("/usr/bin/systemd-nspawn", "--quiet", "--cleanup", "--machine="+ct.Machine, "--directory="+run.Root)
	return fmt.Sprintf(`[Unit]
Description=container %s/%s
%s
[Service]
Type=notify
Delegate=yes
KillMode=mixed
TimeoutStopSec=60
%s%s%s%sExecStart=%s
ExecStartPost=-%s
ExecStopPost=-%s
%sRestart=%s

[Install]
WantedBy=multi-user.target

%s`, r.Project, r.Name, deps, load, limits, mounts, netPre,
		strings.ReplaceAll(quoteArgs(args...), credsDir, "%d"),
		quoteArgs(o.Bin, "internal", "ct-ready", "--project", r.Project, "--name", r.Name)+" --main-pid ${MAINPID}", cleanup, netPost, restart, metadata(r))
}
