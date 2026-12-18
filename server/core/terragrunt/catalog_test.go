// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package terragrunt_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	tg "github.com/runatlantis/atlantis/server/core/terragrunt"
	. "github.com/runatlantis/atlantis/testing"
)

func fixture(t testing.TB, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, body := range files {
		file := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func dirs(units []tg.Unit) []string {
	paths := make([]string, len(units))
	for n, u := range units {
		paths[n] = u.Dir
	}
	return paths
}

func TestExplicitStackSelection(t *testing.T) {
	dir := fixture(t, map[string]string{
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
	idx, err := tg.NewCatalog(0).Index(t.Context(), dir)
	Ok(t, err)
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
	dir := fixture(t, map[string]string{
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
	Ok(t, os.Symlink(filepath.Join(dir, "net"), filepath.Join(dir, "symlink")))
	idx, err := tg.NewCatalog(0).Index(t.Context(), dir)
	Ok(t, err)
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
	all, err := idx.Target(".")
	Ok(t, err)
	Equals(t, []string{"_real", "net", "db", "app"}, dirs(all))
	app, err := idx.Target("app")
	Ok(t, err)
	Equals(t, 2, app[0].Group)
	Equals(t, "opentofu", app[0].Engine)
	Equals(t, "1.11.3", app[0].EngineVersion)
	Equals(t, []string{"db"}, app[0].Dependencies)
	app[0].Dependencies[0] = "tamper"
	again, err := idx.Select([]string{"tags.json"}, false)
	Ok(t, err)
	Equals(t, []string{"db"}, again[0].Dependencies)
	Equals(t, []string{"reads tags.json"}, again[0].Reasons)
}

func TestCatalogUnitFiles(t *testing.T) {
	root := fixture(t, map[string]string{
		"terragrunt.hcl": "",
		"app/terragrunt.hcl": `locals {
  policy = mark_as_read("../shared/policy.json")
  extra_atlantis_dependencies = ["../shared/*.tmpl", "../shared/legacy.json"]
}`,
		"other/terragrunt.hcl": `locals {
  rules = file("../shared/policy.json")
  tags  = mark_as_read("../app/tags.yml")
}`,
		"app/sub/terragrunt.hcl": "",
		"stack/terragrunt.stack.hcl": `unit "worker" {
  source = "../templates/worker"
  path = "worker"
}`,
		"templates/worker/terragrunt.hcl": "",
		"skip/terragrunt.hcl":             `locals { atlantis_skip = true }`,
	})
	idx, err := tg.NewCatalog(0).Index(t.Context(), root)
	Ok(t, err)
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
	} {
		t.Run(file, func(t *testing.T) {
			got, err := idx.Select([]string{file, file}, false)
			Ok(t, err)
			Equals(t, want, dirs(got))
		})
	}
}

func TestCatalogStacks(t *testing.T) {
	root := fixture(t, map[string]string{
		"env/dev/terragrunt.stack.hcl":       `stack "sub" {source=find_in_parent_folders("templates/sub")}`,
		"env/prod/terragrunt.stack.hcl":      `stack "sub" {source=find_in_parent_folders("templates/sub")}`,
		"templates/sub/terragrunt.stack.hcl": `unit "worker" {source="../worker"}`,
		"templates/worker/terragrunt.hcl":    "",
	})
	idx, err := tg.NewCatalog(0).Index(t.Context(), root)
	Ok(t, err)
	units, err := idx.Select([]string{"templates/sub/terragrunt.stack.hcl", "templates/worker/terragrunt.hcl"}, false)
	Ok(t, err)
	Equals(t, []string{"env/dev", "env/prod"}, dirs(units))
	Equals(t, "env/dev", units[0].Stack)
	group, err := idx.Target("env")
	Ok(t, err)
	Equals(t, dirs(units), dirs(group))
	for _, name := range []string{"templates/worker", "templates/sub"} {
		Assert(t, idx.Owns(name), "templates must remain owned")
		excluded, err := idx.Target(name)
		Ok(t, err)
		Equals(t, 0, len(excluded))
	}
}

func TestCatalogParents(t *testing.T) {
	root := fixture(t, map[string]string{
		"shared.hcl":                  `dependency "network" {config_path="../network"}`,
		"prod/network/terragrunt.hcl": "",
		"prod/db/terragrunt.hcl":      `include {path=find_in_parent_folders("shared.hcl")}`,
		"dev/network/terragrunt.hcl":  "",
		"dev/db/terragrunt.hcl":       `include {path=find_in_parent_folders("shared.hcl")}`,
		"dev/shared.hcl":              "",
	})
	idx, err := tg.NewCatalog(0).Index(t.Context(), root)
	Ok(t, err)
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
	root := fixture(t, map[string]string{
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
	idx, err := tg.NewCatalog(0).Index(t.Context(), root)
	Ok(t, err)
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
	root := fixture(t, map[string]string{
		"bad/terragrunt.hcl":     "locals {",
		"a/terragrunt.hcl":       `dependency "b" {config_path="../b"}`,
		"b/terragrunt.hcl":       `dependency "a" {config_path="../a"}`,
		"dynamic/terragrunt.hcl": `locals {tags=file(get_env("INPUT"))}`,
	})
	idx, err := tg.NewCatalog(0).Index(t.Context(), root)
	Ok(t, err)
	for _, p := range []string{"bad", "a", "b", "../unsafe"} {
		_, err = idx.Target(p)
		Assert(t, err != nil, "expected invalid target %q", p)
	}
	selected, err := idx.Target("dynamic")
	Ok(t, err)
	Equals(t, []string{"file in dynamic/terragrunt.hcl"}, selected[0].Unresolved)
}

func TestBaseFile(t *testing.T) {
	const old = `unit "alpha" { path = "alpha" }`
	const file = "live/terragrunt.stack.hcl"
	root := fixture(t, map[string]string{file: old, "live/net/terragrunt.hcl": ""})
	for _, args := range [][]string{{"init", "-q"}, {"add", "live"}, {"-c", "user.name=Fixture", "-c", "user.email=test@example.invalid", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "base", "--no-gpg-sign"}, {"update-ref", "refs/remotes/origin/test/main", "HEAD"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		Ok(t, cmd.Run())
	}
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

func TestCatalogCache(t *testing.T) {
	root := fixture(t, map[string]string{
		"app/terragrunt.hcl":   `include {path=find_in_parent_folders("shared.hcl")}`,
		"shared.hcl":           `locals { policy = mark_as_read("../policy.json") }`,
		"other/terragrunt.hcl": "",
	})
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	git("init", "-q")
	git("add", "app", "shared.hcl")
	// Set HEAD to a tree directly in this disposable fixture.
	tree := exec.Command("git", "write-tree")
	tree.Dir = root
	id, err := tree.Output()
	Ok(t, err)
	Ok(t, os.WriteFile(filepath.Join(root, ".git", "HEAD"), id, 0600))
	cache := tg.NewCatalog(1 << 20)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			idx, e := cache.Index(t.Context(), root)
			if e != nil {
				t.Error(e)
				return
			}
			if !idx.Owns("app") || idx.Owns("other") {
				t.Error("wrong tracked units")
			}
		})
	}
	wg.Wait()
	overlay, err := cache.IndexWithUntracked(t.Context(), root, []string{"other/terragrunt.hcl"})
	Ok(t, err)
	Assert(t, overlay.Owns("other"), "missing overlay")
	idx, err := cache.Index(t.Context(), root)
	Ok(t, err)
	Assert(t, !idx.Owns("other"), "untracked file leaked into cache")
	for _, file := range []string{"policy.json", "app/new.json"} {
		selected, err := idx.Select([]string{file}, false)
		Ok(t, err)
		Equals(t, []string{"app"}, dirs(selected))
	}
	git("add", "other")
	tree = exec.Command("git", "write-tree")
	tree.Dir = root
	id, err = tree.Output()
	Ok(t, err)
	Ok(t, os.WriteFile(filepath.Join(root, ".git", "HEAD"), id, 0600))
	next, err := cache.Index(t.Context(), root)
	Ok(t, err)
	Assert(t, next.Owns("other") && !idx.Owns("other"), "new tree reused stale index")
	for index, want := range map[*tg.Index][]string{idx: {}, next: {"other"}} {
		selected, err := index.Select([]string{"other/policy.json"}, false)
		Ok(t, err)
		Equals(t, want, dirs(selected))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = cache.Index(ctx, root)
	Assert(t, errors.Is(err, context.Canceled), "missing cancellation")
}

func TestCatalogSnapshot(t *testing.T) {
	repo := os.Getenv("ATLANTIS_TEST_TG_REPO")
	if repo == "" {
		t.Skip("requires a local Git snapshot and expected targets")
	}
	cache := tg.NewCatalog(256 << 20)
	idx, err := cache.Index(t.Context(), repo)
	Ok(t, err)
	for _, key := range []string{"DIRECT", "TEMPLATE", "SHARED"} {
		file := os.Getenv("ATLANTIS_TEST_TG_" + key)
		want := os.Getenv("ATLANTIS_TEST_TG_" + key + "_EXPECT")
		if file == "" || want == "" {
			t.Fatalf("missing %s fixture", key)
		}
		found, err := idx.Select([]string{file}, false)
		Ok(t, err)
		if key == "SHARED" {
			count, err := strconv.Atoi(want)
			Ok(t, err)
			Equals(t, count, len(found))
		} else {
			Equals(t, strings.Split(want, ","), dirs(found))
		}
		if key == "TEMPLATE" {
			Assert(t, !slices.Contains(dirs(found), path.Dir(file)) && found[0].Stack != "", "template leaked")
		}
	}
}

func BenchmarkCatalog(b *testing.B) {
	repo := os.Getenv("ATLANTIS_TEST_TG_REPO")
	file := os.Getenv("ATLANTIS_TEST_TG_DIRECT")
	want := strings.Split(os.Getenv("ATLANTIS_TEST_TG_DIRECT_EXPECT"), ",")
	if repo == "" {
		inputs := map[string]string{"root.hcl": ""}
		for n := range 1000 {
			inputs[strconv.Itoa(n)+"/terragrunt.hcl"] = `include {path=find_in_parent_folders("root.hcl")}`
		}
		repo = fixture(b, inputs)
		file = "42/terragrunt.hcl"
		want = []string{"42"}
	}
	for _, mode := range []string{"cold", "repeat"} {
		b.Run(mode, func(b *testing.B) {
			cache := tg.NewCatalog(256 << 20)
			if _, err := cache.Index(b.Context(), repo); err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				if mode == "cold" {
					cache = tg.NewCatalog(256 << 20)
				}
				idx, err := cache.Index(b.Context(), repo)
				if err != nil {
					b.Fatal(err)
				}
				units, err := idx.Select([]string{file}, false)
				if err != nil || !slices.Equal(dirs(units), want) {
					b.Fatal("unexpected selection", err)
				}
			}
		})
	}
}
