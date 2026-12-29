// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package terragrunt

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"slices"

	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// Dependency is one dependency block that applies to a unit.
type Dependency struct {
	// File declares the block. It can be a file the unit includes or reads.
	File string
	// Dir is the producer relative to the repository. It is empty when the
	// path can only be computed by Terragrunt.
	Dir         string
	Mocks       bool
	SkipOutputs bool
}

// UnitDependencies reads the checkout, including generated stack units. It
// follows includes and read_terragrunt_config, because Terragrunt honors
// dependency blocks from both. It rejects mock outputs that an apply could use.
func UnitDependencies(repoDir, dir string) ([]Dependency, error) {
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	s := &snapshot{root: root, parsed: map[string]*facts{}}
	var found []Dependency
	seen := map[string]bool{}
	var visit func(file, evalDir string) error
	visit = func(file, evalDir string) error {
		if seen[file] {
			return nil
		}
		seen[file] = true
		if path.Ext(file) == ".json" {
			return checkJSON(root, file)
		}
		f := s.facts(file)
		if f == nil {
			return fmt.Errorf("missing or unsafe Terragrunt configuration %q", file)
		}
		if f.malformed {
			return fmt.Errorf("invalid Terragrunt configuration in %q", file)
		}
		for _, block := range f.dependencies {
			if err := checkMocks(block.attributes, file); err != nil {
				return err
			}
			producer := relative(evalDir, s.resolve(file, evalDir, block.path, 0))
			if path.Base(producer) == unitFile {
				producer = path.Dir(producer)
			}
			found = append(found, Dependency{
				File: file, Dir: producer,
				Mocks:       block.attributes["mock_outputs"] != nil,
				SkipOutputs: isTrue(block.attributes["skip_outputs"]),
			})
		}
		for _, ref := range f.refs {
			if ref.kind != "include" && ref.kind != "read" {
				continue
			}
			target := relative(path.Dir(file), s.resolve(file, evalDir, ref.value, 0))
			if ref.kind == "include" {
				if target == "" {
					return fmt.Errorf("cannot check mock_outputs for %q because an include path in %q is computed", dir, file)
				}
				if err := visit(target, evalDir); err != nil {
					return err
				}
			} else if target != "" && s.exists(target) {
				if err := visit(target, path.Dir(target)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	err = visit(path.Join(dir, unitFile), dir)
	return found, err
}

// isTrue is false for a computed value, so the outputs are checked.
func isTrue(attr *hclsyntax.Attribute) bool {
	if attr == nil {
		return false
	}
	v, diags := attr.Expr.Value(nil)
	return !diags.HasErrors() && v.IsKnown() && !v.IsNull() && v.Type() == cty.Bool && v.True()
}

// checkJSON accepts JSON configuration that only carries values. Atlantis does
// not evaluate dependency blocks in JSON.
func checkJSON(root *os.Root, file string) error {
	data, err := root.ReadFile(file)
	if err != nil {
		return err
	}
	var blocks map[string]json.RawMessage
	if err := json.Unmarshal(data, &blocks); err != nil {
		return fmt.Errorf("invalid Terragrunt configuration in %q: %w", file, err)
	}
	if blocks["dependency"] != nil {
		return fmt.Errorf("cannot check mock_outputs in %q, declare dependencies in HCL syntax", file)
	}
	return nil
}

// checkMocks requires a literal plan-only restriction. Without one, Terragrunt
// can substitute mock values during an apply.
func checkMocks(attrs hclsyntax.Attributes, file string) error {
	if attrs["mock_outputs"] == nil {
		return nil
	}
	allowed := attrs["mock_outputs_allowed_terraform_commands"]
	if allowed == nil || attrs["skip_outputs"] != nil || attrs["mock_outputs_merge_strategy_with_state"] != nil || attrs["mock_outputs_merge_with_state"] != nil {
		return fmt.Errorf("restrict mock_outputs in %q to plan and enable real output reads", file)
	}
	commands, diags := allowed.Expr.Value(nil)
	if diags.HasErrors() || commands.IsNull() || !commands.Type().IsTupleType() || commands.LengthInt() == 0 {
		return fmt.Errorf("cannot verify mock_outputs restrictions in %q", file)
	}
	for _, command := range commands.AsValueSlice() {
		if command.IsNull() || command.Type() != cty.String || !slices.Contains([]string{"plan", "validate"}, command.AsString()) {
			return fmt.Errorf("unsafe mock_outputs command in %q", file)
		}
	}
	return nil
}
