// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package host

import (
	"testing"

	"github.com/defrostediceman/spawnah/internal/resource"
)

// What a unit records is read back as it was, and one edited by hand into
// something unreadable says so and is never nil.
func TestResource(t *testing.T) {
	for _, r := range []resource.Resource{
		{Project: "lab", Kind: resource.KindNetwork, Name: "lan", Network: &resource.Network{Bridge: "sp-1", Mode: "nat"}},
		{Project: "lab", Kind: resource.KindVM, Name: "web", VM: &resource.VM{Machine: "lab-web", CPUs: 2, NICs: []resource.NIC{{Network: "lan", MAC: "m"}}}},
		{Project: "lab", Kind: resource.KindContainer, Name: "db", Container: &resource.Container{Machine: "lab-db", IP: "10.0.0.2"}},
	} {
		x := Existing{Project: r.Project, Kind: r.Kind, Name: r.Name, Spec: r.SpecJSON()}
		got, ok := x.Resource()
		if !ok || got.SpecJSON() != x.Spec || got.ID() != r.ID() || got.Project != r.Project {
			t.Errorf("%s: %+v, %v; want %s", r.ID(), got, ok, x.Spec)
		}
		for spec, readable := range map[string]bool{"null": true, "{}": true, "": false, "{": false, `{"machine": 5}`: r.Kind == resource.KindNetwork} {
			x.Spec = spec
			got, ok := x.Resource()
			if ok != readable || got.Network == nil && got.VM == nil && got.Container == nil {
				t.Errorf("%s with spec %q: %+v, %v", r.ID(), spec, got, ok)
			}
		}
	}

	// A VM's record from which not all can be read still counts for the rest.
	x := Existing{Kind: resource.KindVM, Spec: `{"cpus": 4, "memory": "x", "disk": 9}`}
	if got, ok := x.Resource(); ok || got.VM.CPUs != 4 || got.VM.Disk != 9 {
		t.Errorf("partly readable: %+v, %v", got.VM, ok)
	}
}
