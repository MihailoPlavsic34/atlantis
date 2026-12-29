// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package tools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runatlantis/atlantis/server/core/stack/terragrunt/tools"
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
			want: tools.Selection{Engine: "terraform", EngineVersion: "1.11.1"},
		},
		{
			name: "nearest pin wins",
			files: map[string]string{
				".tool-versions":         "terraform 1.12.0 # test\nterragrunt latest\n",
				"live/mise.toml":         "[tools]\nopentofu = { version = '1.10.1' }\n[env]\nHOOK = 'ignored'",
				"live/db/terragrunt.hcl": "locals { unused = run_cmd(\"false\") }",
			},
			want: tools.Selection{Engine: "opentofu", EngineVersion: "1.10.1"},
		},
		{
			name: "included engine",
			files: map[string]string{
				"root.hcl":               "terraform_binary = \"tofu\"",
				"live/db/terragrunt.hcl": "include \"root\" { path = find_in_parent_folders(\"root.hcl\") }",
			},
			want: tools.Selection{Engine: "opentofu"},
		},
		{
			name:  "version alone does not select distribution",
			files: map[string]string{"live/db/terragrunt.hcl": "locals { atlantis_terraform_version = \"1.10.2\" }"},
			want:  tools.Selection{Engine: "terraform", EngineVersion: "1.10.2"},
		},
		{
			name:       "catalog hints",
			engineHint: "opentofu", versionHint: "1.10.2",
			want: tools.Selection{Engine: "opentofu", EngineVersion: "1.10.2"},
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
			name:  "untrusted binary path",
			files: map[string]string{"live/db/terragrunt.hcl": "terraform_binary = \"./terraform\""},
			fail:  "unsupported engine",
		},
		{
			name:  "dynamic mise pin",
			files: map[string]string{".mise.toml": "[tools]\nterraform = '{{ exec(command=1) }}'"},
			fail:  "exact stable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			Ok(t, os.MkdirAll(filepath.Join(root, "live/db"), 0o700))
			for name, data := range tc.files {
				Ok(t, os.WriteFile(filepath.Join(root, name), []byte(data), 0o600))
			}
			got, err := tools.Resolve(root, "live/db", "terraform", "1.11.1", tc.engineHint, tc.versionHint)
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
	Ok(t, os.Symlink(filepath.Join(t.TempDir(), "pin"), filepath.Join(root, ".terraform-version")))
	for _, dir := range []string{"../outside", "."} {
		_, err := tools.Resolve(root, dir, "", "", "", "")
		Assert(t, err != nil, "accepted unsafe path for %s", dir)
	}
}
