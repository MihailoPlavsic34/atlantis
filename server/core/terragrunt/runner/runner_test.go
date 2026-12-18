// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package runner_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/runatlantis/atlantis/server/core/terragrunt/runner"
	. "github.com/runatlantis/atlantis/testing"
)

type simulation struct {
	jsonDir                  string
	missingJSON, invalidJSON bool
	outputs                  string
	runner.Config
	file               string
	base               map[string]string
	baseErr            error
	apply              []string
	fail, extra        bool
	cache, disableAuto string
}

func setup(t *testing.T, paths ...string) *simulation {
	root := t.TempDir()
	s := &simulation{Config: runner.Config{
		RepoDir: root, Dir: root, Workspace: "default", Head: "123", Binary: "/test/terragrunt", Version: "1.2.0", Engine: "terraform", EngineVersion: "1.11.0", EnginePath: "/test/terraform", ProviderCache: true, Bootstrap: true, Members: paths, Env: map[string]string{"TG_FILTER": "*", "TG_TF_PATH": "wrong", "TF_CLI_ARGS_apply": "unsafe", "TG_PROVIDER_CACHE": "", "TF_PLUGIN_CACHE_DIR": "", "TG_NO_AUTO_PROVIDER_CACHE_DIR": ""},
	}, file: filepath.Join(t.TempDir(), "default.tfplan"), base: map[string]string{}}
	s.BaseFile = func(_ context.Context, path string) (bool, []byte, error) {
		data, found := s.base[path]
		return found, []byte(data), s.baseErr
	}
	if len(paths) == 0 {
		paths = []string{"."}
	}
	for _, p := range paths {
		dir := filepath.Join(root, p)
		Ok(t, os.MkdirAll(dir, 0700))
		Ok(t, os.WriteFile(filepath.Join(dir, "terragrunt.hcl"), nil, 0600))
	}
	s.Exec = func(ctx context.Context, dir, binary string, args []string, env map[string]string) (string, string, error) {
		Equals(t, s.Binary, binary)
		Equals(t, s.EnginePath, env["TG_TF_PATH"])
		Equals(t, "", env["TG_FILTER"])
		Equals(t, "", env["TF_CLI_ARGS_apply"])
		Equals(t, "true", env["TG_NON_INTERACTIVE"])
		Equals(t, s.Workspace, env["TF_WORKSPACE"])
		s.cache, s.disableAuto = env["TG_PROVIDER_CACHE"], env["TG_NO_AUTO_PROVIDER_CACHE_DIR"]
		path, err := filepath.Rel(root, dir)
		Ok(t, err)
		var selected []string
		for i, a := range args {
			if a == "--filter" {
				selected = append(selected, strings.TrimSuffix(strings.TrimPrefix(args[i+1], "./"), " | type=unit"))
			}
		}
		if args[0] == "stack" {
			dir := filepath.Join(root, ".terragrunt-stack", "one")
			Ok(t, os.MkdirAll(dir, 0700))
			Ok(t, os.WriteFile(filepath.Join(dir, "terragrunt.hcl"), nil, 0600))
			return "", "", nil
		}
		if args[0] == "find" {
			if s.extra {
				selected = append(selected, "unexpected")
			}
			var units []map[string]string
			for _, p := range selected {
				units = append(units, map[string]string{"path": p, "type": "unit"})
			}
			data, err := json.Marshal(units)
			return string(data), "", err
		}
		op := args[slices.Index(args, "--")+1]
		last := args[len(args)-1]
		switch op {
		case "output":
			return s.outputs, "", nil
		case "state":
			return "", "", fmt.Errorf("unexpected state inspection: %v", args)
		case "plan":
			if i := slices.Index(args, "--json-out-dir"); i >= 0 {
				Assert(t, slices.Contains(args, "--out-dir"), "preview binaries must use a temporary directory")
				s.jsonDir = args[i+1]
				for n, member := range selected {
					if s.missingJSON && n == 1 {
						continue
					}
					dir := filepath.Join(s.jsonDir, member)
					Ok(t, os.MkdirAll(dir, 0700))
					data := `{"format_version":"1.0","planned_values":{},"member":"` + member + `"}`
					if s.invalidJSON {
						data = `{"format_version":"1.0","values":{}}`
					}
					Ok(t, os.WriteFile(filepath.Join(dir, "tfplan.json"), []byte(data), 0600))
				}
			}
			if s.fail {
				return "", "dependency has no outputs: private-state", errors.New("bad plan")
			}
			if !slices.Contains(args, "--all") {
				file := strings.TrimPrefix(last, "-out=")
				Assert(t, filepath.IsAbs(file), "plan path must be absolute")
				Ok(t, os.WriteFile(file, []byte("reviewed:"+path), 0600))
			}
			return "Plan: 1 to add, 0 to change, 0 to destroy.", "", nil
		case "apply", "show":
			if slices.Contains(args, "--all") {
				s.apply = append(s.apply, "fresh:"+strings.Join(selected, ","))
			} else {
				data, err := os.ReadFile(last)
				Ok(t, err)
				Equals(t, "reviewed:"+path, string(data))
				if op == "show" {
					return `{"format_version":"1.0","planned_values":{}}`, "", nil
				}
				s.apply = append(s.apply, "saved:"+path)
			}
			if s.fail {
				return "", "", errors.New("lost contact")
			}
			return "ok", "", nil
		}
		t.Fatalf("unexpected command %v", args)
		return "", "", nil
	}
	return s
}

func TestSavedPlan(t *testing.T) {
	s := setup(t)
	s.base["terragrunt.hcl"] = ""
	out, err := s.Plan(t.Context(), s.file)
	Ok(t, err)
	Assert(t, !strings.Contains(out, "private-state"), "state leaked")
	Equals(t, "true", s.cache)
	inputs, err := s.Show(t.Context(), s.file)
	Ok(t, err)
	Equals(t, []string{`{"format_version":"1.0","planned_values":{}}`}, inputs)
	_, err = s.Apply(t.Context(), s.file)
	Ok(t, err)
	_, err = s.Apply(t.Context(), s.file)
	Assert(t, err != nil, "replayed")
	Equals(t, []string{"saved:."}, s.apply)
}

func TestMixedStack(t *testing.T) {
	s := setup(t, "existing", "db", "service")
	s.PolicyCheck = true
	s.base["existing/terragrunt.hcl"] = ""
	out, err := s.Plan(t.Context(), s.file)
	Ok(t, err)
	Assert(t, strings.Contains(out, "db, service"), "missing fresh scope")
	inputs, err := s.Show(t.Context(), s.file)
	Ok(t, err)
	Equals(t, 3, len(inputs))
	Assert(t, strings.Contains(inputs[1], "db") && strings.Contains(inputs[2], "service"), "missing member inputs")
	_, err = os.Stat(s.jsonDir)
	Assert(t, os.IsNotExist(err), "retained a preview file")
	_, err = s.Apply(t.Context(), s.file)
	Ok(t, err)
	Equals(t, []string{"saved:existing", "fresh:db,service"}, s.apply)
}

func TestPreviewRequiresAllPolicyInputs(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		s := setup(t, "a", "b")
		s.PolicyCheck, s.missingJSON, s.invalidJSON = true, !invalid, invalid
		_, err := s.Plan(t.Context(), s.file)
		Assert(t, err != nil, "accepted missing JSON or state in place of a plan")
		_, err = os.Stat(s.file)
		Assert(t, os.IsNotExist(err), "wrote a plan without policy inputs")
	}
}

func TestPreflight(t *testing.T) {
	for _, test := range []string{"base unavailable", "merged unit", "disabled", "head", "tools", "extra", "missing", "invalid", "cancelled", "failed replan"} {
		t.Run(test, func(t *testing.T) {
			s := setup(t, "existing", "new")
			s.base["existing/terragrunt.hcl"] = ""
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err := s.Plan(ctx, s.file)
			Ok(t, err)
			switch test {
			case "base unavailable":
				s.baseErr = errors.New("cannot read base ref")
			case "merged unit":
				s.base["new/terragrunt.hcl"] = ""
			case "disabled":
				s.Bootstrap = false
			case "head":
				s.Head = "456"
			case "tools":
				s.EngineVersion = "1.12.0"
			case "extra":
				s.extra = true
			case "missing":
				Ok(t, os.Remove(s.file))
			case "invalid":
				Ok(t, os.WriteFile(s.file, []byte("{}"), 0600))
			case "cancelled":
				cancel()
			case "failed replan":
				s.fail = true
				_, err = s.Plan(ctx, s.file)
				Assert(t, err != nil && strings.Contains(err.Error(), "mock_outputs"), "expected mock guidance")
				s.fail = false
			}
			out, err := s.Apply(ctx, s.file)
			Assert(t, err != nil, "expected rejection")
			Assert(t, !strings.Contains(out+err.Error(), "private-state"), "state leaked")
			Equals(t, 0, len(s.apply))
		})
	}
}

func TestUncertainApply(t *testing.T) {
	s := setup(t, "new")
	_, err := s.Plan(t.Context(), s.file)
	Ok(t, err)
	s.fail = true
	_, err = s.Apply(t.Context(), s.file)
	Assert(t, err != nil, "expected lost contact")
	s.fail = false
	_, err = s.Apply(t.Context(), s.file)
	Assert(t, err != nil, "replayed failed batch")
	Equals(t, []string{"fresh:new"}, s.apply)
}

func TestSelectedMembersBoundToReview(t *testing.T) {
	s := setup(t)
	s.Stack = true
	s.Members = []string{".terragrunt-stack/one"}
	Ok(t, os.WriteFile(filepath.Join(s.Dir, "terragrunt.stack.hcl"), []byte(`unit "one" {path="one"}
unit "two" {path="two"}`), 0600))
	two := filepath.Join(s.Dir, ".terragrunt-stack", "two")
	Ok(t, os.MkdirAll(two, 0700))
	Ok(t, os.WriteFile(filepath.Join(two, "terragrunt.hcl"), nil, 0600))
	_, err := s.Plan(t.Context(), s.file)
	Ok(t, err)
	s.Members = nil
	_, err = s.Apply(t.Context(), s.file)
	Assert(t, err != nil && strings.Contains(err.Error(), "hash"), "accepted an unbound partial selection")
	data, err := os.ReadFile(s.file)
	Ok(t, err)
	s.ExpectedHash = fmt.Sprintf("%x", sha256.Sum256(data))
	tampered := strings.ReplaceAll(string(data), ".terragrunt-stack/one", ".terragrunt-stack/two")
	root, err := os.OpenRoot(filepath.Dir(s.file))
	Ok(t, err)
	defer root.Close()
	Ok(t, root.WriteFile(filepath.Base(s.file), []byte(tampered), 0600))
	_, err = s.Apply(t.Context(), s.file)
	Assert(t, err != nil && strings.Contains(err.Error(), "changed since review"), "accepted a different member")
	Equals(t, 0, len(s.apply))
}

func TestGeneratedStack(t *testing.T) {
	s := setup(t)
	s.Stack = true
	Ok(t, os.WriteFile(filepath.Join(s.Dir, "terragrunt.stack.hcl"), []byte(`unit "one" {path="one"}`), 0600))
	count, err := s.Count(t.Context())
	Ok(t, err)
	Equals(t, 1, count)
	_, err = s.Plan(t.Context(), s.file)
	Ok(t, err)
	Ok(t, os.WriteFile(filepath.Join(s.Dir, ".terragrunt-stack", "one", "terragrunt.values.hcl"), []byte("changed=true"), 0600))
	_, err = s.Apply(t.Context(), s.file)
	Assert(t, err != nil, "accepted changed values")
	Equals(t, 0, len(s.apply))
}

func TestLimitAndScope(t *testing.T) {
	s := setup(t, "one", "two")
	s.Limit = 1
	_, err := s.Plan(t.Context(), s.file)
	Assert(t, err != nil, "limit ignored")
	s.Limit = 0
	for _, input := range []string{"../outside", "one/**", "one | !two", "one...", "/tmp"} {
		s.Members = []string{input}
		_, err = s.Plan(t.Context(), s.file)
		Assert(t, err != nil, "accepted unsafe path")
	}
	s.Members = []string{"one"}
	Ok(t, os.WriteFile(filepath.Join(s.Dir, "one", "terragrunt.hcl"), []byte(`dependency "db" { mock_outputs = {id="fake"} }`), 0600))
	_, err = s.Plan(t.Context(), s.file)
	Assert(t, err != nil, "accepted unrestricted mocks")
}

func TestCacheAndBootstrapSettings(t *testing.T) {
	s := setup(t)
	s.Bootstrap = false
	s.Engine = "opentofu"
	s.EngineVersion = "1.10.0"
	_, err := s.Plan(t.Context(), s.file)
	Ok(t, err)
	Equals(t, "", s.cache)
	Equals(t, "", s.disableAuto)
	s.ProviderCache = false
	_, err = s.Apply(t.Context(), s.file)
	Ok(t, err)
	Equals(t, "true", s.disableAuto)
	Equals(t, []string{"saved:."}, s.apply)
}

func TestMemberAuthorization(t *testing.T) {
	s := setup(t, "one", "two")
	_, err := s.Plan(t.Context(), s.file)
	Ok(t, err)
	denied := errors.New("access revoked")
	s.ValidateMember = func(path string) error {
		if path == "two" {
			return denied
		}
		return nil
	}
	s.Exec = func(context.Context, string, string, []string, map[string]string) (string, string, error) {
		t.Fatal("started command before authorization")
		return "", "", nil
	}
	_, err = s.Apply(t.Context(), s.file)
	Assert(t, errors.Is(err, denied), "member permission was ignored")
	_, err = s.Plan(t.Context(), s.file)
	Assert(t, errors.Is(err, denied), "member permission was ignored")
}

func TestUndeclaredGeneratedUnit(t *testing.T) {
	s := setup(t)
	s.Stack = true
	Ok(t, os.WriteFile(filepath.Join(s.Dir, "terragrunt.stack.hcl"), []byte(`unit "one" {path="one"}`), 0600))
	stale := filepath.Join(s.Dir, ".terragrunt-stack", "stale")
	Ok(t, os.MkdirAll(stale, 0700))
	Ok(t, os.WriteFile(filepath.Join(stale, "terragrunt.hcl"), nil, 0600))
	_, err := s.Plan(t.Context(), s.file)
	Assert(t, err != nil, "included untracked stack member")
}

func TestSavedPlanRequiresRealOutputs(t *testing.T) {
	s := setup(t, "network", "db")
	s.base["network/terragrunt.hcl"] = ""
	s.base["db/terragrunt.hcl"] = ""
	Ok(t, os.WriteFile(filepath.Join(s.Dir, "db", "terragrunt.hcl"), []byte(`dependency "network" {
  config_path = "../network"
  mock_outputs = {id="fake"}
  mock_outputs_allowed_terraform_commands = ["plan"]
 }`), 0600))
	s.outputs = "{}"
	_, err := s.Plan(t.Context(), s.file)
	Assert(t, err != nil, "mocked saved binary accepted")
	s.outputs = `{"id":{"value":"real-id"}}`
	_, err = s.Plan(t.Context(), s.file)
	Ok(t, err)
	s.outputs = `{"id":{"value":"changed-id"}}`
	_, err = s.Apply(t.Context(), s.file)
	Assert(t, err != nil, "stale producer accepted")
	Equals(t, 0, len(s.apply))
}
