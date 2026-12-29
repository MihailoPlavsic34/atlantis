// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

type unitConfig struct {
	engine, version pin
}

// Only inspect literal selections. Terragrunt checks version constraints when
// the authorized command runs. Catalog hints handle shared locals.
func (c *unitConfig) read(root *os.Root, path string, seen map[string]bool) error {
	if seen[path] {
		return nil
	}
	if len(seen) >= 64 {
		return fmt.Errorf("too many Terragrunt includes at %q", path)
	}
	seen[path] = true
	data, err := readFile(root, path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	file, diags := hclsyntax.ParseConfig(data, path, hcl.InitialPos)
	if diags.HasErrors() {
		return fmt.Errorf("parsing %s: %s", path, diags.Error())
	}
	body := file.Body.(*hclsyntax.Body)
	if name, ok := literal(body.Attributes["terraform_binary"]); ok {
		engine, err := distribution(name)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err := c.engine.merge(engine, path); err != nil {
			return err
		}
	}
	for _, block := range body.Blocks {
		switch block.Type {
		case "locals":
			if raw, ok := literal(block.Body.Attributes["atlantis_terraform_version"]); ok {
				v, err := exact(raw)
				if err != nil {
					return fmt.Errorf("%s: %w", path, err)
				}
				if err := c.version.merge(v, path); err != nil {
					return err
				}
			}
		case "include":
			included, err := includePath(root, filepath.Dir(path), block.Body.Attributes["path"])
			if err != nil {
				return err
			}
			if included != "" {
				if err := c.read(root, included, seen); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func literal(attr *hclsyntax.Attribute) (string, bool) {
	if attr == nil {
		return "", false
	}
	expr, ok := attr.Expr.(*hclsyntax.TemplateExpr)
	if !ok || !expr.IsStringLiteral() {
		return "", false
	}
	value, diags := expr.Value(nil)
	if diags.HasErrors() || value.Type() != cty.String {
		return "", false
	}
	return value.AsString(), true
}

func includePath(root *os.Root, dir string, attr *hclsyntax.Attribute) (string, error) {
	if attr == nil {
		return "", nil
	}
	if path, ok := literal(attr); ok {
		if filepath.IsAbs(path) {
			return "", fmt.Errorf("absolute Terragrunt include path %q", path)
		}
		return filepath.Join(dir, path), nil
	}
	call, ok := attr.Expr.(*hclsyntax.FunctionCallExpr)
	if !ok || call.Name != "find_in_parent_folders" || len(call.Args) > 1 {
		return "", nil
	}
	name := "terragrunt.hcl"
	if len(call.Args) == 1 {
		name, ok = literal(&hclsyntax.Attribute{Expr: call.Args[0]})
		if !ok || !filepath.IsLocal(name) {
			return "", nil
		}
	}
	for dir != "." {
		dir = filepath.Dir(dir)
		path := filepath.Join(dir, name)
		_, err := root.Lstat(path)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	return "", nil
}
