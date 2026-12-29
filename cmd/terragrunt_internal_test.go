// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	. "github.com/runatlantis/atlantis/testing"
)

func TestTerragruntRejectsInvalidSettings(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	Ok(t, os.WriteFile(file, []byte("terragrunt-provider-cache: false\n"), 0600))
	for _, tc := range []struct {
		name, setting string
		args          []string
	}{
		{"flag", "terragrunt-bootstrap", []string{"--terragrunt-bootstrap=false"}},
		{"environment", "terragrunt-autoplan-limit", []string{}},
		{"yaml", "terragrunt-provider-cache", []string{"--config", file}},
		{"zero limit", "terragrunt-autoplan-limit", []string{"--experiments=terragrunt", "--terragrunt-autoplan-limit=0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "environment" {
				t.Setenv("ATLANTIS_TERRAGRUNT_AUTOPLAN_LIMIT", "100")
			}
			c := setupWithDefaults(map[string]any{}, t)
			c.SetArgs(tc.args)
			err := c.Execute()
			ErrContains(t, tc.setting, err)
			ErrContains(t, "docs/experiments", err)
		})
	}
}

func TestTerragruntDefaults(t *testing.T) {
	c := setupWithDefaults(map[string]any{ExperimentsFlag: "terragrunt"}, t)
	Ok(t, c.Execute())
	Equals(t, true, passedConfig.TerragruntBootstrap)
	Equals(t, true, passedConfig.TerragruntProviderCache)
	Equals(t, false, passedConfig.TerragruntCascade)
	Equals(t, 100, passedConfig.TerragruntAutoplanLimit)
}

func TestTerragruntEnvironmentSettings(t *testing.T) {
	t.Setenv("ATLANTIS_EXPERIMENTS", "terragrunt")
	t.Setenv("ATLANTIS_TERRAGRUNT_AUTOPLAN_LIMIT", "42")
	t.Setenv("ATLANTIS_TERRAGRUNT_BOOTSTRAP", "false")
	t.Setenv("ATLANTIS_TERRAGRUNT_PROVIDER_CACHE", "false")
	t.Setenv("ATLANTIS_TERRAGRUNT_CASCADE_DEPENDENCIES", "true")
	c := setupWithDefaults(map[string]any{}, t)
	c.SetArgs([]string{})
	Ok(t, c.Execute())
	Equals(t, false, passedConfig.TerragruntBootstrap)
	Equals(t, false, passedConfig.TerragruntProviderCache)
	Equals(t, true, passedConfig.TerragruntCascade)
	Equals(t, 42, passedConfig.TerragruntAutoplanLimit)
}
