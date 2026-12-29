// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/runatlantis/atlantis/server/core/config/valid"
	"github.com/runatlantis/atlantis/server/core/runtime"
	"github.com/runatlantis/atlantis/server/core/stack"
	"github.com/runatlantis/atlantis/server/core/terraform/tfclient"
	"github.com/runatlantis/atlantis/server/events/command"
	"github.com/runatlantis/atlantis/server/events/models"
	"github.com/runatlantis/atlantis/server/logging"
)

// Stacks connects a stack.Provider to Atlantis. It wraps the existing project
// builder and step runners, so they do not know which tool runs a project.
type Stacks struct {
	Name          string // Shown to users, for example Terragrunt.
	Provider      stack.Provider
	AutoplanLimit int
	// BaseFile reads a file on the target branch. Nil turns previews off.
	BaseFile         func(ctx context.Context, log logging.SimpleLogging, pull models.PullRequest, repoDir, path string) (bool, []byte, error)
	WorkingDir       WorkingDir
	IncludeUntracked bool
	PlanStore        runtime.PlanStore
	Output           JobMessageSender
}

// Attach makes the builder and the runner use s.
func (s *Stacks) Attach(instrumented *InstrumentedProjectCommandBuilder, runner *DefaultProjectCommandRunner) error {
	builder, ok := instrumented.ProjectCommandBuilder.(*DefaultProjectCommandBuilder)
	if !ok {
		return fmt.Errorf("cannot attach %s to %T", s.Name, instrumented.ProjectCommandBuilder)
	}
	builder.Stacks = s
	// Without a clone there is nothing to search for units.
	builder.SkipCloneNoChanges = false
	builder.ProjectCommandContextBuilder = &stackContextBuilder{builder.ProjectCommandContextBuilder, s}

	for name, step := range map[string]*StepRunner{
		"init": &runner.InitStepRunner, "plan": &runner.PlanStepRunner, "show": &runner.ShowStepRunner,
		"policy_check": &runner.PolicyCheckStepRunner, "apply": &runner.ApplyStepRunner,
		"version": &runner.VersionStepRunner, "import": &runner.ImportStepRunner, "output": &runner.OutputStepRunner,
		"state_list": &runner.StateListStepRunner, "state_show": &runner.StateShowStepRunner, "state_rm": &runner.StateRmStepRunner,
	} {
		*step = &stackStepRunner{StepRunner: *step, name: name, stacks: s}
	}
	return nil
}

func (s *Stacks) checkout(ctx *command.Context, repoDir string) (stack.Checkout, error) {
	repo := stack.Checkout{Dir: repoDir}
	if !s.IncludeUntracked {
		return repo, nil
	}
	var err error
	repo.Untracked, err = s.WorkingDir.GetGitUntrackedFiles(ctx.Log, ctx.HeadRepo, ctx.Pull, DefaultWorkspace)
	return repo, err
}

// withStacks replaces discovered directories that the tool manages with the
// tool's own projects. It adds every project if all is set.
func (p *DefaultProjectCommandBuilder) withStacks(ctx *command.Context, repoDir string, repoCfg valid.RepoCfg, all bool, files []string, cfgs []valid.MergedProjectCfg) ([]valid.MergedProjectCfg, error) {
	if p.Stacks == nil || !p.autoDiscoverModeEnabled(ctx, repoCfg) {
		return cfgs, nil
	}
	repo, err := p.Stacks.checkout(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	var projects []stack.Project
	if all {
		projects, err = p.Stacks.Provider.All(context.Background(), repo)
	} else {
		projects, err = p.Stacks.Provider.Changed(context.Background(), repo, files)
	}
	if err != nil {
		return nil, err
	}
	configured := map[string]bool{}
	for _, project := range repoCfg.Projects {
		configured[filepath.Clean(project.Dir)] = true
	}
	var merged []valid.MergedProjectCfg
	for _, cfg := range cfgs {
		dir := filepath.Clean(cfg.RepoRelDir)
		if !configured[dir] {
			// An error also means that the tool manages the directory.
			if found, err := p.Stacks.Provider.Find(context.Background(), repo, dir); found != nil || err != nil {
				continue
			}
		}
		merged = append(merged, cfg)
	}
	for _, project := range projects {
		dir := filepath.Clean(project.Dir)
		if configured[dir] || p.isAutoDiscoverPathIgnored(ctx, repoCfg, dir) {
			continue
		}
		ctx.Log.Info("%s selected %q because of %s", p.Stacks.Name, dir, project.Reason)
		cfg := p.GlobalCfg.DefaultProjCfg(ctx.Log, ctx.Pull.BaseRepo.ID(), dir, DefaultWorkspace)
		cfg.Stack = &project
		merged = append(merged, cfg)
	}
	return merged, nil
}

// limit rejects an automatic plan that selects too many units. A stack can
// generate more units than discovery sees, so the rest of the budget is shared.
func (s *Stacks) limit(projects []command.ProjectContext) error {
	if s == nil {
		return nil
	}
	var plans []*stack.Project
	count := 0
	for _, project := range projects {
		if project.CommandName == command.Plan && project.Stack != nil {
			plans = append(plans, project.Stack)
			count += max(1, project.Stack.Units)
		}
	}
	if count > s.AutoplanLimit {
		return fmt.Errorf("automatic %s plan selected %d units, exceeding the limit of %d. Review the scope and run atlantis plan manually", s.Name, count, s.AutoplanLimit)
	}
	for _, project := range plans {
		project.Limit = max(1, project.Units) + (s.AutoplanLimit-count)/len(plans)
	}
	return nil
}

// stackContextBuilder marks the projects that the tool runs.
type stackContextBuilder struct {
	ProjectCommandContextBuilder
	stacks *Stacks
}

func (b *stackContextBuilder) BuildProjectContext(
	ctx *command.Context,
	cmdName command.Name,
	subCmdName string,
	prjCfg valid.MergedProjectCfg,
	commentFlags []string,
	repoDir string,
	automerge, parallelApply, parallelPlan, verbose, abortOnExecutionOrderFail bool,
	terraformClient tfclient.Client,
) []command.ProjectContext {
	project := b.stacks.project(ctx, prjCfg, repoDir)
	if project != nil {
		abortOnExecutionOrderFail = true
		if prjCfg.ExecutionOrderGroup == 0 {
			prjCfg.ExecutionOrderGroup = project.Order
		}
	}
	cmds := b.ProjectCommandContextBuilder.BuildProjectContext(ctx, cmdName, subCmdName, prjCfg, commentFlags, repoDir,
		automerge, parallelApply, parallelPlan, verbose, abortOnExecutionOrderFail, terraformClient)
	if project != nil {
		for i := range cmds {
			own := *project
			cmds[i].Stack = &own
		}
	}
	return cmds
}

// project returns nil if Atlantis runs the project itself. A custom workflow
// always does, because it already says how to run the tool.
func (s *Stacks) project(ctx *command.Context, cfg valid.MergedProjectCfg, repoDir string) *stack.Project {
	if cfg.Workflow.Name != "" && cfg.Workflow.Name != valid.DefaultWorkflowName {
		return nil
	}
	if cfg.Stack != nil {
		return cfg.Stack
	}
	repo, err := s.checkout(ctx, repoDir)
	if err != nil {
		return &stack.Project{Dir: cfg.RepoRelDir, Err: err}
	}
	project, err := s.Provider.Find(context.Background(), repo, cfg.RepoRelDir)
	if err != nil {
		return &stack.Project{Dir: cfg.RepoRelDir, Err: err}
	}
	return project
}

// stackStepRunner runs one built-in step with the tool if it manages the project.
type stackStepRunner struct {
	StepRunner
	name   string
	stacks *Stacks
}

// builtinStep returns the step runner that Attach wrapped, if any.
func builtinStep(r StepRunner) StepRunner {
	if wrapped, ok := r.(*stackStepRunner); ok {
		return wrapped.StepRunner
	}
	return r
}

func (r *stackStepRunner) Run(ctx command.ProjectContext, extraArgs []string, path string, envs map[string]string) (string, error) {
	switch {
	case ctx.Stack == nil:
		return r.StepRunner.Run(ctx, extraArgs, path, envs)
	case ctx.Stack.Err != nil:
		return "", ctx.Stack.Err
	case r.name == "init":
		return "", nil // The tool initializes each unit.
	case r.name == "policy_check":
		return r.policyCheck(ctx, extraArgs, path, envs)
	case r.name != "plan" && r.name != "show" && r.name != "apply":
		return "", fmt.Errorf("%s does not support %q for %q", r.stacks.Name, r.name, ctx.RepoRelDir)
	case len(extraArgs) > 0 || len(ctx.CommentArgs) > 0:
		return "", fmt.Errorf("%s does not support extra arguments for %q", r.stacks.Name, ctx.RepoRelDir)
	}
	return r.stacks.run(ctx, r.name, path, envs)
}

func (s *Stacks) run(ctx command.ProjectContext, step, path string, envs map[string]string) (string, error) {
	run, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	repoDir, err := s.WorkingDir.GetWorkingDir(ctx.Pull.BaseRepo, ctx.Pull, ctx.Workspace)
	if err != nil {
		return "", err
	}
	repo := stack.Checkout{Dir: repoDir}
	if s.BaseFile != nil && ctx.Pull.Num > 0 && ctx.Pull.BaseBranch != "" {
		repo.BaseFile = func(run context.Context, name string) (bool, []byte, error) {
			return s.BaseFile(run, ctx.Log, ctx.Pull, repoDir, name)
		}
	}
	tool, err := s.Provider.Open(run, repo, ctx.Stack, stack.Run{Workspace: ctx.Workspace, Env: envs, Log: ctx.Log})
	if err != nil {
		return "", err
	}
	planPath, err := safePlanFilePath(ctx, path)
	if err != nil {
		return "", err
	}
	runner := stack.Runner{
		Tool: tool, Project: ctx.RepoRelDir, Head: ctx.Pull.HeadCommit, Workspace: ctx.Workspace,
		Selected: ctx.Stack.Selected, Limit: ctx.Stack.Limit,
		PolicyCheck: len(ctx.PolicySets.PolicySets) > 0, ExpectedHash: ctx.ExpectedPlanHash,
		Authorize: func(unit string) error {
			member := ctx
			member.RepoRelDir = unit
			_, err := filterProjectContextsByTeamAllowlist([]command.ProjectContext{member}, repoDir, true)
			return err
		},
	}
	if step == "show" {
		ctx.Stack.PolicyInputs, err = runner.Show(run, planPath)
		return "", err
	}
	var out string
	if step == "plan" {
		out, err = s.plan(run, ctx, runner, path, planPath)
	} else {
		// The caller already loaded and checked this plan. Loading it again
		// would let a newer plan slip past that check.
		out, err = runner.Apply(run, planPath)
		if err == nil {
			if err = s.PlanStore.Remove(ctx, planPath); errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		}
	}
	s.log(ctx, tool.Version()+"\n"+out)
	return out, err
}

func (s *Stacks) plan(run context.Context, ctx command.ProjectContext, runner stack.Runner, path, planPath string) (string, error) {
	if err := runtime.EnsurePlanFileDir(ctx, path); err != nil {
		return "", err
	}
	out, err := runner.Plan(run, planPath)
	if err != nil {
		return out, err
	}
	if err := s.PlanStore.Save(ctx, planPath); err != nil {
		_ = os.Remove(planPath)
		return "", fmt.Errorf("saving plan: %w", err)
	}
	return out, nil
}

func (s *Stacks) log(ctx command.ProjectContext, text string) {
	if s.Output != nil && !ctx.SuppressJobOutput {
		s.Output.Send(ctx, normalizeJobLineEndings(strings.TrimRight(text, "\r\n"))+"\r\n", false)
	}
}

// policyCheck runs the normal policy check once for each unit and merges the
// results, so one failing unit fails the policy set.
func (r *stackStepRunner) policyCheck(ctx command.ProjectContext, extraArgs []string, path string, envs map[string]string) (string, error) {
	if len(ctx.Stack.PolicyInputs) == 0 {
		return "", errors.New("missing policy inputs")
	}
	input := filepath.Join(path, ctx.GetShowResultFileName())
	defer os.Remove(input)
	var merged []models.PolicySetResult
	var failures error
	for _, doc := range ctx.Stack.PolicyInputs {
		if err := os.WriteFile(input, []byte(doc), 0o600); err != nil {
			return "", err
		}
		out, err := r.StepRunner.Run(ctx, extraArgs, path, envs)
		failures = errors.Join(failures, err)
		if out == "" {
			continue
		}
		var results []models.PolicySetResult
		if err := json.Unmarshal([]byte(out), &results); err != nil {
			return out, errors.Join(failures, fmt.Errorf("reading policy results: %w", err))
		}
		if merged, err = mergePolicyResults(merged, results); err != nil {
			return out, errors.Join(failures, err)
		}
	}
	if merged == nil {
		return "", failures
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return "", err
	}
	err = os.WriteFile(filepath.Join(path, ctx.GetPolicyCheckResultFileName()), out, 0o600)
	return string(out), errors.Join(failures, err)
}

func mergePolicyResults(merged, results []models.PolicySetResult) ([]models.PolicySetResult, error) {
	if merged == nil {
		return results, nil
	}
	if len(merged) != len(results) {
		return nil, errors.New("policy sets changed during the policy check")
	}
	for i, next := range results {
		old := merged[i]
		both, err := models.NewPolicySetResult(old.PolicySetName, old.PolicyOutput+"\n"+next.PolicyOutput, old.Passed && next.Passed, old.ReqApprovalCount, old.PolicyItemRegex)
		if err != nil {
			return nil, err
		}
		merged[i] = *both
	}
	return merged, nil
}
