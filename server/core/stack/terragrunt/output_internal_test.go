// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package terragrunt

import (
	"testing"

	. "github.com/runatlantis/atlantis/testing"
)

func TestPlanTextDropsInitProgress(t *testing.T) {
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
	const warning = "Warning: check this input\n  Initializing the backend...\nPlan: 1 to add, 0 to change, 0 to destroy.\n"
	Equals(t, diff+warning, planText(initLog+diff+warning))
}
