// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"path/filepath"
	"strings"

	"github.com/defrostediceman/spawnah/internal/resource"
)

// ImageConfigPath is where a container's prepare unit keeps the image's own
// program, environment, directory and user, beside the root it unpacked.
func ImageConfigPath(machine string) string {
	return filepath.Join(MachinesDir, "."+machine+".image-config")
}

// RunSettingsDir is where a container's settings are made at each start:
// nspawn reads the first of /etc/systemd/nspawn, this and beside the root.
const RunSettingsDir = "/run/systemd/nspawn"

// SettingsIn is the exported part of a container's settings, which
// settingsScript adds the program to.
func SettingsIn(machine string) string { return filepath.Join(NspawnDir, machine+".nspawn.in") }

// imageTemplate has podman write an image's configuration as records, each
// ended by a NUL and started by a letter that says what it is.
const imageTemplate = `{{range .Config.Entrypoint}}E{{.}}{{"\x00"}}{{end}}` +
	`{{range .Config.Cmd}}C{{.}}{{"\x00"}}{{end}}` +
	`{{range .Config.Env}}V{{.}}{{"\x00"}}{{end}}` +
	`W{{.Config.WorkingDir}}{{"\x00"}}U{{.Config.User}}{{"\x00"}}`

// What of the image runResolve leaves to the host, as Resolve is given it,
// and as settingsScript is: words no spec has, as it takes no tab in them.
var imageParts = []struct{ resolve, start string }{
	{"\ue000entrypoint", "\timage-entrypoint"},
	{"\ue000cmd", "\timage-cmd"},
	{"\ue000env", "\timage-env"},
	{"\ue000dir", "\timage-dir"},
	{"\ue000user", "\timage-user"},
}

// runArgs is the end of nspawn's command line for a container: its
// environment, directory, user and program, with in place of each part of the
// image a word that settingsScript puts it in for. They are put together as up's
// units are, by Resolve.
func runArgs(ct *resource.Container) ([]string, error) {
	m := map[string]string{}
	for _, p := range imageParts {
		m[p.resolve] = p.start
	}
	part := func(i int) string { return imageParts[i].resolve }
	run, err := ct.Resolve("", resource.ImageConfig{
		Entrypoint: []string{part(0)}, Cmd: []string{part(1)}, Env: []string{part(2) + "="},
		WorkingDir: part(3), User: part(4),
	})
	if err != nil {
		return nil, err
	}
	var args []string
	if _, ok := run.Env[part(2)]; ok {
		args = append(args, m[part(2)])
		delete(run.Env, part(2))
	}
	for _, name := range sortedNames(run.Env) {
		args = append(args, "--setenv="+name+"="+run.Env[name])
	}
	switch run.Dir {
	case part(3):
		args = append(args, m[part(3)])
	case "":
		args = append(args, "--chdir=/")
	default:
		args = append(args, "--chdir="+run.Dir)
	}
	switch run.User {
	case part(4):
		args = append(args, m[part(4)])
	case "", "root":
	default:
		args = append(args, "--user="+run.User)
	}
	args = append(args, "--")
	for _, a := range run.Argv {
		if s, ok := m[a]; ok {
			a = s
		}
		args = append(args, a)
	}
	return args, nil
}

// settingsScript writes the settings nspawn starts a container with, at each
// start: the exported ones, given first, then the program, environment,
// directory and user, from runArgs's words with the image's put in, as Resolve
// puts them together: an image's user without its group and 0 as root, its
// environment under the spec's, and no control character but a tab in an
// environment's value. Then it checks what nspawn needs: a program, a getent
// for a user, and words a .nspawn file can hold. Without the image's file, as
// for a root an older export made, the spec's alone are used.
var settingsScript = strings.Join([]string{
	`in=$1 f=$2 root=$3 out=$4 etc=$5; shift 5;`,
	`bad() { printf '%s\n' "$*" >&2; exit 1; };`,
	`[ ! -e "$etc" ] || bad "$etc is there, and nspawn would take it in place of $out, made from $in: remove it";`,
	`plain() { [[ $1 != *[[:cntrl:]]* ]] || bad "the image's configuration has a control character in ${2:-${1@Q}}"; };`,
	// As quote: nspawn splits a list at spaces and unquotes, keeping any
	// escape. Only the image's values can fail here: the spec's are checked
	// at export. $2 says which it is, $3 how to do without it.
	`word() { w=$1; if [[ ${w//$'\t'/} == *[[:cntrl:]]* ]]; then bad "$2, ${w@Q}, has a control character, which a .nspawn file cannot hold: $3";`,
	`elif [[ $w == *\"* && $w == *\'* ]]; then bad "$2, ${w@Q}, has both kinds of quote, which a .nspawn file cannot hold: $3";`,
	`elif [[ $w == *\"* ]]; then w="'$w'"; elif [[ -z $w || $w == *[\ $'\t'\']* || $w == *\\ ]]; then w="\"$w\""; fi; };`,
	`ep=() cmd=() env=() wd= user=;`,
	`if [ -e "$f" ]; then while IFS= read -r -d '' rec; do k=${rec:0:1} v=${rec:1}; case $k in`,
	`E) ep+=("$v") ;; C) cmd+=("$v") ;; V) if [[ $v != =* && $v == *=* ]]; then env+=("$v"); fi ;; W) wd=$v ;; U) user=${v%%:*} ;; esac; done <"$f";`,
	`else echo "$f is not there, so the image's own program, environment, directory and user are not used: to have it made, stop the container, remove $root and start it again" >&2; fi;`,
	`[ "$user" != 0 ] || user=root;`,
	`set=" "; for a; do [ "$a" != -- ] || break; if [[ $a == --setenv=* ]]; then a=${a#--setenv=}; set+="${a%%=*} "; fi; done;`,
	`envs=() from=() dir=/ usr= argv=() what=() program=0;`,
	`for a; do if [ $program = 1 ]; then case $a in`,
	`$'\timage-entrypoint') for v in "${ep[@]}"; do plain "$v"; argv+=("$v") what+=(entrypoint); done ;;`,
	`$'\timage-cmd') for v in "${cmd[@]}"; do plain "$v"; argv+=("$v") what+=(command); done ;;`,
	`*) argv+=("$a") what+=(spec) ;; esac; continue; fi;`,
	`case $a in --) program=1 ;;`,
	`$'\timage-env') for v in "${env[@]}"; do if [[ $set != *" ${v%%=*} "* ]]; then plain "${v%%=*}" "${v@Q}"; t=${v#*=}; plain "${t//$'\t'/}" "${v@Q}"; envs+=("$v") from+=(image); fi; done ;;`,
	`--setenv=*) envs+=("${a#--setenv=}") from+=(spec) ;;`,
	`$'\timage-dir') plain "$wd"; dir=${wd:-/} ;; --chdir=*) dir=${a#--chdir=} ;;`,
	`$'\timage-user') plain "$user"; if [ "$user" != root ]; then usr=$user; fi ;; --user=*) usr=${a#--user=} ;; esac; done;`,
	`[ ${#argv[@]} -gt 0 ] && [ -n "${argv[0]}" ] || bad "the image names no program to run: give the container a command";`,
	`if [ -n "$usr" ]; then found=; for d in usr/bin bin usr/sbin sbin; do if [ -e "$root/$d/getent" ] || [ -L "$root/$d/getent" ]; then found=1; fi; done;`,
	`[ -n "$found" ] || bad "the container's user is $usr, and nspawn looks that up with getent, which the image does not have: give it user = \"root\", or use an image with getent"; fi;`,
	// nspawn ignores a User= with a quote or a backslash, & would run the
	// program as root; a line ending in a backslash goes on to the next.
	`[[ $usr != *[\"\'\\]* ]] || bad "the container's user, ${usr@Q}, has a quote or a backslash, which nspawn refuses, running the program as root in its place: give the container a user, or use up instead of export";`,
	`[[ $dir != *\\ ]] || bad "the container's directory, ${dir@Q}, ends in a backslash, which a .nspawn file takes as going on to the next line: give the container a workdir, or use up instead of export";`,
	// The .in file's checksum is of it alone: this one's first line says
	// what it is made from instead.
	`o=$(sed -e '/^# Checksum: /d' -e "1a # Made from $in, the image and the spec, at each start: a change here goes at the next." -- "$in");`,
	`o+=$'\n\n# Made at the start, from the image and the spec.\n[Exec]\n';`,
	`for i in "${!envs[@]}"; do v=${envs[i]}; word "$v" "the ${from[i]}'s environment variable ${v%%=*}" "set ${v%%=*} in the spec's env, which comes before it, or use up instead of export"; o+="Environment=$w"$'\n'; done;`,
	// Not lists: nspawn takes each whole, quotes and all, as checked above.
	`o+="WorkingDirectory=$dir"$'\n';`,
	`if [ -n "$usr" ]; then o+="User=$usr"$'\n'; fi;`,
	`p=; for i in "${!argv[@]}"; do word "${argv[i]}" "a word of the image's ${what[i]}" "give the container an entrypoint and command, or use up instead of export"; p+=" $w"; done; o+="Parameters=${p# }"$'\n';`,
	`umask 077; mkdir -p -- "${out%/*}"; t="${out%/*}/.${out##*/}.new"; printf '%s' "$o" >"$t"; mv -f -- "$t" "$out"`,
}, " ")
