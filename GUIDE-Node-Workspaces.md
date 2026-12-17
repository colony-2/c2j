# Run a recipe node in another cell

Use `workspace` to run an operation or a group of operations against another cell's repository. The job keeps its original identity, and execution resumes in the enclosing workspace when the node exits.

```yaml
id: inspect-dependency
version: "1.0.0"
sequence:
  - id: inspect
    workspace:
      cell: cellB
      ref: main
    op: command_execution
    inputs:
      working_directory: "{{ context.environment.op.worktree_path }}"
      run: "git status --short; cat README.md"
  - id: continue
    op: command_execution
    inputs:
      working_directory: "{{ context.environment.op.worktree_path }}"
      run: "echo Back in the job's original workspace"
outputs:
  report: "{{ sequence.inspect.outputs.stdout }}"
```

The field accepts an object with required `cell`, optional `ref`, and optional
`initial: empty` for a new Git history. See [empty workspaces](GUIDE-Empty-Workspaces.md)
for initialization and first publication. `cell` and `ref` accept nonempty literal strings or runtime templates. It is available on recipe roots, operations, sequences, state machines, individual states, child groups, and include call sites. Put it on a shared definition or a containing sequence; `shared` reference overrides are not supported.

## Share changes among descendants

Every explicit declaration creates a fresh logical workspace. Descendants without a declaration share its snapshots. Two sibling nodes selecting the same cell get separate workspaces. Group work in a sequence to retain changes between operations:

```yaml
sequence:
  - id: analyze
    workspace: {cell: cellB}
    sequence:
      - id: prepare
        op: command_execution
        inputs:
          working_directory: "{{ context.environment.op.worktree_path }}"
          run: "printf 'temporary analysis\n' > analysis.txt"
      - id: report
        op: command_execution
        inputs:
          working_directory: "{{ context.environment.op.worktree_path }}"
          run: |
            cat analysis.txt
            cp analysis.txt "${{ context.environment.op.outbox }}/report.txt"
    outputs:
      report: "{{ sequence.report.outputs.stdout }}"
```

Selecting the current cell explicitly also creates a fresh workspace. Nesting cellC inside cellB suspends B's state and resumes it afterward. A state-machine declaration shares state across its states and loops; a declaration on an individual state starts fresh on each state entry. Retries and replay within an existing invocation reuse its workspace.

Workspaces are logical, durable state. Every task can run in a different temporary checkout on a different worker. Changes are carried by the existing Git snapshots and thin packs. `const: true` retains its existing meaning: task changes do not advance the snapshot.

Compatible tasks for the same job on one worker reuse downloaded Git history, but each attempt still gets fresh checked-out files, an index, refs, hooks, and local Git configuration. If the origin can only supply shallow history for a checkout, the worker uses a private clone instead of adding incomplete history to the shared base. The worker removes drained attempt directories and keeps staged output files only until JobDB takes them. This does not limit durable artifact storage. The Git cache is local to the worker: a replacement still needs the recorded source commit and any saved snapshot, not just the current branch tip.

Idle pruning retains selected tips and saved workspace dependencies, not every ref advertised by the origin. Remote-tracking branches and tags remain available to Git commands without a manual fetch. If their objects are no longer cached, the worker fetches them into the private checkout and removes them with the attempt. This can add a transfer and temporary disk use for each attempt that needs to materialize pruned refs. If a saved snapshot still needs published ancestry that is not in the checkout, the worker retries the restore in a private clone at the same recorded base.

## Select a cell dynamically

Selectors are evaluated in the incoming context before entering the workspace. They can use visible inputs, earlier outputs, inherited vars, and transition data. Node-local vars and op defaults resolve after entry and see the selected workspace. Composite input bindings retain caller-side evaluation.

```yaml
id: dynamic-inspection
version: "1.0.0"
input_schema:
  target:
    type: string
    default_value: cellB
inputs:
  target: "{{ inputs.target }}"
sequence:
  - id: inspect
    workspace:
      cell: "{{ inputs.target }}"
      ref: main
    op: command_execution
    inputs:
      working_directory: "{{ context.environment.op.worktree_path }}"
      run: "git log -1 --oneline"
outputs:
  summary: "{{ sequence.inspect.outputs.stdout }}"
```

Cell names resolve through JobDB's registry using the owning lease's `LookupCell` API. This works with job submission disabled and with targets excluded from submission scope. Git credentials and the Git server authorize repository access; no workspace permission is required. Optional `workspace.repo` and captured naming configuration supply portable repository assertions, never identity. An assertion must match the registry. Repository URLs and local paths are not cell names. Clients using `recipejob.ResolveTarget` provide a registry resolver and use `BuildStartJob` to preserve the resolved assertion. Workers never consult their current directory's project configuration.

Hooks support the same workspace placements. Their code, source-trust candidate, and configured permissions remain tied to the consuming repository while execution uses the selected workspace. See [hook workspaces](GUIDE-Local-Recipe-Hooks.md#running-a-hook-in-another-workspace).

The default ref follows target resolution: configured self/root refs when applicable, otherwise `main`. For a symbolic ref, entry records an initial observation. Until repository changes are accepted, each task attempt selects a valid hash for that ref during workspace preparation. Consecutive tasks, including steps of one operation and retries, may select different hashes. Const and no-change tasks do not pin later tasks. A running task keeps its selected checkout; completed replay uses recorded results without fetching again. Local paths require access from the worker; use portable Git repository locations for remote workers.

The first accepted repository change fixes the candidate and its base. Later operations restore that snapshot until an explicit Git integration operation advances it. An explicit `rebase`/`thinpackrebase` advances the active snapshot base and HEAD, so the patch diff excludes incorporated upstream changes. It also adopts its selected base when there are no local commits. A full commit ref is fixed from entry. Empty workspaces keep their creation semantics.

Restart reconstructs state from its retained prefix. Discarding the first write allows new operations to follow the branch again; retaining a write preserves its candidate. A previously completed plan or approval remains a historical result and is not automatically revalidated against a newer branch.

`context.workspace.initial_hash` identifies the entry observation. `context.workspace.task_base_hash` is retained for legacy operation observations; `context.git.execution.base_hash` and `head_hash` describe the restored task. Accepted candidate bases take precedence over observations. Cell-hook pin/load tasks retain their selected recipe source without accepting it as workspace work. Unpinned hook-body tasks may select different hashes; accepted hook-body changes propagate normally. Hook source selection remains separate: `source_hooks: from_base` deliberately uses the historical entry observation, `from_base_with_rebase` uses the active base, and `from_current` uses the observed candidate. None of these source selections alone accepts repository changes.

Symbolic workspace resolutions record `ref_policy: follow-per-task-until-change`. Tasks resolve their bases without separate `workspace-base` or `hook-base` chapters. The named-cell release requires fresh JobDB storage; old histories are incompatible. Exact snapshots stay pinned through replay and restart. Upgrade clients and workers together.

The corrected reader supports existing histories. Unchanged older readers are not guaranteed to understand new hook-state handoffs even when task names are unchanged; upgrade embedded story/replay consumers such as Cortex as well as the CLI.

## Context and results

| Field | Meaning inside a cellB workspace owned by a cellA job |
| --- | --- |
| `context.workflow.cell` | cellA, the owning job |
| `context.workspace.cell` | cellB, the working data |
| `context.workspace.scope_id` | Stable identity for this workspace invocation |
| `context.git.*` | cellB's repository, base, author, and current snapshot |
| `context.environment.*` | Current task's worktree, inbox, and outbox paths |
| Recipe and extension sources | Original recipe source, with existing source-resolution rules |

`context.workspace.cell` is also available outside overrides, where it defaults to the owning cell. Commands receive `C2J_WORKSPACE_CELL_NAME` and, for overridden workspaces, `C2J_WORKSPACE_SCOPE_ID`. Existing `C2J_CURRENT_*` variables continue describing job provenance.

Normal node outputs and artifacts remain available through `sequence.<id>` or `states.<name>`. Returning to the parent never adopts the selected workspace's commit. The implicit job-result snapshot belongs to the submitted root workspace, even if the last node—or recipe root—uses another cell. Foreign snapshots and diffs remain in task history with workspace provenance. Internal snapshot filenames (`__git_state_thin_pack__`, `diff_from_parent.diff`, and `diff_from_base.diff`) are reserved in managed-workspace outboxes.

A workspace selection does not change the job's tenant, ownership, execution image, or node execution requirements. It does not reload the recipe from the selected cell. Use `execution_needs` when work needs different execution resources.

Explicit child recipe operations and child groups default to the active workspace's cell and Git data. They receive the matching snapshot when inheriting unmerged changes, while maintaining an independent child lineage. Awaiting their result does not adopt child changes. An explicit child cell override resolves its repository through JobDB; `cell_repo` supplies an optional assertion.

This isolation also applies at the implicit root, before or after a consultation, and to `const` await nodes. Child thin packs and diffs remain available through the result's `outputs.artifacts` references with their original child job/task keys; they are not attached as the awaiting task's automatic snapshot. Child user artifacts continue to propagate normally. For child groups, use each child's artifact map to distinguish evidence with the same filename.

## Persistence and deployment

“Ephemeral” means there is no automatic merge or push to the target cell. Snapshotting still preserves work for retries and replay. Explicit Git publishing operations remain subject to existing runtime credentials and external controls; this feature adds no read-only restriction or approval flow.

Repository access failures fail the node and can use normal catch handling. There is no fallback to the original workspace. Git context patches stay inside their workspace boundary.

Recipe validation and isolated recipe-test mocks do not fetch workspace repositories. Use an embedded or deployed runtime for tests that need real checkout, snapshot, and restore behavior.

Upgrade recipe compilers and task workers together before submitting recipes that use `workspace`. Hosts registering task workers individually must register `compiler.NewWorkspaceResolutionTaskWorker()` and use the updated c2j JobDB schema. Older compilers can ignore unknown YAML fields; mixed old/new worker fleets must not admit these recipes until upgraded. Recipes without the field retain their existing task history and snapshot behavior.

Brokered child submissions preserve compiled include metadata, including workspace-bearing includes. Update the submitting CLI and the parent broker worker together when using this support. Authored recipes still cannot supply `__c2j_internal` metadata.

Artifact dependencies are captured in the task input snapshot. Completed tasks replay their recorded outputs without rebuilding inputs or restore packs. The execution-scope migration requires fresh jobs; old task histories are not converted or repaired.

## Regression coverage

The Go suite exercises root and explicit-workspace child result readers, failed-child evidence, and real merged children with parent candidate snapshots, both with and without consultation and `const` awaits. The default-recipe compatibility CI job also runs the recipes repository's complete `recipe-tests/run-defaults.sh` suite against the built CLI. Its build/evolve lifecycles include broker submission, worker replacement at the child wait, real verification, and both cells' squash merges. The pinned recipe fixtures require the [companion evidence-export patch](testdata/recipe-compatibility/README.md).

Run that suite locally with disposable test cells and a local c2ops checkout:

```sh
C2J_BINARY=/absolute/path/to/c2j \
C2OPS_REPOSITORY=/absolute/path/to/c2ops \
C2J_TEST_LOG_DIR=/tmp/c2j-recipe-regression-logs \
  /absolute/path/to/recipes/recipe-tests/run-defaults.sh
```

See [named cells](https://github.com/colony-2/c2j/blob/main/GUIDE-Named-Cells.md) for explicit registration, permissions, and the storage cutover.
