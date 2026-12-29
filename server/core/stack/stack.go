// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

// Package stack is the contract between Atlantis and tools that manage
// dependent units, such as Terragrunt. A tool finds units and runs commands on
// one unit at a time. Runner decides what may be planned and applied, so every
// tool follows the same review rules.
package stack

import (
	"context"

	"github.com/runatlantis/atlantis/server/logging"
)

// Provider adds one tool to Atlantis.
type Provider interface {
	// Changed returns the projects that the changed files affect. It must not
	// run code from the repository, because nothing is authorized yet.
	Changed(ctx context.Context, repo Checkout, files []string) ([]Project, error)
	// All returns every project. It must not run repository code either.
	All(ctx context.Context, repo Checkout) ([]Project, error)
	// Find returns the project in dir, or nil if the tool does not manage dir.
	// An error means the tool manages dir but Atlantis must not run it.
	Find(ctx context.Context, repo Checkout, dir string) (*Project, error)
	// Open prepares the tool to run one authorized project.
	Open(ctx context.Context, repo Checkout, project *Project, run Run) (Tool, error)
}

// Tool runs one project. Units are named by ID. An ID is unique in the
// repository and stays the same between plan and apply.
type Tool interface {
	// Version names the tool, its engine and their versions. An apply needs the
	// same value as its plan.
	Version() string
	// Units returns the project's units in the order they must run. An empty
	// selection means all of them.
	Units(ctx context.Context, selected []string) ([]Unit, error)
	// Plan writes a plan to file. Without mocks it must fail if an input is a
	// mock value.
	Plan(ctx context.Context, unit, file string, mocks bool) (string, error)
	// Show returns the plan as Terraform JSON.
	Show(ctx context.Context, unit, file string) ([]byte, error)
	// Apply applies exactly the plan in file.
	Apply(ctx context.Context, unit, file string) (string, error)
	// Outputs returns the unit's current outputs as a JSON object.
	Outputs(ctx context.Context, unit string) ([]byte, error)
}

// Unit is one root module with its own state.
type Unit struct {
	ID        string
	DependsOn []string // Units in the same project that must run first.
	Reads     []string // Units whose outputs this unit uses, in any project.
	Inputs    string   // Digest of the unit's configuration.
	New       bool     // Not on the target branch.
	Warning   string   // Shown with a saved plan.
}

// Project is one Atlantis project, with one lock, status and plan file.
type Project struct {
	Dir      string   // Relative to the repository.
	Selected []string // Unit IDs. Empty means every unit.
	Order    int      // Projects with a lower number run first.
	Units    int      // Known units, for the automatic plan limit.
	Reason   string   // Why the change selected this project.

	Limit        int      `json:"-"` // Maximum units in an automatic plan. Zero means no limit.
	PolicyInputs []string `json:"-"` // Plan JSON for each unit, set by the show step.
	Err          error    `json:"-"` // Every step fails with this error.
	Detail       any      `json:"-"` // For the provider's own use.
}

// Checkout is a clone of the pull request.
type Checkout struct {
	Dir       string
	Untracked []string // Files outside Git that the operator allows in discovery.
	// BaseFile reads a file on the target branch. It is nil if the operator
	// turned previews off, and then no unit is New.
	BaseFile func(ctx context.Context, path string) (exists bool, content []byte, err error)
}

// Run holds the settings of one step.
type Run struct {
	Workspace string
	Env       map[string]string
	Log       logging.SimpleLogging
}
