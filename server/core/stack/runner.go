// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package stack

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

// Runner plans and applies one project.
//
// A unit on the target branch gets a saved plan, and apply uses that plan. A new
// unit gets a preview, which may use mocks. Apply plans it again with real
// outputs, after the units it depends on.
type Runner struct {
	Tool      Tool
	Project   string
	Head      string // Commit under review.
	Workspace string
	Selected  []string
	Limit     int
	// PolicyCheck stores plan JSON for previews, because their plans are not kept.
	PolicyCheck bool
	// ExpectedHash is the SHA-256 of the reviewed plan file.
	ExpectedHash string
	Authorize    func(unit string) error
}

type identity struct {
	Format                            int
	Project, Head, Workspace, Version string
}

type review struct {
	Identity identity
	Selected []string `json:",omitempty"`
	Units    []entry
}

type entry struct {
	Unit        Unit
	Outputs     string          `json:",omitempty"` // Digest of the outputs that a saved plan used.
	Plan        []byte          `json:",omitempty"` // Empty for a preview.
	PreviewJSON json.RawMessage `json:",omitempty"`
}

func (r Runner) identity() identity {
	return identity{4, r.Project, r.Head, r.Workspace, r.Tool.Version()}
}

// units checks what the tool returned before anything runs.
func (r Runner) units(ctx context.Context) ([]Unit, error) {
	units, err := r.Tool.Units(ctx, r.Selected)
	if err != nil {
		return nil, err
	}
	if len(units) == 0 {
		return nil, fmt.Errorf("no units in %q", r.Project)
	}
	seen := map[string]bool{}
	all := map[string]bool{}
	for _, u := range units {
		all[u.ID] = true
	}
	for _, u := range units {
		if u.ID == "" || seen[u.ID] || len(r.Selected) > 0 && !slices.Contains(r.Selected, u.ID) {
			return nil, fmt.Errorf("unexpected unit %q in %q", u.ID, r.Project)
		}
		for _, dep := range u.DependsOn {
			if all[dep] && !seen[dep] {
				return nil, fmt.Errorf("unit %q must run after %q", u.ID, dep)
			}
		}
		seen[u.ID] = true
		if r.Authorize != nil {
			if err := r.Authorize(u.ID); err != nil {
				return nil, err
			}
		}
	}
	for _, id := range r.Selected {
		if !seen[id] {
			return nil, fmt.Errorf("missing selected unit %q in %q", id, r.Project)
		}
	}
	return units, nil
}

// outputs reads what other units feed into u. Comparing the digest at apply
// catches a change made after the plan, even by another Atlantis project.
func (r Runner) outputs(ctx context.Context, u Unit) (string, error) {
	h := sha256.New()
	for _, id := range u.Reads {
		out, err := r.Tool.Outputs(ctx, id)
		if err != nil {
			return "", err
		}
		var values map[string]json.RawMessage
		if json.Unmarshal(out, &values) != nil || len(values) == 0 {
			return "", fmt.Errorf("%q needs real outputs from %q, apply that unit first", u.ID, id)
		}
		fmt.Fprintf(h, "%q%x", id, sha256.Sum256(out))
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func (r Runner) checkOutputs(ctx context.Context, e entry) error {
	current, err := r.outputs(ctx, e.Unit)
	if err != nil {
		return err
	}
	if current != e.Outputs {
		return fmt.Errorf("dependency outputs changed for %q, replan required", e.Unit.ID)
	}
	return nil
}

// Plan writes the reviewed project to planPath.
func (r Runner) Plan(ctx context.Context, planPath string) (string, error) {
	if err := os.Remove(planPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	units, err := r.units(ctx)
	if err != nil {
		return "", err
	}
	if r.Limit > 0 && len(units) > r.Limit {
		return "", fmt.Errorf("%d units exceed the automatic limit of %d, request a manual plan", len(units), r.Limit)
	}
	result := review{Identity: r.identity(), Selected: r.Selected}
	previews := map[string]bool{}
	var out strings.Builder
	for _, u := range units {
		var e entry
		var text string
		if u.New {
			previews[u.ID] = true
			fmt.Fprintf(&out, "%s (first creation preview)\nApply plans this unit again with live dependency outputs.\n", u.ID)
			e, text, err = r.preview(ctx, u)
		} else {
			fmt.Fprintf(&out, "%s (saved plan)\n", u.ID)
			if u.Warning != "" {
				fmt.Fprintf(&out, "Warning: %s\n", u.Warning)
			}
			for _, dep := range u.DependsOn {
				if previews[dep] {
					return out.String(), fmt.Errorf("%q needs real outputs from new unit %q before a saved plan can be reviewed", u.ID, dep)
				}
			}
			e, text, err = r.save(ctx, u)
		}
		fmt.Fprintln(&out, text)
		if err != nil {
			return out.String(), err
		}
		result.Units = append(result.Units, e)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return out.String(), write(planPath, result)
}

func (r Runner) save(ctx context.Context, u Unit) (e entry, text string, err error) {
	e.Unit = u
	if e.Outputs, err = r.outputs(ctx, u); err != nil {
		return e, "", err
	}
	err = withFile(nil, func(file string) error {
		if text, err = r.Tool.Plan(ctx, u.ID, file, false); err != nil {
			return err
		}
		if e.Plan, err = os.ReadFile(file); err != nil || len(e.Plan) == 0 {
			return fmt.Errorf("no saved plan for %q", u.ID)
		}
		return nil
	})
	return e, text, err
}

// preview throws the plan away, so a plan made with mocks can never be applied.
func (r Runner) preview(ctx context.Context, u Unit) (e entry, text string, err error) {
	e.Unit = u
	err = withFile(nil, func(file string) error {
		if text, err = r.Tool.Plan(ctx, u.ID, file, true); err != nil || !r.PolicyCheck {
			return err
		}
		e.PreviewJSON, err = r.show(ctx, u.ID, file)
		return err
	})
	return e, text, err
}

func (r Runner) show(ctx context.Context, unit, file string) ([]byte, error) {
	doc, err := r.Tool.Show(ctx, unit, file)
	if err != nil {
		return nil, err
	}
	if !validPlanJSON(doc) {
		return nil, fmt.Errorf("invalid plan JSON for %q", unit)
	}
	return doc, nil
}

func validPlanJSON(data []byte) bool {
	var plan struct {
		Format        string                     `json:"format_version"`
		PlannedValues map[string]json.RawMessage `json:"planned_values"`
	}
	return json.Unmarshal(data, &plan) == nil && plan.Format != "" && plan.PlannedValues != nil
}

// load rejects a plan that no longer matches what was reviewed.
func (r Runner) load(ctx context.Context, path string) (review, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return review{}, err
	}
	if r.ExpectedHash != "" && fmt.Sprintf("%x", sha256.Sum256(data)) != r.ExpectedHash {
		return review{}, errors.New("plan file changed since review, replan required")
	}
	var saved review
	if json.Unmarshal(data, &saved) != nil || saved.Identity != r.identity() {
		return review{}, errors.New("invalid or stale plan, replan required")
	}
	r.Selected = saved.Selected
	units, err := r.units(ctx)
	if err != nil {
		return review{}, err
	}
	if len(units) != len(saved.Units) {
		return review{}, errors.New("units changed since review, replan required")
	}
	for i, u := range units {
		e := saved.Units[i]
		if !reflect.DeepEqual(u, e.Unit) {
			return review{}, fmt.Errorf("unit %q changed since review, replan required", u.ID)
		}
		if u.New != (len(e.Plan) == 0) || u.New && r.PolicyCheck && !validPlanJSON(e.PreviewJSON) {
			return review{}, fmt.Errorf("incomplete plan for %q, replan required", u.ID)
		}
	}
	return saved, nil
}

// Show returns plan JSON for every unit, for policy checks.
func (r Runner) Show(ctx context.Context, planPath string) ([]string, error) {
	saved, err := r.load(ctx, planPath)
	if err != nil {
		return nil, err
	}
	var docs []string
	for _, e := range saved.Units {
		doc := []byte(e.PreviewJSON)
		if !e.Unit.New {
			err = withFile(e.Plan, func(file string) error {
				doc, err = r.show(ctx, e.Unit.ID, file)
				return err
			})
			if err != nil {
				return nil, err
			}
		}
		if !validPlanJSON(doc) {
			return nil, fmt.Errorf("missing plan JSON for %q, replan required", e.Unit.ID)
		}
		docs = append(docs, string(doc))
	}
	return docs, nil
}

// Apply runs the reviewed units in order and stops at the first failure.
func (r Runner) Apply(ctx context.Context, planPath string) (string, error) {
	saved, err := r.load(ctx, planPath)
	if err != nil {
		return "", err
	}
	if len(saved.Selected) > 0 && r.ExpectedHash == "" {
		return "", errors.New("missing hash of the reviewed selection, replan required")
	}
	for _, e := range saved.Units {
		if !e.Unit.New {
			if err := r.checkOutputs(ctx, e); err != nil {
				return "", err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// A crash or a partial apply must never leave a plan that can run again.
	if err := os.Remove(planPath); err != nil {
		return "", err
	}
	var out strings.Builder
	for i, e := range saved.Units {
		mode := "saved plan"
		if e.Unit.New {
			mode = "first creation"
		}
		// An earlier unit may have changed the outputs that this plan used.
		if i > 0 && !e.Unit.New {
			err = r.checkOutputs(ctx, e)
		}
		var text string
		if err == nil {
			text, err = r.apply(ctx, e)
		}
		fmt.Fprintf(&out, "%s (%s)\n%s\n", e.Unit.ID, mode, text)
		if err != nil {
			return out.String(), fmt.Errorf("applying %q, remaining units skipped, check state and replan: %w", e.Unit.ID, err)
		}
	}
	return out.String(), nil
}

func (r Runner) apply(ctx context.Context, e entry) (text string, err error) {
	if e.Unit.New {
		var planned string
		if e, planned, err = r.save(ctx, e.Unit); err != nil {
			return planned, err
		}
		text = planned + "\n"
	}
	err = withFile(e.Plan, func(file string) error {
		applied, err := r.Tool.Apply(ctx, e.Unit.ID, file)
		text += applied
		return err
	})
	return text, err
}

// withFile calls f with a private plan path outside the checkout.
func withFile(content []byte, f func(string) error) error {
	dir, err := os.MkdirTemp("", "atlantis-plan-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "plan")
	if content != nil {
		if err := os.WriteFile(file, content, 0600); err != nil {
			return err
		}
	}
	return f(file)
}

func write(path string, r review) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".atlantis-plan-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(r)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
