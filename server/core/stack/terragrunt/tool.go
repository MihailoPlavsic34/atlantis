// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package terragrunt

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/runatlantis/atlantis/server/core/stack"
)

// tool implements stack.Tool. A unit's ID is its directory in the repository.
type tool struct {
	repo          stack.Checkout
	project       *stack.Project
	unit          Unit // What discovery knows about the project.
	workspace     string
	env           map[string]string
	providerCache bool

	binary, version                   string
	engine, enginePath, engineVersion string

	exec func(ctx context.Context, dir, binary string, args []string, env map[string]string) (stdout, stderr string, err error)
	// unverified units have mocks for a producer that only Terragrunt can find.
	unverified map[string]bool
}

func (t *tool) Version() string {
	return fmt.Sprintf("terragrunt %s, %s %s", t.version, t.engine, t.engineVersion)
}

func (t *tool) Units(ctx context.Context, selected []string) ([]stack.Unit, error) {
	dir := t.project.Dir
	if t.unit.Stack == "" {
		u, err := t.describe(dir)
		if err != nil {
			return nil, err
		}
		// A unit without neighbors gets an exact plan even when it is new.
		if t.unit.Connected && t.repo.BaseFile != nil {
			exists, _, err := t.repo.BaseFile(ctx, filepath.ToSlash(filepath.Join(dir, unitFile)))
			if err != nil {
				return nil, fmt.Errorf("reading %q on the target branch: %w", dir, err)
			}
			u.New = !exists
		}
		return []stack.Unit{u}, nil
	}
	paths, err := t.generated(ctx)
	if err != nil {
		return nil, err
	}
	if len(selected) > 0 {
		paths = slices.DeleteFunc(paths, func(path string) bool { return !slices.Contains(selected, filepath.Join(dir, path)) })
	}
	added, err := t.added(ctx, paths)
	if err != nil {
		return nil, err
	}
	units := make(map[string]stack.Unit, len(paths))
	for _, path := range paths {
		u, err := t.describe(filepath.Join(dir, path))
		if err != nil {
			return nil, err
		}
		u.New = added[path]
		units[path] = u
	}
	return t.order(ctx, paths, units)
}

func (t *tool) Plan(ctx context.Context, unit, file string, mocks bool) (string, error) {
	if !mocks && t.unverified[unit] {
		return "", fmt.Errorf("cannot verify live dependency for %q, use a static config_path with mock_outputs", unit)
	}
	stdout, stderr, err := t.run(ctx, unit, "run", "--", "plan", "-input=false", "-no-color", "-out="+file)
	text := planText(stdout)
	// describe already requires plan-only mocks. This is a second check against
	// the warning Terragrunt prints when it falls back to them.
	if err == nil && !mocks && strings.Contains(stderr, "mock outputs provided") {
		err = fmt.Errorf("cannot save a plan with mock outputs in %q, provide live dependency outputs and replan", unit)
	}
	return text, err
}

func (t *tool) Show(ctx context.Context, unit, file string) ([]byte, error) {
	out, _, err := t.run(ctx, unit, "run", "--", "show", "-json", file)
	return []byte(out), err
}

func (t *tool) Apply(ctx context.Context, unit, file string) (string, error) {
	out, _, err := t.run(ctx, unit, "run", "--", "apply", "-input=false", "-no-color", file)
	return out, err
}

func (t *tool) Outputs(ctx context.Context, unit string) ([]byte, error) {
	out, _, err := t.run(ctx, unit, "run", "--", "output", "-json")
	return []byte(out), err
}

// describe reads one unit from disk without running Terragrunt.
func (t *tool) describe(id string) (stack.Unit, error) {
	u := stack.Unit{ID: id}
	rel, err := filepath.Rel(t.project.Dir, id)
	if err != nil || !validPath(id) {
		return u, fmt.Errorf("invalid Terragrunt path %q", id)
	}
	src, err := t.read(filepath.Join(rel, unitFile))
	if err != nil {
		return u, err
	}
	dependencies, err := UnitDependencies(t.repo.Dir, filepath.ToSlash(id))
	if err != nil {
		return u, err
	}
	var computed []string
	for _, d := range dependencies {
		switch {
		case d.SkipOutputs:
		case d.Dir != "":
			u.Reads = append(u.Reads, d.Dir)
		default:
			computed = append(computed, d.File)
			if d.Mocks {
				t.unverified[id] = true
			}
		}
	}
	slices.Sort(u.Reads)
	u.Reads = slices.Compact(u.Reads)
	if len(computed) > 0 {
		u.Warning = fmt.Sprintf("Atlantis cannot resolve a dependency path in %s. It cannot detect if those outputs change before apply.", strings.Join(computed, ", "))
	}
	digest := sha256.New()
	digest.Write(src)
	for dir := rel; dir != "."; dir = filepath.Dir(dir) {
		values := filepath.Join(dir, "terragrunt.values.hcl")
		if _, err := os.Lstat(filepath.Join(t.repo.Dir, t.project.Dir, values)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		data, err := t.read(values)
		if err != nil {
			return u, err
		}
		fmt.Fprintf(digest, "%q%x", values, sha256.Sum256(data))
	}
	u.Inputs = fmt.Sprintf("%x", digest.Sum(nil))
	return u, nil
}

// order asks Terragrunt for the run order of the selected units.
func (t *tool) order(ctx context.Context, paths []string, units map[string]stack.Unit) ([]stack.Unit, error) {
	args := []string{"find", "--json", "--dependencies", "--exclude", "--as=plan"}
	for _, path := range paths {
		args = append(args, "--filter", "./"+path+" | type=unit")
	}
	out, _, err := t.run(ctx, t.project.Dir, args...)
	if err != nil {
		return nil, err
	}
	var queue []struct {
		Path         string
		Type         string
		Dependencies []string
		Exclude      *struct {
			If      bool
			Actions []string
		}
	}
	if json.Unmarshal([]byte(out), &queue) != nil || len(queue) != len(paths) {
		return nil, errors.New("terragrunt find does not match the selected units")
	}
	var ordered []stack.Unit
	for _, member := range queue {
		u, ok := units[member.Path]
		if !ok || member.Type != "unit" {
			return nil, fmt.Errorf("unexpected Terragrunt unit %q", member.Path)
		}
		if rule := member.Exclude; rule != nil && rule.If && (len(rule.Actions) == 0 || slices.ContainsFunc(rule.Actions, func(action string) bool {
			return action == "all" || action == "plan" || action == "apply"
		})) {
			return nil, fmt.Errorf("unit %q is excluded in its Terragrunt configuration", member.Path)
		}
		for _, dep := range member.Dependencies {
			if strings.HasPrefix(dep, "../") || strings.HasPrefix(dep, "./") {
				dep = filepath.Join(member.Path, dep)
			}
			if !validPath(dep) {
				return nil, fmt.Errorf("external Terragrunt dependency %q", dep)
			}
			u.DependsOn = append(u.DependsOn, filepath.Join(t.project.Dir, dep))
		}
		slices.Sort(u.DependsOn)
		ordered = append(ordered, u)
	}
	return ordered, nil
}

// added compares stack declarations with the target branch. Generated files
// live outside Git, so it compares paths, not block names.
func (t *tool) added(ctx context.Context, paths []string) (map[string]bool, error) {
	if t.repo.BaseFile == nil {
		return nil, nil
	}
	exists, src, err := t.repo.BaseFile(ctx, filepath.ToSlash(filepath.Join(t.project.Dir, stackFile)))
	if err != nil {
		return nil, fmt.Errorf("reading stack %q on the target branch: %w", t.project.Dir, err)
	}
	declared := map[string]string{}
	if exists {
		if err := declareStack(src, stackFile, declared); err != nil {
			return nil, fmt.Errorf("reading stack %q on the target branch: %w", t.project.Dir, err)
		}
	}
	added := make(map[string]bool)
	for _, path := range paths {
		// Treat an existing nested stack conservatively. Its generated
		// children cannot be compared directly to tracked files.
		owner, _, _ := strings.Cut(path, string(filepath.Separator)+".terragrunt-stack"+string(filepath.Separator))
		added[path] = declared[owner] == ""
	}
	return added, nil
}

// generated runs the stack and returns its unit paths, relative to the stack.
func (t *tool) generated(ctx context.Context) ([]string, error) {
	src, err := t.read(stackFile)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(t.repo.Dir, t.project.Dir)
	declared := map[string]string{}
	if err = declareStack(src, stackFile, declared); err != nil {
		return nil, err
	}
	root := filepath.Join(dir, ".terragrunt-stack")
	var paths []string
	generated := false
	scan := func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink in generated stack %q", path)
		}
		if d.IsDir() && (d.Name() == ".terragrunt-cache" || d.Name() == ".terraform" || d.Name() == ".git") {
			return filepath.SkipDir
		}
		if generated && (d.Name() == unitFile || d.Name() == stackFile) {
			rel, err := filepath.Rel(dir, filepath.Dir(path))
			if err != nil {
				return err
			}
			if d.Name() == stackFile {
				if declared[rel] != "stack" {
					return fmt.Errorf("undeclared nested stack %q", rel)
				}
				name := filepath.Join(rel, d.Name())
				src, err := t.read(name)
				if err != nil {
					return err
				}
				return declareStack(src, name, declared)
			}
			paths = append(paths, rel)
		}
		return nil
	}
	if err = filepath.WalkDir(root, scan); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	generated = true
	if _, _, err = t.run(ctx, t.project.Dir, "stack", "generate"); err != nil {
		return nil, err
	}
	if err = filepath.WalkDir(root, scan); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, errors.New("selected Terragrunt stack generated no units")
	}
	for _, path := range paths {
		if declared[path] != "unit" {
			return nil, fmt.Errorf("undeclared generated unit %q", path)
		}
		delete(declared, path)
	}
	for path, kind := range declared {
		if kind == "unit" {
			return nil, fmt.Errorf("missing generated unit %q", path)
		}
		if _, err := t.read(filepath.Join(path, stackFile)); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// declareStack adds the literal generation paths in a stack file to declared.
func declareStack(src []byte, name string, declared map[string]string) error {
	file, diags := hclsyntax.ParseConfig(src, name, hcl.InitialPos)
	if diags.HasErrors() {
		return fmt.Errorf("invalid Terragrunt configuration in %q", name)
	}
	for _, block := range file.Body.(*hclsyntax.Body).Blocks {
		if block.Type != "unit" && block.Type != "stack" {
			continue
		}
		attribute := block.Body.Attributes["path"]
		if attribute == nil || block.Body.Attributes["no_dot_terragrunt_stack"] != nil {
			return errors.New("stack requires a literal path under .terragrunt-stack")
		}
		v, d := attribute.Expr.Value(nil)
		if d.HasErrors() || v.IsNull() || v.Type() != cty.String || !validPath(v.AsString()) || v.AsString() == "." {
			return errors.New("unsafe stack generation path")
		}
		path := filepath.Join(filepath.Dir(name), ".terragrunt-stack", v.AsString())
		if _, ok := declared[path]; ok {
			return fmt.Errorf("duplicate stack path %q", path)
		}
		declared[path] = block.Type
	}
	return nil
}

// read opens a regular file in the project without following links.
func (t *tool) read(path string) ([]byte, error) {
	root, err := filepath.EvalSymlinks(t.repo.Dir)
	if err != nil {
		return nil, err
	}
	name := filepath.Join(root, t.project.Dir, path)
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil || resolved != name || !filepath.IsLocal(path) {
		return nil, fmt.Errorf("unsafe or missing Terragrunt input %q", path)
	}
	info, err := os.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("invalid file %q", path)
	}
	return os.ReadFile(name)
}

var literalPath = regexp.MustCompile(`^[a-zA-Z0-9._/-]+$`)

func validPath(path string) bool {
	return literalPath.MatchString(path) && filepath.IsLocal(path) && filepath.Clean(path) == path && !strings.Contains(path, "...")
}

// Only remove recognized progress messages at column zero. Plans can
// include warnings and output-only changes.
var progress = regexp.MustCompile(`(?m)^(` +
	`Initializing (the backend|provider plugins)\.\.\.|` +
	`Successfully configured the backend "[^"\n]+"! (OpenTofu|Terraform) will automatically\nuse this backend unless the backend configuration changes\.|` +
	`- terraform\.io/builtin/terraform is built in to (OpenTofu|Terraform)|` +
	`(OpenTofu|Terraform) has been successfully initialized!|` +
	`[^\s:]+: Refreshing state\.\.\.( \[id=[^\n]*\])?|` +
	`(OpenTofu|Terraform) used the selected providers to generate the following execution\n` +
	`plan\. Resource actions are indicated with the following symbols:\n` +
	`(  [-+~/<=]+ [^\n]+\n)+\n(OpenTofu|Terraform) will perform the following actions:` +
	`)\n+`)

func planText(output string) string {
	return progress.ReplaceAllString(strings.ReplaceAll(output, "\r\n", "\n"), "")
}
