# config

Checked-in configuration the coordinator loads at start.

* `harness-pins.json`: version, vendor URL and digest of every release-managed CLI target. Activation follows [self-update](../docs/designs/fleet-self-update.md#managed-agent-clis).
* `tool-pins.json`: the same for host tools (node, pnpm, gh, glab), refreshed by `deploy/refresh-tool-pins.mjs`; while `enabled` is false hosts keep their own tools; it turns true only in a release after every host's `fleet-update` carries tool support (this release) ([host updates](../docs/designs/fleet-host-updates.md#3-per-kind)). `skip` names versions that are never proposed: the watch adds a version it reverted, and one can be put in by hand. Remove the `playwright` entry `1.66.1` when Chrome for Testing Stable is 161 or newer.
* `catalogue.json`: the capability catalogue: methods for a capability (for example `web-research`) and the pipeline file each one runs.
* `agents/*.json`: agent profiles (model, effort, instructions, MCP servers).
* `skills/<id>/SKILL.md`: shipped skill entries, including profile-selected [Fleet operations duty](skills/fleet-ops-cycle/SKILL.md) and the shared [fdesign entry](../docs/configuration.md#fdesign-skill-delivery).
* `model-classes/*.json`: ordered harness, model and effort candidates for [work allocation](../docs/work-allocation.md#model-classes).
* `pipelines/*.json`: pipeline definitions run by the coordinator's pipeline runner (`go/coordinator/pipelines.go`).
* `triggers/*.json`: trigger presets: the values `trigger_save` copies into a new trigger ([triggers](../docs/designs/fleet-triggers.md#presets)). Read from the files on each `trigger_list`; changing one does not change triggers made from it.
* `lab/use-cases/<project>.json`: the Lab use-case registry; `lab/examples/*.json`: owner-written example seeds, imported as lab artifacts ([fleet-lab.md](../docs/designs/fleet-lab.md) "Use-case registry and examples").
* No projects: projects live in the coordinator's store and are created with `project_create` ([one home per kind](../docs/designs/fleet-definition-editors.md#one-home-per-kind)). Test configurations seed theirs from `tests/fixtures/projects/<id>/`.
* `bugsink.json`: the operator app's Bugsink DSN, built into the bundle; `executor-defaults.json` holds the executor's (`bugsinkDsn`) ([error tracking](../docs/designs/fleet-error-tracking.md)).
* `connections.example.json`: shape of the host-only connections file. Real connection files and keys never live here.

`agents/`, `model-classes/`, `pipelines/` and `catalogue.json` are the repository revision of definitions the coordinator keeps in its store
(docs/designs/fleet-definition-editors.md): the coordinator imports a file it has not seen, and after that its store wins;
a changed file here shows as `repository-changed` until someone saves it. The files are canonical (keys sorted,
two-space indent, trailing newline). `go/coordinator/definitions_test.go` checks that each one loads.
