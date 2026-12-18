// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package events

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/runatlantis/atlantis/server/core/config/valid"
	"github.com/runatlantis/atlantis/server/core/runtime"
	tg "github.com/runatlantis/atlantis/server/core/terragrunt"
	"github.com/runatlantis/atlantis/server/core/terragrunt/runner"
	"github.com/runatlantis/atlantis/server/core/terragrunt/tools"
	"github.com/runatlantis/atlantis/server/events/command"
	"github.com/runatlantis/atlantis/server/logging"
)

// Only remove recognized progress messages at column zero. A run --all can
// interleave multiple plans, warnings and output-only changes.
var terragruntProgress = regexp.MustCompile(`(?m)^(` +
	`Initializing (the backend|provider plugins)\.\.\.|` +
	`Successfully configured the backend "[^"\n]+"! (OpenTofu|Terraform) will automatically\nuse this backend unless the backend configuration changes\.|` +
	`- terraform\.io/builtin/terraform is built in to (OpenTofu|Terraform)|` +
	`(OpenTofu|Terraform) has been successfully initialized!|` +
	`[^\s:]+: Refreshing state\.\.\.( \[id=[^\n]*\])?|` +
	`(OpenTofu|Terraform) used the selected providers to generate the following execution\n` +
	`plan\. Resource actions are indicated with the following symbols:\n` +
	`(  [-+~/<=]+ [^\n]+\n)+\n(OpenTofu|Terraform) will perform the following actions:` +
	`)\n+`)

func terragruntPlanComment(output string) string {
	body := strings.ReplaceAll(output, "\r\n", "\n")
	if header, rest, ok := strings.Cut(body, "\n"); ok && strings.HasPrefix(header, "Terragrunt ") && strings.Contains(header, " · ") {
		body = rest
		if strings.HasPrefix(body, "Selected by ") {
			_, body, _ = strings.Cut(body, "\n")
		}
	}
	return terragruntProgress.ReplaceAllString(body, "")
}

// TerragruntService is nil unless enabled by the server operator.
type TerragruntService struct {
	BaseFile                                            func(context.Context, command.ProjectContext, string, string) (bool, []byte, error)
	Catalog                                             *tg.Catalog
	AutoplanLimit                                       int
	Cascade, ProviderCache, Bootstrap                   bool
	DefaultVersion, DefaultEngine, DefaultEngineVersion string
	Ensure                                              func(context.Context, string) (string, error)
	EngineBinary                                        func(logging.SimpleLogging, string, string) (string, string, error)
	exec                                                func(context.Context, string, string, []string, map[string]string) (string, string, error)
}

func (s *TerragruntService) config(run context.Context, project command.ProjectContext, root, dir string, env map[string]string) (runner.Config, error) {
	native := project.Terragrunt
	var cfg runner.Config
	defaultTG := s.DefaultVersion
	if defaultTG == "" {
		defaultTG = tools.DefaultTerragrunt
	}
	selection, err := tools.ResolveWithHints(root, project.RepoRelDir, defaultTG, s.DefaultEngine, s.DefaultEngineVersion, native.Engine, native.EngineVersion)
	if err != nil {
		return cfg, fmt.Errorf("resolving Terragrunt tools for %q: %w", project.RepoRelDir, err)
	}
	binary, err := s.Ensure(run, selection.Terragrunt)
	if err != nil {
		return cfg, fmt.Errorf("installing Terragrunt %q: %w", selection.Terragrunt, err)
	}
	engine, actual, err := s.EngineBinary(project.Log, selection.Engine, selection.EngineVersion)
	if err != nil {
		return cfg, fmt.Errorf("resolving %s: %w", selection.Engine, err)
	}
	cfg = runner.Config{
		Members:     native.Members,
		PolicyCheck: len(project.PolicySets.PolicySets) > 0,
		Binary:      binary, EnginePath: engine, Engine: selection.Engine, EngineVersion: actual, Version: selection.Terragrunt,
		Dir: dir, RepoDir: root, Workspace: project.Workspace, Head: project.Pull.HeadCommit,
		Stack: native.Stack, Bootstrap: s.Bootstrap && (native.Stack || native.Connected), ProviderCache: s.ProviderCache,
		ExpectedHash: project.ExpectedPlanHash,
		Limit:        native.AutoplanLimit, Env: env, Exec: s.exec,
		ValidateMember: func(rel string) error {
			if native.Ignored.IsPathIgnored(rel) {
				return fmt.Errorf("ignoring excluded Terragrunt member %q", rel)
			}
			member := project
			member.RepoRelDir = rel
			_, err := filterProjectContextsByTeamAllowlist([]command.ProjectContext{member}, root, true)
			return err
		},
	}
	if cfg.Bootstrap && s.BaseFile != nil && project.Pull.Num > 0 && project.Pull.BaseBranch != "" {
		cfg.BaseFile = func(ctx context.Context, name string) (bool, []byte, error) {
			return s.BaseFile(ctx, project, root, name)
		}
	}
	return cfg, nil
}

func (p *DefaultProjectCommandRunner) runTerragrunt(ctx *command.ProjectContext, dir string, step valid.Step, env map[string]string) (string, error) {
	project := *ctx
	if p.Terragrunt == nil {
		return "", errors.New("native Terragrunt is disabled")
	}
	if len(project.CommentArgs) != 0 || len(step.ExtraArgs) != 0 {
		return "", errors.New("extra arguments are unsupported for native Terragrunt")
	}
	root, err := p.WorkingDir.GetWorkingDir(project.Pull.BaseRepo, project.Pull, project.Workspace)
	if err != nil {
		return "", err
	}
	run, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	cfg, err := p.Terragrunt.config(run, project, root, dir, env)
	if err != nil {
		return "", err
	}
	plan, err := safePlanFilePath(project, dir)
	if err != nil {
		return "", err
	}
	store := p.PlanStore
	if store == nil {
		store = &runtime.LocalPlanStore{}
	}
	switch step.StepName {
	case "plan":
		if err := runtime.EnsurePlanFileDir(project, dir); err != nil {
			return "", err
		}
		out, err := cfg.Plan(run, plan)
		if err != nil {
			return out, err
		}
		if err := store.Save(project, plan); err != nil {
			_ = os.Remove(plan)
			return "", fmt.Errorf("saving Terragrunt plan: %w", err)
		}
		header := fmt.Sprintf("Terragrunt %s · %s %s", cfg.Version, cfg.Engine, cfg.EngineVersion)
		if len(project.Terragrunt.Reasons) > 0 {
			header += "\nSelected by " + strings.Join(project.Terragrunt.Reasons, ", ")
		}
		return header + "\n" + out, nil
	case "apply":
		// doApply already restored and validated this exact artifact. Reloading
		// here would let a concurrent replacement bypass its recorded checksum.
		out, err := cfg.Apply(run, plan)
		if err != nil {
			return out, err
		}
		if err := store.Remove(project, plan); err != nil && !errors.Is(err, os.ErrNotExist) {
			return out, fmt.Errorf("removing consumed Terragrunt plan: %w", err)
		}
		return out, nil
	case "show":
		ctx.TerragruntPolicyInputs, err = cfg.Show(run, plan)
		return "", err
	default:
		return "", fmt.Errorf("unsupported Terragrunt step %q", step.StepName)
	}
}
