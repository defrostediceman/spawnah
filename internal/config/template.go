// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The spawnah authors

package config

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// NameToken in a template's strings becomes the name of the VM that uses it.
const NameToken = "{name}"

// usesTemplates reports whether the spec has templates or a VM that names one.
func usesTemplates(c *Config) bool {
	if len(c.Templates) > 0 {
		return true
	}
	for _, v := range c.VMs {
		if v.Template != "" {
			return true
		}
	}
	for _, e := range c.Envs {
		for _, v := range e.VMs {
			if v.Template != "" {
				return true
			}
		}
	}
	return false
}

// templateErrors are what is wrong with the templates & the VMs' use of them,
// which expandTemplates relies on being nothing.
func templateErrors(c *Config) []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(c.Templates)) {
		if !nameRe.MatchString(name) {
			errs = append(errs, fmt.Errorf("vm_template.%s: name "+nameRule, name))
		}
		if c.Templates[name].Template != "" {
			errs = append(errs, fmt.Errorf("vm_template.%s: a template cannot use another: template is a VM's key only", name))
		}
	}
	check := func(at string, vms map[string]VM) {
		for _, name := range slices.Sorted(maps.Keys(vms)) {
			t := vms[name].Template
			if _, ok := c.Templates[t]; t != "" && !ok {
				errs = append(errs, fmt.Errorf("%s.%s: template %q: there is no vm_template.%s", at, name, t, t))
			}
		}
	}
	check("vm", c.VMs)
	for _, env := range slices.Sorted(maps.Keys(c.Envs)) {
		check("env."+env+".vm", c.Envs[env].VMs)
	}
	return errs
}

// expandTemplates is the spec data with each VM that names a template made of
// the template and the VM's own keys over it, and no templates left. A table
// in both is merged key by key, to any depth; any other value of the VM's,
// a list included, is in place of the template's. NameToken in the template's
// strings becomes the VM's name: within an environment, the name it will have
// as the project's, "<env>-<name>".
func expandTemplates(data string) (string, error) {
	var doc map[string]any
	if _, err := toml.Decode(data, &doc); err != nil {
		return "", err
	}
	if err := oneSpelling("", doc, false); err != nil {
		return "", err
	}
	templates, _ := doc[keyOf(doc, "vm_template")].(map[string]any)
	delete(doc, keyOf(doc, "vm_template"))
	expand := func(vms map[string]any, prefix string) {
		for name, raw := range vms {
			vm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			t, _ := vm[keyOf(vm, "template")].(string)
			delete(vm, keyOf(vm, "template"))
			if t == "" {
				continue
			}
			tmpl, _ := templates[t].(map[string]any)
			vms[name] = merge(withName(tmpl, prefix+name).(map[string]any), vm)
		}
	}
	if vms, ok := doc[keyOf(doc, "vm")].(map[string]any); ok {
		expand(vms, "")
	}
	if envs, ok := doc[keyOf(doc, "env")].(map[string]any); ok {
		for env, raw := range envs {
			if e, ok := raw.(map[string]any); ok {
				if vms, ok := e[keyOf(e, "vm")].(map[string]any); ok {
					expand(vms, env+"-")
				}
			}
		}
	}
	// Again, for a VM and its template that spell a key differently: the
	// merge has it twice.
	if err := oneSpelling("", doc, false); err != nil {
		return "", err
	}
	return encode(doc)
}

// keyOf is name as table spells it: toml.Decode takes a key in any case.
func keyOf(table map[string]any, name string) string {
	for k := range table {
		if strings.EqualFold(k, name) {
			return k
		}
	}
	return name
}

// freeNames are the tables whose keys are names of the user's own, in which
// case matters: every map in a Config.
var freeNames = []string{"network", "vm", "vm_template", "container", "env", "labels", "credentials",
	"credential_commands", "credential_env", "secrets", "files", "env_files"}

// oneSpelling refuses a key that a table has in two spellings, as memory and
// Memory: toml.Decode takes them as one, and either could win. at is the
// table's own name with a dot, and free is for a table of freeNames. Tables
// in lists, such as cards, are looked through too.
func oneSpelling(at string, table map[string]any, free bool) error {
	keys := slices.Sorted(maps.Keys(table))
	for i, k := range keys {
		for _, other := range keys[:i] {
			if !free && strings.EqualFold(k, other) {
				return fmt.Errorf("%q and %q are one key: spell it one way, in a VM and its template alike", at+other, at+k)
			}
		}
		var tables []map[string]any
		names := false
		switch v := table[k].(type) {
		case map[string]any:
			tables = append(tables, v)
			names = !free && slices.ContainsFunc(freeNames, func(n string) bool { return strings.EqualFold(n, k) })
		case []map[string]any:
			tables = v
		case []any:
			for _, x := range v {
				if t, ok := x.(map[string]any); ok {
					tables = append(tables, t)
				}
			}
		}
		for _, t := range tables {
			if err := oneSpelling(at+k+".", t, names); err != nil {
				return err
			}
		}
	}
	return nil
}

// withName is a deep copy of v, with NameToken in its strings made name.
func withName(v any, name string) any {
	switch v := v.(type) {
	case string:
		return strings.ReplaceAll(v, NameToken, name)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			out[k] = withName(x, name)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(v))
		for i, x := range v {
			out[i] = withName(x, name).(map[string]any)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = withName(x, name)
		}
		return out
	}
	return v
}

// merge is over's keys on base, which it changes: tables in both are merged.
func merge(base, over map[string]any) map[string]any {
	for k, v := range over {
		b, bok := base[k].(map[string]any)
		o, ook := v.(map[string]any)
		if bok && ook {
			base[k] = merge(b, o)
			continue
		}
		base[k] = v
	}
	return base
}

func encode(doc map[string]any) (string, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// Expanded is the spec data as Parse reads it: each VM's template filled in,
// and no templates. Comments, order and layout are not kept.
func Expanded(data string) (string, error) {
	var c Config
	if _, err := toml.Decode(data, &c); err != nil {
		return "", err
	}
	if !usesTemplates(&c) {
		var doc map[string]any
		if _, err := toml.Decode(data, &doc); err != nil {
			return "", err
		}
		return encode(doc)
	}
	return expandTemplates(data)
}
