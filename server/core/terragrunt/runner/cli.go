// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/hashicorp/go-version"
)

// Config describes one authorized Atlantis project. Members are literal unit
// paths relative to Dir for an implicit group. A stack generates its own set.
type Config struct {
	// BaseFile reads a repository-relative path from the pull request target.
	BaseFile                                           func(context.Context, string) (exists bool, content []byte, err error)
	PolicyCheck                                        bool
	ExpectedHash                                       string
	ValidateMember                                     func(repoRelativePath string) error
	Binary, EnginePath, Version, EngineVersion, Engine string
	Dir, RepoDir, Workspace, Head                      string
	Stack, Bootstrap, ProviderCache                    bool
	Members                                            []string
	Env                                                map[string]string
	Limit                                              int
	Exec                                               func(ctx context.Context, dir, binary string, args []string, env map[string]string) (stdout, stderr string, err error)
}

func execute(ctx context.Context, dir, binary string, args []string, env map[string]string) (string, string, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

var stableVersion = regexp.MustCompile(`\bv?(1\.\d+\.\d+)\s*$`)

// Version reports the Terragrunt release that runs in dir. Version managers
// such as tenv and mise can select a different release for each directory.
func Version(ctx context.Context, binary, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, binary, "--version") // #nosec G204 -- the operator installs the binary.
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("running terragrunt --version: %w", err)
	}
	match := stableVersion.FindSubmatch(bytes.TrimSpace(out))
	if match == nil {
		return "", fmt.Errorf("expected a stable Terragrunt 1.x release, got %q", bytes.TrimSpace(out))
	}
	return string(match[1]), nil
}

func (c Config) environment(dir string) map[string]string {
	env := make(map[string]string)
	for _, pair := range os.Environ() {
		key, value, _ := strings.Cut(pair, "=")
		env[key] = value
	}
	maps.Copy(env, c.Env)
	// Queue, engine and argument selection must only come from the reviewed scope.
	for key := range env {
		if strings.HasPrefix(key, "TF_CLI_ARGS") || strings.HasPrefix(key, "TG_QUEUE_") || strings.HasPrefix(key, "TG_FILTER") {
			delete(env, key)
		}
	}
	for _, key := range []string{"TG_ALL", "TG_GRAPH", "TG_WORKING_DIR", "TG_CONFIG", "TG_OUT_DIR", "TG_JSON_OUT_DIR", "TG_NO_DEPENDENCY_OUTPUTS", "TG_SOURCE", "TG_SOURCE_MAP"} {
		delete(env, key)
	}
	env["PWD"] = dir
	env["TF_IN_AUTOMATION"] = "true"
	env["TF_INPUT"] = "false"
	env["TF_WORKSPACE"] = c.Workspace
	env["TG_NON_INTERACTIVE"] = "true"
	env["TG_NO_COLOR"] = "true"
	env["TG_LOG_LEVEL"] = "warn" // Errors go to the pull request. The mock check in run needs warnings.
	env["TG_TF_PATH"] = c.EnginePath
	env["TG_TF_FORWARD_STDOUT"] = "true"
	env["TG_NO_AUTO_RETRY"] = "true"
	env["TG_PARALLELISM"] = "1"
	v, err := version.NewVersion(c.EngineVersion)
	auto := (c.Engine == "opentofu" || c.Engine == "tofu") && err == nil && v.GreaterThanOrEqual(version.Must(version.NewVersion("1.10.0")))
	if !c.ProviderCache || env["TF_PLUGIN_CACHE_DIR"] != "" || env["TG_PROVIDER_CACHE"] != "" {
		env["TG_NO_AUTO_PROVIDER_CACHE_DIR"] = "true"
	} else if !auto {
		env["TG_NO_AUTO_PROVIDER_CACHE_DIR"] = "true"
		env["TG_PROVIDER_CACHE"] = "true"
	}
	return env
}

// run returns stdout even on failure, so a partial apply stays visible. The
// error carries stderr, where Terraform and OpenTofu report diagnostics.
// Callers that read outputs or plan JSON must not publish stdout.
func (c Config) run(ctx context.Context, path string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dir := filepath.Join(c.Dir, path)
	run := c.Exec
	if run == nil {
		run = execute
	}
	stdout, stderr, err := run(ctx, dir, c.Binary, args, c.environment(dir))
	if ctx.Err() != nil {
		return stdout, ctx.Err()
	}
	if err != nil {
		err = fmt.Errorf("running terragrunt %s in %q: %w\n%s", strings.Join(args, " "), path, err, strings.TrimSpace(stderr))
		if strings.Contains(stderr, "no outputs") {
			err = fmt.Errorf("%w\nIf the dependency is new, add mock_outputs restricted to plan in the dependency block of %q, then replan", err, path)
		}
		return stdout, err
	}
	// UnitDependencies already requires live outputs. This is a second check
	// against the warning Terragrunt prints when it falls back to mocks.
	if strings.HasPrefix(args[len(args)-1], "-out=") && strings.Contains(stderr, "mock outputs provided") {
		return stdout, fmt.Errorf("cannot save a plan with mock outputs in %q, provide live dependency outputs and replan", path)
	}
	return stdout, nil
}
