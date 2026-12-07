// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/console"
)

func TestExecVM(t *testing.T) {
	f := newFixture(t)
	f.env.root = true
	f.writeSpec("project = \"lab\"\n[vm.db]\nimage = \"x\"\n")
	key := filepath.Join(t.TempDir(), "ed25519")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, addr, keyPath := "running", "vsock/42", key
	var probeErr error
	var probes int
	f.env.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "machinectl":
			if strings.Join(args, " ") != "show lab-db --property=State --property=SSHAddress --property=SSHPrivateKeyPath" {
				t.Errorf("machinectl %q", args)
			}
			return []byte("State=" + state + "\nSSHAddress=" + addr + "\nSSHPrivateKeyPath=" + keyPath + "\n"), nil
		case "ssh":
			probes++
			if got := strings.Join(args, " "); !strings.HasSuffix(got, "BatchMode=yes -T -- root@"+addr+" true") {
				t.Errorf("probe %s", got)
			}
			return nil, probeErr
		}
		t.Errorf("ran %s %q", name, args)
		return nil, errors.New("no")
	}
	var gotArgs []string
	var gotMode console.Mode
	f.env.interact = func(args, _ []string, mode console.Mode) (int, error) {
		gotArgs, gotMode = args, mode
		return 4, nil
	}
	var typed string
	var consoleErr error
	f.env.onConsole = func(_ context.Context, socket, command string, out io.Writer) (int, error) {
		if socket != "/run/spawnah/lab-db/console" {
			t.Errorf("socket %s", socket)
		}
		typed = command
		_, _ = io.WriteString(out, "from the console\n")
		return 6, consoleErr
	}
	exec := func(args ...string) (int, string) {
		f.out.Reset()
		gotArgs, typed = nil, ""
		return run(f.env, append([]string{"exec", "-f", f.specPath}, args...)), f.out.String()
	}

	// Over SSH on its vsock, with vmspawn's key and nobody's settings.
	if code, out := exec("db", "ls", "-la", "it's"); code != 4 {
		t.Fatalf("code %d\n%s", code, out)
	}
	got := strings.Join(gotArgs, " ")
	for _, want := range []string{"ssh -F /dev/null -o ProxyCommand=/usr/lib/systemd/systemd-ssh-proxy %h %p", "-i " + key,
		"-o UserKnownHostsFile=/dev/null", ` -T -- root@vsock/42 'ls' '-la' 'it'\''s'`} {
		if !strings.Contains(got, want) {
			t.Errorf("args %s: no %q", got, want)
		}
	}
	// A shell; -it.
	exec("-it", "db")
	if got := strings.Join(gotArgs, " "); !strings.HasSuffix(got, " -tt -- root@vsock/42") || gotMode != console.Terminal {
		t.Errorf("shell: %s, mode %d", got, gotMode)
	}
	// Another user.
	exec("-u", "1000:10", "db", "id")
	if got := gotArgs[len(gotArgs)-1]; got != `exec setpriv --reuid=1000 --regid=10 --clear-groups -- /bin/sh -c ''\''id'\'''` {
		t.Errorf("-u: %s", got)
	}
	exec("-u", "1000", "db")
	if got := gotArgs[len(gotArgs)-1]; got != `exec setpriv --reuid=1000 --regid=1000 --clear-groups -- /bin/sh -c 'exec /bin/sh -l'` {
		t.Errorf("-u shell: %s", got)
	}

	// No SSH: typed at the console, with a word that it was.
	probeErr = errors.New("reset")
	code, out := exec("db", "ls", "/")
	if code != 6 || typed != "'ls' '/'" || gotArgs != nil || !strings.Contains(out, "does not answer SSH on its vsock; typing the command at its console") ||
		!strings.Contains(out, "from the console") {
		t.Errorf("console: code %d, typed %q\n%s", code, typed, out)
	}
	// A shell is the console's, attached.
	for _, args := range [][]string{{"db"}, {"-it", "db"}, {"-u", "root", "db"}} {
		if code, out := exec(args...); code != exitError || typed != "" || gotArgs != nil ||
			!strings.Contains(out, "attaching to its console, which ^] detaches from\nspawnah: the console needs a terminal") {
			t.Errorf("%q: code %d\n%s", args, code, out)
		}
	}
	// Not what the console cannot do.
	for _, args := range [][]string{{"-i", "db", "cat"}, {"-u", "1000", "db"}, {"-i", "db"}} {
		if code, out := exec(args...); code != exitError || typed != "" || !strings.Contains(out, "attach to its console with: spawnah exec db") {
			t.Errorf("%q: code %d\n%s", args, code, out)
		}
	}
	consoleErr = console.ErrNoPrompt
	if code, out := exec("db", "true"); code != exitError || !strings.Contains(out, "inject.console_autologin = true") {
		t.Errorf("no prompt: code %d\n%s", code, out)
	}
	consoleErr = nil
	probeErr = nil

	// Neither an address nor a key that is not as vmspawn makes them is
	// used: the console is, without asking ssh.
	for _, c := range []struct{ addr, key string }{{"vsock/42 -oProxyCommand=x", key}, {"vsock/42", "relative"}, {"vsock/42", "/nonexistent"}} {
		addr, keyPath, probes = c.addr, c.key, 0
		if code, _ := exec("db", "true"); code != 6 || probes != 0 || gotArgs != nil {
			t.Errorf("%+v: code %d, probes %d", c, code, probes)
		}
	}
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	addr, keyPath, probes = "vsock/42", key, 0
	if code, _ := exec("db", "true"); code != 6 || probes != 0 {
		t.Errorf("readable key: code %d, probes %d", code, probes)
	}
	if err := os.Chmod(key, 0o600); err != nil {
		t.Fatal(err)
	}

	state = "closing"
	if code, out := exec("db", "true"); code != exitError || !strings.Contains(out, "lab-db is not running") {
		t.Errorf("stopped: code %d\n%s", code, out)
	}
	state = "running"

	// ps: the guest's own.
	f.out.Reset()
	if code := run(f.env, []string{"ps", "-f", f.specPath, "db"}); code != exitError ||
		!strings.HasSuffix(strings.Join(gotArgs, " "), "root@vsock/42 'ps' '-ww' '-eo' 'pid,user,time,rss,args'") {
		t.Errorf("ps: code %d, args %q\n%s", code, gotArgs, f.out)
	}
	f.env.interact = func([]string, []string, console.Mode) (int, error) { return 0, nil }
	f.out.Reset()
	if code := run(f.env, []string{"ps", "-f", f.specPath, "db"}); code != exitOK {
		t.Errorf("ps: code %d\n%s", code, f.out)
	}
	f.out.Reset()
	if code := run(f.env, []string{"ps", "--json", "-f", f.specPath, "db"}); code != exitError || !strings.Contains(f.out.String(), "for a container's processes") {
		t.Errorf("ps --json: code %d\n%s", code, f.out)
	}
}
