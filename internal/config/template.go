// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The spawnah authors

package config

import (
	"bytes"
	"fmt"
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
	for _, name := range sortedKeys(c.Templates) {
		if !nameRe.MatchString(name) {
			errs = append(errs, fmt.Errorf("vm_template.%s: name "+nameRule, name))
		}
		if c.Templates[name].Template != "" {
			errs = append(errs, fmt.Errorf("vm_template.%s: a template cannot use another: template is a VM's key only", name))
		}
	}
	check := func(at string, vms map[string]VM) {
		for _, name := range sortedKeys(vms) {
			t := vms[name].Template
			if _, ok := c.Templates[t]; t != "" && !ok {
				errs = append(errs, fmt.Errorf("%s.%s: template %q: there is no vm_template.%s", at, name, t, t))
			}
		}
	}
	check("vm", c.VMs)
	for _, env := range sortedKeys(c.Envs) {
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
	templates, _ := doc["vm_template"].(map[string]any)
	delete(doc, "vm_template")
	expand := func(vms map[string]any, prefix string) {
		for name, raw := range vms {
			vm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			t, _ := vm["template"].(string)
			if t == "" {
				continue
			}
			delete(vm, "template")
			tmpl, _ := templates[t].(map[string]any)
			vms[name] = merge(withName(tmpl, prefix+name).(map[string]any), vm)
		}
	}
	if vms, ok := doc["vm"].(map[string]any); ok {
		expand(vms, "")
	}
	if envs, ok := doc["env"].(map[string]any); ok {
		for env, raw := range envs {
			if e, ok := raw.(map[string]any); ok {
				if vms, ok := e["vm"].(map[string]any); ok {
					expand(vms, env+"-")
				}
			}
		}
	}
	return encode(doc)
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
