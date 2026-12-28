// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

// Package terragrunttest provides a fake Terragrunt for tests. It never starts
// a process.
package terragrunttest

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	atlantistest "github.com/runatlantis/atlantis/testing"
)

// CLI answers the Terragrunt commands that Atlantis runs. Paths in its fields
// are relative to Root unless stated otherwise.
type CLI struct {
	Root string

	// Set these to control the responses.
	Outputs      map[string]string   // Unit to its `output -json` document. The default is one output.
	Generated    map[string]string   // Files that `stack generate` writes, relative to the stack.
	Dependencies map[string][]string // Queue member to its dependencies, as `find` reports them.
	ExtraMember  string              // An unrequested member that `find` also returns.
	PolicyJSON   map[string]string   // Queue member to its preview JSON. Empty means no file.
	PlanError    string              // Fail plans with this stderr.
	ApplyError   string              // Fail applies with this stderr after printing "partial output".
	OnApply      func(unit string)

	// Read these to see what Atlantis did.
	Commands []string          // Every command line.
	Applied  []string          // "saved UNIT" for a binary plan, "fresh UNIT" for a first creation.
	Env      map[string]string // The environment of the last command.

	t *testing.T
}

func New(t *testing.T, root string) *CLI {
	return &CLI{t: t, Root: root, Outputs: map[string]string{}, Generated: map[string]string{}, Dependencies: map[string][]string{}, PolicyJSON: map[string]string{}}
}

// Write creates files under root.
func Write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(root, name)
		atlantistest.Ok(t, os.MkdirAll(filepath.Dir(path), 0o700))
		atlantistest.Ok(t, os.WriteFile(path, []byte(body), 0o600))
	}
}

// Exec has the signature of runner.Config.Exec.
func (c *CLI) Exec(_ context.Context, dir, _ string, args []string, env map[string]string) (string, string, error) {
	c.t.Helper()
	unit, err := filepath.Rel(c.Root, dir)
	atlantistest.Ok(c.t, err)
	c.Commands = append(c.Commands, strings.Join(args, " "))
	c.Env = env
	members := filtered(args)

	switch args[0] {
	case "stack":
		Write(c.t, dir, c.Generated)
		return "", "", nil
	case "find":
		return c.find(members), "", nil
	}
	file := strings.TrimPrefix(args[len(args)-1], "-out=")
	all := slices.Contains(args, "--all")
	switch args[slices.Index(args, "--")+1] {
	case "output":
		if doc, ok := c.Outputs[unit]; ok {
			return doc, "", nil
		}
		return `{"id":{"value":"live"}}`, "", nil
	case "plan":
		if c.PlanError != "" {
			return "", c.PlanError, errors.New("exit status 1")
		}
		if all {
			c.writePreviews(args, members)
		} else {
			atlantistest.Ok(c.t, os.WriteFile(file, []byte("plan for "+unit), 0o600))
		}
		return "Plan: 1 to add, 0 to change, 0 to destroy.", "", nil
	case "show":
		c.checkPlan(file, unit)
		return planJSON("saved " + unit), "", nil
	case "apply":
		if all {
			for _, member := range members {
				c.Applied = append(c.Applied, "fresh "+filepath.Join(unit, member))
			}
		} else {
			c.checkPlan(file, unit)
			c.Applied = append(c.Applied, "saved "+unit)
		}
		if c.OnApply != nil {
			c.OnApply(unit)
		}
		if c.ApplyError != "" {
			return "partial output", c.ApplyError, errors.New("exit status 1")
		}
		return "Apply complete!", "", nil
	}
	c.t.Fatalf("unexpected Terragrunt command %v", args)
	return "", "", nil
}

// checkPlan proves that Atlantis replays the binary it saved for this unit.
func (c *CLI) checkPlan(file, unit string) {
	c.t.Helper()
	data, err := os.ReadFile(file)
	atlantistest.Ok(c.t, err)
	atlantistest.Equals(c.t, "plan for "+unit, string(data))
}

func (c *CLI) find(members []string) string {
	type member struct {
		Path         string   `json:"path"`
		Type         string   `json:"type"`
		Dependencies []string `json:"dependencies,omitempty"`
	}
	if c.ExtraMember != "" {
		members = append(members, c.ExtraMember)
	}
	var queue []member
	for _, path := range members {
		queue = append(queue, member{path, "unit", slices.Clone(c.Dependencies[path])})
	}
	data, err := json.Marshal(queue)
	atlantistest.Ok(c.t, err)
	return string(data)
}

func (c *CLI) writePreviews(args, members []string) {
	i := slices.Index(args, "--json-out-dir")
	if i < 0 {
		return
	}
	for _, member := range members {
		doc, ok := c.PolicyJSON[member]
		if !ok {
			doc = planJSON("preview " + member)
		}
		if doc != "" {
			Write(c.t, args[i+1], map[string]string{filepath.Join(member, "tfplan.json"): doc})
		}
	}
}

func planJSON(label string) string {
	return `{"format_version":"1.0","planned_values":{},"label":"` + label + `"}`
}

// filtered returns the unit paths in "--filter './path | type=unit'" arguments.
func filtered(args []string) []string {
	var paths []string
	for i, arg := range args {
		if arg == "--filter" {
			path, _ := strings.CutSuffix(args[i+1], " | type=unit")
			paths = append(paths, strings.TrimPrefix(path, "./"))
		}
	}
	return paths
}
