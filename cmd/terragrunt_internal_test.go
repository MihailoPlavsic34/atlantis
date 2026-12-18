// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/runatlantis/atlantis/testing"
)

func TestTerragruntNativeOptIn(t *testing.T) {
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

func TestTerragruntNativeSettings(t *testing.T) {
	t.Setenv("ATLANTIS_EXPERIMENTS", "terragrunt")
	for _, limit := range []string{"", "42", "0"} {
		t.Run("limit="+limit, func(t *testing.T) {
			t.Setenv("ATLANTIS_TERRAGRUNT_AUTOPLAN_LIMIT", limit)
			if limit == "42" {
				t.Setenv("ATLANTIS_TERRAGRUNT_BOOTSTRAP", "false")
				t.Setenv("ATLANTIS_TERRAGRUNT_PROVIDER_CACHE", "false")
				t.Setenv("ATLANTIS_TERRAGRUNT_CASCADE_DEPENDENCIES", "true")
			}
			c := setupWithDefaults(map[string]any{}, t)
			c.SetArgs([]string{})
			err := c.Execute()
			if limit == "0" {
				ErrContains(t, "terragrunt-autoplan-limit", err)
				return
			}
			Ok(t, err)
			Equals(t, []string{"terragrunt"}, passedConfig.Experiments)
			Equals(t, limit == "", passedConfig.TerragruntBootstrap)
			Equals(t, limit == "", passedConfig.TerragruntProviderCache)
			Equals(t, limit == "42", passedConfig.TerragruntCascade)
			Equals(t, 512, passedConfig.TerragruntCacheMaxMiB)
			want := 100
			if limit == "42" {
				want = 42
			}
			Equals(t, want, passedConfig.TerragruntAutoplanLimit)
		})
	}
}

func TestTerragruntNativeComparison(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"both", "new"} {
		Ok(t, os.Mkdir(filepath.Join(root, name), 0700))
		Ok(t, os.WriteFile(filepath.Join(root, name, "terragrunt.hcl"), nil, 0600))
	}
	config := filepath.Join(root, "atlantis.yaml")
	Ok(t, os.WriteFile(config, []byte("version: 3\nprojects:\n- dir: both\n  workflow: custom\n- dir: old\n"), 0600))
	cmd := (&TerragruntCompareCmd{}).Init()
	cmd.SetArgs([]string{root, config})
	var out bytes.Buffer
	cmd.SetOut(&out)
	Ok(t, cmd.Execute())
	decoder := json.NewDecoder(&out)
	for _, name := range []string{"both", "new", "old"} {
		var row comparison
		Ok(t, decoder.Decode(&row))
		Equals(t, name, row.Dir)
		Equals(t, name != "old", row.Discovered != nil)
		Equals(t, name != "new", len(row.Configured) > 0)
	}
}
