// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runatlantis/atlantis/server/core/terragrunt/tools"
	. "github.com/runatlantis/atlantis/testing"
)

func TestResolve(t *testing.T) {
	for _, tc := range []struct {
		name, engineHint, versionHint string
		files                         map[string]string
		want                          tools.Selection
		fail                          string
	}{
		{
			name: "defaults",
			want: tools.Selection{Terragrunt: "1.2.4", Engine: "terraform", EngineVersion: "1.11.1"},
		},
		{
			name: "independent nearest pins",
			files: map[string]string{
				".tool-versions":         "terraform 1.12.0\nterragrunt v1.1.6 # test\n",
				"live/mise.toml":         "[tools]\nopentofu = { version = '1.10.1' }\n[env]\nHOOK = 'ignored'",
				"live/db/terragrunt.hcl": "locals { unused = run_cmd(\"false\") }",
			},
			want: tools.Selection{Terragrunt: "1.1.6", Engine: "opentofu", EngineVersion: "1.10.1"},
		},
		{
			name: "intersect included constraints",
			files: map[string]string{
				"root.hcl":               "terragrunt_version_constraint = \"< 1.2.0\"",
				"live/db/terragrunt.hcl": "include \"root\" { path = find_in_parent_folders(\"root.hcl\") }\nterragrunt_version_constraint = \">= 1.1.0\"\nterraform_binary = \"tofu\"",
			},
			want: tools.Selection{Terragrunt: "1.1.6", Engine: "opentofu"},
		},
		{
			name:  "version alone does not select distribution",
			files: map[string]string{"live/db/terragrunt.hcl": "locals { atlantis_terraform_version = \"1.10.2\" }\nterragrunt_version_constraint = get_env(\"TG_CONSTRAINT\")"},
			want:  tools.Selection{Terragrunt: "1.2.4", Engine: "terraform", EngineVersion: "1.10.2"},
		},
		{
			name:       "catalog hints",
			engineHint: "opentofu", versionHint: "1.10.2",
			files: map[string]string{"live/db/terragrunt.hcl": "terragrunt_version_constraint = \"= 1.2.2\""},
			want:  tools.Selection{Terragrunt: "1.2.2", Engine: "opentofu", EngineVersion: "1.10.2"},
		},
		{
			name:       "conflicting engine",
			engineHint: "tofu",
			files:      map[string]string{".terraform-version": "1.11.0"},
			fail:       "conflicting",
		},
		{
			name:  "conflicting versions",
			files: map[string]string{".tofu-version": "1.11.0", ".tool-versions": "opentofu 1.10.1"},
			fail:  "conflicting",
		},
		{
			name:  "unsupported major",
			files: map[string]string{".terragrunt-version": "0.99.0"},
			fail:  "supported range",
		},
		{
			name:  "untrusted binary path",
			files: map[string]string{"live/db/terragrunt.hcl": "terraform_binary = \"./terraform\""},
			fail:  "unsupported engine",
		},
		{
			name:  "dynamic mise pin",
			files: map[string]string{".mise.toml": "[tools]\nterragrunt = '{{ exec(command=1) }}'"},
			fail:  "exact stable",
		},
		{
			name:  "incompatible pin",
			files: map[string]string{".terragrunt-version": "1.2.0", "live/db/terragrunt.hcl": "terragrunt_version_constraint = \"> 1.2.0\""},
			fail:  "live/db/terragrunt.hcl > 1.2.0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			Ok(t, os.MkdirAll(filepath.Join(root, "live/db"), 0o700))
			for name, data := range tc.files {
				Ok(t, os.WriteFile(filepath.Join(root, name), []byte(data), 0o600))
			}
			got, err := tools.ResolveWithHints(root, "live/db", "", "terraform", "1.11.1", tc.engineHint, tc.versionHint)
			if tc.fail != "" {
				Assert(t, err != nil && strings.Contains(err.Error(), tc.fail), "got %v, want %q", err, tc.fail)
				return
			}
			Ok(t, err)
			Equals(t, tc.want, got)
		})
	}
}

func TestResolveRejectsEscapingPaths(t *testing.T) {
	root := t.TempDir()
	Ok(t, os.Symlink(filepath.Join(t.TempDir(), "pin"), filepath.Join(root, ".terragrunt-version")))
	for _, dir := range []string{"../outside", "."} {
		_, err := tools.Resolve(root, dir, "", "", "")
		Assert(t, err != nil, "accepted unsafe path for %s", dir)
	}
}
