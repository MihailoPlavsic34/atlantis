// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package events

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/runatlantis/atlantis/server/core/config"
	"github.com/runatlantis/atlantis/server/core/config/valid"
	"github.com/runatlantis/atlantis/server/core/runtime"
	"github.com/runatlantis/atlantis/server/core/runtime/policy"
	tg "github.com/runatlantis/atlantis/server/core/stack/terragrunt"
	"github.com/runatlantis/atlantis/server/core/stack/terragrunt/terragrunttest"
	tfclientmocks "github.com/runatlantis/atlantis/server/core/terraform/tfclient/mocks"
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

type tgVCS struct {
	vcs.Client
	modified []string
}

func (c *tgVCS) GetModifiedFiles(logging.SimpleLogging, models.Repo, models.PullRequest) ([]string, error) {
	return c.modified, nil
}

type tgLocks struct{ status models.PullStatus }

func (*tgLocks) TryLock(logging.SimpleLogging, models.PullRequest, models.User, string, models.Project, bool) (*TryLockResponse, error) {
	return &TryLockResponse{LockAcquired: true, UnlockFn: func() error { return nil }}, nil
}
func (*tgLocks) GenerateLockURL(string) string { return "lock-url" }
func (l *tgLocks) GetPullStatus(models.PullRequest) (*models.PullStatus, error) {
	return &l.status, nil
}

// jobRecorder keeps what Atlantis sends to the job log.
type jobRecorder []string

func (r *jobRecorder) Send(_ command.ProjectContext, text string, _ bool) { *r = append(*r, text) }

// tgPull is a pull request on a Git repository. Real builders and runners
// handle it. Only the VCS, the locks and the Terragrunt binary are fake.
type tgPull struct {
	t       *testing.T
	root    string
	cli     *terragrunttest.CLI
	vcs     *tgVCS
	locks   *tgLocks
	base    map[string]string // Files on the target branch.
	ctx     *command.Context
	stacks  *Stacks
	jobs    *jobRecorder
	builder *DefaultProjectCommandBuilder
	runner  *DefaultProjectCommandRunner
}

func newTGPull(t *testing.T) *tgPull {
	root := filepath.Join(t.TempDir(), DefaultWorkspace)
	Ok(t, os.Mkdir(root, 0o700))
	logger := logging.NewNoopLogger(t)
	scope := metricstest.NewLoggingScope(t, logger, "atlantis")
	repo := models.Repo{FullName: "example/live", VCSHost: models.VCSHost{Hostname: "example.invalid"}}
	pull := models.PullRequest{HeadCommit: strings.Repeat("a", 40), Num: 1, BaseRepo: repo, BaseBranch: "main"}
	p := &tgPull{
		t: t, root: root, cli: terragrunttest.New(t, root), vcs: &tgVCS{}, base: map[string]string{},
		locks: &tgLocks{status: models.PullStatus{Pull: pull}},
		ctx:   &command.Context{Pull: pull, HeadRepo: repo, Log: logger, Scope: scope},
	}
	p.git("init", "-q")
	workspace, locker, store := &tgWorkspace{root: root}, NewDefaultWorkingDirLocker(), &runtime.LocalPlanStore{}
	p.jobs = &jobRecorder{}
	p.stacks = &Stacks{
		Name: "Terragrunt", AutoplanLimit: 100, WorkingDir: workspace, PlanStore: store, Output: p.jobs,
		Provider: &tg.Provider{
			Catalog: tg.NewCatalog(), Binary: "/test/terragrunt", DefaultEngine: "terraform", DefaultEngineVersion: "1.11.1",
			Version: func(context.Context, string, string) (string, error) { return "1.2.4", nil },
			EngineBinary: func(_ logging.SimpleLogging, name, version string) (string, string, error) {
				return "/test/" + name, version, nil
			},
			Exec: p.cli.Exec,
		},
		BaseFile: func(_ context.Context, _ logging.SimpleLogging, _ models.PullRequest, _, path string) (bool, []byte, error) {
			data, exists := p.base[path]
			return exists, []byte(data), nil
		},
	}
	global := valid.NewGlobalCfgFromArgs(valid.GlobalCfgArgs{RepoConfigFile: "atlantis.yaml"})
	p.builder = NewProjectCommandBuilder(false, &config.ParserValidator{}, &DefaultProjectFinder{}, p.vcs, workspace, locker, global, &DefaultPendingPlanFinder{}, &CommentParser{ExecutableName: "atlantis"}, false, false, false, false, false, "", "**/*.tf,**/terragrunt.hcl", false, "terraform", false, false, "auto", scope, tfclientmocks.NewMockClient(), store)
	p.runner = &DefaultProjectCommandRunner{Locker: p.locks, LockURLGenerator: p.locks, WorkingDir: workspace, WorkingDirLocker: locker, CommandRequirementHandler: &DefaultCommandRequirementHandler{}, PlanStore: store, ApplyPlanValidator: &DefaultApplyPlanValidator{PullStatusFetcher: p.locks}}
	Ok(t, p.stacks.Attach(&InstrumentedProjectCommandBuilder{ProjectCommandBuilder: p.builder}, p.runner))
	return p
}

func (p *tgPull) git(args ...string) {
	p.t.Helper()
	cmd := exec.CommandContext(p.t.Context(), "git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "core.hooksPath=/dev/null"}, args...)...) // #nosec G204 -- tests pass fixed arguments.
	cmd.Dir = p.root
	out, err := cmd.CombinedOutput()
	Assert(p.t, err == nil, "git %v: %v\n%s", args, err, out)
}

func (p *tgPull) commit(files map[string]string) {
	p.t.Helper()
	terragrunttest.Write(p.t, p.root, files)
	p.git("add", ".")
	p.git("commit", "-qm", "test", "--no-gpg-sign")
}

// merged commits files that are already on the target branch.
func (p *tgPull) merged(files map[string]string) {
	p.t.Helper()
	p.commit(files)
	maps.Copy(p.base, files)
}

// push commits files as the changes in the pull request.
func (p *tgPull) push(files map[string]string) {
	p.t.Helper()
	p.commit(files)
	p.vcs.modified = nil
	for name := range files {
		p.vcs.modified = append(p.vcs.modified, name)
	}
}

func (p *tgPull) autoplan() []command.ProjectContext {
	p.t.Helper()
	projects, err := p.builder.BuildAutoplanCommands(p.ctx)
	Ok(p.t, err)
	return projects
}

func (p *tgPull) plan(projects []command.ProjectContext) {
	p.t.Helper()
	for _, project := range projects {
		success, failure, err := p.runner.doPlan(project)
		Ok(p.t, err)
		Equals(p.t, "", failure)
		p.locks.status.Projects = append(p.locks.status.Projects, models.ProjectStatus{RepoRelDir: project.RepoRelDir, ProjectName: project.ProjectName, Workspace: project.Workspace, PlanHash: success.PlanHash, Status: models.PlannedPlanStatus})
	}
}

// applyAll handles an "atlantis apply" comment.
func (p *tgPull) applyAll() {
	p.t.Helper()
	p.ctx.PullStatus = &p.locks.status
	projects, err := p.builder.BuildApplyCommands(p.ctx, &CommentCommand{Name: command.Apply})
	Ok(p.t, err)
	for _, project := range projects {
		_, _, failure, err := p.runner.doApply(project)
		Ok(p.t, err)
		Equals(p.t, "", failure)
	}
}

func projectDirs(projects []command.ProjectContext) []string {
	dirs := []string{}
	for _, project := range projects {
		dirs = append(dirs, project.RepoRelDir)
	}
	return dirs
}

func TestTerragruntUnitPlanAndApply(t *testing.T) {
	p := newTGPull(t)
	p.merged(map[string]string{"unit/terragrunt.hcl": ""})
	p.push(map[string]string{"unit/terragrunt.hcl": "inputs = {}"})
	p.plan(p.autoplan())
	p.applyAll()
	Equals(t, []string{"unit"}, p.cli.Applied)
}

func TestTerragruntDependentsApplyInOrder(t *testing.T) {
	p := newTGPull(t)
	p.merged(map[string]string{
		"live/app/terragrunt.hcl":     `dependency "network" { config_path = "../network" }`,
		"live/network/terragrunt.hcl": "",
	})
	p.push(map[string]string{"live/network/terragrunt.hcl": "inputs = {}"})
	p.plan(p.autoplan())
	p.applyAll()
	Equals(t, []string{"live/network", "live/app"}, p.cli.Applied)
}

func TestTerragruntNewUnitAppliesAfterItsDependency(t *testing.T) {
	p := newTGPull(t)
	p.merged(map[string]string{"live/network/terragrunt.hcl": ""})
	p.push(map[string]string{
		"live/network/terragrunt.hcl": "inputs = {}",
		"live/new/terragrunt.hcl":     `dependency "network" { config_path = "../network" }`,
	})
	p.plan(p.autoplan())
	p.applyAll()
	Equals(t, []string{"live/network", "live/new"}, p.cli.Applied)
}

func TestTerragruntPlansEveryUnitOnRequest(t *testing.T) {
	p := newTGPull(t)
	p.merged(map[string]string{"one/terragrunt.hcl": "", "two/terragrunt.hcl": "", "two/main.tf": "", "plain/main.tf": ""})
	projects, err := p.builder.BuildPlanCommands(p.ctx, &CommentCommand{Name: command.Plan, DiscoverAllProjects: true})
	Ok(t, err)
	dirs := projectDirs(projects)
	slices.Sort(dirs)
	Equals(t, []string{"one", "plain", "two"}, dirs)
	for _, project := range projects {
		Equals(t, project.RepoRelDir != "plain", project.Stack != nil)
	}
}

func TestTerragruntRunsListedAndTargetedUnits(t *testing.T) {
	p := newTGPull(t)
	p.merged(map[string]string{
		"atlantis.yaml":           "version: 3\nprojects:\n- dir: unit\n",
		"unit/terragrunt.hcl":     "",
		"template/terragrunt.hcl": "",
		"live/terragrunt.stack.hcl": `unit "a" {
  source = "../template"
  path   = "a"
}`,
	})
	target := func(dir string) command.ProjectContext {
		projects, err := p.builder.BuildPlanCommands(p.ctx, &CommentCommand{Name: command.Plan, RepoRelDir: dir, Workspace: DefaultWorkspace})
		Ok(t, err)
		Equals(t, 1, len(projects))
		return projects[0]
	}
	p.plan([]command.ProjectContext{target("unit")})
	Equals(t, 1, len(p.locks.status.Projects))

	_, _, err := p.runner.doPlan(target("template"))
	ErrContains(t, "template or is skipped", err)
}

func TestTerragruntRefusesOtherCommandsAndArguments(t *testing.T) {
	p := newTGPull(t)
	p.push(map[string]string{"unit/terragrunt.hcl": ""})
	project := p.autoplan()[0]
	_, err := p.runner.ImportStepRunner.Run(project, nil, p.root, nil)
	ErrContains(t, `Terragrunt does not support "import"`, err)
	project.CommentArgs = []string{"-target=x"}
	_, err = p.runner.PlanStepRunner.Run(project, nil, p.root, nil)
	ErrContains(t, "extra arguments", err)
	Equals(t, 0, len(p.cli.Commands))
}

func TestTerragruntJobLog(t *testing.T) {
	p := newTGPull(t)
	p.push(map[string]string{"unit/terragrunt.hcl": ""})
	projects := p.autoplan()
	p.plan(projects)
	Equals(t, 1, len(*p.jobs))
	Assert(t, strings.HasPrefix((*p.jobs)[0], "terragrunt 1.2.4, terraform 1.11.1\r\nunit (saved plan)"), "got %q", (*p.jobs)[0])
	projects[0].SuppressJobOutput = true
	p.plan(projects)
	Equals(t, 1, len(*p.jobs))
}

func TestTerragruntFollowsAutodiscoverMode(t *testing.T) {
	const listed = "projects:\n- dir: listed\n"
	for name, tc := range map[string]struct {
		atlantisYAML string
		want         []string
	}{
		"no config":                    {"", []string{"ignored", "listed", "other"}},
		"auto without projects":        {"version: 3\n", []string{"ignored", "listed", "other"}},
		"auto with projects":           {"version: 3\n" + listed, []string{"listed"}},
		"enabled with projects":        {"version: 3\nautodiscover: {mode: enabled}\n" + listed, []string{"ignored", "listed", "other"}},
		"enabled with an ignored path": {"version: 3\nautodiscover: {mode: enabled, ignore_paths: [ignored]}\n", []string{"listed", "other"}},
		"disabled":                     {"version: 3\nautodiscover: {mode: disabled}\n", []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newTGPull(t)
			if tc.atlantisYAML != "" {
				p.merged(map[string]string{"atlantis.yaml": tc.atlantisYAML})
			}
			p.push(map[string]string{"ignored/terragrunt.hcl": "", "listed/terragrunt.hcl": "", "other/terragrunt.hcl": ""})
			dirs := projectDirs(p.autoplan())
			slices.Sort(dirs)
			Equals(t, tc.want, dirs)
		})
	}
}

func TestTerragruntAutoplanLimit(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"units": {"one/terragrunt.hcl": "", "two/terragrunt.hcl": ""},
		"stack": {"live/terragrunt.stack.hcl": `unit "a" { path = "a" }
unit "b" { path = "b" }`},
	} {
		t.Run(name, func(t *testing.T) {
			p := newTGPull(t)
			p.push(files)
			p.stacks.AutoplanLimit = 1
			_, err := p.builder.BuildAutoplanCommands(p.ctx)
			ErrContains(t, "selected 2 units", err)
			p.stacks.AutoplanLimit = 2
			p.autoplan()
			Equals(t, 0, len(p.cli.Commands))
		})
	}
}

const alphaBetaStack = `unit "alpha" {
  source = "../units/alpha"
  path   = "alpha"
}
unit "beta" {
  source = "../units/beta"
  path   = "beta"
}`

const betaUnit = `dependency "alpha" {
  config_path = "../alpha"
  mock_outputs = { id = "fake" }
  mock_outputs_allowed_terraform_commands = ["plan"]
}`

// newStackPull has the files of a stack where beta depends on alpha.
func newStackPull(t *testing.T) (*tgPull, map[string]string) {
	p := newTGPull(t)
	p.cli.Generated = map[string]string{
		".terragrunt-stack/alpha/terragrunt.hcl": "",
		".terragrunt-stack/beta/terragrunt.hcl":  betaUnit,
	}
	p.cli.Dependencies[".terragrunt-stack/beta"] = []string{"../alpha"}
	return p, map[string]string{
		"live/terragrunt.stack.hcl":  alphaBetaStack,
		"units/alpha/terragrunt.hcl": "",
		"units/beta/terragrunt.hcl":  betaUnit,
	}
}

func TestTerragruntNewStackAppliesInOrder(t *testing.T) {
	p, files := newStackPull(t)
	p.push(files)
	projects := p.autoplan()
	Equals(t, []string{"live"}, projectDirs(projects))
	p.plan(projects)
	p.applyAll()
	Equals(t, []string{"live/.terragrunt-stack/alpha", "live/.terragrunt-stack/beta"}, p.cli.Applied)
}

func TestTerragruntStackMemberEditLeavesSiblingsAlone(t *testing.T) {
	p, files := newStackPull(t)
	p.merged(files)
	p.push(map[string]string{"units/alpha/terragrunt.hcl": "inputs = {}"})
	p.plan(p.autoplan())
	p.applyAll()
	Equals(t, []string{"live/.terragrunt-stack/alpha"}, p.cli.Applied)
	Assert(t, !strings.Contains(strings.Join(p.cli.Commands, "\n"), "beta"), "beta must stay out of every command")
}

// tgConftest is the conftest binary. It records the files it checks.
type tgConftest struct {
	t             *testing.T
	fail          string // Fail inputs that contain this text.
	files, inputs []string
}

func (*tgConftest) LookPath(string) (string, error) { return "conftest", nil }

func (c *tgConftest) CombinedOutput(args []string, _ map[string]string, _ string) (string, error) {
	for _, arg := range args {
		if filepath.Ext(arg) == ".json" {
			data, err := os.ReadFile(arg)
			Ok(c.t, err)
			c.files = append(c.files, arg)
			c.inputs = append(c.inputs, string(data))
			if c.fail != "" && strings.Contains(string(data), c.fail) {
				return "FAIL - denied\n1 test, 0 passed, 0 warnings, 1 failure, 0 exceptions", errors.New("exit status 1")
			}
		}
	}
	return "all checks passed", nil
}

type tgPolicyStep struct{ conftest *tgConftest }

func (s tgPolicyStep) Run(ctx command.ProjectContext, extraArgs []string, path string, env map[string]string) (string, error) {
	workflow := policy.ConfTestExecutorWorkflow{SourceResolver: &policy.LocalSourceResolver{}, Exec: s.conftest}
	return workflow.Run(ctx, "conftest", env, path, extraArgs)
}

func TestTerragruntPolicyChecksEveryStackMember(t *testing.T) {
	p, files := newStackPull(t)
	p.push(files)
	project := p.autoplan()[0]
	project.PolicySets.PolicySets = []valid.PolicySet{{Name: "required", Path: "policies", PolicyItemRegex: valid.DefaultPolicyItemRegex}}
	p.plan([]command.ProjectContext{project})

	conftest := &tgConftest{t: t}
	step, ok := p.runner.PolicyCheckStepRunner.(*stackStepRunner)
	Assert(t, ok, "the policy check must be wrapped")
	step.StepRunner = tgPolicyStep{conftest}
	project.CommandName = command.PolicyCheck
	project.Steps = []valid.Step{{StepName: "show"}, {StepName: "policy_check"}}
	result, _, err := p.runner.doPolicyCheck(project)
	Ok(t, err)
	Equals(t, 1, len(result.PolicySetResults))
	Equals(t, true, result.PolicySetResults[0].Passed)

	// One failing unit fails the set, even if a later unit passes.
	step.StepRunner = tgPolicyStep{&tgConftest{t: t, fail: "alpha"}}
	result, _, err = p.runner.doPolicyCheck(project)
	Ok(t, err)
	Equals(t, 1, len(result.PolicySetResults))
	Equals(t, false, result.PolicySetResults[0].Passed)
	Assert(t, strings.Contains(result.PolicySetResults[0].PolicyOutput, "FAIL - denied"), "got %q", result.PolicySetResults[0].PolicyOutput)
	Equals(t, []string{
		`{"format_version":"1.0","planned_values":{},"label":"live/.terragrunt-stack/alpha"}`,
		`{"format_version":"1.0","planned_values":{},"label":"live/.terragrunt-stack/beta"}`,
	}, conftest.inputs)
	for _, file := range conftest.files {
		_, err := os.Stat(file)
		Assert(t, os.IsNotExist(err), "policy input %q left on disk", file)
	}
}

// runRecorder is a custom run step that keeps the context it received.
type runRecorder struct{ ctx command.ProjectContext }

func (r *runRecorder) Run(ctx command.ProjectContext, _ *valid.CommandShell, _, _ string, _ map[string]string, _ bool, _ []valid.PostProcessRunOutputOption, _ []*regexp.Regexp) (string, error) {
	r.ctx = ctx
	return "", nil
}

func TestTerragruntKeepsRemoteApplyLinksForTerraform(t *testing.T) {
	p := newTGPull(t)
	p.merged(map[string]string{"plain/main.tf": ""})
	step, ok := p.runner.ApplyStepRunner.(*stackStepRunner)
	Assert(t, ok, "the apply step must be wrapped")
	step.StepRunner = &runtime.ApplyStepRunner{}
	recorder := &runRecorder{}
	p.runner.RunStepRunner, p.runner.ApplyPlanValidator = recorder, nil
	_, _, failure, err := p.runner.doApply(command.ProjectContext{
		CommandName: command.Apply, Log: p.ctx.Log, Pull: p.ctx.Pull, HeadRepo: p.ctx.HeadRepo,
		RepoRelDir: "plain", Workspace: DefaultWorkspace, Steps: []valid.Step{{StepName: "run"}},
	})
	Ok(t, err)
	Equals(t, "", failure)
	Assert(t, recorder.ctx.RemoteApplyRunURL != nil, "a Terraform Cloud apply must be able to report its run URL")
}
