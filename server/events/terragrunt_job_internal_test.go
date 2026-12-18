// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package events

import (
	"testing"

	"github.com/runatlantis/atlantis/server/core/config/valid"
	"github.com/runatlantis/atlantis/server/events/command"
	"github.com/runatlantis/atlantis/server/events/models"
	. "github.com/runatlantis/atlantis/testing"
)

type nativeJobRunner struct {
	ProjectCommandRunner
	output string
}

func (r nativeJobRunner) Plan(command.ProjectContext) command.ProjectCommandOutput {
	return command.ProjectCommandOutput{PlanSuccess: &models.PlanSuccess{TerraformOutput: r.output}}
}

func (nativeJobRunner) Apply(command.ProjectContext) command.ProjectCommandOutput {
	return command.ProjectCommandOutput{ApplySuccess: "db (saved plan)\r\nApply complete."}
}

type nativeJobMessage struct {
	text string
	done bool
}

type nativeJobRecorder []nativeJobMessage

func (r *nativeJobRecorder) Send(_ command.ProjectContext, text string, done bool) {
	*r = append(*r, nativeJobMessage{text, done})
}

func TestTerragruntNativeJobOutput(t *testing.T) {
	for _, tc := range []struct {
		name                string
		native, suppress    bool
		wantPlan, wantApply string
	}{
		{"native", true, false, "First creation preview\r\nPlan: 1 to add.\r\n", "db (saved plan)\r\nApply complete.\r\n"},
		{"suppressed", true, true, "", ""},
		{"terraform already streamed", false, false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := command.ProjectContext{SuppressVCSStatus: true, SuppressJobOutput: tc.suppress}
			if tc.native {
				ctx.Terragrunt = &valid.TerragruntProject{}
			}
			var received nativeJobRecorder
			w := ProjectOutputWrapper{ProjectCommandRunner: nativeJobRunner{output: "First creation preview\nPlan: 1 to add.\n"}, JobMessageSender: &received}
			w.Plan(ctx)
			w.Apply(ctx)
			var want nativeJobRecorder
			if !tc.suppress {
				for _, output := range []string{tc.wantPlan, tc.wantApply} {
					if output != "" {
						want = append(want, nativeJobMessage{text: output})
					}
					want = append(want, nativeJobMessage{done: true})
				}
			}
			Equals(t, want, received)
		})
	}
}

func TestTerragruntNativePlanComment(t *testing.T) {
	const header = "Terragrunt 1.2.4 · opentofu 1.13.8\nSelected by source alpha/main.tf\n"
	const unit = ".terragrunt-stack/alpha (saved plan)\n"
	const initLog = `Initializing the backend...

Successfully configured the backend "s3"! OpenTofu will automatically
use this backend unless the backend configuration changes.

Initializing provider plugins...
- terraform.io/builtin/terraform is built in to OpenTofu

OpenTofu has been successfully initialized!
terraform_data.marker: Refreshing state... [id=123]

OpenTofu used the selected providers to generate the following execution
plan. Resource actions are indicated with the following symbols:
  ~ update in-place (current -> planned)

OpenTofu will perform the following actions:

`
	const diff = `  # terraform_data.marker will be updated in-place
  ~ resource "terraform_data" "marker" {
      ~ input = "alpha-v1" -> "alpha-v2"
    }

Plan: 0 to add, 1 to change, 0 to destroy.

Changes to Outputs:
  ~ marker = (known after apply)
`
	const next = "First creation preview for beta. Apply will use live dependency outputs.\n"
	const warning = "Warning: check this input\n  Initializing the backend...\nPlan: 1 to add, 0 to change, 0 to destroy.\n"
	raw := header + unit + initLog + diff + next + initLog + warning
	for _, native := range []bool{true, false} {
		ctx := command.ProjectContext{SuppressVCSStatus: true}
		want := raw
		if native {
			ctx.Terragrunt = &valid.TerragruntProject{}
			want = unit + diff + next + warning
		}
		var received nativeJobRecorder
		w := ProjectOutputWrapper{ProjectCommandRunner: nativeJobRunner{output: raw}, JobMessageSender: &received}
		Equals(t, want, w.Plan(ctx).PlanSuccess.TerraformOutput)
		if native {
			Equals(t, normalizeJobLineEndings(raw), received[0].text)
		}
	}
}
