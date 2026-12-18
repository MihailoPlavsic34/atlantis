// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package runner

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
)

type unit struct {
	Added        bool
	Path         string
	Dependencies []string
	MockSources  []string
	Input        [32]byte
}

var literal = regexp.MustCompile(`^[a-zA-Z0-9._/-]+$`)

func validPath(path string) bool {
	return literal.MatchString(path) && filepath.IsLocal(path) && filepath.Clean(path) == path && !strings.Contains(path, "...")
}

func (c Config) check() error {
	rel, err := filepath.Rel(c.RepoDir, c.Dir)
	if err != nil || !filepath.IsAbs(c.RepoDir) || !filepath.IsLocal(rel) || c.EnginePath == "" || c.Binary == "" || c.Head == "" || c.Workspace == "" || c.Version == "" || c.EngineVersion == "" {
		return errors.New("invalid Terragrunt project or toolchain")
	}
	root, err := filepath.EvalSymlinks(c.RepoDir)
	if err != nil {
		return err
	}
	actual, err := filepath.EvalSymlinks(c.Dir)
	if err != nil || actual != filepath.Join(root, rel) {
		return errors.New("unsafe Terragrunt project directory")
	}
	return nil
}

func (c Config) read(path string) ([]byte, error) {
	root, err := filepath.EvalSymlinks(c.Dir)
	if err != nil {
		return nil, err
	}
	name := filepath.Join(root, path)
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

// Do not permit a plan-only substitute to reach an actual apply.
func validateHCL(src []byte, name string, declared map[string]string, u *unit) error {
	file, diags := hclsyntax.ParseConfig(src, name, hcl.InitialPos)
	if diags.HasErrors() {
		return fmt.Errorf("invalid Terragrunt configuration in %q", name)
	}
	for _, block := range file.Body.(*hclsyntax.Body).Blocks {
		attrs := block.Body.Attributes
		if declared != nil && (block.Type == "unit" || block.Type == "stack") {
			attribute := attrs["path"]
			if attribute == nil || attrs["no_dot_terragrunt_stack"] != nil {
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
		if block.Type != "dependency" || attrs["mock_outputs"] == nil {
			continue
		}
		allowed := attrs["mock_outputs_allowed_terraform_commands"]
		if allowed == nil || attrs["skip_outputs"] != nil || attrs["mock_outputs_merge_strategy_with_state"] != nil || attrs["mock_outputs_merge_with_state"] != nil {
			return fmt.Errorf("restrict mock_outputs in %q to plan and enable real output reads", name)
		}
		commands, d := allowed.Expr.Value(nil)
		if d.HasErrors() || commands.IsNull() || !commands.Type().IsTupleType() || commands.LengthInt() == 0 {
			return fmt.Errorf("cannot verify mock_outputs restrictions in %q", name)
		}
		for _, command := range commands.AsValueSlice() {
			if command.IsNull() || command.Type() != cty.String || !slices.Contains([]string{"plan", "validate"}, command.AsString()) {
				return fmt.Errorf("unsafe mock_outputs command in %q", name)
			}
		}
		if u != nil {
			// A dynamic producer may be previewed, but cannot prove a binary
			// was built from live outputs.
			source := ""
			if path := attrs["config_path"]; path != nil {
				if value, d := path.Expr.Value(nil); !d.HasErrors() && !value.IsNull() && value.Type() == cty.String && !filepath.IsAbs(value.AsString()) {
					source = filepath.Join(u.Path, value.AsString())
				}
			}
			u.MockSources = append(u.MockSources, source)
		}
	}
	return nil
}

func filters(paths []string) []string {
	var args []string
	for _, path := range paths {
		args = append(args, "--filter", "./"+path+" | type=unit")
	}
	return args
}

func (c Config) queue(ctx context.Context, action string, paths []string) ([]unit, error) {
	args := []string{"find", "--json", "--dependencies", "--exclude", "--as=" + action}
	args = append(args, filters(paths)...)
	out, err := c.run(ctx, ".", args...)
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
		return nil, errors.New("actual Terragrunt queue does not match the authorized selection")
	}
	units := make([]unit, len(queue))
	for i, member := range queue {
		if member.Type != "unit" {
			return nil, fmt.Errorf("unexpected Terragrunt member type in %q", member.Path)
		}
		if rule := member.Exclude; rule != nil && rule.If && (len(rule.Actions) == 0 || slices.Contains(rule.Actions, "all") || slices.Contains(rule.Actions, action)) {
			return nil, fmt.Errorf("unit %q excluded from Terragrunt %s", member.Path, action)
		}
		units[i] = unit{Path: member.Path, Dependencies: member.Dependencies}
	}
	seen := map[string]bool{}
	for i, u := range units {
		if !slices.Contains(paths, u.Path) || seen[u.Path] {
			return nil, fmt.Errorf("unexpected Terragrunt member %q", u.Path)
		}
		for j, dep := range u.Dependencies {
			if strings.HasPrefix(dep, "../") || strings.HasPrefix(dep, "./") {
				dep = filepath.Join(u.Path, dep)
			}
			if !validPath(dep) {
				return nil, fmt.Errorf("external Terragrunt dependency %q", dep)
			}
			if slices.Contains(paths, dep) && !seen[dep] {
				return nil, fmt.Errorf("cyclic or unordered dependency %q of %q", dep, u.Path)
			}
			units[i].Dependencies[j] = dep
		}
		slices.Sort(units[i].Dependencies)
		seen[u.Path] = true
	}
	return units, nil
}

func (c Config) generated(ctx context.Context) ([]string, error) {
	src, err := c.read("terragrunt.stack.hcl")
	if err != nil {
		return nil, err
	}
	declared := map[string]string{}
	if err = validateHCL(src, "terragrunt.stack.hcl", declared, nil); err != nil {
		return nil, err
	}
	root := filepath.Join(c.Dir, ".terragrunt-stack")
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
		if generated && (d.Name() == "terragrunt.hcl" || d.Name() == "terragrunt.stack.hcl") {
			rel, err := filepath.Rel(c.Dir, filepath.Dir(path))
			if err != nil {
				return err
			}
			if d.Name() == "terragrunt.stack.hcl" {
				if declared[rel] != "stack" {
					return fmt.Errorf("undeclared nested stack %q", rel)
				}
				name := filepath.Join(rel, d.Name())
				src, err := c.read(name)
				if err != nil {
					return err
				}
				return validateHCL(src, name, declared, nil)
			}
			paths = append(paths, rel)
		}
		return nil
	}
	if err = filepath.WalkDir(root, scan); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	generated = true
	if _, err = c.run(ctx, ".", "stack", "generate"); err != nil {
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
		if _, err := c.read(filepath.Join(path, "terragrunt.stack.hcl")); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// addedUnits compares the selected paths to the Git target. Generated files
// live outside Git, so compare stack declarations by path, not block name.
func (c Config) addedUnits(ctx context.Context, paths []string) (map[string]bool, error) {
	if !c.Bootstrap || c.BaseFile == nil {
		return nil, nil
	}
	dir, err := filepath.Rel(c.RepoDir, c.Dir)
	if err != nil {
		return nil, err
	}
	added := make(map[string]bool)
	if !c.Stack {
		for _, path := range paths {
			name := filepath.ToSlash(filepath.Join(dir, path, "terragrunt.hcl"))
			exists, _, err := c.BaseFile(ctx, name)
			if err != nil {
				return nil, fmt.Errorf("reading base unit %q: %w", name, err)
			}
			added[path] = !exists
		}
		return added, nil
	}
	const file = "terragrunt.stack.hcl"
	exists, src, err := c.BaseFile(ctx, filepath.ToSlash(filepath.Join(dir, file)))
	if err != nil {
		return nil, fmt.Errorf("reading base stack: %w", err)
	}
	declared := map[string]string{}
	if exists {
		if err := validateHCL(src, file, declared, nil); err != nil {
			return nil, fmt.Errorf("reading base stack: %w", err)
		}
	}
	for _, path := range paths {
		// Treat an existing nested stack conservatively. Its generated
		// children cannot be compared directly to tracked files.
		owner, _, _ := strings.Cut(path, string(filepath.Separator)+".terragrunt-stack"+string(filepath.Separator))
		added[path] = declared[owner] == ""
	}
	return added, nil
}

func (c Config) scope(ctx context.Context, action string) ([]unit, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	paths := c.Members
	if c.Stack {
		generated, err := c.generated(ctx)
		if err != nil {
			return nil, err
		}
		if len(paths) == 0 {
			paths = generated
		}
		for _, path := range paths {
			if !slices.Contains(generated, path) {
				return nil, fmt.Errorf("missing selected Terragrunt member %q", path)
			}
		}
	} else if len(paths) == 0 {
		paths = []string{"."}
	}
	inputs := map[string]unit{}
	for _, path := range paths {
		if !validPath(path) {
			return nil, fmt.Errorf("invalid Terragrunt path %q", path)
		}
		if c.ValidateMember != nil {
			rel, err := filepath.Rel(c.RepoDir, filepath.Join(c.Dir, path))
			if err != nil {
				return nil, err
			}
			if err = c.ValidateMember(filepath.ToSlash(rel)); err != nil {
				return nil, err
			}
		}
		name := filepath.Join(path, "terragrunt.hcl")
		src, err := c.read(name)
		if err != nil {
			return nil, err
		}
		u := unit{Path: path}
		if err = validateHCL(src, name, nil, &u); err != nil {
			return nil, err
		}
		digest := sha256.New()
		digest.Write(src)
		if c.Stack {
			for dir := path; dir != "."; dir = filepath.Dir(dir) {
				values := filepath.Join(dir, "terragrunt.values.hcl")
				if _, err := os.Lstat(filepath.Join(c.Dir, values)); errors.Is(err, os.ErrNotExist) {
					continue
				}
				data, err := c.read(values)
				if err != nil {
					return nil, err
				}
				fmt.Fprintf(digest, "%q%x", values, sha256.Sum256(data))
			}
		}
		u.Input = [32]byte(digest.Sum(nil))
		inputs[path] = u
	}
	added, err := c.addedUnits(ctx, paths)
	if err != nil {
		return nil, err
	}
	if !c.Stack && len(c.Members) == 0 {
		u := inputs["."]
		u.Added = added["."]
		return []unit{u}, nil
	}
	units, err := c.queue(ctx, action, paths)
	if err != nil {
		return nil, err
	}
	for i := range units {
		input := inputs[units[i].Path]
		units[i].Input = input.Input
		units[i].Added = added[units[i].Path]
		units[i].MockSources = input.MockSources
	}
	return units, nil
}

// Count expands an authorized stack before Atlantis schedules any plans.
func (c Config) Count(ctx context.Context) (int, error) {
	units, err := c.scope(ctx, "plan")
	return len(units), err
}
