// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package varlink

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type pipe struct {
	in  io.Reader
	out bytes.Buffer
}

func (p *pipe) Read(b []byte) (int, error)  { return p.in.Read(b) }
func (p *pipe) Write(b []byte) (int, error) { return p.out.Write(b) }

func serve(t *testing.T, s *Service, calls ...string) ([]string, error) {
	t.Helper()
	p := &pipe{in: strings.NewReader(strings.Join(calls, "\x00") + "\x00")}
	err := s.Serve(context.Background(), p)
	out := strings.Split(strings.TrimSuffix(p.out.String(), "\x00"), "\x00")
	if p.out.Len() == 0 {
		out = nil
	}
	return out, err
}

func TestServe(t *testing.T) {
	s := &Service{
		Product: "spawnah", Interface: "io.example.Test", Description: "interface io.example.Test\n",
		Methods: map[string]Method{
			"Echo": func(_ context.Context, c *Call) (any, error) {
				var p struct {
					Word string `json:"word"`
				}
				if err := c.Decode(&p); err != nil {
					return nil, err
				}
				return map[string]string{"word": p.Word}, nil
			},
			"Count": func(_ context.Context, c *Call) (any, error) {
				for i := range 2 {
					if err := c.Send(map[string]int{"n": i}); err != nil {
						return nil, err
					}
				}
				return map[string]int{"n": 2}, nil
			},
			"Fail": func(context.Context, *Call) (any, error) {
				return nil, &Error{Name: "io.example.Test.Nope", Parameters: map[string]string{"why": "because"}}
			},
		},
	}
	got, err := serve(t, s,
		`{"method":"io.example.Test.Echo","parameters":{"word":"hi"}}`,
		`{"method":"io.example.Test.Echo","parameters":{"word":"quiet"},"oneway":true}`,
		`{"method":"io.example.Test.Echo","parameters":{"nope":1}}`,
		`{"method":"io.example.Test.Echo","parameters":{"word":1}}`,
		`{"method":"io.example.Test.Count","more":true}`,
		`{"method":"io.example.Test.Count"}`,
		`{"method":"io.example.Test.Fail"}`,
		`{"method":"io.example.Test.Gone"}`,
		`{"method":"io.example.Other.Echo"}`,
		`{"method":"org.varlink.service.GetInterfaceDescription","parameters":{"interface":"io.example.Test"}}`,
		`{"method":"io.example.Test.Echo","upgrade":true}`,
	)
	want := []string{
		`{"parameters":{"word":"hi"}}`,
		`{"parameters":{"parameter":"nope"},"error":"org.varlink.service.InvalidParameter"}`,
		`{"parameters":{"parameter":"word"},"error":"org.varlink.service.InvalidParameter"}`,
		`{"parameters":{"n":0},"continues":true}`,
		`{"parameters":{"n":1},"continues":true}`,
		`{"parameters":{"n":2}}`,
		`{"parameters":{},"error":"the call was not made with more"}`,
	}
	if err == nil || len(got) < 6 || !equal(got[:6], want[:6]) {
		t.Fatalf("got %v\n%q", err, got)
	}
	// A method's own failure that is not a Varlink error ends the
	// connection.
	if !strings.Contains(err.Error(), "not made with more") {
		t.Errorf("err %v", err)
	}

	got, err = serve(t, s,
		`{"method":"io.example.Test.Fail"}`,
		`{"method":"io.example.Test.Gone"}`,
		`{"method":"io.example.Other.Echo"}`,
		`{"method":"org.varlink.service.GetInterfaceDescription","parameters":{"interface":"io.example.Test"}}`,
		`{"method":"io.example.Test.Echo","upgrade":true}`,
		`{"method":"org.varlink.service.GetInfo"}`,
	)
	want = []string{
		`{"parameters":{"why":"because"},"error":"io.example.Test.Nope"}`,
		`{"parameters":{"method":"io.example.Test.Gone"},"error":"org.varlink.service.MethodNotFound"}`,
		`{"parameters":{"interface":"io.example.Other"},"error":"org.varlink.service.InterfaceNotFound"}`,
		`{"parameters":{"description":"interface io.example.Test\n"}}`,
		`{"parameters":{"parameter":"upgrade"},"error":"org.varlink.service.InvalidParameter"}`,
		`{"parameters":{"interfaces":["org.varlink.service","io.example.Test"],"product":"spawnah","url":"","vendor":"","version":""}}`,
	}
	if err != nil || !equal(got, want) {
		t.Errorf("got %v\n%q", err, got)
	}

	if _, err := serve(t, s, `{"nomethod":true}`); err == nil {
		t.Error("not a call: no error")
	}
}

func TestUpgrade(t *testing.T) {
	var rest string
	s := &Service{
		Interface: "io.example.Test",
		Methods:   map[string]Method{"Attach": func(context.Context, *Call) (any, error) { return nil, nil }},
		After: map[string]func(context.Context, *Call) error{"io.example.Test.Attach": func(_ context.Context, c *Call) error {
			b, err := io.ReadAll(c.Upgraded())
			rest = string(b)
			_, _ = c.Upgraded().Write([]byte("raw"))
			return err
		}},
	}
	p := &pipe{in: strings.NewReader(`{"method":"io.example.Test.Attach","upgrade":true}` + "\x00bytes\x00after")}
	if err := s.Serve(context.Background(), p); err != nil || rest != "bytes\x00after" || p.out.String() != "{\"parameters\":{}}\x00raw" {
		t.Errorf("%v %q %q", err, rest, p.out.String())
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestFinalAndIdle(t *testing.T) {
	s := &Service{
		Interface: "io.example.Test",
		Methods: map[string]Method{"No": func(context.Context, *Call) (any, error) {
			return nil, &Error{Name: "io.example.Test.Denied", Final: true}
		}},
		Idle: 50 * time.Millisecond,
	}
	got, err := serve(t, s, `{"method":"io.example.Test.No"}`, `{"method":"io.example.Test.No"}`)
	if err != nil || len(got) != 1 || got[0] != `{"parameters":{},"error":"io.example.Test.Denied"}` {
		t.Errorf("final: %v %q", err, got)
	}

	server, client := net.Pipe()
	defer client.Close()
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), server) }()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("idle: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("an idle caller was kept")
	}
}

func TestOnewayUpgrade(t *testing.T) {
	s := &Service{
		Interface: "io.example.Test",
		Methods:   map[string]Method{"Attach": func(context.Context, *Call) (any, error) { t.Error("called"); return nil, nil }},
		After:     map[string]func(context.Context, *Call) error{"io.example.Test.Attach": func(context.Context, *Call) error { return nil }},
	}
	if _, err := serve(t, s, `{"method":"io.example.Test.Attach","upgrade":true,"oneway":true}`); err != nil {
		t.Error(err)
	}
}

// A write to a caller that reads nothing ends at its deadline, on the real
// connection.
func TestUpgradedWriteDeadline(t *testing.T) {
	l, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	caller, err := net.Dial("unix", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	up := (&Call{conn: &conn{r: bufio.NewReader(c), w: c, rw: c}}).Upgraded()
	if err := up.(interface{ SetWriteDeadline(time.Time) error }).SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := up.Write(make([]byte, 64<<20)); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the write did not end")
	}
}
