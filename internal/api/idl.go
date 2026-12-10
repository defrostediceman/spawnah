// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package api checks spawnah's Varlink interface definition against the
// grammar at https://varlink.org/Interface-Definition.
package api

import (
	"fmt"
	"regexp"
	"strings"
)

// Interface is a parsed Varlink interface.
type Interface struct {
	Name    string
	Types   map[string]*Type
	Methods map[string]Method
	Errors  map[string]*Type
}

// Method is a method's input and output structs.
type Method struct {
	In, Out *Type
}

// Type is a Varlink type. Kind is bool, int, float, string, object, any,
// struct, enum or ref (a named type); Elem is set for maybe, array and map.
type Type struct {
	Kind   string
	Name   string
	Elem   *Type
	Fields []Field
	Values []string
}

// Field is a struct member.
type Field struct {
	Name string
	Type *Type
}

var (
	ifaceRe = regexp.MustCompile(`^[A-Za-z]([-]*[A-Za-z0-9])*(\.[A-Za-z0-9]([-]*[A-Za-z0-9])*)+$`)
	nameRe  = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
	fieldRe = regexp.MustCompile(`^[A-Za-z](_?[A-Za-z0-9])*$`)
)

type parser struct {
	toks []string
	pos  int
}

// Parse parses and checks src: every name valid and unique, every type it
// names defined.
func Parse(src string) (*Interface, error) {
	p := &parser{toks: lex(src)}
	if p.next() != "interface" {
		return nil, fmt.Errorf("does not start with interface")
	}
	in := &Interface{Name: p.next(), Types: map[string]*Type{}, Methods: map[string]Method{}, Errors: map[string]*Type{}}
	if !ifaceRe.MatchString(in.Name) {
		return nil, fmt.Errorf("interface name %q is not valid", in.Name)
	}
	seen := map[string]bool{}
	for p.pos < len(p.toks) {
		kw, name := p.next(), p.next()
		if !nameRe.MatchString(name) {
			return nil, fmt.Errorf("%s name %q is not valid", kw, name)
		}
		if seen[name] {
			return nil, fmt.Errorf("%s is declared twice", name)
		}
		seen[name] = true
		var err error
		switch kw {
		case "type":
			var t *Type
			if t, err = p.structOrEnum(); err == nil {
				in.Types[name] = t
			}
		case "error":
			var t *Type
			if t, err = p.structType(); err == nil {
				in.Errors[name] = t
			}
		case "method":
			var m Method
			if m.In, err = p.structType(); err != nil {
				break
			}
			if p.next() != "->" {
				return nil, fmt.Errorf("method %s: want ->", name)
			}
			m.Out, err = p.structType()
			in.Methods[name] = m
		default:
			return nil, fmt.Errorf("unexpected keyword %q: want type, method or error", kw)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("no members")
	}
	return in, in.resolve()
}

func (in *Interface) resolve() error {
	var check func(*Type) error
	check = func(t *Type) error {
		switch {
		case t.Kind == "ref":
			if in.Types[t.Name] == nil {
				return fmt.Errorf("type %s is not defined", t.Name)
			}
		case t.Elem != nil:
			return check(t.Elem)
		}
		for _, f := range t.Fields {
			if err := check(f.Type); err != nil {
				return fmt.Errorf("%s: %w", f.Name, err)
			}
		}
		return nil
	}
	all := map[string]*Type{}
	for n, t := range in.Types {
		all["type "+n] = t
	}
	for n, t := range in.Errors {
		all["error "+n] = t
	}
	for n, m := range in.Methods {
		all["method "+n+" in"], all["method "+n+" out"] = m.In, m.Out
	}
	for n, t := range all {
		if err := check(t); err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
	}
	return nil
}

func lex(src string) []string {
	var toks []string
	for _, line := range strings.Split(src, "\n") {
		line, _, _ = strings.Cut(line, "#")
		for i := 0; i < len(line); {
			c := line[i]
			switch {
			case c == ' ' || c == '\t' || c == '\r':
				i++
			case c == '-' && i+1 < len(line) && line[i+1] == '>':
				toks = append(toks, "->")
				i += 2
			case c == '[':
				j := strings.IndexByte(line[i:], ']')
				if j < 0 {
					toks = append(toks, line[i:])
					i = len(line)
					break
				}
				toks = append(toks, line[i:i+j+1])
				i += j + 1
			case strings.IndexByte("(),:?", c) >= 0:
				toks = append(toks, string(c))
				i++
			default:
				j := i
				for j < len(line) && strings.IndexByte(" \t\r(),:?[#", line[j]) < 0 && (line[j] != '-' || j+1 >= len(line) || line[j+1] != '>') {
					j++
				}
				toks = append(toks, line[i:j])
				i = j
			}
		}
	}
	return toks
}

func (p *parser) next() string {
	if p.pos >= len(p.toks) {
		return ""
	}
	p.pos++
	return p.toks[p.pos-1]
}

func (p *parser) peek(i int) string {
	if p.pos+i >= len(p.toks) {
		return ""
	}
	return p.toks[p.pos+i]
}

func (p *parser) structOrEnum() (*Type, error) {
	if p.peek(0) == "(" && fieldRe.MatchString(p.peek(1)) && (p.peek(2) == "," || p.peek(2) == ")") {
		return p.enum()
	}
	return p.structType()
}

func (p *parser) enum() (*Type, error) {
	p.next()
	t := &Type{Kind: "enum"}
	seen := map[string]bool{}
	for {
		v := p.next()
		if !fieldRe.MatchString(v) || seen[v] {
			return nil, fmt.Errorf("enum value %q is not valid or repeated", v)
		}
		seen[v] = true
		t.Values = append(t.Values, v)
		switch p.next() {
		case ",":
		case ")":
			return t, nil
		default:
			return nil, fmt.Errorf("enum: want , or )")
		}
	}
}

func (p *parser) structType() (*Type, error) {
	if p.next() != "(" {
		return nil, fmt.Errorf("want (")
	}
	t := &Type{Kind: "struct"}
	if p.peek(0) == ")" {
		p.next()
		return t, nil
	}
	seen := map[string]bool{}
	for {
		name := p.next()
		if !fieldRe.MatchString(name) || seen[name] {
			return nil, fmt.Errorf("field %q is not valid or repeated", name)
		}
		seen[name] = true
		if p.next() != ":" {
			return nil, fmt.Errorf("field %s: want a colon", name)
		}
		ft, err := p.vtype(false)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", name, err)
		}
		t.Fields = append(t.Fields, Field{name, ft})
		switch p.next() {
		case ",":
		case ")":
			return t, nil
		default:
			return nil, fmt.Errorf("field %s: want , or )", name)
		}
	}
}

func (p *parser) vtype(maybe bool) (*Type, error) {
	tok := p.peek(0)
	switch {
	case tok == "?":
		if maybe {
			return nil, fmt.Errorf("?? is not a type")
		}
		p.next()
		e, err := p.vtype(true)
		return &Type{Kind: "maybe", Elem: e}, err
	case tok == "[]" || tok == "[string]":
		p.next()
		e, err := p.vtype(false)
		kind := "array"
		if tok == "[string]" {
			kind = "map"
		}
		return &Type{Kind: kind, Elem: e}, err
	case tok == "bool" || tok == "int" || tok == "float" || tok == "string" || tok == "object" || tok == "any":
		p.next()
		return &Type{Kind: tok}, nil
	case nameRe.MatchString(tok):
		p.next()
		return &Type{Kind: "ref", Name: tok}, nil
	case tok == "(":
		return p.structOrEnum()
	}
	return nil, fmt.Errorf("%q is not a type", tok)
}
