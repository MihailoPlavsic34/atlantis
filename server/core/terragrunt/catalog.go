// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

// Package terragrunt indexes Git snapshots without running repository code.
package terragrunt

import (
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

const (
	unitFile  = "terragrunt.hcl"
	stackFile = "terragrunt.stack.hcl"
)

// Unit represents one runnable directory or an explicit stack awaiting generation.
type Unit struct {
	Members               []string
	Dir, Stack            string
	Group                 int
	DeclaredUnits         int
	Connected             bool
	Dependencies          []string
	EngineVersion, Engine string
	Reasons, Unresolved   []string
}

// Index is immutable after publication. Path keys are relative to the Git root.
type Index struct {
	sourceMembers map[string]map[string]string
	units         map[string]*Unit
	owned         map[string]bool
	readers       map[string][]string
	sources       map[string][]string
	dependents    map[string][]string
	globs         map[string][]string
	invalid       map[string]error
}

func (i *Index) Owns(dir string) bool { return i.owned[path.Clean(dir)] }

// Target resolves exact units first. A directory without its own configuration
// can name an implicit stack, including the whole repository.
func (i *Index) Target(dir string) ([]Unit, error) {
	dir = path.Clean(dir)
	if !fs.ValidPath(dir) {
		return nil, fmt.Errorf("invalid terragrunt target %q", dir)
	}
	reasons := map[string][]string{}
	if dir != "." && i.owned[dir] {
		reasons[dir] = []string{"target " + dir}
	} else {
		for d := range i.units {
			if dir == "." || strings.HasPrefix(d, dir+"/") {
				reasons[d] = []string{"target " + dir}
			}
		}
	}
	return i.result(reasons)
}

// Select keeps file triggers separate from the ordering graph. A producer's
// auxiliary file is not a dependency trigger for its consumers.
func (i *Index) Select(changed []string, cascade bool) ([]Unit, error) {
	reasons := map[string][]string{}
	members := map[string][]string{}
	addMember := func(d, r, member string) {
		if i.units[d] != nil {
			reasons[d] = append(reasons[d], r)
			if i.sourceMembers[d] != nil {
				members[d] = append(members[d], member)
			}
		}
	}
	add := func(d, r string) { addMember(d, r, "") }
	for _, file := range changed {
		file = path.Clean(file)
		if !fs.ValidPath(file) {
			return nil, fmt.Errorf("invalid changed path %q", file)
		}
		if excluded(file) {
			continue
		}
		dir := path.Dir(file)
		for _, d := range i.readers[file] {
			add(d, "reads "+file)
		}
		for _, d := range i.dependents[file] {
			add(d, "dependency "+file)
		}
		for pattern, dirs := range i.globs {
			if ok, _ := doublestar.Match(pattern, file); ok {
				for _, d := range dirs {
					add(d, "matches "+file)
				}
			}
		}
		for p := dir; ; p = path.Dir(p) {
			for _, d := range i.sources[p] {
				addMember(d, "source "+file, i.sourceMembers[d][p])
			}
			if p == "." {
				break
			}
		}
		// A module can open a sibling file that Terragrunt only receives as a path.
		// Keep the narrower triggers for the repository root and explicit stacks.
		unit := i.units[dir]
		if unit != nil && ((dir != "." && unit.Stack == "") || directFile(path.Base(file))) {
			add(dir, "changed "+file)
		}
	}
	if cascade {
		queue := slices.Sorted(maps.Keys(reasons))
		for len(queue) > 0 {
			p := queue[0]
			queue = queue[1:]
			for _, d := range i.dependents[path.Join(p, unitFile)] {
				if len(reasons[d]) == 0 && i.units[d] != nil {
					queue = append(queue, d)
				}
				add(d, "downstream of "+p)
			}
		}
	}
	selected, err := i.result(reasons)
	for j := range selected {
		u := &selected[j]
		paths := members[u.Dir]
		if len(paths) == 0 || slices.Contains(paths, "") {
			continue
		}
		slices.Sort(paths)
		if paths = slices.Compact(paths); len(paths) < u.DeclaredUnits {
			u.Members = paths
			u.DeclaredUnits = len(paths)
		}
	}
	return selected, err
}

func directFile(name string) bool {
	switch name {
	case unitFile, stackFile, ".terraform.lock.hcl", ".terragrunt-version", ".terraform-version", ".opentofu-version", ".tool-versions", "mise.toml", ".mise.toml":
		return true
	}
	switch path.Ext(strings.TrimSuffix(name, ".json")) {
	case ".tf", ".tfvars", ".tofu", ".hcl":
		return true
	}
	return false
}

func (i *Index) result(reasons map[string][]string) ([]Unit, error) {
	out := make([]Unit, 0, len(reasons))
	for _, d := range slices.Sorted(maps.Keys(reasons)) {
		if err := i.invalid[d]; err != nil {
			return nil, err
		}
		if u := i.units[d]; u != nil {
			v := *u
			v.Connected = len(u.Dependencies) > 0 || len(i.dependents[path.Join(d, unitFile)]) > 0
			v.Dependencies = slices.Clone(u.Dependencies)
			v.Unresolved = slices.Clone(u.Unresolved)
			slices.Sort(reasons[d])
			v.Reasons = slices.Compact(reasons[d])
			out = append(out, v)
		}
	}
	slices.SortStableFunc(out, func(a, b Unit) int { return a.Group - b.Group })
	return out, nil
}

// Compute levels against the complete graph, even for single-unit targets.
func (i *Index) order() {
	done := map[string]bool{}
	visiting := map[string]bool{}
	var visit func(string, []string) error
	visit = func(d string, chain []string) error {
		u := i.units[d]
		if u == nil || done[d] || i.invalid[d] != nil {
			return i.invalid[d]
		}
		if visiting[d] {
			return fmt.Errorf("terragrunt dependency cycle %s", strings.Join(append(chain, d), " -> "))
		}
		visiting[d] = true
		for _, p := range u.Dependencies {
			if err := visit(p, append(chain, d)); err != nil {
				i.invalid[d] = err
				break
			}
			if parent := i.units[p]; parent != nil {
				u.Group = max(u.Group, parent.Group+1)
			}
		}
		delete(visiting, d)
		done[d] = true
		return i.invalid[d]
	}
	for _, d := range slices.Sorted(maps.Keys(i.units)) {
		_ = visit(d, nil)
	}
}
