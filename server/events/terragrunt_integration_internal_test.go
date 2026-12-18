// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package events

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/runatlantis/atlantis/server/core/config"
	"github.com/runatlantis/atlantis/server/core/config/valid"
	"github.com/runatlantis/atlantis/server/core/runtime"
	"github.com/runatlantis/atlantis/server/core/runtime/policy"
	tfclientmocks "github.com/runatlantis/atlantis/server/core/terraform/tfclient/mocks"
	tg "github.com/runatlantis/atlantis/server/core/terragrunt"
	"github.com/runatlantis/atlantis/server/events/command"
	"github.com/runatlantis/atlantis/server/events/models"
	"github.com/runatlantis/atlantis/server/events/vcs"
	"github.com/runatlantis/atlantis/server/logging"
	"github.com/runatlantis/atlantis/server/metrics/metricstest"
	. "github.com/runatlantis/atlantis/testing"
)

type tgWorkspace struct {
	WorkingDir
	root string
}

func (w *tgWorkspace) Clone(logging.SimpleLogging, models.Repo, models.PullRequest, string) (string, error) {
	return w.root, nil
}
func (w *tgWorkspace) MergeAgain(logging.SimpleLogging, models.Repo, models.PullRequest, string) (bool, error) {
	return false, nil
}
func (w *tgWorkspace) GetWorkingDir(models.Repo, models.PullRequest, string) (string, error) {
	return w.root, nil
}
func (w *tgWorkspace) GitReadLock(models.Repo, models.PullRequest, string) func() { return func() {} }
func (w *tgWorkspace) GetPullDir(models.Repo, models.PullRequest) (string, error) {
	return filepath.Dir(w.root), nil
}

type tgChanges struct {
	vcs.Client
	files []string
}

func (c *tgChanges) GetModifiedFiles(logging.SimpleLogging, models.Repo, models.PullRequest) ([]string, error) {
	return c.files, nil
}

type tgLocks struct{ status models.PullStatus }

func (*tgLocks) TryLock(logging.SimpleLogging, models.PullRequest, models.User, string, models.Project, bool) (*TryLockResponse, error) {
	return &TryLockResponse{LockAcquired: true, UnlockFn: func() error { return nil }}, nil
}
func (*tgLocks) GenerateLockURL(string) string { return "mock" }
func (l *tgLocks) GetPullStatus(models.PullRequest) (*models.PullStatus, error) {
	return &l.status, nil
}

type tgFixture struct {
	t              *testing.T
	root           string
	wd             *tgWorkspace
	changes        *tgChanges
	locks          *tgLocks
	builder        *DefaultProjectCommandBuilder
	runner         *DefaultProjectCommandRunner
	ctx            *command.Context
	calls, applied []string
	missingMock    bool
	generated      map[string]string
	base           map[string]string
	dependent      bool
	betaInput      string
}

func (f *tgFixture) write(name, contents string) {
	f.t.Helper()
	Assert(f.t, filepath.IsLocal(name), "outside fixture")
	root, err := os.OpenRoot(f.root)
	Ok(f.t, err)
	defer root.Close()
	Ok(f.t, root.MkdirAll(filepath.Dir(name), 0700))
	Ok(f.t, root.WriteFile(name, []byte(contents), 0600))
}

func newTGFixture(t *testing.T) *tgFixture {
	root := filepath.Join(t.TempDir(), DefaultWorkspace)
	Ok(t, os.Mkdir(root, 0700))
	t.Setenv("TMPDIR", root)
	logger := logging.NewNoopLogger(t)
	scope := metricstest.NewLoggingScope(t, logger, "atlantis")
	repo := models.Repo{FullName: "example/live", VCSHost: models.VCSHost{Hostname: "example.invalid"}}
	pull := models.PullRequest{HeadCommit: strings.Repeat("a", 40), Num: 1, BaseRepo: repo, BaseBranch: "main"}
	f := &tgFixture{root: root, t: t, wd: &tgWorkspace{root: root}, changes: &tgChanges{}, locks: &tgLocks{status: models.PullStatus{Pull: pull}}, ctx: &command.Context{Pull: pull, HeadRepo: repo, Log: logger, Scope: scope}}
	svc := &TerragruntService{Catalog: tg.NewCatalog(256 << 20), AutoplanLimit: 100, Bootstrap: true, ProviderCache: true, DefaultEngine: "terraform", DefaultEngineVersion: "1.11.1",
		Ensure: func(_ context.Context, v string) (string, error) {
			f.calls = append(f.calls, "install "+v)
			return "/mock/terragrunt", nil
		},
		EngineBinary: func(_ logging.SimpleLogging, name, version string) (string, string, error) {
			return "/mock/" + name, version, nil
		}, exec: f.simulate}
	f.base = map[string]string{}
	svc.BaseFile = func(_ context.Context, _ command.ProjectContext, _ string, path string) (bool, []byte, error) {
		raw, exists := f.base[path]
		return exists, []byte(raw), nil
	}
	global := valid.NewGlobalCfgFromArgs(valid.GlobalCfgArgs{RepoConfigFile: ".atlantis-mock.yaml"})
	locker := NewDefaultWorkingDirLocker()
	store := &runtime.LocalPlanStore{}
	f.builder = NewProjectCommandBuilder(false, &config.ParserValidator{}, &DefaultProjectFinder{}, f.changes, f.wd, locker, global, &DefaultPendingPlanFinder{}, &CommentParser{ExecutableName: "atlantis"}, false, false, false, false, false, "", "**/*.tf,**/terragrunt.hcl", false, "terraform", false, false, "auto", scope, tfclientmocks.NewMockClient(), store)
	f.builder.Terragrunt = svc
	f.runner = &DefaultProjectCommandRunner{Locker: f.locks, LockURLGenerator: f.locks, WorkingDir: f.wd, WorkingDirLocker: locker, CommandRequirementHandler: &DefaultCommandRequirementHandler{}, PlanStore: store, Terragrunt: svc, ApplyPlanValidator: &DefaultApplyPlanValidator{PullStatusFetcher: f.locks}}
	return f
}

// simulate is the only executor. Even when discovery reads an external Git
// snapshot, all generated files and reviewed plans must live in t.TempDir.
func (f *tgFixture) simulate(_ context.Context, dir, binary string, args []string, env map[string]string) (string, string, error) {
	t := f.t
	Equals(t, "/mock/terragrunt", binary)
	rel, err := filepath.Rel(f.root, dir)
	Ok(t, err)
	Assert(t, filepath.IsLocal(rel), "unexpected working directory")
	f.calls = append(f.calls, strings.Join(args, " "))
	var selected []map[string]string
	for i, a := range args {
		if a == "--filter" {
			selected = append(selected, map[string]string{"path": strings.TrimSuffix(strings.TrimPrefix(args[i+1], "./"), " | type=unit"), "type": "unit"})
		}
	}
	switch args[0] {
	case "stack":
		if len(f.generated) > 0 {
			for path, body := range f.generated {
				f.write(filepath.Join(rel, path), body)
			}
			return "", "", nil
		}
		for _, u := range []string{"old", "new"} {
			f.write(filepath.Join(rel, ".terragrunt-stack", u, "terragrunt.hcl"), "")
		}
		return "", "", nil
	case "find":
		if f.dependent && len(selected) == 2 {
			Equals(t, ".terragrunt-stack/alpha", selected[0]["path"])
			Equals(t, ".terragrunt-stack/beta", selected[1]["path"])
			return `[{"path":".terragrunt-stack/alpha","type":"unit"},{"path":".terragrunt-stack/beta","type":"unit","dependencies":["../alpha"]}]`, "", nil
		}
		data, err := json.Marshal(selected)
		return string(data), "", err
	}
	last := args[len(args)-1]
	all := slices.Contains(args, "--all")
	switch args[slices.Index(args, "--")+1] {
	case "state":
		t.Fatalf("unexpected state inspection: %v", args)
		return "", "", errors.New("unexpected state inspection")
	case "plan":
		if f.missingMock || (f.dependent && all && !strings.Contains(f.generated[".terragrunt-stack/beta/terragrunt.hcl"], "mock_outputs")) {
			return "", "dependency has no outputs", errors.New("mock CLI failure")
		}
		if i := slices.Index(args, "--json-out-dir"); i >= 0 {
			for _, member := range selected {
				name, err := filepath.Rel(f.root, filepath.Join(args[i+1], member["path"], "tfplan.json"))
				Ok(t, err)
				value := ""
				if f.dependent && filepath.Base(member["path"]) == "beta" {
					value = "mock-alpha-plan-only"
				}
				f.write(name, `{"format_version":"1.0","planned_values":{},"input":"`+value+`","preview":"`+member["path"]+`"}`)
			}
		}
		if !all {
			name, err := filepath.Rel(f.root, strings.TrimPrefix(last, "-out="))
			Ok(t, err)
			f.write(name, "reviewed:"+rel)
		}
		return "Plan: 1 to add, 0 to change, 0 to destroy.", "", nil
	case "show":
		data, err := os.ReadFile(last)
		Ok(t, err)
		Equals(t, "reviewed:"+rel, string(data))
		return `{"format_version":"1.0","planned_values":{},"saved":"` + rel + `"}`, "", nil
	case "apply":
		if all {
			alphaID := ""
			for _, member := range selected {
				if f.dependent {
					switch filepath.Base(member["path"]) {
					case "alpha":
						alphaID = "live-alpha-id"
					case "beta":
						if alphaID == "" {
							return "", "", errors.New("alpha must run before beta in one batch")
						}
						f.betaInput = alphaID
					}
				}
				f.applied = append(f.applied, "fresh:"+member["path"])
			}
		} else {
			data, err := os.ReadFile(last)
			Ok(t, err)
			Equals(t, "reviewed:"+rel, string(data))
			f.applied = append(f.applied, "saved:"+rel)
		}
		return "ok", "", nil
	}
	t.Fatalf("unexpected command %v", args)
	return "", "", nil
}

func (f *tgFixture) plan(p command.ProjectContext) command.ProjectContext {
	t := f.t
	t.Helper()
	Assert(t, p.Terragrunt != nil, "native project required")
	Equals(t, f.root, f.wd.root)
	success, failure, err := f.runner.doPlan(p)
	Ok(t, err)
	Equals(t, "", failure)
	Equals(t, 64, len(success.PlanHash))
	f.locks.status.Projects = append(f.locks.status.Projects, models.ProjectStatus{RepoRelDir: p.RepoRelDir, ProjectName: p.ProjectName, Workspace: p.Workspace, PlanHash: success.PlanHash, Status: models.PlannedPlanStatus})
	cmds, err := f.builder.buildProjectCommandCtx(f.ctx, command.Apply, "", "", nil, f.root, p.RepoRelDir, p.Workspace, false, false, false)
	Ok(t, err)
	Equals(t, 1, len(cmds))
	Assert(t, cmds[0].Terragrunt != nil, "apply lost native project")
	return cmds[0]
}

func (f *tgFixture) apply(p command.ProjectContext) {
	f.t.Helper()
	_, _, failure, err := f.runner.doApply(p)
	Ok(f.t, err)
	Equals(f.t, "", failure)
}

func TestTerragruntNativeLifecycle(t *testing.T) {
	f := newTGFixture(t)
	f.write("unit/terragrunt.hcl", "")
	f.write(".terragrunt-version", "1.2.0")
	f.changes.files = []string{"unit/terragrunt.hcl"}
	cmds, err := f.builder.BuildAutoplanCommands(f.ctx)
	Ok(t, err)
	Equals(t, 1, len(cmds))
	apply := f.plan(cmds[0])
	Equals(t, "install 1.2.0", f.calls[0])
	f.apply(apply)
	Equals(t, []string{"saved:unit"}, f.applied)
	_, _, _, err = f.runner.doApply(apply)
	Assert(t, err != nil, "accepted consumed plan")
	Equals(t, 1, len(f.applied))
}

func TestTerragruntNativeFileTriggers(t *testing.T) {
	for _, file := range []string{"role/policy.json", "shared/marked.json", "shared/legacy.json", "shared/vars.yml"} {
		t.Run(file, func(t *testing.T) {
			f := newTGFixture(t)
			const body = `locals {
  policy = mark_as_read("../shared/marked.json")
  vars = file("../shared/vars.yml")
  extra_atlantis_dependencies = ["../shared/legacy.json"]
}`
			f.base["role/terragrunt.hcl"] = body
			f.write("role/terragrunt.hcl", body)
			f.write("unrelated/terragrunt.hcl", "")
			f.write(file, "{}")
			f.changes.files = []string{file, file}
			plans, err := f.builder.BuildAutoplanCommands(f.ctx)
			Ok(t, err)
			Equals(t, 1, len(plans))
			Equals(t, "role", plans[0].RepoRelDir)
			Equals(t, 0, len(f.calls))
			f.apply(f.plan(plans[0]))
			Equals(t, []string{"saved:role"}, f.applied)
		})
	}
}

func TestTerragruntNativeFileScope(t *testing.T) {
	f := newTGFixture(t)
	for _, dir := range []string{"explicit", "ignored", "one", "two"} {
		f.write(dir+"/terragrunt.hcl", "")
		f.write(dir+"/policy.json", "{}")
		f.changes.files = append(f.changes.files, dir+"/policy.json")
	}
	f.write(".atlantis-mock.yaml", `version: 3
autodiscover:
  mode: enabled
  ignore_paths: ["ignored"]
projects:
- dir: explicit
  autoplan:
    enabled: true
    when_modified: ["terragrunt.hcl"]
`)
	f.builder.Terragrunt.AutoplanLimit = 1
	_, err := f.builder.BuildAutoplanCommands(f.ctx)
	ErrContains(t, "selected 2 units", err)
	f.builder.Terragrunt.AutoplanLimit = 2
	plans, err := f.builder.BuildAutoplanCommands(f.ctx)
	Ok(t, err)
	Equals(t, 2, len(plans))
	Equals(t, "one", plans[0].RepoRelDir)
	Equals(t, "two", plans[1].RepoRelDir)
	f.builder.Terragrunt = nil
	plans, err = f.builder.BuildAutoplanCommands(f.ctx)
	Ok(t, err)
	Equals(t, 0, len(plans))
	Equals(t, 0, len(f.calls))
}

func TestTerragruntNativeApplyAll(t *testing.T) {
	f := newTGFixture(t)
	f.base["live/net/terragrunt.hcl"] = ""
	f.base["live/db/terragrunt.hcl"] = ""
	f.write("live/db/terragrunt.hcl", `dependency "network" { config_path = "../net" }`)
	f.write("live/net/terragrunt.hcl", "")
	for _, args := range [][]string{{"init", "-q"}, {"add", "live"}, {"-c", "user.name=Fixture", "-c", "user.email=test@example.invalid", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "fixture", "--no-gpg-sign"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = f.root
		Ok(t, cmd.Run())
	}
	f.changes.files = []string{"live/net/terragrunt.hcl"}
	plans, err := f.builder.BuildAutoplanCommands(f.ctx)
	Ok(t, err)
	Equals(t, 2, len(plans))
	for _, p := range plans {
		f.plan(p)
	}
	f.ctx.PullStatus = &f.locks.status
	cmds, err := f.builder.BuildApplyCommands(f.ctx, &CommentCommand{Name: command.Apply})
	Ok(t, err)
	Equals(t, 2, len(cmds))
	for _, p := range cmds {
		Equals(t, 64, len(p.ExpectedPlanHash))
		f.apply(p)
	}
	Equals(t, []string{"saved:live/net", "saved:live/db"}, f.applied)
}

func TestTerragruntNativeLimit(t *testing.T) {
	f := newTGFixture(t)
	f.write("live/terragrunt.stack.hcl", `unit "a" {path="a"}
unit "b" {path="b"}`)
	f.changes.files = []string{"live/terragrunt.stack.hcl"}
	f.builder.Terragrunt.AutoplanLimit = 1
	_, err := f.builder.BuildAutoplanCommands(f.ctx)
	ErrContains(t, "selected 2 units", err)
	Equals(t, 0, len(f.calls))
	f.builder.Terragrunt.AutoplanLimit = 2
	cmds, err := f.builder.BuildAutoplanCommands(f.ctx)
	Ok(t, err)
	Equals(t, 2, cmds[0].Terragrunt.AutoplanLimit)
}

func TestTerragruntNativeImplicitStack(t *testing.T) {
	f := newTGFixture(t)
	f.base["live/net/terragrunt.hcl"] = ""
	f.write("live/new/terragrunt.hcl", `dependency "network" { config_path = "../net" }`)
	f.write("live/net/terragrunt.hcl", "")
	f.write("other/terragrunt.hcl", "")
	target := func(name command.Name) []command.ProjectContext {
		cmds, err := f.builder.buildProjectCommandCtx(f.ctx, name, "", "", nil, f.root, "live", DefaultWorkspace, false, false, false)
		Ok(t, err)
		Equals(t, 2, len(cmds))
		Equals(t, "live/net", cmds[0].RepoRelDir)
		Equals(t, "live/new", cmds[1].RepoRelDir)
		return cmds
	}
	for _, p := range target(command.Plan) {
		f.plan(p)
	}
	for _, p := range target(command.Apply) {
		f.apply(p)
	}
	Equals(t, []string{"saved:live/net", "fresh:new"}, f.applied)
}

type tgPolicy struct {
	t             *testing.T
	files, inputs []string
}

func (p *tgPolicy) Run(ctx command.ProjectContext, extraArgs []string, path string, env map[string]string) (string, error) {
	client := policy.ConfTestExecutorWorkflow{SourceResolver: &policy.LocalSourceResolver{}, Exec: p}
	return client.Run(ctx, "conftest", env, path, extraArgs)
}

func (p *tgPolicy) LookPath(string) (string, error) { return "conftest", nil }

func (p *tgPolicy) CombinedOutput(args []string, _ map[string]string, _ string) (string, error) {
	Equals(p.t, []string{"conftest", "test", "-p", "mandatory"}, args[:4])
	Equals(p.t, "--no-color", args[len(args)-1])
	for _, name := range args[4 : len(args)-1] {
		bytes, err := os.ReadFile(name)
		Ok(p.t, err)
		p.files = append(p.files, name)
		p.inputs = append(p.inputs, string(bytes))
	}
	return "all checks passed", nil
}

func TestTerragruntNativeExplicitStackPolicy(t *testing.T) {
	f := newTGFixture(t)
	f.dependent = true
	f.write("live/terragrunt.stack.hcl", `unit "alpha" {
 source = find_in_parent_folders("_units/alpha")
 path = "alpha"
}
unit "beta" {
 source = find_in_parent_folders("_units/beta")
 path = "beta"
}`)
	f.generated = map[string]string{}
	for _, member := range []string{"alpha", "beta"} {
		f.write("_units/"+member+"/terragrunt.hcl", "")
		f.generated[".terragrunt-stack/"+member+"/terragrunt.hcl"] = ""
	}
	const consumer = `dependency "alpha" {
  config_path = "../alpha"
  mock_outputs = {marker_id = "mock-alpha-plan-only"}
  mock_outputs_allowed_terraform_commands = ["plan"]
}
inputs = {marker = dependency.alpha.outputs.marker_id}`
	f.write("_units/beta/terragrunt.hcl", consumer)
	f.generated[".terragrunt-stack/beta/terragrunt.hcl"] = consumer
	f.changes.files = []string{"live/terragrunt.stack.hcl", "_units/alpha/terragrunt.hcl", "_units/beta/terragrunt.hcl"}
	for round := range 2 {
		if round == 1 {
			base, err := os.ReadFile(filepath.Join(f.root, "live/terragrunt.stack.hcl"))
			Ok(t, err)
			f.base["live/terragrunt.stack.hcl"] = string(base)
			f.ctx.Pull.HeadCommit = strings.Repeat("b", 40)
			f.locks.status = models.PullStatus{Pull: f.ctx.Pull}
			f.changes.files = []string{"_units/alpha/terragrunt.hcl"}
			f.write(f.changes.files[0], `inputs={marker="alpha-v2"}`)
			f.generated[".terragrunt-stack/alpha/terragrunt.hcl"] = `inputs={marker="alpha-v2"}`
			f.calls = nil
		}
		cmds, err := f.builder.BuildAutoplanCommands(f.ctx)
		Ok(t, err)
		Equals(t, 1, len(cmds))
		p := cmds[0]
		p.PolicySets.PolicySets = []valid.PolicySet{{Name: "required", Path: "mandatory", PolicyItemRegex: valid.DefaultPolicyItemRegex}}
		if round == 0 {
			f.generated[".terragrunt-stack/beta/terragrunt.hcl"] = `dependency "alpha" {config_path = "../alpha"}
inputs = {marker = dependency.alpha.outputs.marker_id}`
			success, _, planErr := f.runner.doPlan(p)
			Assert(t, success == nil && planErr != nil && strings.Contains(planErr.Error(), "mock_outputs"), "expected missing mock failure: %v", planErr)
			Equals(t, 0, len(f.applied))
			f.generated[".terragrunt-stack/beta/terragrunt.hcl"] = consumer
		}
		apply := f.plan(p)
		check := &tgPolicy{t: t}
		f.runner.PolicyCheckStepRunner = check
		p.CommandName = command.PolicyCheck
		p.Steps = []valid.Step{{StepName: "show"}, {StepName: "policy_check"}}
		_, _, err = f.runner.doPolicyCheck(p)
		Ok(t, err)
		Equals(t, 2-round, len(check.inputs))
		for _, name := range check.files {
			_, err := os.Stat(name)
			Assert(t, os.IsNotExist(err), "policy input left on disk")
		}
		if round == 0 {
			Assert(t, strings.Contains(check.inputs[0], "preview") && strings.Contains(check.inputs[1], "mock-alpha-plan-only"), "missing dependent preview")
		} else {
			Assert(t, strings.Contains(check.inputs[0], "saved") && strings.Contains(check.inputs[0], "alpha"), "expected saved alpha input")
		}
		f.apply(apply)
		if round == 0 {
			Equals(t, 1, strings.Count(strings.Join(f.calls, "\n"), "-- apply -input=false"))
			Assert(t, strings.Contains(strings.Join(f.calls, "\n"), "run --all"), "expected one batch")
		}
	}
	Assert(t, !strings.Contains(strings.Join(f.calls, " "), "beta"), "sibling included in second queue")
	Equals(t, "live-alpha-id", f.betaInput)
	Equals(t, []string{"fresh:.terragrunt-stack/alpha", "fresh:.terragrunt-stack/beta", "saved:live/.terragrunt-stack/alpha"}, f.applied)
}

func TestTerragruntNativeStack(t *testing.T) {
	for _, fail := range []bool{false, true} {
		f := newTGFixture(t)
		f.base["live/terragrunt.stack.hcl"] = `unit "old" {path = "old"}`
		f.write("live/terragrunt.stack.hcl", `unit "old" {
 source = "../templates/old"
 path = "old"
}
unit "new" {
 source = "../templates/new"
 path = "new"
}`)
		f.changes.files = []string{"live/terragrunt.stack.hcl"}
		cmds, err := f.builder.BuildAutoplanCommands(f.ctx)
		Ok(t, err)
		Equals(t, 1, len(cmds))
		f.missingMock = fail
		if fail {
			success, _, err := f.runner.doPlan(cmds[0])
			Assert(t, success == nil && err != nil && strings.Contains(err.Error(), "mock"), "expected actionable plan error: %v", err)
			Equals(t, 0, len(f.applied))
			continue
		}
		f.apply(f.plan(cmds[0]))
		slices.Sort(f.applied)
		Equals(t, []string{"fresh:.terragrunt-stack/new", "saved:live/.terragrunt-stack/old"}, f.applied)
	}
}

func TestTerragruntNativeSnapshot(t *testing.T) {
	repo := os.Getenv("ATLANTIS_TEST_TG_REPO")
	if repo == "" {
		t.Skip("requires a local Git snapshot")
	}
	f := newTGFixture(t)
	f.wd.root = repo
	for _, key := range []string{"SHARED", "TEMPLATE", "DIRECT"} {
		file := os.Getenv("ATLANTIS_TEST_TG_" + key)
		want := os.Getenv("ATLANTIS_TEST_TG_" + key + "_EXPECT")
		Assert(t, file != "" && want != "", "missing snapshot case")
		f.changes.files = []string{file}
		cmds, err := f.builder.BuildAutoplanCommands(f.ctx)
		if key == "SHARED" {
			if expanded := os.Getenv("ATLANTIS_TEST_TG_SHARED_UNITS"); expanded != "" {
				want = expanded
			}
			Assert(t, err != nil && strings.Contains(err.Error(), want) && strings.Contains(err.Error(), "limit of 100"), "scope check: %v", err)
			Equals(t, 0, len(cmds))
			Equals(t, 0, len(f.calls))
			continue
		}
		Ok(t, err)
		var got []string
		for _, p := range cmds {
			Assert(t, p.Terragrunt != nil, "unexpected Terraform project")
			Equals(t, key == "TEMPLATE", p.Terragrunt.Stack)
			got = append(got, p.RepoRelDir)
		}
		Equals(t, strings.Split(want, ","), got)
		f.wd.root = f.root
		// Replay only tracked HCL in a sandbox without running the config.
		copyConfig := func(path string) string {
			Assert(t, filepath.IsLocal(path) && filepath.Ext(path) == ".hcl", "invalid snapshot file")
			// #nosec G204 G702 -- The validated local HCL path is part of a HEAD object name, never a Git option.
			cmd := exec.CommandContext(t.Context(), "git", "cat-file", "blob", "HEAD:"+filepath.ToSlash(path))
			cmd.Dir = repo
			body, err := cmd.Output()
			Ok(t, err)
			f.write(path, string(body))
			return string(body)
		}
		copyConfig(os.Getenv("ATLANTIS_TEST_TG_SHARED"))
		if key == "TEMPLATE" {
			raw := os.Getenv("ATLANTIS_TEST_TG_GENERATED")
			if raw != "" {
				var files map[string]string
				Ok(t, json.Unmarshal([]byte(raw), &files))
				f.generated = map[string]string{}
				copyConfig(filepath.Join(want, "terragrunt.stack.hcl"))
				var members []string
				for dest, src := range files {
					Assert(t, filepath.IsLocal(dest) && filepath.Ext(dest) == ".hcl", "invalid generated path")
					f.generated[dest] = copyConfig(src)
					if filepath.Base(dest) == "terragrunt.hcl" {
						members = append(members, filepath.Dir(dest))
					}
				}
				Assert(t, len(members) > 1, "need a multi-unit stack")
				for _, mode := range []string{"fresh", "saved"} {
					if mode == "saved" {
						name := filepath.Join(want, "terragrunt.stack.hcl")
						f.base[filepath.ToSlash(name)] = copyConfig(name)
					}
					f.locks.status.Projects = nil
					f.applied = nil
					f.apply(f.plan(cmds[0]))
					Equals(t, len(members), len(f.applied))
					for _, member := range members {
						if mode == "saved" {
							member = filepath.Join(want, member)
						}
						Assert(t, slices.Contains(f.applied, mode+":"+member), "wrong apply mode for %q", member)
					}
				}
				t.Logf("replayed nested stack with %d new units, then %d reviewed binaries", len(members), len(members))
			}
			f.wd.root = repo
			f.generated = nil
			f.applied = nil
		} else {
			for _, p := range cmds {
				name := filepath.Join(p.RepoRelDir, "terragrunt.hcl")
				f.base[filepath.ToSlash(name)] = copyConfig(name)
			}
			for _, p := range cmds {
				f.apply(f.plan(p))
			}
			Equals(t, len(got), len(f.applied))
		}
	}
}
