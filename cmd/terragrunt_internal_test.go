// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/runatlantis/atlantis/testing"
)

func TestTerragruntRejectsInvalidSettings(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	Ok(t, os.WriteFile(file, []byte("terragrunt-version: 1.2.4\n"), 0600))
	for _, tc := range []struct {
		name, setting string
		args          []string
	}{
		{"flag", "terragrunt-bootstrap", []string{"--terragrunt-bootstrap=false"}},
		{"environment", "terragrunt-autoplan-limit", []string{}},
		{"yaml", "terragrunt-version", []string{"--config", file}},
		{"invalid version", "terragrunt-version", []string{"--experiments=terragrunt", "--terragrunt-version=0.72.5"}},
		{"zero limit", "terragrunt-autoplan-limit", []string{"--experiments=terragrunt", "--terragrunt-autoplan-limit=0"}},
		{"unsafe mirror", "terragrunt-mirror", []string{"--experiments=terragrunt", "--terragrunt-mirror=http://example.org"}},
		{"mirror credentials", "terragrunt-mirror", []string{"--experiments=terragrunt", "--terragrunt-mirror=https://user:private@example.org"}},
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
			Assert(t, !strings.Contains(err.Error(), "private"), "mirror credentials leaked")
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

func TestTerragruntCompare(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"both", "new"} {
		Ok(t, os.Mkdir(filepath.Join(root, name), 0700))
		Ok(t, os.WriteFile(filepath.Join(root, name, "terragrunt.hcl"), nil, 0600))
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "test", "--no-gpg-sign"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		Ok(t, cmd.Run())
	}
	config := filepath.Join(root, "atlantis.yaml")
	Ok(t, os.WriteFile(config, []byte("version: 3\nprojects:\n- dir: both\n  workflow: custom\n- dir: old\n"), 0600))
	cmd := (&TerragruntCompareCmd{}).Init()
	cmd.SetArgs([]string{root, config})
	var out bytes.Buffer
	cmd.SetOut(&out)
	Ok(t, cmd.Execute())
	decoder := json.NewDecoder(&out)
	for _, want := range []struct {
		dir                    string
		configured, discovered bool
	}{
		{"both", true, true},
		{"new", false, true},
		{"old", true, false},
	} {
		var row comparison
		Ok(t, decoder.Decode(&row))
		Equals(t, want.dir, row.Dir)
		Equals(t, want.configured, len(row.Configured) > 0)
		Equals(t, want.discovered, row.Discovered != nil)
	}
}
