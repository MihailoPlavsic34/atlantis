// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"

	"github.com/runatlantis/atlantis/server/core/stack/terragrunt"
	"github.com/runatlantis/atlantis/server/core/terraform/tfclient"
	"github.com/runatlantis/atlantis/server/events"
	"github.com/runatlantis/atlantis/server/events/models"
	"github.com/runatlantis/atlantis/server/events/vcs"
	"github.com/runatlantis/atlantis/server/logging"
)

// attachStacks does nothing unless the operator enabled a stack tool.
func attachStacks(builder *events.InstrumentedProjectCommandBuilder, runner *events.DefaultProjectCommandRunner, userConfig UserConfig, vcsClient vcs.Client, output events.JobMessageSender, terraformClient *tfclient.DefaultClient) error {
	if !slices.Contains(userConfig.Experiments, terragruntExperiment) {
		return nil
	}
	binary, err := exec.LookPath("terragrunt")
	if err != nil {
		return fmt.Errorf("the terragrunt experiment needs Terragrunt 1.x on PATH: %w", err)
	}
	if terraformClient == nil || terraformClient.DefaultVersion() == nil {
		return errors.New("the terragrunt experiment needs a configured Terraform or OpenTofu client")
	}
	engine := "terraform"
	if terraformClient.DefaultDistribution().BinName() == "tofu" {
		engine = "opentofu"
	}
	stacks := &events.Stacks{
		Name: "Terragrunt",
		Provider: &terragrunt.Provider{
			Catalog:              terragrunt.NewCatalog(),
			Cascade:              userConfig.TerragruntCascade,
			ProviderCache:        userConfig.TerragruntProviderCache,
			Binary:               binary,
			DefaultEngine:        engine,
			DefaultEngineVersion: terraformClient.DefaultVersion().String(),
			EngineBinary:         terraformClient.EngineBinary,
		},
		AutoplanLimit:    userConfig.TerragruntAutoplanLimit,
		WorkingDir:       runner.WorkingDir,
		IncludeUntracked: userConfig.IncludeGitUntrackedFiles,
		PlanStore:        runner.PlanStore,
		Output:           output,
	}
	if userConfig.TerragruntBootstrap {
		stacks.BaseFile = func(ctx context.Context, log logging.SimpleLogging, pull models.PullRequest, repoDir, path string) (bool, []byte, error) {
			if userConfig.CheckoutStrategy == "merge" {
				return terragrunt.BaseFile(ctx, repoDir, pull.BaseBranch, path)
			}
			if !vcsClient.SupportsSingleFileDownload(pull.BaseRepo) {
				return false, nil, errors.New("cannot compare with the target branch, use merge checkout")
			}
			return vcsClient.GetFileContent(log, pull.BaseRepo, pull.BaseBranch, path)
		}
	}
	return stacks.Attach(builder, runner)
}
