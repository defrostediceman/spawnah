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
	m := func(args string) string { return head + "method M(" + args + ") -> ()\n" }
	for src, want := range map[string]string{
		"type X (a: int)\n":         "does not start with interface",
		head:                        "no members",
		head + "method m() -> ()\n": "method name",
		head + "method M() -> ()\nmethod M() -> ()\n": "declared twice",
		m("a: Nope"):                      "type Nope is not defined",
		m("a: ??int"):                     "?? is not a type",
		m("a: int, a: int"):               "repeated",
		m("bad__name: int"):               "not valid",
		m("_a: int"):                      "not valid",
		m("a_: int"):                      "not valid",
		m("a int"):                        "want a colon",
		m("a: ?"):                         "not a type",
		m("a: []"):                        "not a type",
		m("a: int,"):                      "not valid",
		m("a: ?[ ]string"):                "not a type",
		m("a: [int]string"):               "not a type",
		m("a: []?(x: int, y: [string]E)"): "type E is not defined",
		head + "method M(a: int":          "want , or )",
		head + "method M() ()\n":          "want ->",
		head + "type T\n":                 "want (",
		head + "type E (a, a)\n":          "repeated",
		head + "type E (a, b: int)\n":     "enum",
		head + "error Failed ()\nmethod M(a: Failed) -> ()\n": "type Failed is not defined",
		head + "frob X ()\n":                   "unexpected keyword \"frob\"",
		"interface nodots\nmethod M() -> ()\n": "interface name",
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
type S (a: ?[]?string, b: [string]E, c: (inner: bool), d: (x, y), e: object, f: float, g: [][]string, h: [string][]int, i: any)
method M(s: S)->(e: ?E)
method K(type: int, method: string, error: bool, interface: int) -> ()
error Failed ()
`
	in, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	got := in.Types["S"].Fields
	if len(got) != 9 || got[0].Type.Kind != "maybe" || got[0].Type.Elem.Kind != "array" || got[0].Type.Elem.Elem.Kind != "maybe" ||
		got[1].Type.Kind != "map" || got[3].Type.Kind != "enum" || got[6].Type.Elem.Kind != "array" ||
		got[7].Type.Kind != "map" || got[7].Type.Elem.Kind != "array" || got[8].Type.Kind != "any" {
		t.Errorf("S: %+v", got)
	}
	if f := in.Methods["K"].In.Fields; len(f) != 4 || f[0].Name != "type" {
		t.Errorf("K: %+v", f)
	}
	if _, err := Parse("interface org.example.only\nerror Failed ()\n"); err != nil {
		t.Errorf("errors alone: %v", err)
	}
}
