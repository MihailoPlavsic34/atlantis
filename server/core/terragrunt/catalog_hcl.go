// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package terragrunt

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// Keep a small vocabulary of path expressions. Never evaluate HCL functions,
// interpolate environment variables or retain the parsed document.
type expression struct {
	op, text string
	args     []expression
}

func expr(e hclsyntax.Expression) expression {
	switch x := e.(type) {
	case *hclsyntax.ParenthesesExpr:
		return expr(x.Expression)
	case *hclsyntax.TemplateWrapExpr:
		return expr(x.Wrapped)
	case *hclsyntax.TemplateExpr:
		if x.IsStringLiteral() {
			v, _ := x.Value(nil)
			return expression{text: v.AsString()}
		}
		return expression{op: "concat", args: expressions(x.Parts)}
	case *hclsyntax.LiteralValueExpr:
		if !x.Val.IsNull() {
			switch x.Val.Type() {
			case cty.String:
				return expression{text: x.Val.AsString()}
			case cty.Bool:
				return expression{text: fmt.Sprint(x.Val.True())}
			}
		}
	case *hclsyntax.ScopeTraversalExpr:
		if x.Traversal.RootName() == "local" {
			var names []string
			for _, step := range x.Traversal[1:] {
				a, ok := step.(hcl.TraverseAttr)
				if !ok {
					return expression{op: "?"}
				}
				names = append(names, a.Name)
			}
			return expression{op: "local", text: strings.Join(names, ".")}
		}
	case *hclsyntax.RelativeTraversalExpr:
		if len(x.Traversal) == 2 {
			a, ok := x.Traversal[0].(hcl.TraverseAttr)
			b, valid := x.Traversal[1].(hcl.TraverseAttr)
			if ok && valid && a.Name == "locals" {
				return expression{op: "field", text: b.Name, args: []expression{expr(x.Source)}}
			}
		}
	case *hclsyntax.FunctionCallExpr:
		switch x.Name {
		case "find_in_parent_folders", "get_repo_root", "get_terragrunt_dir", "get_original_terragrunt_dir", "dirname", "basename", "read_terragrunt_config":
			return expression{op: x.Name, args: expressions(x.Args)}
		}
	}
	return expression{op: "?"}
}

func expressions(items []hclsyntax.Expression) []expression {
	var out []expression
	for _, v := range items {
		out = append(out, expr(v))
	}
	return out
}

type reference struct {
	kind  string
	value expression
}
type facts struct {
	unitPaths map[int]string // template reference index to literal generated unit path
	nested    bool
	units     int
	refs      []reference
	locals    map[string]expression
	malformed bool
}

// Keep only locals that participate in discovery in a unit. Shared HCL
// documents can export any local to another file and remain uncached.
func (f *facts) reduce() int64 {
	used := make(map[string]expression)
	size := int64(256)
	var walk func(expression)
	walk = func(e expression) {
		size += int64(160 + len(e.text))
		if e.op == "local" {
			name, _, _ := strings.Cut(e.text, ".")
			if local, exists := f.locals[name]; exists {
				if _, ok := used[name]; !ok {
					used[name] = local
					size += int64(192 + len(name))
					walk(local)
				}
			}
		}
		for _, child := range e.args {
			walk(child)
		}
	}
	for _, p := range f.unitPaths {
		size += int64(64 + len(p))
	}
	for _, ref := range f.refs {
		walk(ref.value)
	}
	for name, local := range f.locals {
		if local.op == "" && (versionPattern.MatchString(local.text) || local.text == "true" || local.text == "false") {
			used[name] = local
			size += int64(256 + len(name) + len(local.text))
		}
	}
	f.locals = used
	return size
}

func parseFacts(data []byte) *facts {
	f, diags := hclsyntax.ParseConfig(data, "config.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		return &facts{malformed: true}
	}
	body := f.Body.(*hclsyntax.Body)
	r := &facts{locals: map[string]expression{}}
	add := func(kind string, a *hclsyntax.Attribute) {
		if a == nil {
			return
		}
		if list, ok := a.Expr.(*hclsyntax.TupleConsExpr); ok {
			for _, e := range list.Exprs {
				r.refs = append(r.refs, reference{kind, expr(e)})
			}
		} else {
			value := expr(a.Expr)
			if kind == "module" || kind == "template" {
				prefix := value.text
				if value.op == "concat" && len(value.args) > 0 {
					prefix = value.args[0].text
				}
				if strings.Contains(prefix, "://") || strings.HasPrefix(prefix, "git@") {
					return
				}
			}
			r.refs = append(r.refs, reference{kind, value})
		}
	}
	for _, b := range body.Blocks {
		a := b.Body.Attributes
		switch b.Type {
		case "include":
			add("include", a["path"])
		case "dependency":
			if v := a["enabled"]; v != nil && expr(v.Expr).text == "false" {
				continue
			}
			add("dependency", a["config_path"])
		case "dependencies":
			add("dependency", a["paths"])
		case "unit", "stack":
			start := len(r.refs)
			add("template", a["source"])
			if b.Type == "unit" {
				r.units++
				if p := a["path"]; p != nil && len(r.refs) == start+1 && a["no_dot_terragrunt_stack"] == nil {
					v := expr(p.Expr)
					if v.op == "" && fs.ValidPath(v.text) && v.text != "." {
						if r.unitPaths == nil {
							r.unitPaths = make(map[int]string)
						}
						r.unitPaths[start] = path.Join(".terragrunt-stack", v.text)
					}
				}
			} else {
				r.nested = true
			}
		case "terraform":
			add("module", a["source"])
			for _, nested := range b.Body.Blocks {
				if nested.Type == "extra_arguments" {
					add("file", nested.Body.Attributes["required_var_files"])
					add("file", nested.Body.Attributes["optional_var_files"])
				}
			}
		case "locals":
			for name, attr := range a {
				switch name {
				case "extra_atlantis_dependencies":
					add("glob", attr)
				case "atlantis_skip", "atlantis_terraform_version":
					add(name, attr)
				default:
					r.locals[name] = expr(attr.Expr)
				}
			}
		}
	}
	add("binary", body.Attributes["terraform_binary"])
	add("skip", body.Attributes["skip"])
	_ = hclsyntax.VisitAll(body, func(n hclsyntax.Node) hcl.Diagnostics {
		call, ok := n.(*hclsyntax.FunctionCallExpr)
		if !ok || len(call.Args) == 0 {
			return nil
		}
		switch call.Name {
		case "read_terragrunt_config":
			r.refs = append(r.refs, reference{"read", expr(call.Args[0])})
		case "mark_as_read":
			r.refs = append(r.refs, reference{"mark_as_read", expr(call.Args[0])})
		case "file", "filebase64", "templatefile", "fileexists", "sops_decrypt_file", "read_tfvars_file":
			r.refs = append(r.refs, reference{"file", expr(call.Args[0])})
		case "find_in_parent_folders":
			r.refs = append(r.refs, reference{"parent", expr(call)})
		}
		return nil
	})
	return r
}

type snapshot struct {
	files  map[string]string
	dirs   map[string]bool
	parsed map[string]*facts
}

// Included locals belong to file, but directory helpers run in the including unit.
func (s *snapshot) resolve(file, dir string, e expression, depth int) string {
	if depth > 32 {
		return ""
	}
	arg := func(n int) string {
		if n >= len(e.args) {
			return ""
		}
		return s.resolve(file, dir, e.args[n], depth+1)
	}
	switch e.op {
	case "":
		return e.text
	case "concat":
		var b strings.Builder
		for i := range e.args {
			part := arg(i)
			if part == "" || b.Len()+len(part) > 4096 {
				return ""
			}
			b.WriteString(part)
		}
		return b.String()
	case "get_repo_root":
		return "@/"
	case "get_original_terragrunt_dir", "get_terragrunt_dir":
		return "@/" + dir
	case "read_terragrunt_config":
		return arg(0)
	case "basename", "dirname":
		if a := arg(0); a != "" {
			if e.op == "dirname" {
				return path.Dir(a)
			}
			return path.Base(a)
		}
	case "find_in_parent_folders":
		name := unitFile
		if len(e.args) > 0 {
			name = arg(0)
		}
		if name == "" || !fs.ValidPath(name) {
			return ""
		}
		for d := dir; d != "."; {
			d = path.Dir(d)
			p := path.Join(d, name)
			if s.files[p] != "" || s.dirs[p] {
				return "@/" + p
			}
		}
		return arg(1)
	case "field":
		p := relative(dir, arg(0))
		if other := s.parsed[p]; other != nil {
			return s.resolve(p, path.Dir(p), other.locals[e.text], depth+1)
		}
	case "local":
		name, key, has := strings.Cut(e.text, ".locals.")
		v := s.parsed[file].locals[name]
		if has {
			v = expression{op: "field", text: key, args: []expression{v}}
		}
		return s.resolve(file, dir, v, depth+1)
	}
	return ""
}

func relative(dir, p string) string {
	if p == "" || path.IsAbs(p) || strings.Contains(p, "://") || strings.HasPrefix(p, "git@") {
		return ""
	}
	if p == "@" {
		return "."
	}
	if strings.HasPrefix(p, "@/") {
		dir = "."
		p = p[2:]
	}
	p = path.Join(dir, p)
	if !fs.ValidPath(p) {
		return ""
	}
	return p
}

var versionPattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+([+-][A-Za-z0-9.-]+)?$`)

type candidate struct {
	Unit
	sourceMembers map[string]string
	refs          []reference
	skip          bool
	err           error
}

// Follow shared configuration and nested stack sources in each consumer's
// context. Identical Git blobs can resolve to different directories.
func (s *snapshot) gather(c *candidate, file string, seen map[string]bool, context string) {
	if seen[file] {
		return
	}
	seen[file] = true
	root := context == "root"
	f := s.parsed[file]
	if f == nil {
		return
	}
	if f.malformed {
		c.err = fmt.Errorf("invalid terragrunt configuration in %q", file)
		return
	}
	if path.Base(file) == stackFile {
		c.DeclaredUnits += f.units
	}
	toolSource := root || context == "template" && path.Base(file) == unitFile
	evalDir := path.Dir(file)
	if context == "include" {
		evalDir = c.Dir
	}
	for index, r := range f.refs {
		v := s.resolve(file, evalDir, r.value, 0)
		switch r.kind {
		case "skip", "atlantis_skip":
			if root {
				if v == "true" {
					c.skip = true
				}
				if v != "true" && v != "false" {
					c.err = fmt.Errorf("unresolved %s in %q", r.kind, file)
				}
			}
			continue
		case "atlantis_terraform_version":
			if toolSource {
				if versionPattern.MatchString(v) {
					if c.EngineVersion != "" && c.EngineVersion != v {
						c.err = fmt.Errorf("conflicting engine versions in stack %q", c.Dir)
					}
					c.EngineVersion = v
				} else {
					c.Unresolved = append(c.Unresolved, "engine version in "+file)
				}
			}
			continue
		case "binary":
			if toolSource {
				previous := c.Engine
				if v == "" && r.value.op == "concat" && len(r.value.args) > 0 {
					v = r.value.args[len(r.value.args)-1].text
				}
				switch path.Base(v) {
				case "tofu", "opentofu":
					c.Engine = "opentofu"
				case "terraform":
					c.Engine = "terraform"
				default:
					c.Unresolved = append(c.Unresolved, "engine in "+file)
				}
				if previous != "" && c.Engine != previous {
					c.err = fmt.Errorf("conflicting engines in stack %q", c.Dir)
				}
			}
			continue
		}
		if !root && context != "include" && r.kind == "dependency" {
			continue
		}
		if r.kind == "module" || r.kind == "template" {
			if strings.Contains(v, "://") || strings.HasPrefix(v, "git@") {
				continue
			}
			v, _, _ = strings.Cut(v, "?")
		}
		dir := path.Dir(file)
		if r.kind == "dependency" || r.kind == "mark_as_read" {
			dir = evalDir
		}
		p := relative(dir, v)
		// A deleted nearer parent may expose a more distant fallback.
		// Track the missing candidates too, up to the nearest match.
		if r.kind == "parent" && len(r.value.args) > 0 {
			name := s.resolve(file, evalDir, r.value.args[0], 0)
			if fs.ValidPath(name) && name != "." {
				for d := evalDir; d != "."; {
					d = path.Dir(d)
					candidate := path.Join(d, name)
					if candidate == p {
						break
					}
					c.refs = append(c.refs, reference{"parent", expression{text: candidate}})
				}
			}
		}
		if p == "" {
			if r.kind != "parent" {
				c.Unresolved = append(c.Unresolved, r.kind+" in "+file)
			}
			continue
		}
		c.refs = append(c.refs, reference{r.kind, expression{text: p}})
		switch r.kind {
		case "read", "include":
			s.gather(c, p, seen, r.kind)
		case "template":
			if root && !f.nested && f.unitPaths[index] != "" && s.parsed[path.Join(p, unitFile)] != nil {
				if c.sourceMembers == nil {
					c.sourceMembers = make(map[string]string)
				}
				c.sourceMembers[p] = f.unitPaths[index]
			}
			for _, name := range []string{unitFile, stackFile} {
				child := path.Join(p, name)
				if seen[child] {
					continue
				}
				s.gather(c, child, seen, "template")
			}
		case "dependency":
			if path.Base(p) == unitFile {
				p = path.Dir(p)
			}
			c.Dependencies = append(c.Dependencies, p)
		}
	}
}

func (s *snapshot) build() *Index {
	i := &Index{units: map[string]*Unit{}, owned: map[string]bool{}, readers: map[string][]string{}, sources: map[string][]string{}, dependents: map[string][]string{}, globs: map[string][]string{}, invalid: map[string]error{}}
	candidates := map[string]*candidate{}
	i.sourceMembers = make(map[string]map[string]string)
	templates := map[string]bool{}
	for file := range s.parsed {
		name := path.Base(file)
		if name != unitFile && name != stackFile {
			continue
		}
		d := path.Dir(file)
		if i.owned[d] {
			i.invalid[d] = fmt.Errorf("ambiguous terragrunt unit and stack in %q", d)
			continue
		}
		i.owned[d] = true
		c := &candidate{Unit: Unit{Dir: d}}
		if name == stackFile {
			c.Stack = d
		}
		s.gather(c, file, map[string]bool{}, "root")
		for _, r := range c.refs {
			if r.kind == "template" {
				templates[r.value.text] = true
			}
		}
		candidates[d] = c
	}
	for d, c := range candidates {
		if templates[d] || c.skip {
			continue
		}
		if c.err != nil {
			i.invalid[d] = c.err
		}
		slices.Sort(c.Dependencies)
		c.Dependencies = slices.Compact(c.Dependencies)
		slices.Sort(c.Unresolved)
		c.Unresolved = slices.Compact(c.Unresolved)
		u := c.Unit
		i.units[d] = &u
		// Nested stacks, repeated sources and dynamic paths need the full queue.
		if u.Stack != "" && len(c.sourceMembers) == u.DeclaredUnits && len(u.Unresolved) == 0 {
			i.sourceMembers[d] = c.sourceMembers
		}
		for _, p := range c.Dependencies {
			file := path.Join(p, unitFile)
			if i.owned[p] {
				i.dependents[file] = append(i.dependents[file], d)
			}
		}
		for _, r := range c.refs {
			p := r.value.text
			switch r.kind {
			case "dependency":
				continue
			case "template", "module":
				if r.kind == "module" && i.sourceMembers[d][p] != "" {
					delete(i.sourceMembers, d)
				}
				i.sources[p] = append(i.sources[p], d)
			case "glob":
				if strings.ContainsAny(p, "*?[{") {
					i.globs[p] = append(i.globs[p], d)
				} else {
					i.readers[p] = append(i.readers[p], d)
				}
			default:
				i.readers[p] = append(i.readers[p], d)
			}
		}
		for p := d; ; p = path.Dir(p) {
			for _, pin := range []string{".tool-versions", ".terraform-version", ".terragrunt-version", ".opentofu-version", "mise.toml", ".mise.toml"} {
				if file := path.Join(p, pin); s.files[file] != "" {
					i.readers[file] = append(i.readers[file], d)
				}
			}
			if p == "." {
				break
			}
		}
	}
	i.order()
	return i
}
