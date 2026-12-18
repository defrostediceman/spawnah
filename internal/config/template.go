// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The spawnah authors

package config

import (
	"bytes"
	"fmt"
	"reflect"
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
	var raw map[string]any
	if _, err := toml.Decode(data, &raw); err != nil {
		return "", err
	}
	// The keys as Parse names them, so that two spellings of one key, as
	// memory in a template and Memory in a VM, are merged as one.
	canon, err := canonical(raw, reflect.TypeFor[Config]())
	if err != nil {
		return "", err
	}
	doc := canon.(map[string]any)
	templates, _ := doc["vm_template"].(map[string]any)
	delete(doc, "vm_template")
	expand := func(vms map[string]any, prefix string) {
		for name, raw := range vms {
			vm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			t, _ := vm["template"].(string)
			delete(vm, "template")
			if t == "" {
				continue
			}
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

// canonical is v with each key of a struct's table written as the struct's
// toml tag names it, which toml.Decode takes in any case. Keys of maps, such
// as labels, are kept as written. Two spellings of one key in a table are an
// error: which is used would depend on the order a map gives them in.
func canonical(v any, t reflect.Type) (any, error) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		switch t.Kind() {
		case reflect.Struct:
			fields := map[string]reflect.StructField{}
			for _, f := range reflect.VisibleFields(t) {
				name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
				if !f.IsExported() || name == "-" {
					continue
				}
				if name == "" {
					name = f.Name
				}
				fields[name] = f
			}
			// The field a key is, as toml.Decode finds it: by name, or else
			// by name in any case, as strings.EqualFold has it.
			field := func(k string) (string, reflect.StructField, bool) {
				if f, ok := fields[k]; ok {
					return k, f, true
				}
				for name, f := range fields {
					if strings.EqualFold(name, k) {
						return name, f, true
					}
				}
				return "", reflect.StructField{}, false
			}
			written := map[string]string{}
			for k, x := range v {
				name, f, ok := field(k)
				if !ok {
					out[k] = x // unknown: Parse has said so already
					continue
				}
				if was, dup := written[name]; dup {
					a, b := min(was, k), max(was, k)
					return nil, fmt.Errorf("%s: %q and %q are one key, written twice: write it once, as %q", name, a, b, name)
				}
				written[name] = k
				y, err := canonical(x, f.Type)
				if err != nil {
					return nil, fmt.Errorf("%s.%w", name, err)
				}
				out[name] = y
			}
		case reflect.Map:
			for k, x := range v {
				y, err := canonical(x, t.Elem())
				if err != nil {
					return nil, fmt.Errorf("%s.%w", k, err)
				}
				out[k] = y
			}
		default:
			return v, nil
		}
		return out, nil
	case []map[string]any:
		if t.Kind() != reflect.Slice {
			return v, nil
		}
		out := make([]map[string]any, len(v))
		for i, x := range v {
			y, err := canonical(x, t.Elem())
			if err != nil {
				return nil, err
			}
			out[i] = y.(map[string]any)
		}
		return out, nil
	case []any:
		if t.Kind() != reflect.Slice {
			return v, nil
		}
		out := make([]any, len(v))
		for i, x := range v {
			y, err := canonical(x, t.Elem())
			if err != nil {
				return nil, err
			}
			out[i] = y
		}
		return out, nil
	}
	return v, nil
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
