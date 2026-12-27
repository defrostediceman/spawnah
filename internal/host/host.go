// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package host finds the spawnah resources that already exist on this
// machine.
package host

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/defrostediceman/spawnah/internal/hint"
	"github.com/defrostediceman/spawnah/internal/resource"
)

const Section = "X-Spawnah"

type Existing struct {
	Project  string
	Kind     resource.Kind
	Name     string
	Hash     string
	DiskHash string
	// ImageDigest is the image the VM's disk was built from, if the
	// registry could be asked at the time.
	ImageDigest string
	// Base names the cached disk the VM's own was copied from.
	Base string
	// Spec is the spec the unit was rendered from, as JSON.
	Spec     string
	UnitPath string
	// Active is whether the unit is running.
	Active bool
	// Disabled is whether the unit has been kept from starting at boot,
	// filled in likewise.
	Disabled bool
	// Edited is whether the file is no longer what spawnah wrote.
	Edited bool
	// Content is what is in the file, but for the line with its sum.
	Content string
}

// Sum is what a unit records of its own content, without the line that
// holds it.
func Sum(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])[:16]
}

func (e Existing) UnitName() string { return filepath.Base(e.UnitPath) }

func (e Existing) ID() string {
	return resource.Resource{Kind: e.Kind, Name: e.Name}.ID()
}

// Resource is the resource as its unit records it, and false if the record
// cannot be read, when it holds only what could be.
func (e Existing) Resource() (resource.Resource, bool) {
	r := resource.Resource{Project: e.Project, Kind: e.Kind, Name: e.Name}
	var err error
	switch e.Kind {
	case resource.KindNetwork:
		r.Network = &resource.Network{}
		err = json.Unmarshal([]byte(e.Spec), r.Network)
	case resource.KindVM:
		r.VM = &resource.VM{}
		err = json.Unmarshal([]byte(e.Spec), r.VM)
	case resource.KindContainer:
		r.Container = &resource.Container{}
		err = json.Unmarshal([]byte(e.Spec), r.Container)
	}
	return r, err == nil
}

// Discover returns the project's resources found in unitDir, sorted by kind
// then name.
func Discover(unitDir, project string) ([]Existing, error) {
	pattern := filepath.Join(unitDir, filepath.Base(resource.UnitGlob(project)))
	paths, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	var out []Existing
	for _, p := range paths {
		e, err := readUnit(p)
		if err != nil {
			return nil, err
		}
		// Nothing but this project's units match the glob while project
		// names have no "-" in them; this holds if that ever changes.
		if e.Project != project {
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// DiscoverVMs returns every project's VMs on this host.
func DiscoverVMs(unitDir string) ([]Existing, error) {
	return discoverKinds(unitDir, resource.KindVM)
}

// DiscoverNetworks returns every project's networks on this host.
func DiscoverNetworks(unitDir string) ([]Existing, error) {
	return discoverKinds(unitDir, resource.KindNetwork)
}

// DiscoverGuests is DiscoverVMs with every project's containers too.
func DiscoverGuests(unitDir string) ([]Existing, error) {
	return discoverKinds(unitDir, resource.KindVM, resource.KindContainer)
}

// DiscoverAll returns every spawnah resource installed on this host.
func DiscoverAll(unitDir string) ([]Existing, error) {
	return discoverKinds(unitDir, resource.KindNetwork, resource.KindVM, resource.KindContainer)
}

func discoverKinds(unitDir string, kinds ...resource.Kind) ([]Existing, error) {
	var paths []string
	for _, k := range kinds {
		found, err := filepath.Glob(filepath.Join(unitDir, "spawnah-*-"+string(k)+"-*.service"))
		if err != nil {
			return nil, err
		}
		paths = append(paths, found...)
	}
	// A name may hold another kind's word, as VM ct-a's unit, which the
	// pattern for containers matches too: each unit is read once, and kept
	// only as what it is.
	var out []Existing
	seen := map[string]bool{}
	for _, p := range paths {
		if seen[p] {
			continue
		}
		seen[p] = true
		e, err := readUnit(p)
		if err != nil {
			return nil, err
		}
		if slices.Contains(kinds, e.Kind) {
			out = append(out, e)
		}
	}
	return out, nil
}

func readUnit(path string) (Existing, error) {
	f, err := os.Open(path)
	if err != nil {
		return Existing{}, err
	}
	defer f.Close()

	e := Existing{UnitPath: path}
	in := false
	var rest strings.Builder
	sum := ""
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if s, ok := strings.CutPrefix(sc.Text(), "Sum="); ok && in {
			sum = s
		} else {
			rest.WriteString(sc.Text() + "\n")
		}
		if strings.HasPrefix(line, "[") {
			in = line == "["+Section+"]"
			continue
		}
		if !in {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "Project":
			e.Project = v
		case "Kind":
			e.Kind = resource.Kind(v)
		case "Name":
			e.Name = v
		case "Hash":
			e.Hash = v
		case "DiskHash":
			e.DiskHash = v
		case "ImageDigest":
			e.ImageDigest = v
		case "Base":
			e.Base = v
		case "Spec":
			e.Spec = v
		}
	}
	if err := sc.Err(); err != nil {
		return Existing{}, fmt.Errorf("%s: %w", path, err)
	}
	e.Content = rest.String()
	e.Edited = sum != "" && sum != Sum(e.Content)
	// The names are used to build paths that get removed, so they must be
	// the ones the unit's own file name was made from.
	named := e.Project != "" && e.Name != "" && filepath.Base(path) == resource.UnitName(e.Project, e.Kind, e.Name)
	if !named || (e.Kind != resource.KindNetwork && e.Kind != resource.KindVM && e.Kind != resource.KindContainer) {
		return Existing{}, hint.New(
			fmt.Sprintf("%s: its [%s] section is missing, incomplete or names another unit, so spawnah did not create it", path, Section),
			"spawnah owns the unit names spawnah-<project>-*; move this file out of the way")
	}
	return e, nil
}
