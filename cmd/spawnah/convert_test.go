// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/defrostediceman/spawnah/internal/config"
)

const kubePod = `apiVersion: v1
kind: Pod
metadata:
  name: web
spec:
  containers:
  - name: nginx
    image: docker.io/library/nginx:1
    ports:
    - containerPort: 8080
      hostPort: 80
`

// The spec goes to standard output and the warnings to standard error, from
// standard input or a file, and only input with nothing to convert fails.
func TestConvert(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "pod.yaml")
	if err := os.WriteFile(file, []byte(kubePod), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"convert", "-"}, {"convert", file}, {"convert", "--project", "lab", file}} {
		f := newFixture(t)
		var stdout, stderr bytes.Buffer
		f.env.stdin, f.env.stdout, f.env.stderr = strings.NewReader(kubePod), &stdout, &stderr
		if code := run(f.env, args); code != exitOK {
			t.Fatalf("%v: %d\n%s", args, code, stderr.String())
		}
		c, err := config.Parse(stdout.String(), dir)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, stdout.String())
		}
		want := "web"
		if len(args) == 4 {
			want = "lab"
		}
		ct := "nginx"
		if want == "lab" {
			ct = "web-nginx"
		}
		if c.Project != want || c.Containers[ct].Image != "docker.io/library/nginx:1" {
			t.Errorf("%v:\n%s", args, stdout.String())
		}
		if !strings.Contains(stderr.String(), "warning: pod web, container nginx: hostPort 80: not converted") {
			t.Errorf("%v: stderr:\n%s", args, stderr.String())
		}
		if strings.Contains(stdout.String(), "warning:") {
			t.Errorf("%v: a warning on stdout", args)
		}
	}
	for _, tc := range []struct {
		args  []string
		stdin string
		say   string
	}{
		{[]string{"convert"}, "", "convert takes one file"},
		{[]string{"convert", "a", "b"}, "", "convert takes one file"},
		{[]string{"convert", filepath.Join(dir, "missing.yaml")}, "", "no such file"},
		{[]string{"convert", "-"}, "apiVersion: v1\nkind: Service\nmetadata:\n  name: web\n", "warning: service web: not converted"},
		{[]string{"convert", "-"}, "kind: [", "convert: -: document 1"},
		{[]string{"convert", "--project", "my-lab", "-"}, kubePod, `--project "my-lab"`},
	} {
		f := newFixture(t)
		f.env.stdin = strings.NewReader(tc.stdin)
		if code := run(f.env, tc.args); code != exitError || !strings.Contains(f.out.String(), tc.say) {
			t.Errorf("%v: %d\n%s", tc.args, code, f.out.String())
		}
	}
}
