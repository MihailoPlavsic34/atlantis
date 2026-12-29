// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package stack_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/runatlantis/atlantis/server/core/stack"
	. "github.com/runatlantis/atlantis/testing"
)

// fakeTool keeps units in memory. A plan file holds the unit's name and whether
// the plan used mocks, so tests can see exactly which plan was applied.
type fakeTool struct {
	t        *testing.T
	version  string
	units    []stack.Unit
	outputs  map[string]string
	planJSON map[string]string
	planErr  error
	applyErr error
	onApply  func(unit string)

	calls   []string
	applied []string
}

func (f *fakeTool) Version() string { return f.version }

func (f *fakeTool) Units(_ context.Context, selected []string) ([]stack.Unit, error) {
	var units []stack.Unit
	for _, u := range f.units {
		if len(selected) == 0 || slices.Contains(selected, u.ID) {
			units = append(units, u)
		}
	}
	return units, nil
}

func (f *fakeTool) Plan(_ context.Context, unit, file string, mocks bool) (string, error) {
	f.calls = append(f.calls, "plan "+unit)
	if f.planErr != nil {
		return "", f.planErr
	}
	Ok(f.t, os.WriteFile(file, fmt.Appendf(nil, "%s mocks=%t", unit, mocks), 0o600))
	return "planned " + unit, nil
}

func (f *fakeTool) Show(_ context.Context, unit, file string) ([]byte, error) {
	if doc, ok := f.planJSON[unit]; ok {
		return []byte(doc), nil
	}
	data, err := os.ReadFile(file)
	Ok(f.t, err)
	return fmt.Appendf(nil, `{"format_version":"1.0","planned_values":{},"plan":%q}`, data), nil
}

func (f *fakeTool) Apply(_ context.Context, unit, file string) (string, error) {
	data, err := os.ReadFile(file)
	Ok(f.t, err)
	Equals(f.t, unit+" mocks=false", string(data))
	f.calls = append(f.calls, "apply "+unit)
	f.applied = append(f.applied, unit)
	if f.onApply != nil {
		f.onApply(unit)
	}
	return "partial output", f.applyErr
}

func (f *fakeTool) Outputs(_ context.Context, unit string) ([]byte, error) {
	return []byte(f.outputs[unit]), nil
}

type review struct {
	stack.Runner
	t    *testing.T
	tool *fakeTool
	file string
}

// newReview has a network and an app that reads its outputs.
func newReview(t *testing.T) *review {
	tool := &fakeTool{
		t: t, version: "tool 1",
		units: []stack.Unit{
			{ID: "network", Inputs: "a"},
			{ID: "app", Inputs: "b", DependsOn: []string{"network"}, Reads: []string{"network"}},
		},
		outputs: map[string]string{"network": `{"id":1}`}, planJSON: map[string]string{},
	}
	r := &review{t: t, tool: tool, file: filepath.Join(t.TempDir(), "plan")}
	r.Runner = stack.Runner{Tool: tool, Project: "live", Head: "abc", Workspace: "default"}
	return r
}

func (r *review) plan() string {
	r.t.Helper()
	out, err := r.Plan(r.t.Context(), r.file)
	Ok(r.t, err)
	return out
}

func (r *review) planFails(want string) {
	r.t.Helper()
	_, err := r.Plan(r.t.Context(), r.file)
	ErrContains(r.t, want, err)
	_, err = os.Stat(r.file)
	Assert(r.t, os.IsNotExist(err), "a failed plan must not leave a plan file")
}

func (r *review) apply() {
	r.t.Helper()
	_, err := r.Apply(r.t.Context(), r.file)
	Ok(r.t, err)
}

func (r *review) applyFails(want string, applied ...string) string {
	r.t.Helper()
	out, err := r.Apply(r.t.Context(), r.file)
	ErrContains(r.t, want, err)
	Equals(r.t, applied, r.tool.applied)
	return out
}

func TestApplyUsesTheSavedPlanOnce(t *testing.T) {
	r := newReview(t)
	r.plan()
	r.tool.calls = nil
	r.apply()
	Equals(t, []string{"apply network", "apply app"}, r.tool.calls)
	r.applyFails("no such file", "network", "app")
}

func TestNewUnitIsPlannedAgainAfterItsDependency(t *testing.T) {
	r := newReview(t)
	r.tool.units[0].New, r.tool.units[1].New = true, true
	r.tool.outputs["network"] = "{}"
	out := r.plan()
	Assert(t, strings.Contains(out, "app (first creation preview)"), "got %q", out)

	r.tool.calls = nil
	r.tool.onApply = func(string) { r.tool.outputs["network"] = `{"id":1}` }
	r.apply()
	Equals(t, []string{"plan network", "apply network", "plan app", "apply app"}, r.tool.calls)
}

func TestNewUnitNeedsRealOutputsAtApply(t *testing.T) {
	r := newReview(t)
	r.tool.units[0].New, r.tool.units[1].New = true, true
	r.tool.outputs["network"] = "{}"
	r.plan()
	r.applyFails("needs real outputs", "network")
}

func TestSavedPlanNeedsRealOutputs(t *testing.T) {
	r := newReview(t)
	r.tool.outputs["network"] = "{}"
	r.planFails("needs real outputs")

	r = newReview(t)
	r.tool.units[0].New = true
	r.planFails("needs real outputs from new unit")
}

func TestApplyRequiresWhatWasReviewed(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*review)
		want   string
	}{
		"commit":       {func(r *review) { r.Head = "def" }, "replan required"},
		"workspace":    {func(r *review) { r.Workspace = "other" }, "replan required"},
		"tool version": {func(r *review) { r.tool.version = "tool 2" }, "replan required"},
		"inputs":       {func(r *review) { r.tool.units[0].Inputs = "changed" }, "replan required"},
		"new unit":     {func(r *review) { r.tool.units[0].New = true }, "replan required"},
		"extra unit":   {func(r *review) { r.tool.units = append(r.tool.units, stack.Unit{ID: "extra"}) }, "replan required"},
		"outputs":      {func(r *review) { r.tool.outputs["network"] = `{"id":2}` }, "outputs changed"},
		"corrupt plan": {func(r *review) { Ok(r.t, os.WriteFile(r.file, []byte("{}"), 0o600)) }, "replan required"},
		"plan hash":    {func(r *review) { r.ExpectedHash = "other" }, "changed since review"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReview(t)
			r.plan()
			tc.change(r)
			r.applyFails(tc.want)
		})
	}
}

func TestApplyStopsWhenAnEarlierUnitChangesOutputs(t *testing.T) {
	r := newReview(t)
	r.plan()
	r.tool.onApply = func(string) { r.tool.outputs["network"] = `{"id":2}` }
	r.applyFails("outputs changed", "network")
}

func TestFailedApplyStopsAndCannotBeRetried(t *testing.T) {
	r := newReview(t)
	r.plan()
	r.tool.applyErr = errors.New("lost contact")
	out := r.applyFails("lost contact", "network")
	Assert(t, strings.Contains(out, "partial output"), "a partial apply must stay visible, got %q", out)
	r.tool.applyErr = nil
	r.applyFails("no such file", "network")
}

func TestFailedPlanDiscardsTheOldPlan(t *testing.T) {
	r := newReview(t)
	r.plan()
	r.tool.planErr = errors.New("broken")
	r.planFails("broken")
}

func TestCanceledApplyStartsNothing(t *testing.T) {
	r := newReview(t)
	r.plan()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := r.Apply(ctx, r.file)
	Assert(t, errors.Is(err, context.Canceled), "got %v", err)
	Equals(t, 0, len(r.tool.applied))
}

func TestPartialSelectionIsBoundToTheReview(t *testing.T) {
	r := newReview(t)
	r.Selected = []string{"network"}
	r.plan()
	r.Selected = nil // An apply does not repeat the selection.
	r.applyFails("missing hash")

	plan, err := os.ReadFile(r.file)
	Ok(t, err)
	r.ExpectedHash = fmt.Sprintf("%x", sha256.Sum256(plan))
	r.apply()
	Equals(t, []string{"network"}, r.tool.applied)
}

func TestRunnerRejectsUnitsItCannotTrust(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*review)
		want   string
	}{
		"none":             {func(r *review) { r.tool.units = nil }, "no units"},
		"duplicate":        {func(r *review) { r.tool.units[1].ID = "network" }, "unexpected unit"},
		"wrong order":      {func(r *review) { slices.Reverse(r.tool.units) }, "must run after"},
		"missing selected": {func(r *review) { r.Selected = []string{"network", "gone"} }, "missing selected unit"},
		"over the limit":   {func(r *review) { r.Limit = 1 }, "exceed the automatic limit of 1"},
		"not authorized":   {func(r *review) { r.Authorize = func(string) error { return errors.New("denied") } }, "denied"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReview(t)
			tc.change(r)
			r.planFails(tc.want)
			Equals(t, 0, len(r.tool.calls))
		})
	}
}

func TestPolicyInputsCoverEveryUnit(t *testing.T) {
	r := newReview(t)
	r.PolicyCheck = true
	r.tool.units[1].New = true
	r.plan()
	docs, err := r.Show(t.Context(), r.file)
	Ok(t, err)
	Equals(t, []string{
		`{"format_version":"1.0","planned_values":{},"plan":"network mocks=false"}`,
		`{"format_version":"1.0","planned_values":{},"plan":"app mocks=true"}`,
	}, docs)

	r.tool.planJSON["app"] = `{"format_version":"1.0","values":{}}`
	r.planFails(`invalid plan JSON for "app"`)
}

func TestWarningIsShown(t *testing.T) {
	r := newReview(t)
	r.tool.units[0].Warning = "check this"
	out := r.plan()
	Assert(t, strings.Contains(out, "Warning: check this"), "got %q", out)
}
