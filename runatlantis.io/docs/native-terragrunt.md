# Native Terragrunt

The [Terragrunt experiment](experiments.md#native-terragrunt) lets Atlantis plan and apply Terragrunt 1.x units and stacks without generating an `atlantis.yaml`. The experiment is off by default. Its configuration and plan format can change.

::: warning Enable only for trusted repositories
Discovery reads HCL without running Terragrunt. Planning and applying can run hooks, commands and downloaded code with the server's credentials. Review your [security settings](security.md) before enabling the experiment.
:::

## Enable the experiment

Add `terragrunt` to the server's comma-separated list of experiments and restart Atlantis. For example, on a server with no other experiments set these environment variables.

```sh
export ATLANTIS_EXPERIMENTS=terragrunt
export ATLANTIS_TERRAGRUNT_AUTOPLAN_LIMIT=100
```

Discovery follows [`autodiscover.mode`](repo-level-atlantis-yaml.md#autodiscovery-config). With the default `auto` mode, Atlantis discovers units only when `atlantis.yaml` lists no projects. Set the mode to `enabled` to discover the remaining units alongside listed projects. Discovered units use the built-in workflow. An explicit project keeps its configured workflow. To compare existing projects with discovery before migrating, run the following command against a local Git checkout.

```sh
atlantis terragrunt-compare . atlantis.yaml
```

The command prints one JSON object per directory. Compare the configured projects with units discovered at `HEAD`. It reads metadata only. Check workflow steps, permissions and computed paths separately.

Pin an exact release in `.terragrunt-version`. The server fallback is `1.2.4`. Terraform and OpenTofu resolve separately. Atlantis checks the signed release checksums and verifies the binary before use. The bundled [Gruntwork key](https://gruntwork.io/.well-known/pgp-key.txt) has fingerprint `68C8 0F86 DF98 E710 C0F2 2E2E 5777 74AC A847 CC49`. Protect the server's binary cache. With `--tf-download=false`, the verified version must already be cached.

## How Atlantis selects units

- A change beside a non-root `terragrunt.hcl` selects that unit, even for scripts and documentation. Files in subdirectories need a matching trigger. The repository root and explicit stack directories use configuration and source triggers.
- Atlantis follows static includes, shared file reads and local module sources. A change to a local stack member's source can select just that member. A shared input can select the entire stack.
- For files a module reads outside the unit, use [`mark_as_read()`](https://docs.terragrunt.com/reference/hcl/functions/mark_as_read/) in `locals` or keep existing `extra_atlantis_dependencies` paths and globs. Discovery can miss computed paths. Check the planned projects before applying.
- Atlantis adds direct dependents by default. Set `ATLANTIS_TERRAGRUNT_CASCADE_DEPENDENCIES=true` to include transitive dependents. Automatic planning stops above 100 units by default. Review the selection and plan a smaller scope manually if needed.

See [server configuration](server-configuration.md#terragrunt-autoplan-limit) for mirror, version and planning settings.

## Review a stack plan

Suppose a change adds a network and an application that needs its ID. Atlantis compares paths with the target branch. It never queries state to classify a unit. Use [merge checkout](checkout-strategy.md) if the VCS provider cannot read individual files on the target branch.

| Review | What happens on apply |
| --- | --- |
| First-creation preview for eligible new members | Atlantis runs the selected members in dependency order. The application receives the real network ID. |
| Saved plan for an existing member or standalone unit | Atlantis applies the reviewed binary for that unit. If a dependency's outputs changed since the plan, it stops and asks for a new plan. |

If the ID is unavailable at plan time, configure a [dependency mock](https://docs.terragrunt.com/reference/hcl/blocks/dependency/) restricted to `plan`. Atlantis checks this restriction in the unit and in every file it includes or reads with `read_terragrunt_config`. An include path that only Terragrunt can compute fails the plan. A missing required output fails planning. Fix the mock and replan. Atlantis never creates the network to repair a failed preview.

**A first-creation preview can differ from the apply.** Conftest evaluates each selected member's plan and may see mock values. A renamed path may already have infrastructure. A path still looks new after an apply until the change merges. To require a saved binary for every unit, set `ATLANTIS_TERRAGRUNT_BOOTSTRAP=false` and stage dependent changes across pull requests when necessary.

After merge, an edit to just the application can produce one saved plan. Review the selected paths and use the usual `atlantis apply` command. Explicit stacks share one lock and plan file. Independently discovered units keep separate locks. Treat stored plans as sensitive.

### Limitations

Generated stack paths must be literal. Native projects use the built-in init, plan, show and apply steps. Import, state removal and extra command arguments are unsupported. Deleting a unit does not schedule a destroy.

## Disable and roll back

1. Stop new plans. Finish or discard outstanding plans and reconcile any partial applies.
2. Remove all `terragrunt-*` settings from server flags and YAML, and unset `ATLANTIS_TERRAGRUNT_*` variables. Explicit settings without the experiment prevent startup.
3. Remove `terragrunt` from the experiments list, restore any previous workflows and restart the server. If reverting the server version, use its matching configuration.
4. Replan open pull requests before applying. Older versions cannot consume the native plan records.

## Terragrunt graduation checklist

Track progress in [#7152](https://github.com/runatlantis/atlantis/issues/7152). These tests provide initial evidence for review.

- [ ] Verify file selection, dependency ordering and plan limits on representative repositories with the [discovery and workflow tests](https://github.com/runatlantis/atlantis/blob/main/server/events/terragrunt_internal_test.go).
- [ ] Verify first creation, stale plan rejection and recovery after partial failure with the [runner tests](https://github.com/runatlantis/atlantis/blob/main/server/core/terragrunt/runner/runner_test.go) and real Terragrunt releases.
- [ ] Review signature verification, cache integrity and offline use against the [installer tests](https://github.com/runatlantis/atlantis/blob/main/server/core/terragrunt/tools/install_internal_test.go).
- [ ] Exercise enablement, failed startup and rollback with pending plans. Extend the [configuration tests](https://github.com/runatlantis/atlantis/blob/main/cmd/terragrunt_internal_test.go) with upgrade evidence before graduation.
