// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/runatlantis/atlantis/server/core/terraform"
	"github.com/runatlantis/atlantis/server/core/terraform/tfclient"
	"github.com/runatlantis/atlantis/server/events"
	"github.com/runatlantis/atlantis/server/jobs"
	"github.com/runatlantis/atlantis/server/logging"
	. "github.com/runatlantis/atlantis/testing"
)

func TestAttachStacks(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"terragrunt", "terraform1.11.1"} {
		Ok(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o700)) // #nosec G306 -- must be executable.
	}
	t.Setenv("PATH", bin)
	output := &jobs.NoopProjectOutputHandler{}
	client, err := tfclient.NewClient(logging.NewNoopLogger(t), terraform.NewDistributionTerraform(), bin, t.TempDir(), "", "", "1.11.1", "default-tf-version", "", false, false, output)
	Ok(t, err)

	for _, experiments := range [][]string{nil, {terragruntExperiment}} {
		builder := &events.DefaultProjectCommandBuilder{}
		err := attachStacks(&events.InstrumentedProjectCommandBuilder{ProjectCommandBuilder: builder}, &events.DefaultProjectCommandRunner{},
			UserConfig{Experiments: experiments, TerragruntAutoplanLimit: 7}, nil, output, client)
		Ok(t, err)
		Equals(t, len(experiments) > 0, builder.Stacks != nil)
	}
}
