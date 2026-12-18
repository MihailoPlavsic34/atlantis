// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

// Package tools selects pinned tools without executing repository code.
package tools

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/go-version"
	"github.com/pelletier/go-toml/v2"
)

const DefaultTerragrunt = "1.2.4"

// Selection holds canonical versions. A missing engine version must be filled
// from that distribution's client before recording the plan.
type Selection struct {
	Terragrunt    string
	Engine        string
	EngineVersion string
}

type pin struct {
	value, source string
}

func (p *pin) merge(value, source string) error {
	if p.value != "" && p.value != value {
		return fmt.Errorf("conflicting selections %q in %s and %q in %s", p.value, p.source, value, source)
	}
	*p = pin{value, source}
	return nil
}

func exact(value string, terragrunt bool) (string, error) {
	v, err := version.NewVersion(value)
	if err != nil || v.String() != strings.TrimPrefix(value, "v") || len(v.Segments()) != 3 || v.Prerelease() != "" || v.Metadata() != "" {
		return "", fmt.Errorf("expected an exact stable version X.Y.Z, got %q", value)
	}
	if terragrunt && v.Segments()[0] != 1 {
		return "", fmt.Errorf("unsupported Terragrunt pin %q, supported range is >= 1.0.0, < 2.0.0", value)
	}
	return v.String(), nil
}

func distribution(name string) (string, error) {
	switch name {
	case "terraform":
		return "terraform", nil
	case "tofu", "opentofu":
		return "opentofu", nil
	}
	return "", fmt.Errorf("unsupported engine %q, expected terraform or opentofu", name)
}

func Resolve(repoDir, dir, defaultTG, defaultEngine, defaultEngineVersion string) (Selection, error) {
	return ResolveWithHints(repoDir, dir, defaultTG, defaultEngine, defaultEngineVersion, "", "")
}

// ResolveWithHints accepts statically resolved HCL values from the catalog.
// The nearest directory specifying each tool wins. Conflicts at the same
// level or with an explicit HCL selection are errors.
func ResolveWithHints(repoDir, dir, defaultTG, defaultEngine, defaultEngineVersion, engineHint, versionHint string) (Selection, error) {
	if !filepath.IsAbs(repoDir) || !filepath.IsLocal(dir) {
		return Selection{}, fmt.Errorf("invalid repository or unit path %q", dir)
	}
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return Selection{}, err
	}
	defer root.Close()

	dir = filepath.Clean(dir)
	var tg, engine, engineVersion pin
	for path := dir; ; path = filepath.Dir(path) {
		pins, err := directoryPins(root, path, tg.value == "", engine.value == "")
		if err != nil {
			return Selection{}, err
		}
		if pins.tg.value != "" {
			tg = pins.tg
		}
		if pins.engine.value != "" {
			engine, engineVersion = pins.engine, pins.version
		}
		if path == "." || (tg.value != "" && engine.value != "") {
			break
		}
	}

	config := unitConfig{engine: engine, version: engineVersion}
	if engineHint != "" {
		name, err := distribution(engineHint)
		if err != nil {
			return Selection{}, err
		}
		if err := config.engine.merge(name, "unit configuration"); err != nil {
			return Selection{}, err
		}
	}
	if versionHint != "" {
		v, err := exact(versionHint, false)
		if err != nil {
			return Selection{}, err
		}
		if err := config.version.merge(v, "atlantis_terraform_version"); err != nil {
			return Selection{}, err
		}
	}
	if err := config.read(root, filepath.Join(dir, "terragrunt.hcl"), make(map[string]bool)); err != nil {
		return Selection{}, err
	}
	selected, err := config.selectTerragrunt(tg, defaultTG)
	if err != nil {
		return Selection{}, err
	}
	if defaultEngine == "" {
		defaultEngine = "terraform"
	}
	defaultEngine, err = distribution(defaultEngine)
	if err != nil {
		return Selection{}, err
	}
	if config.engine.value == "" {
		config.engine.value = defaultEngine
	}
	if config.version.value == "" && config.engine.value == defaultEngine && defaultEngineVersion != "" {
		config.version.value, err = exact(defaultEngineVersion, false)
		if err != nil {
			return Selection{}, err
		}
	}
	return Selection{Terragrunt: selected, Engine: config.engine.value, EngineVersion: config.version.value}, nil
}

type pins struct {
	tg, engine, version pin
}

func directoryPins(root *os.Root, dir string, wantTG, wantEngine bool) (pins, error) {
	var result pins
	add := func(tool, raw, path string) error {
		if tool == "terragrunt" {
			if !wantTG {
				return nil
			}
			v, err := exact(raw, true)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			return result.tg.merge(v, path)
		}
		name, err := distribution(tool)
		if !wantEngine || err != nil {
			return nil
		}
		v, err := exact(raw, false)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err := result.engine.merge(name, path); err != nil {
			return err
		}
		return result.version.merge(v, path)
	}
	for _, name := range []string{".terragrunt-version", ".terraform-version", ".tofu-version", ".opentofu-version", ".tool-versions", "mise.toml", ".mise.toml", ".config/mise/config.toml"} {
		path := filepath.Join(dir, name)
		data, err := readFile(root, path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return pins{}, err
		}
		switch {
		case name == ".tool-versions":
			for line := range strings.SplitSeq(string(data), "\n") {
				line, _, _ = strings.Cut(line, "#")
				fields := strings.Fields(line)
				if len(fields) > 0 {
					if err := add(fields[0], strings.Join(fields[1:], " "), path); err != nil {
						return pins{}, err
					}
				}
			}
		case strings.HasSuffix(name, ".toml"):
			var mise struct{ Tools map[string]any }
			if err := toml.Unmarshal(data, &mise); err != nil {
				return pins{}, fmt.Errorf("parsing %s: %w", path, err)
			}
			for _, tool := range []string{"terragrunt", "terraform", "tofu", "opentofu"} {
				raw, ok := mise.Tools[tool]
				if !ok {
					continue
				}
				if table, ok := raw.(map[string]any); ok {
					raw = table["version"]
				}
				v, _ := raw.(string)
				if err := add(tool, v, path); err != nil {
					return pins{}, err
				}
			}
		default:
			tool := strings.TrimSuffix(strings.TrimPrefix(name, "."), "-version")
			if err := add(tool, strings.TrimSpace(string(data)), path); err != nil {
				return pins{}, err
			}
		}
	}
	return result, nil
}

func readFile(root *os.Root, path string) ([]byte, error) {
	const limit = 2 << 20
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("expected regular file %q under %d bytes", path, limit)
	}
	file, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if len(data) > limit {
		return nil, fmt.Errorf("%q exceeds %d bytes", path, limit)
	}
	return data, err
}
