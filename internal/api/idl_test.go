// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"os"
	"strings"
	"testing"
)

func TestProjectInterface(t *testing.T) {
	src, err := os.ReadFile("../../api/io.spawnah.Project.varlink")
	if err != nil {
		t.Fatal(err)
	}
	in, err := Parse(string(src))
	if err != nil {
		t.Fatal(err)
	}
	if in.Name != "io.spawnah.Project" {
		t.Errorf("name %q", in.Name)
	}
	for _, m := range []string{"GetInfo", "Plan", "Apply", "List", "Get", "Start", "Stop", "Restart", "Reset", "Destroy", "Watch", "AttachConsole", "ImportDisk"} {
		if _, ok := in.Methods[m]; !ok {
			t.Errorf("no method %s", m)
		}
	}
	for _, e := range []string{"RevisionConflict", "PolicyDenied", "NotFound", "InvalidSpec", "CeilingExceeded", "DataLossRefused", "ImportRefused"} {
		if in.Errors[e] == nil {
			t.Errorf("no error %s", e)
		}
	}
	if f := field(in.Methods["Plan"].In, "expected_revision"); f == nil || f.Kind != "maybe" {
		t.Errorf("Plan's expected_revision is not optional")
	}
}

func field(t *Type, name string) *Type {
	for _, f := range t.Fields {
		if f.Name == name {
			return f.Type
		}
	}
	return nil
}

func TestParseRefuses(t *testing.T) {
	head := "interface org.example.test\n"
	for src, want := range map[string]string{
		"type X (a: int)\n":         "does not start with interface",
		head:                        "no methods",
		head + "method m() -> ()\n": "method name",
		head + "method M() -> ()\nmethod M() -> ()\n":         "declared twice",
		head + "method M(a: Nope) -> ()\n":                    "type Nope is not defined",
		head + "method M(a: ??int) -> ()\n":                   "?? is not a type",
		head + "method M(a: int, a: int) -> ()\n":             "repeated",
		head + "method M(bad__name: int) -> ()\n":             "not valid",
		head + "method M(a int) -> ()\n":                      "want a colon",
		head + "method M() ()\n":                              "want ->",
		head + "type E (a, a)\nmethod M() -> ()\n":            "repeated",
		head + "frob X ()\nmethod M() -> ()\n":                "unexpected",
		"interface nodots\nmethod M() -> ()\n":                "interface name",
		head + "method M(a: [int]string) -> ()\n":             "not a type",
		head + "method M(a: []?(x: int, y: [string]E)) -> ()": "type E is not defined",
	} {
		if _, err := Parse(src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", src, err, want)
		}
	}
}

func TestParseAccepts(t *testing.T) {
	src := `# comment
interface org.example.more-things
type E (one, two_three) # trailing
type S (a: ?[]string, b: [string]E, c: (inner: bool), d: (x, y), e: object, f: float)
method M(s: S) -> (e: ?E)
error Failed ()
`
	in, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	if got := in.Types["S"].Fields; len(got) != 6 || got[0].Type.Kind != "maybe" || got[0].Type.Elem.Kind != "array" ||
		got[1].Type.Kind != "map" || got[3].Type.Kind != "enum" {
		t.Errorf("S: %+v", got)
	}
}
