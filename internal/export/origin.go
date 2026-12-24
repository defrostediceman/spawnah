// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/defrostediceman/spawnah/internal/resource"
)

const sumPrefix = "# Checksum: sha256:"

// headerRe matches the header export writes, and the one with the tool's name
// that older exports wrote, which hosts still have.
var headerRe = regexp.MustCompile(`^# Exported (?:by spawnah )?from (network|vm|container) ([a-z0-9-]+) of project ([a-z0-9]+)\.\n`)

// seal adds, after the header, a sum of the rest, so that a file changed by
// hand since can be told from the one spawnah wrote.
func seal(content string) string {
	first, rest, _ := strings.Cut(content, "\n")
	return first + "\n" + sumPrefix + sum(content) + "\n" + rest
}

func sum(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}

// Origin is what a file says it was exported from.
type Origin struct {
	Project, Name string
	Kind          resource.Kind
	// Summed is false for a file of spawnah 0.15.0's, which has no checksum.
	Summed bool
	// Old is whether the header is the one older exports wrote.
	Old bool
	// Edited is whether the file is not as spawnah wrote it.
	Edited bool
}

// ReadOrigin reads an exported file's header; ok is false for a file that
// spawnah export did not write.
func ReadOrigin(content string) (o Origin, ok bool) {
	m := headerRe.FindStringSubmatch(content)
	if m == nil {
		return Origin{}, false
	}
	kinds := map[string]resource.Kind{"network": resource.KindNetwork, "vm": resource.KindVM, "container": resource.KindContainer}
	o = Origin{Kind: kinds[m[1]], Name: m[2], Project: m[3], Old: strings.HasPrefix(m[0], "# Exported by ")}
	line, rest, _ := strings.Cut(content[len(m[0]):], "\n")
	var want string
	if want, o.Summed = strings.CutPrefix(line, sumPrefix); o.Summed {
		o.Edited = want != sum(m[0]+rest)
	}
	return o, true
}

// maxFile is more than any exported file takes.
const maxFile = 1 << 20

// ReadFile reads a file that export may have written. ok is false for what
// it cannot have: a link, a directory or a file too large.
func ReadFile(path string) (content string, ok bool, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", false, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFile {
		return "", false, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // one of the paths export writes to
	return string(data), err == nil, err
}

// Found is a file of a project's that an earlier export wrote.
type Found struct {
	// Path is the file's on a host, without the directory it was exported
	// under.
	Path string
	// Origin is the file's, or for a link that of the unit it enables.
	Origin Origin
	// Doubtful is set for a link that may be somebody else's: it enables a
	// unit of the project's by name, and nothing of export's is there for it.
	Doubtful bool
}

// Find lists the files under dir that export wrote for the project, and the
// links that enable the units among them. One that was copied to a name
// export does not give such a file is not listed.
func Find(dir, project string) ([]Found, error) {
	var out []Found
	for _, pattern := range []string{
		NetworkDir + "/10-*.netdev", NetworkDir + "/10-*.network", NspawnDir + "/*.nspawn", NspawnDir + "/*.nspawn.in",
		UnitDir + "/prepare-*.service", UnitDir + "/vmspawn-*.service", UnitDir + "/systemd-nspawn@*.service.d/spawnah.conf",
		PresetDir + "/50-vmspawn-*.preset", PresetDir + "/50-nspawn-*.preset",
	} {
		// The directory is not part of the pattern: it may hold any character.
		paths, err := fs.Glob(os.DirFS(dir), strings.TrimPrefix(pattern, "/"))
		if err != nil {
			return nil, err
		}
		for _, p := range paths {
			path := "/" + p
			content, ok, err := ReadFile(filepath.Join(dir, path))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if o, ok := ReadOrigin(content); ok && o.Project == project && o.owns(path) {
				out = append(out, Found{Path: path, Origin: o})
			}
		}
	}
	links, err := findLinks(dir, project, out)
	if err != nil {
		return nil, err
	}
	out = append(out, links...)
	slices.SortFunc(out, func(a, b Found) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// findLinks lists the links that enable the project's guests, given the files
// found. One that leads elsewhere is not export's.
func findLinks(dir, project string, files []Found) ([]Found, error) {
	var out []Found
	for _, kind := range []resource.Kind{resource.KindVM, resource.KindContainer} {
		unitOf := VMUnit
		if kind == resource.KindContainer {
			unitOf = ContainerUnit
		}
		prefix, suffix, _ := strings.Cut(unitOf(resource.MachineName(project, "*")), "*")
		names, err := fs.Glob(os.DirFS(dir), strings.TrimPrefix(enableLink(prefix+"*"+suffix, "").Path, "/"))
		if err != nil {
			return nil, err
		}
		for _, p := range names {
			unit := filepath.Base(p)
			name := strings.TrimSuffix(strings.TrimPrefix(unit, prefix), suffix)
			link, main := enableLink(unit, filepath.Join(UnitDir, unit)), filepath.Join(UnitDir, unit)
			if kind == resource.KindContainer {
				link, main = enableLink(unit, nspawnTemplate), filepath.Join(UnitDir, unit+".d", "spawnah.conf")
			}
			if target, err := os.Readlink(filepath.Join(dir, p)); err != nil || target != link.Link {
				continue
			}
			f := Found{Path: link.Path, Origin: Origin{Project: project, Name: name, Kind: kind, Summed: true}, Doubtful: true}
			if _, err := os.Lstat(filepath.Join(dir, main)); kind == resource.KindVM && errors.Is(err, os.ErrNotExist) {
				// It leads to a unit only export makes, and that is gone.
				f.Doubtful = false
			}
			for _, o := range files {
				if o.Origin.Kind == kind && o.Origin.Name == name && (f.Doubtful || o.Path == main) {
					f.Origin, f.Doubtful = o.Origin, false
				}
			}
			out = append(out, f)
		}
	}
	return out, nil
}

// owns is whether path is one that export gives a file of this origin.
func (o Origin) owns(path string) bool {
	machine := resource.MachineName(o.Project, o.Name)
	port := func(prefix string) bool {
		ok, _ := filepath.Match(NetworkDir+"/10-"+prefix+"*.network", path)
		return ok
	}
	switch o.Kind {
	case resource.KindNetwork:
		base := NetworkDir + "/10-" + resource.BridgeName(o.Project, o.Name)
		return path == base+".netdev" || path == base+".network"
	case resource.KindVM:
		return path == filepath.Join(UnitDir, VMUnit(machine)) || path == filepath.Join(UnitDir, PrepareUnit(o.Kind, machine)) ||
			path == filepath.Join(UnitDir, DataUnit(machine)) || path == presetFile(o.Kind, machine) || port("vt-")
	}
	// The .nspawn file is an older export's.
	return path == SettingsIn(machine) || path == filepath.Join(NspawnDir, machine+".nspawn") || path == presetFile(o.Kind, machine) || path == filepath.Join(UnitDir, PrepareUnit(o.Kind, machine)) ||
		path == filepath.Join(UnitDir, ContainerUnit(machine)+".d", "spawnah.conf") || port("vb-")
}
