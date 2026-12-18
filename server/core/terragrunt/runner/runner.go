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
	"reflect"
	"slices"
	"strings"
)

type identity struct {
	Format                                                   int
	Project, Head, Workspace, Version, Engine, EngineVersion string
	Stack                                                    bool
}

type review struct {
	Identity identity
	Selected []string `json:",omitempty"`
	Units    []entry
}

type entry struct {
	LiveInputs  [32]byte
	Unit        unit
	Mode        string
	Binary      []byte
	PreviewJSON json.RawMessage `json:",omitempty"`
	Outputs     [32]byte
}

const (
	saved   = "saved plan"
	preview = "first creation"
)

func (c Config) identity() identity {
	rel, _ := filepath.Rel(c.RepoDir, c.Dir)
	return identity{2, rel, c.Head, c.Workspace, c.Version, c.Engine, c.EngineVersion, c.Stack}
}

// Only saved plans with another saved consumer need output freshness checks.
func (c Config) outputHash(ctx context.Context, path string) ([32]byte, error) {
	raw, err := c.run(ctx, path, "run", "--", "output", "-json")
	if err != nil {
		return [32]byte{}, err
	}
	if !json.Valid([]byte(raw)) {
		return [32]byte{}, fmt.Errorf("cannot verify outputs in %q", path)
	}
	return sha256.Sum256([]byte(raw)), nil
}

func (c Config) validatePlanPath(path string) error {
	if err := c.check(); err != nil {
		return err
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Ext(path) != ".tfplan" {
		return errors.New("invalid Terragrunt plan path")
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return errors.New("invalid Terragrunt plan file")
	}
	return nil
}

func (c Config) Plan(ctx context.Context, planPath string) (string, error) {
	if err := c.validatePlanPath(planPath); err != nil {
		return "", err
	}
	if err := os.Remove(planPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	units, err := c.scope(ctx, "plan")
	if err != nil {
		return "", err
	}
	if c.Limit > 0 && len(units) > c.Limit {
		return "", fmt.Errorf("%d Terragrunt units exceed automatic limit %d, request a manual plan", len(units), c.Limit)
	}
	plan := review{Identity: c.identity()}
	if c.Stack {
		plan.Selected = c.Members
	}
	var fresh []string
	var out strings.Builder
	for i, u := range units {
		e := entry{Unit: u, Mode: saved}
		if u.Added {
			e.Mode = preview
		}
		fmt.Fprintf(&out, "%s (%s)\n", u.Path, e.Mode)
		if e.Mode == preview {
			fresh = append(fresh, u.Path)
		} else {
			for _, dep := range u.Dependencies {
				if slices.Contains(fresh, dep) {
					return out.String(), fmt.Errorf("%q needs real outputs from %q before a saved plan can be reviewed", u.Path, dep)
				}
			}
			for _, consumer := range units[i+1:] {
				if !consumer.Added && slices.Contains(consumer.Dependencies, u.Path) {
					e.Outputs, err = c.outputHash(ctx, u.Path)
					if err != nil {
						return out.String(), err
					}
					break
				}
			}
			e.LiveInputs, err = c.liveInputs(ctx, u)
			if err != nil {
				return out.String(), err
			}
			text, binary, err := c.save(ctx, u.Path)
			if err != nil {
				return out.String(), err
			}
			e.Binary = binary
			fmt.Fprintln(&out, text)
		}
		plan.Units = append(plan.Units, e)
	}
	if len(fresh) > 0 {
		fmt.Fprintf(&out, "First creation preview for %s. Apply will use live dependency outputs.\n", strings.Join(fresh, ", "))
		text, err := c.preview(ctx, fresh, plan.Units)
		if err != nil {
			return out.String(), err
		}
		fmt.Fprintln(&out, text)
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(planPath), ".atlantis-plan-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(plan)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	return out.String(), os.Rename(f.Name(), planPath)
}

func (c Config) liveInputs(ctx context.Context, u unit) ([32]byte, error) {
	h := sha256.New()
	for _, source := range u.MockSources {
		rel, err := filepath.Rel(c.RepoDir, filepath.Join(c.Dir, source))
		if source == "" || err != nil || !validPath(rel) {
			return [32]byte{}, fmt.Errorf("cannot verify live dependency for %q, no binary plan saved", u.Path)
		}
		repo := c
		repo.Dir = c.RepoDir
		if _, err := repo.read(filepath.Join(rel, "terragrunt.hcl")); err != nil {
			return [32]byte{}, err
		}
		if c.ValidateMember != nil {
			if err = c.ValidateMember(filepath.ToSlash(rel)); err != nil {
				return [32]byte{}, err
			}
		}
		out, err := c.run(ctx, source, "run", "--", "output", "-json")
		if err != nil {
			return [32]byte{}, err
		}
		var values map[string]json.RawMessage
		if json.Unmarshal([]byte(out), &values) != nil || len(values) == 0 {
			return [32]byte{}, fmt.Errorf("cannot save a plan for %q until %q has real outputs", u.Path, source)
		}
		fmt.Fprintf(h, "%q%x", source, sha256.Sum256([]byte(out)))
	}
	return [32]byte(h.Sum(nil)), nil
}

func (c Config) save(ctx context.Context, path string) (string, []byte, error) {
	dir, err := os.MkdirTemp("", "atlantis-plan-*")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(dir)
	name := filepath.Join(dir, "binary")
	text, err := c.run(ctx, path, "run", "--", "plan", "-input=false", "-no-color", "-out="+name)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", nil, fmt.Errorf("no saved plan for %q", path)
	}
	data, err := os.ReadFile(name)
	return text, data, err
}

// An implicit stack keeps each Atlantis lock and plan separate. Use one
// literal filter per project so a sibling can never enter the same apply.
func (c Config) batchScope(paths []string) (Config, []string, error) {
	if c.Stack || len(c.Members) > 0 {
		return c, paths, nil
	}
	member := filepath.Base(c.Dir)
	if !validPath(member) || c.Dir == c.RepoDir || !slices.Equal(paths, []string{"."}) {
		return c, nil, errors.New("cannot isolate new Terragrunt unit")
	}
	c.Dir = filepath.Dir(c.Dir)
	return c, []string{member}, nil
}

func (c Config) preview(ctx context.Context, fresh []string, entries []entry) (string, error) {
	if !c.PolicyCheck {
		return c.batch(ctx, "plan", fresh)
	}
	_, paths, err := c.batchScope(fresh)
	if err != nil {
		return "", err
	}
	// Keep Terragrunt's preview binaries out of the checkout and never replay them.
	dir, err := os.MkdirTemp("", "atlantis-preview-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	out, err := c.batch(ctx, "plan", fresh, "--out-dir", filepath.Join(dir, "binary"), "--json-out-dir", filepath.Join(dir, "json"))
	if err != nil {
		return "", err
	}
	reader := Config{Dir: dir}
	n := 0
	for i := range entries {
		if entries[i].Mode != preview {
			continue
		}
		doc, err := reader.read(filepath.Join("json", paths[n], "tfplan.json"))
		if err != nil {
			return "", fmt.Errorf("reading policy input for %q: %w", fresh[n], err)
		}
		if !validPlanJSON(doc) {
			return "", fmt.Errorf("invalid preview policy JSON for %q", fresh[n])
		}
		entries[i].PreviewJSON = doc
		n++
	}
	return out, nil
}

func (c Config) batch(ctx context.Context, action string, paths []string, options ...string) (string, error) {
	c, paths, err := c.batchScope(paths)
	if err != nil {
		return "", err
	}
	if _, err := c.queue(ctx, action, paths); err != nil {
		return "", err
	}
	args := append([]string{"run", "--all"}, filters(paths)...)
	args = append(args, options...)
	args = append(args, "--", action, "-input=false", "-no-color")
	return c.run(ctx, ".", args...)
}

func (c Config) load(ctx context.Context, path string) (review, error) {
	if err := c.validatePlanPath(path); err != nil {
		return review{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return review{}, err
	}
	var r review
	if c.ExpectedHash != "" && fmt.Sprintf("%x", sha256.Sum256(data)) != c.ExpectedHash {
		return review{}, errors.New("saved Terragrunt plan changed since review, replan required")
	}
	if json.Unmarshal(data, &r) != nil || r.Identity != c.identity() || len(r.Units) == 0 {
		return review{}, errors.New("invalid or stale Terragrunt plan, replan required")
	}
	for _, e := range r.Units {
		if c.PolicyCheck && e.Mode == preview && !validPlanJSON(e.PreviewJSON) {
			return review{}, fmt.Errorf("missing valid preview policy input for %q, replan required", e.Unit.Path)
		}
		hasPlan := e.Mode == saved && len(e.Binary) > 0
		hasPreview := e.Mode == preview && len(e.Binary) == 0 && c.Bootstrap
		if !hasPlan && !hasPreview {
			return review{}, errors.New("invalid plan or disabled first creation, replan required")
		}
	}
	if len(c.Members) > 0 && c.Stack && !slices.Equal(c.Members, r.Selected) || len(r.Selected) > 0 && !c.Stack {
		return review{}, errors.New("reviewed Terragrunt selection changed, replan required")
	}
	if c.Stack {
		c.Members = r.Selected
	}
	units, err := c.scope(ctx, "apply")
	if err != nil {
		return review{}, err
	}
	if len(units) != len(r.Units) {
		return review{}, errors.New("reviewed Terragrunt membership changed, replan required")
	}
	for i, u := range units {
		if !reflect.DeepEqual(u, r.Units[i].Unit) || u.Added != (r.Units[i].Mode == preview) {
			return review{}, fmt.Errorf("reviewed Terragrunt inputs changed at %q, replan required", u.Path)
		}
	}
	return r, nil
}

func (c Config) restored(ctx context.Context, e entry, action string) (string, error) {
	dir, err := os.MkdirTemp("", "atlantis-reviewed-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "binary")
	if err = os.WriteFile(file, e.Binary, 0600); err != nil {
		return "", err
	}
	args := []string{"run", "--", action}
	if action == "show" {
		args = append(args, "-json")
	} else {
		args = append(args, "-input=false", "-no-color")
	}
	return c.run(ctx, e.Unit.Path, append(args, file)...)
}

func validPlanJSON(data []byte) bool {
	var plan struct {
		Format        string                     `json:"format_version"`
		PlannedValues map[string]json.RawMessage `json:"planned_values"`
	}
	return json.Unmarshal(data, &plan) == nil && plan.Format != "" && plan.PlannedValues != nil
}

func (c Config) Show(ctx context.Context, planPath string) ([]string, error) {
	r, err := c.load(ctx, planPath)
	if err != nil {
		return nil, err
	}
	inputs := make([]string, len(r.Units))
	for i, e := range r.Units {
		doc := string(e.PreviewJSON)
		if e.Mode == saved {
			doc, err = c.restored(ctx, e, "show")
			if err != nil {
				return nil, err
			}
		}
		if !validPlanJSON([]byte(doc)) {
			return nil, fmt.Errorf("invalid plan policy JSON for %q", e.Unit.Path)
		}
		inputs[i] = doc
	}
	return inputs, nil
}

func (c Config) Apply(ctx context.Context, planPath string) (string, error) {
	r, err := c.load(ctx, planPath)
	if err != nil {
		return "", err
	}
	if len(r.Selected) > 0 && c.ExpectedHash == "" {
		return "", errors.New("missing Terragrunt selection hash, replan required")
	}
	var fresh []string
	for _, e := range r.Units {
		if e.Mode == preview {
			fresh = append(fresh, e.Unit.Path)
		} else {
			currentInputs, err := c.liveInputs(ctx, e.Unit)
			if err != nil {
				return "", err
			}
			if currentInputs != e.LiveInputs {
				return "", fmt.Errorf("dependency outputs changed for %q, replan required", e.Unit.Path)
			}
		}
	}
	if len(fresh) > 0 {
		batch, paths, err := c.batchScope(fresh)
		if err != nil {
			return "", err
		}
		if _, err = batch.queue(ctx, "apply", paths); err != nil {
			return "", err
		}
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	// A lost process or partially applied stack must never leave a retryable plan.
	if err = os.Remove(planPath); err != nil {
		return "", err
	}
	var out strings.Builder
	for i, e := range r.Units {
		if e.Mode != saved {
			continue
		}
		text, err := c.restored(ctx, e, "apply")
		if err != nil {
			return out.String(), fmt.Errorf("applying %q, remaining units skipped, reconcile state and replan: %w", e.Unit.Path, err)
		}
		fmt.Fprintf(&out, "%s (saved plan)\n%s\n", e.Unit.Path, text)
		for _, consumer := range r.Units[i+1:] {
			if consumer.Mode == saved && slices.Contains(consumer.Unit.Dependencies, e.Unit.Path) {
				current, err := c.outputHash(ctx, e.Unit.Path)
				if err != nil || current != e.Outputs {
					return out.String(), fmt.Errorf("outputs of %q changed or cannot be verified, replan before applying %q", e.Unit.Path, consumer.Unit.Path)
				}
				break
			}
		}
	}
	if len(fresh) > 0 {
		text, err := c.batch(ctx, "apply", fresh)
		if err != nil {
			return out.String(), fmt.Errorf("first creation interrupted, reconcile state and replan: %w", err)
		}
		fmt.Fprintf(&out, "%s (first creation)\n%s\n", strings.Join(fresh, ", "), text)
	}
	return out.String(), nil
}
