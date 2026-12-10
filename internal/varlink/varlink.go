// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package varlink serves one Varlink interface on a connection: JSON
// messages, each ended by a NUL byte, as https://varlink.org describes.
package varlink

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"syscall"
	"time"
)

// MaxMessage is the largest request read.
const MaxMessage = 1 << 20

// Call is one request.
type Call struct {
	Method     string          `json:"method"`
	Parameters json.RawMessage `json:"parameters,omitempty"`
	More       bool            `json:"more,omitempty"`
	Oneway     bool            `json:"oneway,omitempty"`
	Upgrade    bool            `json:"upgrade,omitempty"`

	conn *conn
}

// Error is a Varlink error reply.
type Error struct {
	Name       string
	Parameters any
	// Final ends the connection once the reply is sent.
	Final bool
}

func (e *Error) Error() string {
	data, _ := json.Marshal(e.Parameters)
	return e.Name + " " + string(data)
}

// InvalidParameter is the standard error for a parameter that is missing,
// unknown or of the wrong type.
func InvalidParameter(name string) *Error {
	return &Error{Name: "org.varlink.service.InvalidParameter", Parameters: map[string]string{"parameter": name}}
}

// Decode reads the call's parameters into v, refusing any it does not know.
func (c *Call) Decode(v any) error {
	params := c.Parameters
	if len(params) == 0 || string(params) == "null" {
		params = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		var field *json.UnmarshalTypeError
		name := "parameters"
		switch {
		case errors.As(err, &field):
			name = field.Field
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			name = strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
		}
		return InvalidParameter(name)
	}
	return nil
}

// Send sends a reply that more follow, to a call made with more.
func (c *Call) Send(params any) error {
	if !c.More {
		return errors.New("the call was not made with more")
	}
	return c.conn.write(reply{Parameters: params, Continues: true})
}

// ErrHangUp is what a method returns to end the connection without a reply:
// the caller has gone.
var ErrHangUp = errors.New("the caller hung up")

// HangUp is closed once the caller hangs up, or sends anything more, while a
// method called with more is sending its replies. The connection is then
// done with.
func (c *Call) HangUp() <-chan struct{} {
	done := make(chan struct{})
	if d, ok := c.conn.rw.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = d.SetReadDeadline(time.Time{})
	}
	go func() {
		_, _ = c.conn.r.ReadByte()
		close(done)
	}()
	return done
}

// Upgraded is the connection itself, for a method called with upgrade to use
// once it has replied: what was read past the call is read from it first.
// It has SetWriteDeadline, which does nothing where the connection has none,
// and SyscallConn.
func (c *Call) Upgraded() io.ReadWriter {
	return upgraded{c.conn.r, c.conn.w}
}

type upgraded struct {
	io.Reader
	io.Writer
}

// SetWriteDeadline bounds a write to a caller that reads nothing.
func (u upgraded) SetWriteDeadline(t time.Time) error {
	if d, ok := u.Writer.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return d.SetWriteDeadline(t)
	}
	return nil
}

// SyscallConn is the connection's, for a caller that has hung up to be seen
// with nothing read from it.
func (u upgraded) SyscallConn() (syscall.RawConn, error) {
	if c, ok := u.Writer.(syscall.Conn); ok {
		return c.SyscallConn()
	}
	return nil, errors.ErrUnsupported
}

// Method answers a call with its reply's parameters, or an error. One called
// with more may Send others first.
type Method func(ctx context.Context, c *Call) (any, error)

// Service is an interface's methods, and what org.varlink.service says.
type Service struct {
	Vendor, Product, Version, URL string
	// Interface is the interface's name, and Description its definition.
	Interface, Description string
	Methods                map[string]Method
	// After, if set, is run once a call called with upgrade has its reply,
	// and the connection is then left to it.
	After map[string]func(ctx context.Context, c *Call) error
	// Idle, if set, is how long a caller may take to send its next call,
	// and to read each reply.
	Idle time.Duration
	// Lifetime, if set, is how long the connection may last at all.
	Lifetime time.Duration
}

type reply struct {
	Parameters any    `json:"parameters,omitempty"`
	Continues  bool   `json:"continues,omitempty"`
	Error      string `json:"error,omitempty"`
}

type conn struct {
	r    *bufio.Reader
	w    io.Writer
	rw   io.ReadWriter
	idle time.Duration
}

func (c *conn) write(r reply) error {
	if r.Parameters == nil {
		r.Parameters = struct{}{}
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if d, ok := c.w.(interface{ SetWriteDeadline(time.Time) error }); ok && c.idle > 0 {
		if err := d.SetWriteDeadline(time.Now().Add(c.idle)); err != nil {
			return err
		}
		defer func() { _ = d.SetWriteDeadline(time.Time{}) }()
	}
	_, err = c.w.Write(append(data, 0))
	return err
}

func (c *conn) read() ([]byte, error) {
	var msg []byte
	for {
		chunk, err := c.r.ReadSlice(0)
		msg = append(msg, chunk...)
		if len(msg) > MaxMessage {
			return nil, fmt.Errorf("a message over %d bytes", MaxMessage)
		}
		switch {
		case err == nil:
			return msg[:len(msg)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(msg) > 0:
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

// Serve answers calls on rw, one after another, until the caller hangs up or
// a call is upgraded.
func (s *Service) Serve(ctx context.Context, rw io.ReadWriter) error {
	c := &conn{r: bufio.NewReader(rw), w: rw, rw: rw, idle: min(s.Idle, time.Minute)}
	deadline, _ := rw.(interface{ SetReadDeadline(time.Time) error })
	end := time.Now().Add(s.Lifetime)
	for {
		if s.Idle > 0 && deadline != nil {
			next := time.Now().Add(s.Idle)
			if s.Lifetime > 0 && end.Before(next) {
				next = end
			}
			if err := deadline.SetReadDeadline(next); err != nil {
				return err
			}
		}
		msg, err := c.read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		call := &Call{conn: c}
		if err := json.Unmarshal(msg, call); err != nil || call.Method == "" {
			return fmt.Errorf("not a Varlink call: %q", truncate(msg))
		}
		params, err := s.dispatch(ctx, call)
		if errors.Is(err, ErrHangUp) {
			return nil
		}
		if call.Oneway {
			continue
		}
		var verr *Error
		switch {
		case errors.As(err, &verr):
			err = c.write(reply{Error: verr.Name, Parameters: verr.Parameters})
		case err != nil:
			return err
		default:
			err = c.write(reply{Parameters: params})
		}
		if err != nil {
			return err
		}
		if verr != nil && verr.Final {
			return nil
		}
		if s.Idle > 0 && deadline != nil {
			if err := deadline.SetReadDeadline(time.Time{}); err != nil {
				return err
			}
		}
		if after := s.After[call.Method]; after != nil && call.Upgrade && verr == nil {
			return after(ctx, call)
		}
	}
}

func (s *Service) dispatch(ctx context.Context, c *Call) (any, error) {
	iface, name, _ := cutLast(c.Method, ".")
	switch {
	case c.Method == "org.varlink.service.GetInfo":
		return map[string]any{
			"vendor": s.Vendor, "product": s.Product, "version": s.Version, "url": s.URL,
			"interfaces": []string{"org.varlink.service", s.Interface},
		}, nil
	case c.Method == "org.varlink.service.GetInterfaceDescription":
		var p struct {
			Interface string `json:"interface"`
		}
		if err := c.Decode(&p); err != nil {
			return nil, err
		}
		switch p.Interface {
		case s.Interface:
			return map[string]string{"description": s.Description}, nil
		case "org.varlink.service":
			return map[string]string{"description": serviceDescription}, nil
		}
		return nil, &Error{Name: "org.varlink.service.InterfaceNotFound", Parameters: map[string]string{"interface": p.Interface}}
	case iface != s.Interface:
		return nil, &Error{Name: "org.varlink.service.InterfaceNotFound", Parameters: map[string]string{"interface": iface}}
	}
	m, ok := s.Methods[name]
	if !ok {
		return nil, &Error{Name: "org.varlink.service.MethodNotFound", Parameters: map[string]string{"method": c.Method}}
	}
	if c.Upgrade && c.Oneway {
		return nil, InvalidParameter("oneway")
	}
	if c.Upgrade && s.After[c.Method] == nil {
		return nil, &Error{Name: "org.varlink.service.InvalidParameter", Parameters: map[string]string{"parameter": "upgrade"}}
	}
	return m(ctx, c)
}

func cutLast(s, sep string) (before, after string, found bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return "", s, false
}

func truncate(b []byte) []byte {
	if len(b) > 80 {
		return b[:80]
	}
	return b
}

const serviceDescription = `# The Varlink Service Interface is provided by every varlink service. It
# describes the service and the interfaces it implements.
interface org.varlink.service

# Get a list of all the interfaces a service provides and information
# about the implementation.
method GetInfo() -> (
  vendor: string,
  product: string,
  version: string,
  url: string,
  interfaces: []string
)

# Get the description of an interface that is implemented by this service.
method GetInterfaceDescription(interface: string) -> (description: string)

# The requested interface was not found.
error InterfaceNotFound (interface: string)

# The requested method was not found
error MethodNotFound (method: string)

# The interface defines the requested method, but the service does not
# implement it.
error MethodNotImplemented (method: string)

# One of the passed parameters is invalid.
error InvalidParameter (parameter: string)

# Client is denied access
error PermissionDenied ()

# Method is expected to be called with 'more' set to true, but wasn't
error ExpectedMore ()
`
