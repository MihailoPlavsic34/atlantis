// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package terragrunt_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	tg "github.com/runatlantis/atlantis/server/core/stack/terragrunt"
	. "github.com/runatlantis/atlantis/testing"
)

// gitRepo commits files to a new repository.
func gitRepo(t testing.TB, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "init", "-q")
	commit(t, dir)
	return dir
}

func commit(t testing.TB, dir string) {
	t.Helper()
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-qm", "test", "--no-gpg-sign")
}

func git(t testing.TB, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "core.hooksPath=/dev/null"}, args...)...) // #nosec G204 -- tests pass fixed arguments.
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func index(t *testing.T, repo string) *tg.Index {
	t.Helper()
	idx, err := tg.NewCatalog().Index(t.Context(), repo)
	Ok(t, err)
	return idx
}

func dirs(units []tg.Unit) []string {
	paths := make([]string, len(units))
	for n, u := range units {
		paths[n] = u.Dir
	}
	return paths
}

func TestExplicitStackSelection(t *testing.T) {
	dir := gitRepo(t, map[string]string{
		"live/test/terragrunt.stack.hcl": `unit "a" {
 source = find_in_parent_folders("_units/a")
 path = "alpha"
}
unit "b" {
 source = "../../_units/b"
 path = "beta"
}`,
		"_units/a/terragrunt.hcl": `terraform {source="../../shared"}`,
		"_units/b/terragrunt.hcl": `terraform {source="../../shared"}`,
	})
	idx := index(t, dir)
	for _, test := range []struct {
		files, members []string
	}{
		{[]string{"_units/a/terragrunt.hcl"}, []string{".terragrunt-stack/alpha"}},
		{[]string{"_units/a/policy.json"}, []string{".terragrunt-stack/alpha"}},
		{[]string{"_units/b/inputs.tfvars"}, []string{".terragrunt-stack/beta"}},
		{[]string{"_units/a/terragrunt.hcl", "shared/main.tf"}, nil},
		{[]string{"_units/a/terragrunt.hcl", "live/test/terragrunt.stack.hcl"}, nil},
		{[]string{"_units/a/terragrunt.hcl", "_units/b/terragrunt.hcl"}, nil},
	} {
		units, err := idx.Select(test.files, false)
		Ok(t, err)
		Equals(t, []string{"live/test"}, dirs(units))
		Equals(t, test.members, units[0].Members)
	}
}

func TestCatalogSelection(t *testing.T) {
	dir := gitRepo(t, map[string]string{
		"net/terragrunt.hcl":    `terraform {source="../modules/net"}`,
		"hidden/terragrunt.hcl": `locals {atlantis_skip=true}`,
		"db/terragrunt.hcl": `
 dependency "network" {config_path="../net"}
 dependencies {paths=["../hidden"]}
 `,
		"app/terragrunt.hcl": `
 include "common" {path=find_in_parent_folders("shared.hcl")}
 locals {
  vars=read_terragrunt_config(find_in_parent_folders("versions.hcl"))
  atlantis_terraform_version=local.vars.locals.engine
  extra_atlantis_dependencies=["../rules/**/*.yaml"]
 }
 terraform_binary = "tofu"
 dependency "database" {config_path="../db/terragrunt.hcl"}
 `,
		"shared.hcl": `locals {tags=file("tags.json")}`,
		"versions.hcl": `locals {
 engine="1.11.3"
 unrelated=run_cmd("do-not-run")
 }`,
		"vendor/ignored/terragrunt.hcl":            "",
		"cache/.terragrunt-cache/terragrunt.hcl":   "",
		"ignored/.terragrunt-stack/terragrunt.hcl": "",
		"_real/terragrunt.hcl":                     "",
	})
	Ok(t, os.Symlink("net", filepath.Join(dir, "symlink")))
	commit(t, dir)
	idx := index(t, dir)
	Assert(t, idx.Owns("hidden"), "skipped unit must remain owned")
	for _, test := range []struct {
		changed string
		cascade bool
		want    []string
	}{
		{"net/terragrunt.hcl", false, []string{"net", "db"}},
		{"net/terragrunt.hcl", true, []string{"net", "db", "app"}},
		{"hidden/terragrunt.hcl", false, []string{"db"}},
		{"net/inputs.tfvars", false, []string{"net"}},
		{"net/README.md", false, []string{"net"}},
		{"deleted/terragrunt.hcl", false, []string{}},
		{"rules/qa/config.yaml", false, []string{"app"}},
		{"tags.json", false, []string{"app"}},
		{"shared.hcl", false, []string{"app"}},
		{"modules/net/sub/file.txt", false, []string{"net"}},
		{"versions.hcl", false, []string{"app"}},
	} {
		t.Run(test.changed, func(t *testing.T) {
			units, e := idx.Select([]string{test.changed, test.changed}, test.cascade)
			Ok(t, e)
			Equals(t, test.want, dirs(units))
		})
	}
	all, err := idx.All()
	Ok(t, err)
	Equals(t, []string{"_real", "net", "db", "app"}, dirs(all))
	app, err := idx.Find("app")
	Ok(t, err)
	Equals(t, 2, app.Group)
	Equals(t, "opentofu", app.Engine)
	Equals(t, "1.11.3", app.EngineVersion)
	Equals(t, []string{"db"}, app.Dependencies)
	app.Dependencies[0] = "tamper"
	again, err := idx.Select([]string{"tags.json"}, false)
	Ok(t, err)
	Equals(t, []string{"db"}, again[0].Dependencies)
	Equals(t, []string{"reads tags.json"}, again[0].Reasons)
}

func TestCatalogUnitFiles(t *testing.T) {
	root := gitRepo(t, map[string]string{
		"terragrunt.hcl": "",
		"app/terragrunt.hcl": `locals {
  policy = mark_as_read("../shared/policy.json")
  extra_atlantis_dependencies = ["../shared/*.tmpl", "../shared/legacy.json"]
}`,
		"other/terragrunt.hcl": `locals {
  rules = file("../shared/policy.json")
  tags  = mark_as_read("../app/tags.yml")
}`,
		"app/sub/terragrunt.hcl":        "",
		"pins/.tofu-version":            "1.10.0",
		"pins/.config/mise/config.toml": "",
		"pins/unit/terragrunt.hcl":      "",
		"stack/terragrunt.stack.hcl": `unit "worker" {
  source = "../templates/worker"
  path = "worker"
}`,
		"templates/worker/terragrunt.hcl": "",
		"skip/terragrunt.hcl":             `locals { atlantis_skip = true }`,
	})
	idx := index(t, root)
	for file, want := range map[string][]string{
		"app/policy.json":                       {"app"},
		"app/script":                            {"app"},
		"app/tags.yml":                          {"app", "other"},
		"app/sub/script.js":                     {"app/sub"},
		"app/unrelated/file.txt":                {},
		"app/.terraform/state.json":             {},
		"app/.terragrunt-cache/policy.json":     {},
		"shared/policy.json":                    {"app", "other"},
		"shared/legacy.json":                    {"app"},
		"shared/role.tmpl":                      {"app"},
		"shared/unknown.json":                   {},
		"README.md":                             {},
		"terragrunt.hcl":                        {"."},
		"stack/README.md":                       {},
		"stack/.terragrunt-stack/worker/script": {},
		"templates/worker/script":               {"stack"},
		"skip/script":                           {},
		"pins/.tofu-version":                    {"pins/unit"},
		"pins/.config/mise/config.toml":         {"pins/unit"},
	} {
		t.Run(file, func(t *testing.T) {
			got, err := idx.Select([]string{file, file}, false)
			Ok(t, err)
			Equals(t, want, dirs(got))
		})
	}
}

func TestCatalogStacks(t *testing.T) {
	root := gitRepo(t, map[string]string{
		"env/dev/terragrunt.stack.hcl":       `stack "sub" {source=find_in_parent_folders("templates/sub")}`,
		"env/prod/terragrunt.stack.hcl":      `stack "sub" {source=find_in_parent_folders("templates/sub")}`,
		"templates/sub/terragrunt.stack.hcl": `unit "worker" {source="../worker"}`,
		"templates/worker/terragrunt.hcl":    "",
	})
	idx := index(t, root)
	units, err := idx.Select([]string{"templates/sub/terragrunt.stack.hcl", "templates/worker/terragrunt.hcl"}, false)
	Ok(t, err)
	Equals(t, []string{"env/dev", "env/prod"}, dirs(units))
	Equals(t, "env/dev", units[0].Stack)
	for _, name := range []string{"templates/worker", "templates/sub"} {
		Assert(t, idx.Owns(name), "templates must remain owned")
		_, err := idx.Find(name)
		ErrContains(t, "template or is skipped", err)
	}
}

func TestCatalogParents(t *testing.T) {
	root := gitRepo(t, map[string]string{
		"shared.hcl":                  `dependency "network" {config_path="../network"}`,
		"prod/network/terragrunt.hcl": "",
		"prod/db/terragrunt.hcl":      `include {path=find_in_parent_folders("shared.hcl")}`,
		"dev/network/terragrunt.hcl":  "",
		"dev/db/terragrunt.hcl":       `include {path=find_in_parent_folders("shared.hcl")}`,
		"dev/shared.hcl":              "",
	})
	idx := index(t, root)
	for file, want := range map[string][]string{
		"prod/network/terragrunt.hcl": {"prod/network", "prod/db"},
		"dev/network/terragrunt.hcl":  {"dev/network"},
		"shared.hcl":                  {"prod/db"},
		"prod/shared.hcl":             {"prod/db"},
		"dev/shared.hcl":              {"dev/db"},
	} {
		units, err := idx.Select([]string{file}, false)
		Ok(t, err)
		Equals(t, want, dirs(units))
	}
}

func TestCatalogIncludedReads(t *testing.T) {
	root := gitRepo(t, map[string]string{
		"root.hcl": `locals {
  tags_path = "${get_terragrunt_dir()}/tags.yml"
  tags = try(yamldecode(file(local.tags_path)), {})
  script_input = mark_as_read("config.json")
  region = read_terragrunt_config(find_in_parent_folders("region.hcl"))
  shared = read_terragrunt_config(find_in_parent_folders("shared.hcl"))
}`,
		"shared.hcl":      `locals { data = file("${get_terragrunt_dir()}/data.json") }`,
		"dev/region.hcl":  "",
		"prod/region.hcl": "",
		"dev/app/terragrunt.hcl": `include "root" { path = find_in_parent_folders("root.hcl") }
locals { policy = mark_as_read("${get_terragrunt_dir()}/policy.json") }`,
		"prod/app/terragrunt.hcl": `include "root" { path = find_in_parent_folders("root.hcl") }
locals { extra_atlantis_dependencies = ["policy.json"] }`,
	})
	idx := index(t, root)
	for file, want := range map[string][]string{
		"dev/app/tags.yml":     {"dev/app"},
		"dev/app/config.json":  {"dev/app"},
		"config.json":          {},
		"prod/app/tags.yml":    {"prod/app"},
		"tags.yml":             {},
		"data.json":            {"dev/app", "prod/app"},
		"dev/region.hcl":       {"dev/app"},
		"prod/region.hcl":      {"prod/app"},
		"dev/app/policy.json":  {"dev/app"},
		"prod/app/policy.json": {"prod/app"},
	} {
		t.Run(file, func(t *testing.T) {
			units, err := idx.Select([]string{file}, false)
			Ok(t, err)
			Equals(t, want, dirs(units))
		})
	}
}

func TestCatalogUnresolved(t *testing.T) {
	root := gitRepo(t, map[string]string{
		"bad/terragrunt.hcl":     "locals {",
		"a/terragrunt.hcl":       `dependency "b" {config_path="../b"}`,
		"b/terragrunt.hcl":       `dependency "a" {config_path="../a"}`,
		"dynamic/terragrunt.hcl": `locals {tags=file(get_env("INPUT"))}`,
	})
	idx := index(t, root)
	for _, p := range []string{"bad", "a", "b"} {
		_, err := idx.Find(p)
		Assert(t, err != nil, "expected an error for %q", p)
	}
	selected, err := idx.Find("dynamic")
	Ok(t, err)
	Equals(t, []string{"file in dynamic/terragrunt.hcl"}, selected.Unresolved)
}

func TestBaseFile(t *testing.T) {
	const old = `unit "alpha" { path = "alpha" }`
	const file = "live/terragrunt.stack.hcl"
	root := gitRepo(t, map[string]string{file: old, "live/net/terragrunt.hcl": ""})
	git(t, root, "update-ref", "refs/remotes/origin/test/main", "HEAD")
	Ok(t, os.WriteFile(filepath.Join(root, file), []byte(`unit "beta" { path = "beta" }`), 0600))
	exists, data, err := tg.BaseFile(t.Context(), root, "test/main", file)
	Ok(t, err)
	Assert(t, exists, "missing base stack")
	Equals(t, old, string(data))
	exists, _, err = tg.BaseFile(t.Context(), root, "test/main", "live/net/terragrunt.hcl")
	Ok(t, err)
	Assert(t, exists, "empty tracked unit treated as new")
	exists, _, err = tg.BaseFile(t.Context(), root, "test/main", "live/db/terragrunt.hcl")
	Ok(t, err)
	Assert(t, !exists, "new unit treated as existing")
	_, _, err = tg.BaseFile(t.Context(), root, "missing", file)
	Assert(t, err != nil, "missing ref treated as new unit")
}

func TestIndexFollowsHead(t *testing.T) {
	repo := gitRepo(t, map[string]string{"app/terragrunt.hcl": ""})
	catalog := tg.NewCatalog()
	before, err := catalog.Index(t.Context(), repo)
	Ok(t, err)
	Ok(t, os.Mkdir(filepath.Join(repo, "other"), 0o700))
	Ok(t, os.WriteFile(filepath.Join(repo, "other/terragrunt.hcl"), nil, 0o600))

	overlay, err := catalog.IndexWithUntracked(t.Context(), repo, []string{"other/terragrunt.hcl"})
	Ok(t, err)
	Assert(t, overlay.Owns("other"), "the overlay must include the untracked unit")
	again, err := catalog.Index(t.Context(), repo)
	Ok(t, err)
	Assert(t, !again.Owns("other"), "an untracked unit must not reach the cache")

	commit(t, repo)
	after, err := catalog.Index(t.Context(), repo)
	Ok(t, err)
	Assert(t, after.Owns("other") && !before.Owns("other"), "a new commit needs a new index")
}

// Atlantis clones each pull request into its own directory.
func TestIndexIsSharedBetweenClones(t *testing.T) {
	first := gitRepo(t, map[string]string{"app/terragrunt.hcl": ""})
	second := filepath.Join(t.TempDir(), "clone")
	git(t, first, "clone", "-q", first, second)
	catalog := tg.NewCatalog()
	a, err := catalog.Index(t.Context(), first)
	Ok(t, err)
	b, err := catalog.Index(t.Context(), second)
	Ok(t, err)
	Assert(t, a == b, "clones of one commit must share an index")
}

func TestIndexConcurrentCallers(t *testing.T) {
	repo := gitRepo(t, map[string]string{"app/terragrunt.hcl": ""})
	catalog := tg.NewCatalog()
	var group sync.WaitGroup
	for range 10 {
		group.Go(func() {
			idx, err := catalog.Index(t.Context(), repo)
			if err != nil || !idx.Owns("app") {
				t.Errorf("unexpected index, error %v", err)
			}
		})
	}
	group.Wait()
}

func TestIndexCanceled(t *testing.T) {
	repo := gitRepo(t, map[string]string{"app/terragrunt.hcl": ""})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := tg.NewCatalog().Index(ctx, repo)
	Assert(t, errors.Is(err, context.Canceled), "got %v", err)
}

func BenchmarkIndex(b *testing.B) {
	files := map[string]string{"root.hcl": ""}
	for n := range 1000 {
		files[strconv.Itoa(n)+"/terragrunt.hcl"] = `include {path=find_in_parent_folders("root.hcl")}`
	}
	repo := gitRepo(b, files)
	b.Run("cold", func(b *testing.B) {
		for b.Loop() {
			if _, err := tg.NewCatalog().Index(b.Context(), repo); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("cached", func(b *testing.B) {
		catalog := tg.NewCatalog()
		for b.Loop() {
			if _, err := catalog.Index(b.Context(), repo); err != nil {
				b.Fatal(err)
			}
		}
	})
}
