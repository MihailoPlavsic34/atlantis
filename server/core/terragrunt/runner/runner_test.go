// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package runner_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/runatlantis/atlantis/server/core/terragrunt/runner"
	"github.com/runatlantis/atlantis/server/core/terragrunt/terragrunttest"
	. "github.com/runatlantis/atlantis/testing"
)

const readsNetwork = `dependency "network" {
  config_path = "../network"
}`

const mocksNetwork = `dependency "network" {
  config_path = "../network"
  mock_outputs = { id = "fake" }
  mock_outputs_allowed_terraform_commands = ["plan"]
}`

// project is one Atlantis project in a temporary repository. Units are new in
// the pull request unless existing() marks them as present on the base branch.
type project struct {
	runner.Config
	t        *testing.T
	cli      *terragrunttest.CLI
	planFile string
	base     map[string]string
	baseErr  error
}

func newProject(t *testing.T, files map[string]string) *project {
	root := t.TempDir()
	terragrunttest.Write(t, root, files)
	p := &project{t: t, cli: terragrunttest.New(t, root), planFile: filepath.Join(t.TempDir(), "default.tfplan"), base: map[string]string{}}
	p.Config = runner.Config{
		RepoDir: root, Dir: root, Workspace: "default", Head: "abc", Bootstrap: true,
		Binary: "/test/terragrunt", Version: "1.2.0",
		EnginePath: "/test/terraform", Engine: "terraform", EngineVersion: "1.11.0",
		Exec: p.cli.Exec,
		BaseFile: func(_ context.Context, path string) (bool, []byte, error) {
			data, found := p.base[path]
			return found, []byte(data), p.baseErr
		},
	}
	return p
}

// existingUnit is a single unit at the repository root that is already on the
// base branch, so it always gets a saved plan.
func existingUnit(t *testing.T) *project {
	return newProject(t, map[string]string{"terragrunt.hcl": ""}).existing(".")
}

// networkAndApp has two units in one project. The app depends on the network.
func networkAndApp(t *testing.T, app string) *project {
	p := newProject(t, map[string]string{"network/terragrunt.hcl": "", "app/terragrunt.hcl": app})
	p.Members = []string{"network", "app"}
	p.cli.Dependencies["app"] = []string{"network"}
	return p
}

func (p *project) existing(units ...string) *project {
	for _, unit := range units {
		p.base[filepath.Join(unit, "terragrunt.hcl")] = ""
	}
	return p
}

func (p *project) plan() (string, error)  { return p.Plan(p.t.Context(), p.planFile) }
func (p *project) apply() (string, error) { return p.Apply(p.t.Context(), p.planFile) }

func (p *project) mustPlan() string {
	p.t.Helper()
	out, err := p.plan()
	Ok(p.t, err)
	return out
}

func (p *project) mustApply() {
	p.t.Helper()
	_, err := p.apply()
	Ok(p.t, err)
}

func (p *project) applyFails(want string) {
	p.t.Helper()
	_, err := p.apply()
	ErrContains(p.t, want, err)
}

func (p *project) planFails(want string) {
	p.t.Helper()
	_, err := p.plan()
	ErrContains(p.t, want, err)
	_, err = os.Stat(p.planFile)
	Assert(p.t, os.IsNotExist(err), "a failed plan must not leave a plan file")
}

// The fake binary answers like a version manager, which reads a pin from the
// directory it runs in.
func TestVersionComesFromTheUnitDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	binary := filepath.Join(t.TempDir(), "terragrunt")
	Ok(t, os.WriteFile(binary, []byte("#!/bin/sh\necho \"terragrunt version $(cat pin)\"\n"), 0o700)) // #nosec G306 -- must be executable.
	for pin, want := range map[string]string{"1.2.4": "1.2.4", "v1.1.6": "1.1.6", "0.99.0": "", "1.3.0-rc1": "", "latest": ""} {
		dir := t.TempDir()
		Ok(t, os.WriteFile(filepath.Join(dir, "pin"), []byte(pin), 0o600))
		got, err := runner.Version(t.Context(), binary, dir)
		Equals(t, want, got)
		Equals(t, want == "", err != nil)
	}
}

func TestExistingUnitAppliesItsSavedPlanOnce(t *testing.T) {
	p := existingUnit(t)
	p.mustPlan()
	p.mustApply()
	Equals(t, []string{"saved ."}, p.cli.Applied)

	p.applyFails("no such file")
	Equals(t, []string{"saved ."}, p.cli.Applied)
}

func TestNewUnitsApplyTogetherAfterSavedPlans(t *testing.T) {
	p := newProject(t, map[string]string{"old/terragrunt.hcl": "", "db/terragrunt.hcl": "", "web/terragrunt.hcl": ""}).existing("old")
	p.Members = []string{"old", "db", "web"}
	out := p.mustPlan()
	Assert(t, strings.Contains(out, "db (first creation)\nweb (first creation)\nFirst creation preview."), "got %q", out)
	p.mustApply()
	Equals(t, []string{"saved old", "fresh db", "fresh web"}, p.cli.Applied)
}

func TestBootstrapDisabledSavesNewUnits(t *testing.T) {
	p := newProject(t, map[string]string{"terragrunt.hcl": ""})
	p.Bootstrap = false
	p.mustPlan()
	p.mustApply()
	Equals(t, []string{"saved ."}, p.cli.Applied)
}

func TestSavedPlanCannotDependOnNewUnit(t *testing.T) {
	networkAndApp(t, readsNetwork).existing("app").planFails("needs real outputs")
}

func TestPolicyInputsCoverEveryMember(t *testing.T) {
	p := newProject(t, map[string]string{"old/terragrunt.hcl": "", "new/terragrunt.hcl": ""}).existing("old")
	p.Members, p.PolicyCheck = []string{"old", "new"}, true
	p.mustPlan()
	inputs, err := p.Show(t.Context(), p.planFile)
	Ok(t, err)
	Equals(t, []string{
		`{"format_version":"1.0","planned_values":{},"label":"saved old"}`,
		`{"format_version":"1.0","planned_values":{},"label":"preview new"}`,
	}, inputs)
}

func TestPreviewNeedsPolicyInputs(t *testing.T) {
	for name, doc := range map[string]string{
		"missing":                "",
		"state in place of plan": `{"format_version":"1.0","values":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			p := newProject(t, map[string]string{"a/terragrunt.hcl": "", "b/terragrunt.hcl": ""})
			p.Members, p.PolicyCheck = []string{"a", "b"}, true
			p.cli.PolicyJSON["b"] = doc
			p.planFails(`"b"`)
		})
	}
}

func TestApplyRequiresTheReviewedInputs(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*project)
		want   string
	}{
		"base branch unreadable": {func(p *project) { p.baseErr = errors.New("no base ref") }, "no base ref"},
		"new unit merged":        {func(p *project) { p.existing("new") }, "replan required"},
		"bootstrap disabled":     {func(p *project) { p.Bootstrap = false }, "replan required"},
		"new commit":             {func(p *project) { p.Head = "def" }, "replan required"},
		"new engine version":     {func(p *project) { p.EngineVersion = "1.12.0" }, "replan required"},
		"unexpected member":      {func(p *project) { p.cli.ExtraMember = "other" }, "does not match"},
		"plan file missing":      {func(p *project) { Ok(p.t, os.Remove(p.planFile)) }, "no such file"},
		"plan file corrupt":      {func(p *project) { Ok(p.t, os.WriteFile(p.planFile, []byte("{}"), 0o600)) }, "replan required"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newProject(t, map[string]string{"old/terragrunt.hcl": "", "new/terragrunt.hcl": ""}).existing("old")
			p.Members = []string{"old", "new"}
			p.mustPlan()
			tc.change(p)
			p.applyFails(tc.want)
			Equals(t, 0, len(p.cli.Applied))
		})
	}
}

func TestFailedReplanDiscardsTheOldPlan(t *testing.T) {
	p := existingUnit(t)
	p.mustPlan()
	p.cli.PlanError = "Error: broken"
	p.planFails("Error: broken")
}

func TestCanceledApplyStartsNothing(t *testing.T) {
	p := existingUnit(t)
	p.mustPlan()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := p.Apply(ctx, p.planFile)
	Assert(t, errors.Is(err, context.Canceled), "got %v", err)
	Equals(t, 0, len(p.cli.Applied))
}

func TestFailedApplyCannotBeRetried(t *testing.T) {
	p := newProject(t, map[string]string{"new/terragrunt.hcl": ""})
	p.Members = []string{"new"}
	p.mustPlan()
	p.cli.ApplyError = "Error: lost contact"
	out, err := p.apply()
	ErrContains(t, "Error: lost contact", err)
	Assert(t, strings.Contains(out, "partial output"), "a partial apply must stay visible, got %q", out)

	p.cli.ApplyError = ""
	p.applyFails("no such file")
	Equals(t, []string{"fresh new"}, p.cli.Applied)
}

func TestErrorsIncludeTerragruntDiagnostics(t *testing.T) {
	p := existingUnit(t)
	p.cli.PlanError = `Error: unsupported argument in resource "x" "credentials"`
	p.planFails(p.cli.PlanError)

	p.cli.PlanError = "../network is a dependency of ./terragrunt.hcl but detected no outputs"
	p.planFails(p.cli.PlanError)
	p.planFails("add mock_outputs restricted to plan")
}

func TestMocksMustBeRestrictedToPlan(t *testing.T) {
	unrestricted := strings.Replace(mocksNetwork, `["plan"]`, `["plan", "apply"]`, 1)
	unset := `dependency "network" {
  config_path  = "../network"
  mock_outputs = { id = "fake" }
}`
	for name, tc := range map[string]struct{ app, shared, want string }{
		"plan only":             {app: mocksNetwork},
		"plan only in include":  {app: `include "shared" { path = "../shared.hcl" }`, shared: mocksNetwork},
		"unset":                 {app: unset, want: "app/terragrunt.hcl"},
		"apply allowed":         {app: unrestricted, want: "app/terragrunt.hcl"},
		"unset in include":      {app: `include "shared" { path = "../shared.hcl" }`, shared: unset, want: "shared.hcl"},
		"unset in found parent": {app: `include "shared" { path = find_in_parent_folders("shared.hcl") }`, shared: unset, want: "shared.hcl"},
		"unset in read config":  {app: `locals { shared = read_terragrunt_config("../shared.hcl") }`, shared: unset, want: "shared.hcl"},
		"computed include":      {app: `include "shared" { path = get_env("SHARED") }`, want: "include path"},
	} {
		t.Run(name, func(t *testing.T) {
			p := networkAndApp(t, tc.app)
			terragrunttest.Write(t, p.RepoDir, map[string]string{"shared.hcl": tc.shared})
			if tc.want == "" {
				p.mustPlan()
				return
			}
			p.planFails(tc.want)
			Equals(t, 0, len(p.cli.Commands))
		})
	}
}

func TestSharedJSONConfiguration(t *testing.T) {
	const app = `locals { shared = read_terragrunt_config("../shared.hcl.json") }`
	p := networkAndApp(t, app)
	terragrunttest.Write(t, p.RepoDir, map[string]string{"shared.hcl.json": `{"locals": {"region": "eu"}}`})
	p.mustPlan()

	terragrunttest.Write(t, p.RepoDir, map[string]string{"shared.hcl.json": `{"dependency": {"network": {"config_path": "../network", "mock_outputs": {}}}}`})
	p.planFails("shared.hcl.json")
}

func TestSavedPlanNeedsLiveOutputs(t *testing.T) {
	p := networkAndApp(t, mocksNetwork).existing("network", "app")
	p.cli.Outputs["network"] = "{}"
	p.planFails("real outputs")
}

// The app is its own Atlantis project, as Atlantis discovers it outside a stack.
func TestChangedProducerOutputsRequireReplan(t *testing.T) {
	for name, app := range map[string]string{
		"dependency":            readsNetwork,
		"dependency with mocks": mocksNetwork,
		"dependency in include": `include "shared" { path = "../shared.hcl" }`,
	} {
		t.Run(name, func(t *testing.T) {
			p := networkAndApp(t, app).existing("network", "app")
			terragrunttest.Write(t, p.RepoDir, map[string]string{"shared.hcl": readsNetwork})
			p.Dir, p.Members = filepath.Join(p.RepoDir, "app"), nil
			p.cli.Outputs["network"] = `{"id":{"value":"v1"}}`
			p.mustPlan()
			p.cli.Outputs["network"] = `{"id":{"value":"v2"}}`
			p.applyFails("dependency outputs changed")
			Equals(t, 0, len(p.cli.Applied))
		})
	}
}

func TestApplyStopsWhenAnEarlierMemberChangesOutputs(t *testing.T) {
	p := networkAndApp(t, readsNetwork).existing("network", "app")
	p.mustPlan()
	p.cli.OnApply = func(string) { p.cli.Outputs["network"] = `{"id":{"value":"changed"}}` }
	p.applyFails("dependency outputs changed")
	Equals(t, []string{"saved network"}, p.cli.Applied)
}

func TestUnresolvedDependencyPathWarns(t *testing.T) {
	p := networkAndApp(t, `dependency "network" { config_path = get_env("NETWORK") }`).existing("network", "app")
	out := p.mustPlan()
	Assert(t, strings.Contains(out, "cannot resolve a dependency path in app/terragrunt.hcl"), "got %q", out)
}

// newStack returns an explicit stack that generates the named units.
func newStack(t *testing.T, units ...string) *project {
	var stack strings.Builder
	p := newProject(t, nil)
	p.Stack = true
	for _, unit := range units {
		fmt.Fprintf(&stack, "unit %q { path = %q }\n", unit, unit)
		p.cli.Generated[".terragrunt-stack/"+unit+"/terragrunt.hcl"] = ""
	}
	terragrunttest.Write(t, p.Dir, map[string]string{"terragrunt.stack.hcl": stack.String()})
	return p
}

func TestPartialStackSelectionIsBoundToTheReview(t *testing.T) {
	p := newStack(t, "one", "two")
	p.Members = []string{".terragrunt-stack/one"}
	p.mustPlan()
	p.Members = nil // An apply does not repeat the selection.
	p.applyFails("missing Terragrunt selection hash")

	reviewed, err := os.ReadFile(p.planFile)
	Ok(t, err)
	p.ExpectedHash = fmt.Sprintf("%x", sha256.Sum256(reviewed))
	tampered := strings.ReplaceAll(string(reviewed), "stack/one", "stack/two")
	Ok(t, os.WriteFile(p.planFile, []byte(tampered), 0o600)) // #nosec G703 -- the path is under t.TempDir.
	p.applyFails("changed since review")
	Equals(t, 0, len(p.cli.Applied))

	Ok(t, os.WriteFile(p.planFile, reviewed, 0o600)) // #nosec G703 -- the path is under t.TempDir.
	p.mustApply()
	Equals(t, []string{"fresh .terragrunt-stack/one"}, p.cli.Applied)
}

func TestChangedStackValuesRequireReplan(t *testing.T) {
	p := newStack(t, "one")
	p.mustPlan()
	p.cli.Generated[".terragrunt-stack/one/terragrunt.values.hcl"] = "changed = true"
	p.applyFails("replan required")
	Equals(t, 0, len(p.cli.Applied))
}

func TestStackRejectsUndeclaredUnits(t *testing.T) {
	p := newStack(t, "one")
	p.cli.Generated[".terragrunt-stack/stale/terragrunt.hcl"] = ""
	p.planFails("undeclared generated unit")
}

func TestAutomaticPlanLimit(t *testing.T) {
	p := newProject(t, map[string]string{"one/terragrunt.hcl": "", "two/terragrunt.hcl": ""})
	p.Members, p.Limit = []string{"one", "two"}, 1
	p.planFails("exceed automatic limit 1")
}

func TestMembersMustBeLiteralLocalPaths(t *testing.T) {
	for _, member := range []string{"../outside", "one/**", "one | !two", "one...", "/tmp"} {
		p := newProject(t, nil)
		p.Members = []string{member}
		p.planFails("invalid Terragrunt path")
	}
}

func TestMemberAuthorizationPrecedesCommands(t *testing.T) {
	p := newProject(t, map[string]string{"one/terragrunt.hcl": "", "two/terragrunt.hcl": ""})
	p.Members = []string{"one", "two"}
	p.mustPlan()
	p.cli.Commands = nil
	p.ValidateMember = func(path string) error {
		if path == "two" {
			return errors.New("access revoked")
		}
		return nil
	}
	p.applyFails("access revoked")
	_, err := p.plan()
	ErrContains(t, "access revoked", err)
	Equals(t, 0, len(p.cli.Commands))
}

func TestEnvironmentCannotWidenTheScope(t *testing.T) {
	p := existingUnit(t)
	p.Env = map[string]string{"TG_FILTER": "*", "TF_CLI_ARGS_apply": "-target=x", "TG_TF_PATH": "/other/terraform", "TG_LOG_LEVEL": "error", "KEEP": "yes"}
	p.mustPlan()
	Equals(t, "", p.cli.Env["TG_FILTER"])
	Equals(t, "", p.cli.Env["TF_CLI_ARGS_apply"])
	Equals(t, "/test/terraform", p.cli.Env["TG_TF_PATH"])
	Equals(t, "default", p.cli.Env["TF_WORKSPACE"])
	Equals(t, "warn", p.cli.Env["TG_LOG_LEVEL"])
	Equals(t, "yes", p.cli.Env["KEEP"])
}

// OpenTofu 1.10 has a native provider cache, which Terragrunt enables itself.
func TestProviderCache(t *testing.T) {
	for name, tc := range map[string]struct {
		engine, version          string
		enabled                  bool
		wantServer, wantNoNative string
	}{
		"terraform":       {"terraform", "1.11.0", true, "true", "true"},
		"older opentofu":  {"opentofu", "1.9.0", true, "true", "true"},
		"native opentofu": {"opentofu", "1.10.0", true, "", ""},
		"disabled":        {"opentofu", "1.10.0", false, "", "true"},
	} {
		t.Run(name, func(t *testing.T) {
			p := existingUnit(t)
			p.Engine, p.EngineVersion, p.ProviderCache = tc.engine, tc.version, tc.enabled
			p.Env = map[string]string{"TF_PLUGIN_CACHE_DIR": "", "TG_PROVIDER_CACHE": "", "TG_NO_AUTO_PROVIDER_CACHE_DIR": ""}
			p.mustPlan()
			Equals(t, tc.wantServer, p.cli.Env["TG_PROVIDER_CACHE"])
			Equals(t, tc.wantNoNative, p.cli.Env["TG_NO_AUTO_PROVIDER_CACHE_DIR"])
		})
	}
}
