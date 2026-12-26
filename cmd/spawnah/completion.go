// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/hint"
)

// cliFlag is a flag as a shell completes it. arg is empty for a flag that
// takes no value, "FILE" for one that takes a path, or what the value is.
type cliFlag struct {
	name, arg, about string
}

// cliCommand is a command as the shells and the manual page know it. Its
// flags are checked against the ones the command parses by a test.
type cliCommand struct {
	name, about string
	flags       []cliFlag
	// subs are the words the command takes first, such as images' prune.
	subs []string
	// files is true when the command's arguments are paths.
	files bool
}

var (
	flagSpec    = cliFlag{"-f", "FILE", "spec file"}
	flagVerbose = cliFlag{"-v", "", "show the output of a command that failed"}
	flagLabel   = cliFlag{"-l", "KEY=VALUE", "only the VMs with this label"}
	flagEnv     = cliFlag{"-e", "ENV", "only the VMs of this environment"}
	flagJSON    = cliFlag{"--json", "", "print JSON, for a program to read"}
	flagYes     = cliFlag{"-y", "", "do not ask before destroying data"}
	flagReplace = cliFlag{"--replace", "VM", "build the VM's disk again, losing what is on it"}
)

func specFlags(more ...cliFlag) []cliFlag {
	return append([]cliFlag{flagSpec, flagVerbose}, more...)
}

var cliCommands = []cliCommand{
	{name: "plan", about: "show what would change", flags: specFlags(flagLabel, flagEnv, flagJSON, flagReplace)},
	{name: "up", about: "make this host match the spec", flags: specFlags(flagLabel, flagEnv, flagReplace, flagYes)},
	{name: "refresh", about: "ephemeral VMs & running containers onto images that have moved", flags: specFlags(flagLabel, flagEnv, flagYes)},
	{name: "down", about: "stop everything, keeping disks", flags: specFlags(flagLabel, flagEnv)},
	{name: "destroy", about: "remove everything, disks included", flags: specFlags(flagLabel, flagEnv, flagYes)},
	{name: "start", about: "start the VMs and containers named", flags: specFlags()},
	{name: "stop", about: "stop the VMs and containers named", flags: specFlags(
		cliFlag{"--until-boot", "", "leave them to start at the host's next boot"})},
	{name: "restart", about: "restart the VMs and containers named", flags: specFlags()},
	{name: "status", about: "installed resources, their state and addresses; -f scopes to a spec", flags: specFlags(flagLabel, flagEnv, flagJSON,
		cliFlag{"--check", "", "print only what is wrong, and exit 2 if anything is"})},
	{name: "ps", about: "installed VMs and containers that are up, or one's processes", flags: specFlags(flagLabel, flagEnv, flagJSON)},
	{name: "top", about: "the processes running in a VM or container", flags: specFlags(flagLabel, flagEnv, flagJSON)},
	{name: "cp", about: "copy between the host and a running container", flags: specFlags(), files: true},
	{name: "config", about: "the spec as spawnah reads it, templates filled in", flags: []cliFlag{flagSpec}},
	{name: "export", about: "the spec as plain systemd files, for a host without spawnah", flags: []cliFlag{flagSpec, flagLabel, flagEnv,
		{"-o", "DIR", "write the files under this directory"},
		{"--arch", "ARCH", "the architecture of the host they are for, amd64 or arm64"},
		{"--base-dir", "DIR", "where relative paths in the spec start on the host they are for"},
		{"--replace", "", "with -o, write over the files an earlier export wrote"}}},
	{name: "convert", about: "podman kube YAML as a spawnah spec", files: true, flags: []cliFlag{
		{"--project", "NAME", "the spec's project, in place of the first pod's name"}}},
	{name: "inspect", about: "all spawnah knows of what is named, as JSON", flags: specFlags(
		cliFlag{"--format", "TEMPLATE", "print each through this Go template"})},
	{name: "stats", about: "processor, memory and disk use", flags: specFlags(flagLabel, flagEnv, flagJSON,
		cliFlag{"--no-stream", "", "show the figures once"})},
	{name: "exec", about: "run a command, or a shell, in a VM or container", flags: specFlags(
		cliFlag{"-u", "USER", "who to run as in a container"},
		cliFlag{"-i", "", "pipes, even on a terminal"},
		cliFlag{"-t", "", "a terminal, even when this is not one"},
		cliFlag{"--console", "", "attach to a VM's console"},
		cliFlag{"--escape", "KEY", "the key that detaches from the console, as ^A"})},
	{name: "logs", about: "what a container's program, or a VM, has printed", flags: specFlags(
		cliFlag{"--follow", "", "go on printing what comes"},
		cliFlag{"-F", "", "the same as --follow"},
		cliFlag{"-n", "LINES", "only the last this many lines, or all"},
		cliFlag{"--tail", "LINES", "the same as -n"},
		cliFlag{"--since", "TIME", "only what came since this time"},
		cliFlag{"-t", "", "show when each line came"},
		cliFlag{"--timestamps", "", "the same as -t"})},
	{name: "images", about: "the cached disks, unpacked images and imports", subs: []string{"prune", "rm"}},
	{name: "image", about: "podman's image ls, rm and prune -a", subs: []string{"ls", "rm", "prune"}},
	{name: "rmi", about: "remove cached disks, unpacked images or imports"},
	{name: "import", about: "take a disk file in, for a VM's disk_import", files: true, flags: []cliFlag{
		{"--digest", "sha256:HEX", "the file's sha256, which must match"},
		{"--size", "BYTES", "the file's size, which must match"},
		{"--json", "", "print JSON"}}},
	{name: "api", about: "turn the local Varlink API on or off", subs: []string{"enable", "disable"}},
	{name: "check", about: "check that this host has what spawnah needs"},
	{name: "update", about: "download, verify and install the latest release", flags: []cliFlag{
		{"--tag", "TAG", "install this release instead of the latest"}}},
	{name: "completion", about: "print a shell's completion script", subs: []string{"bash", "zsh", "fish"}},
	{name: "version", about: "print the version"},
	{name: "help", about: "list the commands"},
}

func cmdCompletion(e env, args []string) int {
	gen := map[string]func(io.Writer){"bash": bashCompletion, "zsh": zshCompletion, "fish": fishCompletion}
	if len(args) != 1 || gen[args[0]] == nil {
		return e.fail(hint.New("completion takes a shell: bash, zsh or fish",
			"spawnah completion bash > /etc/bash_completion.d/spawnah, for one"))
	}
	gen[args[0]](e.stdout)
	return exitOK
}

func flagNames(c cliCommand, pick func(cliFlag) bool) string {
	var out []string
	for _, f := range c.flags {
		if pick(f) {
			out = append(out, f.name)
		}
	}
	return strings.Join(out, " ")
}

// sq is s for a shell's single quotes.
func sq(s string) string { return strings.ReplaceAll(s, "'", `'\''`) }

// zshText is s for a description or message in _arguments.
func zshText(s string) string {
	return strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, ":", `\:`).Replace(s)
}

func commandNames() string {
	var out []string
	for _, c := range cliCommands {
		out = append(out, c.name)
	}
	return strings.Join(out, " ")
}

func bashCompletion(w io.Writer) {
	fmt.Fprintf(w, `# bash completion for spawnah; made by: spawnah completion bash
_spawnah() {
    local cur prev words cword
    # Words as typed, with NAME:PATH and KEY=VALUE kept whole.
    if declare -F _get_comp_words_by_ref >/dev/null; then
        _get_comp_words_by_ref -n := cur prev words cword
    else
        words=("${COMP_WORDS[@]}") cword=$COMP_CWORD
        cur=${words[cword]} prev=${words[cword-1]}
    fi
    local flags= values= fileflags= subs= files=
    if ((cword == 1)); then
        mapfile -t COMPREPLY < <(compgen -W "%s" -- "$cur")
        return
    fi
    case ${words[1]} in
`, commandNames())
	for _, c := range cliCommands {
		var set []string
		add := func(name, v string) {
			if v != "" {
				set = append(set, fmt.Sprintf("%s=%q", name, v))
			}
		}
		add("flags", flagNames(c, func(cliFlag) bool { return true }))
		add("values", flagNames(c, func(f cliFlag) bool { return f.arg != "" }))
		add("fileflags", flagNames(c, func(f cliFlag) bool { return f.arg == "FILE" }))
		add("subs", strings.Join(c.subs, " "))
		if c.files {
			add("files", "1")
		}
		if len(set) > 0 {
			fmt.Fprintf(w, "    %s) %s ;;\n", c.name, strings.Join(set, " "))
		}
	}
	fmt.Fprint(w, `    esac
    if [[ " $values " == *" $prev "* ]]; then
        if [[ " $fileflags " == *" $prev "* ]]; then
            compopt -o filenames
            mapfile -t COMPREPLY < <(compgen -f -- "$cur")
        fi
        return
    fi
    if [[ $cur == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "$flags" -- "$cur")
    elif [[ -n $subs ]] && ((cword == 2)); then
        mapfile -t COMPREPLY < <(compgen -W "$subs" -- "$cur")
    elif [[ -n $files ]]; then
        compopt -o filenames
        mapfile -t COMPREPLY < <(compgen -f -- "$cur")
    fi
}
complete -F _spawnah spawnah
`)
}

func zshCompletion(w io.Writer) {
	fmt.Fprint(w, `#compdef spawnah
# zsh completion for spawnah; made by: spawnah completion zsh

_spawnah() {
  local -a commands
  commands=(
`)
	for _, c := range cliCommands {
		fmt.Fprintf(w, "    '%s:%s'\n", c.name, sq(c.about))
	}
	fmt.Fprint(w, `  )
  if (( CURRENT == 2 )); then
    _describe command commands
    return
  fi
  local cmd=$words[2]
  shift words
  (( CURRENT-- ))
  case $cmd in
`)
	for _, c := range cliCommands {
		var specs []string
		for _, f := range c.flags {
			spec := f.name + "[" + zshText(f.about) + "]"
			switch {
			case f.arg == "FILE":
				spec += ":file:_files"
			case f.arg != "":
				spec += ":" + zshText(strings.ToLower(f.arg)) + ":"
			}
			if f.name == "-l" || f.name == "-e" || f.name == "--replace" {
				spec = "*" + spec
			}
			specs = append(specs, "'"+sq(spec)+"'")
		}
		switch {
		case len(c.subs) > 0:
			specs = append(specs, "'1:command:("+strings.Join(c.subs, " ")+")'", "'*:name:'")
		case c.files:
			specs = append(specs, "'*:file:_files'")
		}
		if len(specs) > 0 {
			fmt.Fprintf(w, "    %s) _arguments %s ;;\n", c.name, strings.Join(specs, " "))
		}
	}
	fmt.Fprint(w, `  esac
}

# Loaded from fpath, or sourced.
if [[ $funcstack[1] == _spawnah ]]; then
  _spawnah "$@"
else
  compdef _spawnah spawnah
fi
`)
}

func fishCompletion(w io.Writer) {
	fmt.Fprint(w, "# fish completion for spawnah; made by: spawnah completion fish\ncomplete -c spawnah -f\n")
	for _, c := range cliCommands {
		fmt.Fprintf(w, "complete -c spawnah -n __fish_use_subcommand -a %s -d '%s'\n", c.name, sq(c.about))
	}
	for _, c := range cliCommands {
		cond := "__fish_seen_subcommand_from " + c.name
		for _, f := range c.flags {
			opt := "-s " + strings.TrimPrefix(f.name, "-")
			if strings.HasPrefix(f.name, "--") {
				opt = "-l " + strings.TrimPrefix(f.name, "--")
			}
			switch {
			case f.arg == "FILE":
				opt += " -r -F"
			case f.arg != "":
				opt += " -x"
			}
			fmt.Fprintf(w, "complete -c spawnah -n '%s' %s -d '%s'\n", cond, opt, sq(f.about))
		}
		if len(c.subs) > 0 {
			fmt.Fprintf(w, "complete -c spawnah -n '%s; and not __fish_seen_subcommand_from %s' -a '%s'\n",
				cond, strings.Join(c.subs, " "), strings.Join(c.subs, " "))
		}
		if c.files {
			fmt.Fprintf(w, "complete -c spawnah -n '%s' -F\n", cond)
		}
	}
}

// usageSection is the entries of one section of the usage text, each a
// term and its description, joined from the lines it runs over.
func usageSection(title string) [][2]string {
	var out [][2]string
	in := false
	for _, line := range strings.Split(usage, "\n") {
		switch {
		case line == title+":":
			in = true
		case !in:
		case line == "":
			in = false
		case strings.HasPrefix(line, "            "):
			out[len(out)-1][1] = strings.TrimSpace(out[len(out)-1][1] + " " + strings.TrimSpace(line))
		default:
			term, about, _ := strings.Cut(strings.TrimSpace(line), "  ")
			out = append(out, [2]string{term, strings.TrimSpace(about)})
		}
	}
	return out
}

// roff escapes text for the manual page.
func roff(s string) string {
	s = strings.NewReplacer(`\`, `\e`, "-", `\-`).Replace(s)
	if strings.HasPrefix(s, ".") || strings.HasPrefix(s, "'") {
		s = `\&` + s
	}
	return s
}

// manTerm is a flag, in bold, and what it takes, in italics.
func manTerm(flag, arg string) string {
	if arg == "" {
		return ".B " + roff(flag)
	}
	return fmt.Sprintf(".BI \"%s \" \"%s\"", roff(flag), roff(arg))
}

func manPage(w io.Writer) {
	fmt.Fprint(w, `.\" Made by spawnah's tests from its usage text; do not edit.
.TH SPAWNAH 1 "" "spawnah" "User Commands"
.SH NAME
spawnah \- declarative VMs, containers and virtual networks on systemd
.SH SYNOPSIS
.B spawnah
.I command
.RI [ flags ]
.RI [ argument ...]
.SH DESCRIPTION
.B spawnah
makes a host's virtual machines, containers and networks match a spec, one
TOML file, as units of systemd's own:
.BR systemd\-vmspawn (1)
runs the VMs and
.BR systemd\-nspawn (1)
the containers. There is no state file: each unit records what it is, and
.B plan
compares those with the spec.
.SH COMMANDS
`)
	for _, c := range usageSection("Commands") {
		fmt.Fprintf(w, ".TP\n.B %s\n%s\n", roff(c[0]), roff(c[1]))
	}
	fmt.Fprint(w, ".SH FLAGS\n")
	for _, f := range usageSection("Flags") {
		name, arg, _ := strings.Cut(f[0], " ")
		fmt.Fprintf(w, ".TP\n%s\n%s\n", manTerm(name, arg), roff(f[1]))
	}
	fmt.Fprint(w, ".SS Flags of one command\n")
	general := []string{"-f", "-v", "-l", "-e", "--json", "--check", "-y", "--replace"}
	for _, c := range cliCommands {
		for _, f := range c.flags {
			if slices.Contains(general, f.name) {
				continue
			}
			about := strings.ToUpper(f.about[:1]) + f.about[1:]
			fmt.Fprintf(w, ".TP\n%s\n%s.\n", manTerm(c.name+" "+f.name, f.arg), roff(about))
		}
	}
	fmt.Fprint(w, `.SH EXIT STATUS
.TP
.B 0
Success; for
.BR plan ,
the host matches the spec.
.TP
.B 1
An error; for
.BR plan ,
also that
.B up
would refuse the plan on this host.
.TP
.B 2
.B plan
found changes to make, or
.B status \-\-check
something wrong.
.PP
.B exec
exits as the command it ran did, and
.B logs
as
.BR journalctl (1)
did.
.SH FILES
.TP
.I /var/lib/spawnah
VMs' disks and what else spawnah keeps, and the image cache.
.TP
.I /etc/systemd/system/spawnah\-*
The units spawnah writes, which record what each resource is.
.TP
.I /etc/spawnah/api
The local API's policies, one per client.
.TP
.I /run/spawnah/io.spawnah.Project
The local API's socket, while it is on.
.SH SEE ALSO
.BR systemd\-vmspawn (1),
.BR systemd\-nspawn (1),
.BR podman (1)
.PP
https://github.com/defrostediceman/spawnah/tree/main/docs
`)
}
