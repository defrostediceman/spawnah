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
