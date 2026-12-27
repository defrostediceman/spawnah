// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/api"
	"github.com/defrostediceman/spawnah/internal/plan"
)

// idlNames lists the fields, or an enum's values, in the brackets after what
// head matches in the interface. It reads none with brackets inside them. That
// the file is valid is varlinkctl's to say, in just rpm-check.
func idlNames(t *testing.T, head string) []string {
	t.Helper()
	src := regexp.MustCompile(`#.*`).ReplaceAllString(api.IDL, "")
	m := regexp.MustCompile(`(?m)^` + head + ` ?\(([^()]*)\)`).FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("no %s that can be read in the interface", head)
	}
	var out []string
	for _, f := range strings.Split(m[1], ",") {
		name, _, _ := strings.Cut(f, ":")
		out = append(out, strings.TrimSpace(name))
	}
	return out
}

// The API's types use the names the CLI's JSON already uses for the same
// things.
func TestAPIMatchesCLI(t *testing.T) {
	tags := func(v any) []string {
		var out []string
		rt := reflect.TypeOf(v)
		for i := range rt.NumField() {
			tag, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
			out = append(out, tag)
		}
		return out
	}

	if got, want := idlNames(t, "type Card"), tags(inspectCard{}); !slices.Equal(got, want) {
		t.Errorf("Card %v, inspect's cards %v", got, want)
	}
	// Resource is inspect's output less host paths.
	inspect, resource := tags(inspectInfo{}), idlNames(t, "type Resource")
	for _, f := range resource {
		if !slices.Contains(inspect, f) {
			t.Errorf("Resource.%s is not in inspect's output", f)
		}
	}
	for _, f := range inspect {
		hostPath := f == "unit_file" || f == "base" || f == "disk" || f == "root" || f == "project"
		if !hostPath && !slices.Contains(resource, f) {
			t.Errorf("inspect's %s is not in Resource", f)
		}
	}

	// An update, so that plan --json shows changes, which it leaves out when
	// empty.
	f := newFixture(t)
	f.install()
	f.writeSpec(strings.Replace(spec, `memory = "4G"`, `memory = "8G"`, 1))
	f.out.Reset()
	run(f.env, []string{"plan", "--json", "-f", f.specPath})
	var planned struct {
		Actions []map[string]any `json:"actions"`
	}
	if err := json.Unmarshal(f.out.Bytes(), &planned); err != nil || len(planned.Actions) != 1 {
		t.Fatalf("plan --json: %v\n%s", err, f.out)
	}
	action := idlNames(t, "type Action")
	for k := range planned.Actions[0] {
		if !slices.Contains(action, k) {
			t.Errorf("plan's %s is not in Action", k)
		}
	}
	for _, k := range action {
		if _, ok := planned.Actions[0][k]; !ok {
			t.Errorf("Action.%s is not in plan's output", k)
		}
	}
	if out := idlNames(t, `method Plan\([^()]*\) ->`); !slices.Contains(out, "unchecked_images") {
		t.Errorf("Plan returns %v", out)
	}
	var ops []string
	for o := plan.Op(0); o.String() != ""; o++ {
		ops = append(ops, o.String())
	}
	got := idlNames(t, "type Op")
	slices.Sort(got)
	slices.Sort(ops)
	if !slices.Equal(got, ops) {
		t.Errorf("Op %v, plan's %v", got, ops)
	}
}

// Callers tell these errors apart by name, and may leave out Plan's revision.
func TestAPIInterface(t *testing.T) {
	for _, line := range []string{
		`interface ` + regexp.QuoteMeta(apiInterface) + `$`,
		`method Plan\([^()]*\bexpected_revision: \?string\b`,
		`error RevisionConflict `, `error PolicyDenied `, `error NotFound `, `error InvalidSpec `,
		`error CeilingExceeded `, `error DataLossRefused `, `error ImportRefused `,
	} {
		if !regexp.MustCompile(`(?m)^` + line).MatchString(api.IDL) {
			t.Errorf("the interface has no %s", line)
		}
	}
}

// The API's units describe what they are, not the tool that wrote them.
func TestAPIUnitDescriptions(t *testing.T) {
	for unit, want := range map[string]string{
		apiSocketUnit:  "Description=Local project API\n",
		apiServiceUnit: "Description=Local project API, for one caller\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("no %q in\n%s", want, unit)
		}
		for line := range strings.Lines(unit) {
			if strings.HasPrefix(line, "Description=") && strings.Contains(line, "spawnah") {
				t.Errorf("names the tool: %q", line)
			}
		}
	}
}
