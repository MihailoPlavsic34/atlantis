// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package events

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/runatlantis/atlantis/server/core/config/valid"
	tg "github.com/runatlantis/atlantis/server/core/terragrunt"
	"github.com/runatlantis/atlantis/server/events/command"
)

type nativeProjects struct {
	index    *tg.Index
	projects []valid.MergedProjectCfg
}

func (n nativeProjects) owns(dir string) bool {
	return n.index != nil && n.index.Owns(filepath.ToSlash(dir))
}

func (p *DefaultProjectCommandBuilder) nativeEnabled(ctx *command.Context, cfg valid.RepoCfg) bool {
	if p.Terragrunt == nil {
		return false
	}
	mode := valid.AutoDiscoverMode(p.AutoDiscoverMode)
	if cfg.AutoDiscover != nil {
		mode = cfg.AutoDiscover.Mode
	}
	if global := p.GlobalCfg.RepoAutoDiscoverCfg(ctx.Pull.BaseRepo.ID()); global != nil {
		mode = global.Mode
	}
	return mode != valid.AutoDiscoverDisabledMode
}

func (p *DefaultProjectCommandBuilder) nativeIndex(ctx *command.Context, root string) (*tg.Index, error) {
	if p.IncludeGitUntrackedFiles {
		files, err := p.WorkingDir.GetGitUntrackedFiles(ctx.Log, ctx.HeadRepo, ctx.Pull, DefaultWorkspace)
		if err != nil {
			return nil, err
		}
		return p.Terragrunt.Catalog.IndexWithUntracked(context.Background(), root, files)
	}
	return p.Terragrunt.Catalog.Index(context.Background(), root)
}

func (p *DefaultProjectCommandBuilder) discoverTerragrunt(ctx *command.Context, root string, cfg valid.RepoCfg, changes []string, all bool) (nativeProjects, error) {
	var result nativeProjects
	if !p.nativeEnabled(ctx, cfg) {
		return result, nil
	}
	index, err := p.nativeIndex(ctx, root)
	if err != nil {
		return result, fmt.Errorf("indexing Terragrunt projects: %w", err)
	}
	result.index = index
	var units []tg.Unit
	if all {
		units, err = index.Target(".")
	} else {
		units, err = index.Select(changes, p.Terragrunt.Cascade)
	}
	if err != nil {
		return result, fmt.Errorf("selecting Terragrunt projects: %w", err)
	}
	result.projects = p.nativeConfigs(ctx, cfg, units, DefaultWorkspace)
	return result, nil
}

func (p *DefaultProjectCommandBuilder) nativeConfigs(ctx *command.Context, cfg valid.RepoCfg, units []tg.Unit, workspace string) []valid.MergedProjectCfg {
	explicit := make(map[string]bool, len(cfg.Projects))
	for _, c := range cfg.Projects {
		explicit[filepath.Clean(c.Dir)] = true
	}
	projects := make([]valid.MergedProjectCfg, 0, len(units))
	var ignored valid.AutoDiscover
	if cfg.AutoDiscover != nil {
		ignored = *cfg.AutoDiscover
	}
	if global := p.GlobalCfg.RepoAutoDiscoverCfg(ctx.Pull.BaseRepo.ID()); global != nil && global.IgnorePaths != nil {
		ignored = *global
	}
	for _, unit := range units {
		dir := filepath.Clean(unit.Dir)
		if explicit[dir] || p.isAutoDiscoverPathIgnored(ctx, cfg, dir) {
			continue
		}
		project := p.GlobalCfg.DefaultProjCfg(ctx.Log, ctx.Pull.BaseRepo.ID(), dir, workspace)
		if project.Workflow.Name == valid.DefaultWorkflowName || project.Workflow.Name == "" {
			project.Terragrunt = &valid.TerragruntProject{
				Members: unit.Members,
				Stack:   unit.Stack != "", Connected: unit.Connected, Engine: unit.Engine, EngineVersion: unit.EngineVersion,
				Reasons: unit.Reasons, Ignored: ignored, DeclaredUnits: unit.DeclaredUnits,
			}
			project.ExecutionOrderGroup = unit.Group
		}
		projects = append(projects, project)
	}
	return projects
}

func (p *DefaultProjectCommandBuilder) terragruntTargets(ctx *command.Context, root string, repo *valid.RepoCfg, fallback valid.MergedProjectCfg, cmd command.Name) ([]valid.MergedProjectCfg, error) {
	ordinary := []valid.MergedProjectCfg{fallback}
	var cfg valid.RepoCfg
	if repo != nil {
		cfg = *repo
	}
	if !p.nativeEnabled(ctx, cfg) {
		return ordinary, nil
	}
	dir := filepath.ToSlash(filepath.Clean(fallback.RepoRelDir))
	if !filepath.IsLocal(dir) || strings.Contains("/"+dir+"/", "/.terragrunt-stack/") || strings.Contains("/"+dir+"/", "/.terragrunt-cache/") {
		return nil, fmt.Errorf("invalid Terragrunt project path %q", dir)
	}
	index, err := p.nativeIndex(ctx, root)
	if err != nil {
		return nil, err
	}
	if !index.Owns(dir) && cmd != command.Plan && cmd != command.Apply {
		return ordinary, nil
	}
	units, err := index.Target(dir)
	if err != nil {
		return nil, err
	}
	if len(units) == 0 && !index.Owns(dir) {
		return ordinary, nil
	}
	if cmd != command.Plan && cmd != command.Apply && cmd != command.ApprovePolicies && cmd != command.PolicyCheck {
		return nil, fmt.Errorf("command %q is unsupported for native Terragrunt projects", cmd.String())
	}
	if index.Owns(dir) {
		// A direct unit target must never implicitly select its descendants.
		for _, u := range units {
			if u.Dir == dir {
				units = []tg.Unit{u}
				break
			}
		}
		if len(units) != 1 || units[0].Dir != dir {
			return nil, ErrIgnoredTargetedDir
		}
	}
	if p.RestrictFileList && !ctx.SkipPRModifiedFiles && !index.Owns(dir) {
		return nil, fmt.Errorf("target individual units when restrict-file-list is enabled")
	}
	projects := p.nativeConfigs(ctx, cfg, units, fallback.Workspace)
	if len(projects) == 0 {
		return nil, ErrIgnoredTargetedDir
	}
	return projects, nil
}

func (s *TerragruntService) limitAutoplan(projects []command.ProjectContext) error {
	count, stacks := 0, 0
	for _, project := range projects {
		if project.CommandName == command.Plan && project.Terragrunt != nil {
			count += max(1, project.Terragrunt.DeclaredUnits)
			if project.Terragrunt.Stack {
				stacks++
			}
		}
	}
	if count > s.AutoplanLimit {
		return fmt.Errorf("automatic Terragrunt plan selected %d units, exceeding the limit of %d. Review the scope and run atlantis plan manually", count, s.AutoplanLimit)
	}
	// Generated membership is available only after project authorization.
	// Divide the remaining budget so concurrent stacks cannot exceed the limit.
	if stacks > 0 {
		extra := (s.AutoplanLimit - count) / stacks
		for _, project := range projects {
			if project.Terragrunt != nil && project.Terragrunt.Stack {
				project.Terragrunt.AutoplanLimit = max(1, project.Terragrunt.DeclaredUnits) + extra
			}
		}
	}
	return nil
}
