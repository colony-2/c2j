# Repository-local recipe hooks

A shared recipe can call a recipe in the owning cell's recorded main repository
with `cell://`. The job keeps that repository even if the cell is reassigned.
The call resolves when execution reaches it. It records the current candidate before
binding inputs, then records the selected hook source and definition (including
relative includes), or its absence. By default, the definition comes from the
current candidate workspace, including the job's own hook edits. Source resolution
does not pin a floating workspace, including the implicit root workspace: read-only
and absent hooks allow later tasks to follow upstream until changes are persisted
or a base is explicitly adopted. Hook-body tasks follow the same workspace rules.
Older recorded hook resolutions retain their original pinning behavior on replay.
Existing non-cell includes keep their eager expansion behavior.

```yaml
id: build
source_hooks: from_current # Default; may be omitted.
sequence:
  - id: project_check
    include:
      recipe: cell://.c2/recipes/hooks/check.yaml
      if_missing:
        outputs: {decision: continue, summary: No additional checks.}
    inputs:
      candidate: '${{ context.git.hash }}'
    expect_outputs:
      type: object
      required: [decision, summary]
      properties:
        decision: {enum: [continue, revise]}
        summary: {type: string}
outputs:
  decision: '${{ sequence.project_check.outputs.decision }}'
  summary: '${{ sequence.project_check.outputs.summary }}'
```

A corresponding `.c2/recipes/hooks/check.yaml` could contain:

```yaml
id: project_check
input_schema:
  candidate: {type: string, required: true}
inputs:
  candidate: '${{ inputs.candidate }}'
sequence:
  - id: checks
    op: command_execution
    inputs:
      run: ./scripts/project-checks.sh
outputs:
  decision: continue
  summary: Project checks passed.
```

State-machine calls use the same syntax; parent transitions read
`states.project_check.outputs.decision`. The hook returns results, and the parent
owns revision routes and any required revalidation or approval gates.

Caller input expressions resolve once against the selected candidate. Their
results remain data: request text containing `{{ example }}` or
`${{ not_a_reference }}` reaches present hooks and optional fallbacks unchanged.
The selected hook's input schema still applies defaults and rejects invalid or
missing required values before its body runs. Workers need the literal-input
repair for this behavior; existing recipes and request text need no edits.

Only an absent ordinary file triggers `if_missing`. Invalid YAML, symlinks,
lookup failures, and invalid outputs fail the invocation. `expect_outputs` is a
self-contained JSON Schema; external schema references are rejected. The schema
is checked before hook execution and outputs are checked before publication or
parent transitions, including optional fallback and catch-continue outputs.

## Choosing the hook source

Set `source_hooks` on the consuming recipe root:

| Value | Definition source at a new hook invocation |
| --- | --- |
| `from_base` | The initial upstream base, retained across rebases. |
| `from_base_with_rebase` | The current execution base, advancing when the workspace rebases. |
| `from_current` (default) | The current candidate, including job edits saved in unpushed thin-pack artifacts. |

For example, after rebasing a candidate from upstream A onto upstream B,
`from_base` continues loading hooks from A, `from_base_with_rebase` loads them
from B, and `from_current` loads them from B plus the job's changes. Advancing
the upstream branch alone does not change an already established execution base.
An implicit workspace with a floating ref establishes its durable execution base
when it first persists changes or explicitly adopts a base; `from_base` records
its source base before recipe operations begin. Explicit workspaces use their own
initial and execution bases.
Base-source modes require a base commit; an empty-base workspace must use
`from_current` after creating its first candidate commit.

The consuming recipe controls this setting throughout its included recipes and
nested hooks. A loaded hook's own `source_hooks` does not override it. A separate
child job uses its own recipe's setting.

All modes select hook code from the recorded owner repository. Relative recipe includes
and local selector ops/CEL packages use the selected hook source commit. The body
runs in the active execution workspace, which defaults to the consuming workspace.
A command such as `./scripts/project-checks.sh` reads its script from that execution
workspace, so source selection alone does not isolate executed code from job edits.

Pinning and loading are separate durable tasks. Resume uses the recorded candidate,
source, and permission policy. Hook retries reuse that definition, even if the
workspace rebases during the invocation. A later invocation selects its source
again using the recipe's mode. Missing-hook fallback is also evaluated against
that selected source, not against the candidate.

### Running a hook in another workspace

Use ordinary `workspace` metadata on the hook include, on a containing node, or
inside the hook recipe:

```yaml
sequence:
  - id: check_in_tools
    include: cell://.c2/hooks/check.yaml
    workspace:
      cell: shared-tools
      ref: main
```

The hook's definition, relative includes, configured permissions, and source-trust
candidate still belong to the owning cell's repository. When invoked from another
workspace, loading uses the nearest enclosing owner workspace, including its
unpushed changes. If no owner workspace is in scope, a managed submission must
carry a recorded owner repository and ref or commit in `hook_owner_base`.
Loading pins this source without forwarding the caller's workspace snapshot.
Nested `cell://` hooks follow the same rules. Selecting a different execution
workspace does not load that repository's hook or apply its policy. A missing
owner binding is an error, not `if_missing` and not a tenant-only policy lookup.

Completed hook decisions replay from their stored evidence when it proves the
owner source. Older jobs that still need to run an unversioned hook policy,
pin, or load task must be submitted again; the worker does not authorize fresh
hook work using the old binding contract.

For a rolling deployment, drain or hold unfinished older hook work. Roll out
the updated job schema and workers before updating remote submitters that write
the new binding marker.

Inside the body, `context.git.*` and `context.workspace.cell` describe the selected
workspace; `context.workflow.cell` retains the owning job's identity. Include
inputs retain their normal caller-context binding. Returning restores the
enclosing workspace, and target changes stay in their own snapshot lineage.

Workspace selection works with `jobs.submit: false`. JobDB's lease `LookupCell`
resolves the registered repository independently of submission authority; Git
credentials and the Git server authorize access. Hook permissions remain in the
JobDB configuration block, and existing secret grants govern obtaining credentials
stored there. No workspace permission or per-hook cell allowlist is needed.
The hook's grant also applies when preparing a workspace declared on its include.

After successful source loading confirms an optional hook is absent, its
`if_missing` outputs run without entering the workspace declared on that include.
c2j does not evaluate that workspace's selectors, look up its target, or fetch it.
Source discovery still runs and can require Git access: `from_current` includes
saved unpushed hook additions and removals in the consuming workspace.

Fallback expressions use the incoming caller's `context.workspace` and
`context.git`, with the include's bound inputs and variables. An explicit candidate
input still names the selected consuming candidate. The fallback retains empty
hook authority and normal output validation, retries and catch handling. A
workspace on an enclosing node still applies; put a workspace there if it must
be entered even when the hook is absent. Ordinary empty sequences retain their
workspace behavior. Present hooks retain their declared execution workspace.

The load result records this choice. Retained legacy loads without the decision
keep their original workspace entry and fallback input/context behavior during
resume, retry, restart and replay. Discarding that load on restart permits a fresh
decision. Upgrade both compiler and task workers to obtain suppression for new
invocations; a combination with an older peer conservatively keeps the legacy
path. This does not repair an already failed workspace or repeat publication.

Deploy c2j with a JobDB server supporting the lease cell lookup API (the c2j
dependency includes commit `6bcbb4e`). Older servers have no lookup fallback.

### Updating hooks through a child job

Set `source_hooks: from_base_with_rebase` to keep hook improvements separate from
the work being checked:

1. The parent starts on upstream A and runs A's hooks against its candidate.
2. If a hook needs fixing, the parent starts a child job to make and validate the
   hook change. That child's recipe can use `from_current` to test its edited hook.
3. After those changes pass review and are published upstream as B, the parent
   explicitly rebases onto B.
4. The parent's next hook invocation uses B's updated definition against its
   rebased candidate.

Completing a child job does not automatically adopt its changes. Publication and
the parent's rebase are explicit steps. This is the recommended pattern when a
job needs improved checks: it can adopt reviewed hook changes without using its
own unreviewed hook edits to approve itself. Use `from_base` when checks must stay
fixed for the whole job, or `from_current` when testing candidate hook changes.

Static validation checks the caller's contract and uses its output shape as a
placeholder. It does not fetch a hook or predict whether it will exist at runtime.

## Permission administration

Hook permissions live exclusively in jobdb configuration. Each entry is keyed by
its exact repository-relative hook path. All fields in the recipe `perms` schema
are supported, including secret resolution, job submission, and limits. No grants
means no hook JobDB capabilities; ordinary operation defaults do not restore them.
The secret provider retains the final authorization decision.

Choose `--tenant-wide` or `--cell CELL` explicitly. `CELL` accepts a registered
name or alias, not a repository locator. The editor resolves it to the immutable
cell ID. `--jobdb URI` selects the tenant; endpoint
configuration and `--embed` follow the other c2j administration commands.

```sh
c2j hooks perms add .c2/recipes/hooks/check.yaml \
  --tenant-wide --secret TEST_TOKEN --trust-candidate-code

c2j hooks perms clear .c2/recipes/hooks/check.yaml --cell service
c2j hooks perms add .c2/recipes/hooks/check.yaml \
  --cell service --submit-jobs --trust-candidate-code

c2j hooks perms remove .c2/recipes/hooks/check.yaml \
  --cell service --submit-jobs

c2j hooks perms get .c2/recipes/hooks/check.yaml --cell service
c2j hooks perms list --all-cells
c2j hooks perms clear .c2/recipes/hooks/check.yaml --cell service
c2j hooks perms inherit .c2/recipes/hooks/check.yaml --cell service
```

Cell reads show the stored tenant and cell values and their independent
revisions, plus the effective entries and their sources. They are not an atomic
two-scope read. `list --all-cells` lists configured policies by cell ID for the
cells visible to the caller. Edits report the new snapshot of the edited scope
only; use `get` or `list` to refresh the effective view.

For scripts, add `--json`:

```sh
c2j hooks perms list --all-cells --json
c2j hooks perms get .c2/recipes/hooks/check.yaml --cell service --json
```

Each snapshot has `tenant_id`, `revision`, optional `cell_id`, and a `value`
field only when stored. `get` and scoped `list` report `tenant`, optional `cell`,
and `hooks`; `list --all-cells` reports `tenant` and `cells`. Edits report
`operation` and `snapshot`.

| Command | Effect |
| --- | --- |
| `add HOOK --secret NAME` / `add HOOK --submit-jobs` | Add selected grants with explicit source trust. Repeat `--secret` for more names. |
| `remove HOOK --secret NAME` / `remove HOOK --submit-jobs` | Remove selected grants, retaining an explicit empty entry if necessary. |
| `set HOOK --policy-json JSON` | Replace this hook's entire permission and trust entry; `-` reads stdin. |
| `clear HOOK` | Store an explicit deny for this hook. |
| `inherit HOOK --cell CELL` | Remove the cell override, restoring tenant inheritance. |
| `get HOOK` / `list` | Show stored values, revisions and effective entries with their sources. |
| `list --all-cells` | Show tenant defaults and configured cell documents. |

A cell entry replaces the tenant entry for that hook. An absent override inherits;
an explicitly empty override denies, even if a tenant default is added later.
Cell `add` and `remove` require an existing local entry. Use `set` to provide a
complete override, or `clear` to start with no grants. Each write uses only the
edited scope's revision and fails on a concurrent change; provide
`--expected-revision` to apply a revision from an earlier read. Tenant defaults
are not a mandatory ceiling. Job-wide and callsite limits still apply.

An admin client can delete a stored tenant default with
`Editor.Apply(ctx, tenantSnapshot, PolicyEdit{Hook: path, Operation: DeleteTenantEntry})`.
This is not a CLI command. It removes just that path, or removes just the
tenant policy key if that path was the last entry. It rejects a cell snapshot,
an absent entry, and invalid stored policy. A revision conflict is returned
without a reread or retry. The cell override is untouched. Deleting a tenant
default can change grants on a later worker read when no applicable legacy
repository override supplies the hook entry.

`add` requires either `--trust-candidate-code` or `--candidate-commit FULL_SHA`.
The latter still requires the invocation's **candidate** to equal that commit,
regardless of `source_hooks`; choosing upstream hook code does not broaden the
permission grant to other candidates. Trust is stored separately for
each granted capability. Changing existing trust through `add` requires
`--replace`. `set` replaces the complete entry, for example:

```json
{
  "perms": {
    "jobdb": {"secrets": {"resolve": ["TEST_TOKEN"]}},
    "limit": {"jobdb": {"secrets": {"resolve": ["TEST_TOKEN"]}}}
  },
  "source_trust": {
    "jobdb.secrets.resolve": {"TEST_TOKEN": {"mode": "candidate"}}
  }
}
```

The editor stores `_c2j_hook_policy_tenant` in tenant configuration and
`_c2j_hook_policy_local` in cell-local configuration. The cell document contains
`version: 1` and a `hooks` map, with no repository field. It stays with the cell ID
after a repository change. The editor requires exact JSON field names, including
for source trust; case variants are invalid. Literal JSON `null` is invalid, not
absence. Malformed relevant policy is not used and does not fall back to
inheritance.

The editor neither reads nor migrates repository-keyed overrides. **These
cell-local edits do not yet affect workers.** Until the separate worker rollout,
workers still use the existing tenant default key and their legacy
`_c2j_hook_policy_cell_<sha256(canonical repository identity)>` documents. A CLI
effective view of cell-local policy is not a report of current worker authority.

With execution-scoped hook policy, an enabled hook uses the same configuration
snapshot as ordinary `context.config` inputs. JobDB caches the first successful
read for one live execution. A hook that has not finished loading can see edits
when the job resumes in a new execution. A completed load records its decision
and replays it without reading configuration. Validation and disabled hooks do
not resolve hook policy. An edit does not revoke an already recorded decision;
immediate credential revocation belongs at the secret provider.

To roll out this format, deploy readers for both formats and make the updated
recipe admission schema available. Drain or stop all old workers that can claim
`recipe` jobs, and prevent old images from returning, before setting
`C2J_WRITE_EXECUTION_HOOK_POLICY=true` in every submitter, including workers that
submit children. The setting defaults to off. Unmarked jobs retain their
recorded policy and task sequence. Restarts retain the original start format.
Turning off new writes does not convert already accepted jobs or make a worker
downgrade safe.

Delegated tokens cannot read or write configuration. Administration commands
reject an execution context before discovering provisioning credentials. No
permission command resolves secret values.

## Execution boundaries

Configured authority belongs to the hook, not its shared caller. Input secret
materialization and direct resolution both check that authority, including when
values have been cached. Cross-repository includes retain their explicit
permission boundaries: same-repository includes inherit authority, while foreign
includes need explicit delegation. External recipe and op references accept
branches and tags, including when secrets or other permissions are delegated.
They use ordinary include/op resolution; authors need not supply a full commit
SHA. Local selector ops use the hook source repository and commit; that commit
must currently be fetchable by the extension source loader. Ordinary ops and
relative recipe includes support unpushed candidates.

Hooks may submit recipe children through c2j's controller. The controller replaces
any claimed inherited authority with the actual ceiling and consuming-repository
binding. Execution-scoped children resolve their own hook policy; children of
legacy hooks keep the captured legacy policy even after activation.
Raw delegated tokens have job submission disabled for this path. Arbitrary child
job types are rejected. Candidate-code grants may propagate within that ceiling;
commit-bound grants authorize the recorded invocation and are withheld from
arbitrary child bodies. A child's hook callback must satisfy both its applicable
hook policy and its inherited ceiling.

Hooks and their included recipes may declare `extensions.functions` using the
same CEL package loader as other recipes. Floating package references are resolved
when the hook definition is loaded and recorded for retries and replay. Imports
are available inside that hook invocation alongside inherited CEL functions.
Local package selectors use the hook source repository and recorded source commit;
like local selector ops, the package loader currently requires a fetchable commit.
CEL package execution keeps its existing behavior; any future changes should
apply to ordinary includes and hooks alike. Provider-side hook identity
authorization is outside this implementation.
