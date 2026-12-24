// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/api"
	"github.com/defrostediceman/spawnah/internal/plan"
)

// The API's types use the names the CLI's JSON already uses for the same
// things.
func TestAPIMatchesCLI(t *testing.T) {
	src, err := os.ReadFile("../../api/io.spawnah.Project.varlink")
	if err != nil {
		t.Fatal(err)
	}
	in, err := api.Parse(string(src))
	if err != nil {
		t.Fatal(err)
	}
	names := func(ty *api.Type) []string {
		var out []string
		for _, f := range ty.Fields {
			out = append(out, f.Name)
		}
		return out
	}
	tags := func(v any) []string {
		var out []string
		rt := reflect.TypeOf(v)
		for i := range rt.NumField() {
			tag, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
			out = append(out, tag)
		}
		return out
	}

	if got, want := names(in.Types["Card"]), tags(inspectCard{}); !slices.Equal(got, want) {
		t.Errorf("Card %v, inspect's cards %v", got, want)
	}
	// Resource is inspect's output less host paths.
	inspect := tags(inspectInfo{})
	for _, f := range names(in.Types["Resource"]) {
		if !slices.Contains(inspect, f) {
			t.Errorf("Resource.%s is not in inspect's output", f)
		}
	}
	for _, f := range inspect {
		hostPath := f == "unit_file" || f == "base" || f == "disk" || f == "root" || f == "project"
		if !hostPath && !slices.Contains(names(in.Types["Resource"]), f) {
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
	action := names(in.Types["Action"])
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
	if out := names(in.Methods["Plan"].Out); !slices.Contains(out, "unchecked_images") {
		t.Errorf("Plan returns %v", out)
	}
	var ops []string
	for o := plan.Op(0); o.String() != ""; o++ {
		ops = append(ops, o.String())
	}
	got := slices.Clone(in.Types["Op"].Values)
	slices.Sort(got)
	slices.Sort(ops)
	if !slices.Equal(got, ops) {
		t.Errorf("Op %v, plan's %v", got, ops)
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
