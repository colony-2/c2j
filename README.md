# c2j

`c2j` is the local job-oriented CLI for submitting and running recipe jobs through JobDB.

Use it when you want to:

- submit a recipe job from a named recipe or a local recipe file
- run or continue an existing job
- count and claim available jobs for external scheduling
- run a tenant worker loop with bounded local concurrency
- use the embedded local runtime for fast iteration
- inspect the current cell configuration used for job targeting
- list jobs for a cell

Examples below assume you are running from the repo root.

For grouped recipe submissions and ordered receiver contributions, see the
[recipe grouping guide](GUIDE-Recipe-Grouping.md).

Use [parallel recipe branches](GUIDE-Parallel-Recipes.md) to run independent inline nodes as separate jobs and join their results.

For log levels and selective DEBUG output, see the [logging user guide](GUIDE-Logging.md).
For shared logger configuration across C2J, JobDB, Pulse, and Cortex, see the
[logging integration guide](GUIDE-Logging-Integration.md).

For resolving agent-returned paths against published artifact names, see the
[`path_match` user guide](GUIDE-Path-Matching.md).

For selecting restart points and inspecting context before a patch, see the
[restart CLI and context API guide](GUIDE-Restart-Context.md).

For Python script libraries, retained virtualenvs and CLI/native dependencies, see
[execution tools](EXECUTION_TOOLS.md#python-script-environments).

For execution requirements, actual allocation inputs, compatibility filtering,
job status, progress, handoffs, and child-job lineage, see the
[execution tracking user guide](GUIDE-Execution-Tracking.md).

For schema-driven human input and document review using existing artifact
attachments, see the [recipe author's guide](GUIDE-Review-Recipe-Authors.md)
and [application integration guide](GUIDE-Structured-Input-And-Review.md).
Reviews use one `input` op with `form.kind: review`, ordinary questions, and
stored document references. No review extension or preparation recipe is needed.

Recipes can declare an `execution` block for CPU, memory, scratch, a provider-defined `base`,
and capabilities such as `docker` or `virtualization.kvm`. Capability
requirements combine by union; providers report actual capabilities separately.
Use repeatable `--require-capability NAME` for submission and
`--execution-capability NAME` for supplied facts. See the
[capability contracts](pkg/execution/README.md#execution-capabilities).
Use `c2j execution bases` to see allowed capabilities and CPU/memory ranges,
including explicit restrictions. `bases check` explains a complete request;
`--json` provides structured output. Operators can edit one base, capability or
range through focused commands; see the [base catalog guide](GUIDE-Execution-Base-Catalog.md).

Node-level `execution_needs` adds scoped requirements and templatable resource/base overrides that
inherit within a job and restore the parent on exit. Completed tasks replay
without requesting their historical environments. Pass actual executor facts using individual `--execution-*` flags
or `C2J_EXECUTION_*` variables. If requirements change or the environment is
insufficient, execution yields the same job and reports `environment_required`.
A provisioner can then resume it in a compatible environment; c2j does not
provision resources itself. Listings show submission/latest-yield requirements
only for waiting jobs; in-flight needs are not presented as current snapshots.

Commands and extensions execute directly in the worker environment. Provision
any container isolation externally. Operation-level Shai execution has been
removed; see the [breaking release notes and migration](RELEASE-NOTES-Remove-Op-Sandboxing.md).

## JobDB upgrade compatibility

The typed-route JobDB update requires fresh format-3 databases/artifact storage
and matching server/worker versions; existing jobs are not migrated. Job and
task types now travel separately, preserving existing task names. Read
[the upgrade notes](JOBDB_UPGRADE_NOTES.md) before deploying it. No existing data
is automatically reset.

## Command Summary

```bash
c2j self
c2j cells
c2j init
c2j version
c2j submit
c2j run
c2j run one
c2j run with-lease
c2j ready
c2j list
c2j job log JOB
c2j job snapshot JOB --task TASK --dir ./recovered
c2j job cancel OLD --superseded-by NEW
c2j job clear-crash-concern JOB --reason 'worker issue fixed'
c2j test
```

Use `go run ./cmd/c2j --help` or `c2j --help` to see the full command tree.

See [Inspect jobs and recover saved work](GUIDE-Job-Inspection.md) for task outputs,
artifact downloads, child-job inspection, and cumulative snapshots exported as
ready-to-use Git checkouts.

Use `c2j job metrics JOB` to inspect tagged task counters, gauges and histograms.
[Task metrics](GUIDE-Task-Metrics.md) explains emission, automatic timings,
CPU coverage, ordinal/scope filters and completion snapshots.

Use `c2j job cancel OLD --superseded-by NEW` to cancel OLD and confirm its link
to an existing NEW job on an authenticated, supersession-capable remote JobDB.
See [linked cancellation](GUIDE-Job-Inspection.md#cancel-a-job-and-link-its-successor).

Use `c2j job clear-crash-concern JOB` to restore a job's crash credit and allow
normal scheduling to resume on the same job. It supports `--jobdb`, `--embed`,
`--reason`, `--worker-id`, and `--json`. See [crash-concern recovery](GUIDE-Cortex-RecipeJob-API.md#clear-crash-concern)
for the CLI and public Go API used by hosts such as Cortex.

## Version Information

Use the `version` subcommand to identify the exact executable you are running:

```bash
c2j version
```

Release builds report the release version injected by the release pipeline. Local
`go build`, `go run`, and `go install` builds fall back to Go's embedded VCS
metadata, so untagged builds include the current git revision when it is
available. Dirty suffixes are only included when Go reports that the worktree was
modified at build time.

JobDB execution headers and activation records use the same build information:
`consumer_versions.c2j` records the version, and `consumer_versions["c2j.commit"]`
records the full Git commit when known. Release and Nix builds stamp both values
even with Go's VCS stamping disabled. Applications embedding c2j report its Go
dependency version; they can supply provenance overrides when registering workers.

See [Execution tools](EXECUTION_TOOLS.md) for repository `packages` in `.c2/config.yaml`,
pnpm/uv tools, Nix native libraries, and provider-owned cache storage.
See [Extension ops](EXTENSION_OPS.md) for authoring, publishing, and invoking prebuilt Nix ops.

## Nix package

The Nix package contains only the `c2j` executable, with no Node/npm wrapper or
bundled tool runtimes. The package definition supports Linux and macOS on x86-64
and ARM64 for local builds. CI does not build or publish the Nix package.

```bash
nix run github:colony-2/c2j/main#c2j -- version
# Install into your profile:
nix profile add github:colony-2/c2j/main#c2j
```

Pin a commit instead of `main` for reproducible builds. New revisions may require
local compilation because there is no automatic Cachix publication. `main` builds
report `unstable-<commit>` as their version. Runtime tools such as Git, Nix, pnpm,
and uv are supplied separately by the execution environment when needed.

Maintainers: `nix build .#c2j` builds the executable; `nix flake check` also runs
its installation checks. After changing Go dependencies, update `vendorHash` in
`nix/package.nix` to the hash reported by a build with `lib.fakeHash`.

## Quick Start

### 1. Check current-cell resolution

`submit` targets the current cell by default. That usually comes from `.c2/config.yaml`, but supported project types can also be auto-detected.

Configuration now lives in `.c2/config.yaml`; the old `.c2j` directory is not
searched or migrated automatically. Move existing configuration and recipes to
`.c2` before running this version.

Inspect the resolved config:

```bash
c2j self
```

List configured dependency routes:

```bash
c2j cell list --dependencies
```

Generate a starter config if needed:

```bash
c2j init --stdout
```

If the current directory does not resolve as a cell, either:

- create `.c2/config.yaml`, or
- pass `--cell NAME` explicitly to `submit` or `list`; `submit` also accepts an optional `--cell-repo REPO` assertion

### 2. Register the cell, then submit and run a build job

Register the `self.cell` name and repository shown by `c2j self` in the target
JobDB before first submission. For an embedded runtime:

```bash
c2j cell create <cell-name> --repo <repository> --jobdb embed:///
```

Fresh embedded stores initialize the local `0` and `c2` projects. Existing stores
require explicit offline JobDB migration and project installation; see
[embedded upgrade requirements](pkg/executionruntime/README.md#resource-backoff).

#### Create and list projects

Projects are identified by immutable IDs, not names. To create a local project,
list the catalog, then register a cell in that project:

```bash
c2j project create --embed --name reports --request-id create-reports-1
c2j project list --embed --name reports
c2j cell create <cell-name> --repo <repository> --jobdb embed:///PROJECT_ID
```

Creation accepts `--description` and repeatable typed metadata, for example
`--metadata 'retentionDays=30' --metadata 'department="finance"'`. If you omit
`--request-id`, c2j prints a generated ID to stderr before creating anything.
If a response is lost, repeat the same command with identical project inputs
and that request ID. Use `--json` for the creation receipt or a list page.
List returns one page; pass the next token with `--page-token`, keeping the same
`--name` filter and `--page-size` (default 50).

For remote catalog commands, `--jobdb https://jobdb.example.com` and
`--jobdb https://jobdb.example.com/PROJECT_ID` target the same catalog. Ordinary
remote commands still use `https://jobdb.example.com/PROJECT_ID`; bare
`embed:///` still selects local project `0` for ordinary commands. An explicit
`--jobdb` or `--embed` takes precedence over `C2J_JOBDB` and then repository
config. Remote catalog access requires authorization at the existing JobDB
administrative ingress and uses `JOBDB_BEARER_TOKEN` when set. Neither command
is available inside a task or through its broker. Embedded list does not
initialize or repair a database.

#### Submit the build

Configuration alone does not register a cell. Submissions use the build recipe:

```bash
c2j submit "Implement the new endpoint" --run --embed
```

That does all of the following:

- starts an embedded JobDB runtime
- submits the job
- resolves the shared build recipe directly from `colony-2/recipes`
- immediately executes it against the target cell

See [submitting jobs](#submitting-jobs) for the hosted recipe names and [advanced recipe selection](#advanced-recipe-selection) for custom local files.

### 3. Continue or inspect a job later

Find recent jobs for the current cell:

```bash
c2j list --self --embed
```

Continue a submitted job:

```bash
c2j run --job-id <job-id> --embed
```

## Current Cell Commands

### `c2j self`

Run this at the start of an agent task to discover the current execution and
available c2j actions:

```bash
c2j self
c2j self --json
```

Inside a command or extension operation, it reports job/tenant/goal identity,
engine task ID and task attempt, invocation, active workspace and paths, lease
state, renewable expiry, operation deadline, effective permissions, and inherited
child restrictions. Extension authors need no additional setup. Recipe operation
retries can create a new engine task ID with task attempt 1; the task attempt is
not the recipe retry count.

The action table distinguishes permission (`granted`, `denied`, `unknown`) from
availability (`ready`, `unavailable`, `unknown`) for submission, both workspace
submission modes, and `c2j secret get NAME`. Follow the reported routes and
restrictions. Recheck after a lease or permission failure. `ready` means the
runtime has the grant and route; it does not guarantee that a particular request
or secret lookup will succeed.

Outside a running task, the report explicitly says **standalone**: no current
job, task, lease, or task workspace is detected. Standalone JobDB permissions
remain **unknown**, even when a connection is configured. Without cell config,
`self` still returns a useful report and exits successfully. Advertised execution
context with a missing, old, or unreachable helper reports unknown authority;
it never falls back to treating the process as standalone.

JSON retains the existing cell keys (`short_name`, `repo`, `ref`, `root_repo`,
`root_ref`, `pattern`, `packages`, `config_path`, `jobdb`) and adds
`schema_version: 1`, `observed_at`, `execution`, `workspace`, `lease`,
`permissions`, `capabilities`, and `diagnostics`. Unknown identifiers are `null`.
The cell resolved from the working directory is distinct from the task workspace,
so changing directories does not change the reported job. Parent identity is
currently `null` because operation context does not carry that metadata.

Inspection reads runtime metadata without resolving secrets, issuing credentials,
renewing leases, or probing authorization. Lease validity is `last_known`, not a
fresh JobDB validation. Helper requests time out after two seconds. Configuration
commands receive a separate two-second context deadline. URLs and registered secret values are
redacted. Use structured statuses, rather than exit status, to decide what is
known: a useful partial report also exits successfully.

### `c2j cell create` and `c2j cell list`

Explicitly register each cell before submitting work (`root` is an ordinary name):

```bash
c2j cell create root --repo github.com/acme/root
c2j cell create payments --repo github.com/acme/payments
c2j cell list --all
c2j cell list --state ALL --json
c2j cell list --dependencies
```

`c2j cells` is also supported. The default lists active cells visible in JobDB;
`--state ALL` includes retired cells. `--dependencies` displays configured routing
entries with `short_name`, `repo`, and optional `description`. Routing entries do
not grant authority or register cells. Creation registers a name and repository
mapping; it does not create a Git repository. Within a recipe operation,
`perms.jobdb.cells.create: true` enables creation through the current task's
restricted lease; optional `cells.cellNames` restricts the names. Creation is
denied by default and does not grant submission access to the created cell.
Use `--request-id KEY` to reconcile retries. See [Named cells](GUIDE-Named-Cells.md).

### `c2j cell add`

Add or update a manually listed dependent cell in the nearest `.c2/config.yaml`:

```bash
c2j cell add github.com/acme/auth --description 'Authentication service'
c2j cell add auth --description 'Identity and sessions' --stdout
c2j cell add auth --description ''
```

Short names require a configured or derived pattern. `--stdout` previews the
complete YAML without writing. Omitting `--description` preserves the current
description; an empty value clears it. Repeating the same edit leaves the file
unchanged. Edits preserve comments and unrelated config; YAML indentation may
be normalized. If no config exists, run `c2j init --no-skills` at the project root.

Manual lists support simple strings and detailed mappings, including mixed lists:

```yaml
pattern: 'github.com/acme/${{ cell }}'
dependents:
  - github.com/acme/shared
  - repo: github.com/acme/auth
    description: Authentication service
```

A manual list defines the complete allowed set and bypasses discovery filtering.
Automatically detected cells are used directly and stay live. Adding an already
detected cell without a description succeeds without writing. Adding undetected
cells or descriptions in discovery mode is not supported by this command;
descriptions currently belong to manual entries.

### `c2j init`

Writes a commented `.c2/config.yaml` template and installs bundled c2j skills for Codex-compatible agents.

```bash
c2j init
c2j init --stdout
c2j init --force
c2j init --no-skills
c2j init --with-op-skills
```

The generated template can derive values from the Go module in the current repo when `base: go` is appropriate. `--stdout` prints only the config and does not install skills.

`base: go` reads `go.mod` directly, with no Go installation or network access required. It derives the current repository from the `module` directive and discovers only direct dependencies: `require` entries without `// indirect`. Discovery uses declared module paths, not replacement destinations, and does not resolve versions or combine `go.work` modules. Keep `go.mod` current with `go mod tidy` during development.

To retain the previous command-based discovery, use `base: gocmd`. It requires Go on `PATH` and runs `go list -m` for the current module and `go list -m all` for dependencies, including transitive dependencies. Both bases retain the same repository normalization, pattern inference, filtering, and explicit config overrides. Automatic Go project detection and `c2j init` default to `base: go`.

Bundled skill install controls:

```bash
c2j init --skills-scope auto
c2j init --skills-scope project
c2j init --skills-scope user
c2j init --skills-force
```

`auto` currently installs to the project-local `.agents/skills` directory. `user` installs to `${CODEX_HOME:-$HOME/.codex}/skills`. Install metadata is recorded in `.c2/skills-lock.yaml`.

Refresh the installed skills independently of configuration:

```bash
c2j skills update
c2j skills update --scope user
c2j skills update --force  # replace locally edited bundled skill folders
```

Run from the project root. This installs the bundle shipped in your c2j binary;
upgrade c2j first for newer references. It preserves local edits by default and
reports skipped skills. It does not fetch live GitHub skills or install c2ops
executables. The c2ops catalog records the upstream revision it was reviewed
against. Reload the agent session after updating. See the
[skill CLI reference](skills/c2j-operations/references/cli-reference.md).

You can also install the repo skills directly with the public `skills` tool:

```bash
npx skills add colony-2/c2j
```

## Submitting Jobs

Submissions create independent jobs. To recover an ambiguous response for a
prepared submission, use `--job-id ID` with `--request-file PATH` and replay the
saved request with `--replay PATH` under the same authority. This does not replay
a job's execution history; that is a read by tenant and exact job ID.

### Submit a replacement job

```bash
c2j submit "Replacement work" --supersede OLD --jobdb https://jobdb.example/tenant
```

`--supersede` requires an authenticated remote with `JOBDB_BEARER_TOKEN`. Use
exact tenant and job IDs containing only ASCII letters, digits, `.`, `_`, `-`,
or `~`; `.` and `..` are not allowed. NEW gets a generated ID unless you set
`--job-id`. Embedded, task/broker, `--run`, `--request-file`, and `--replay`
submissions do not support this option.

After confirming submission of NEW, c2j attempts one linked cancellation of
OLD, with the reason `Superseded by job "NEW".` It leaves an already-finished
OLD unchanged. Only an exact read of OLD showing NEW confirms the link. A
confirmed link or finished-job skip exits successfully; a denied, unsupported,
or unconfirmed supersession exits nonzero but still reports the confirmed NEW
identity. With `--json`, inspect `supersession.status` and, when present,
`supersession.reason` alongside the usual submission fields.

Submission and cancellation are not atomic: NEW can become runnable before
the cancellation outcome is known. c2j does not roll back NEW, and you should
not blindly rerun after a partial failure. Wait flags still target exact jobs;
`--wait-job-success OLD` may block NEW if OLD is cancelled. To link two jobs
that already exist, use `c2j job cancel OLD --superseded-by NEW` instead.


### Basic forms

Submit a build job:

```bash
c2j submit "Implement the new endpoint" --embed
```

With no recipe option, c2j uses the shared build recipe directly:

- `git+https://github.com/colony-2/recipes.git//build.yaml@main`

Bootstrap does not look for a recipe in the target repository. This allows the shared recipe to configure credentials before accessing a private target. A local `.c2/recipes/build.yaml` does not override the default. The shared recipe still operates on the target cell's worktree, and its source is pinned and cached by the job execution machinery.

Use `--advanced-recipe build` to explicitly select `.c2/recipes/build.yaml` in the target cell's repository at its configured Git ref. Bare names keep the existing target-cell lookup behavior (including the missing-file shared fallback for `build`); uncommitted files are not used. With `--cell`, lookup uses the target cell, not the submitting project's recipes.

Every submission requires a non-empty prompt, passed as `inputs.prompt`. Omit the argument in a terminal to enter it interactively:

```bash
c2j submit --embed
```

For automation, provide the positional prompt, `--prompt-file PATH`, or a string `prompt` in `--inputs-json`/`--inputs-file`; missing prompts with non-terminal stdin fail immediately. Interactive prompts go to stderr, so `--json` stdout stays machine-readable.

To submit a prompt saved in a text file:

```bash
c2j submit --self --prompt-file prompt.md
```

`--prompt-file` reads a non-empty UTF-8 text file, preserving its whitespace and
line breaks. Relative paths are resolved from the current working directory.
It cannot be combined with a positional prompt or `inputs.prompt`, but other
inputs can still be supplied through `--inputs-json` or `--inputs-file`. It
leaves stdin available for subsequent interaction with `--run`.

### Waiting for jobs and time

Submit now and require all named dependencies and the optional earliest start
time before execution:

```bash
c2j submit "Clean up after both checks" --wait-job CHECK_A --wait-job CHECK_B
c2j submit "Continue after this build succeeds" --wait-job-success BUILD
c2j submit "Run this afternoon" --wait-until '1:30pm'
c2j submit "Run in January" --wait-until '2027-01-01 12:20'
c2j submit "Follow up later" --wait-job CHECK --wait-job-success REPAIR --wait-until 1h30m --json
```

`--wait-job` requires the exact job to reach any terminal outcome, including
failure, timeout or cancellation. `--wait-job-success` requires that exact job
to succeed; terminal failure prevents recipe execution and is recorded as a
dependency failure. Retrying attempts, suspension and expired leases are not
terminal completion. Another candidate cannot satisfy an exact-job wait.

Inspect a wait with `c2j job dependencies show CONSUMER WAIT`, list one
consumer's retained wait history with `c2j job dependencies history CONSUMER`,
or list currently pending waits on an exact producer with
`c2j job dependencies pending TARGET`. List commands return one JSON page and
accept `--page-size` and `--page-token`. Use the same authorized JobDB connection,
tenant, and filters for subsequent pages. These diagnostics do not fall back to
ambient JobDB credentials inside a task.

Each dependency flag takes one literal ID and can be repeated. IDs are trimmed,
commas remain literal, and identical requirements collapse in their original
order. Empty IDs, self-dependencies and naming one job under both job flags are
errors. Targets must already exist in the same tenant; JobDB validates targets
and cycles atomically at publication. A rejected publication can leave staged
history or artifacts, but no executable consumer.

`--wait-until` accepts one RFC3339 instant with `Z` or numeric offset, local
`YYYY-MM-DD HH:MM[:SS]`, local `H:MMam/pm` (case-insensitive), local
`HH:MM[:SS]`, or a positive Go duration such as `1h30m`. Local forms use the
submitting process's timezone. Clock-only input selects today if later than
the current local clock, otherwise the next calendar date. Ambiguous or
nonexistent local times are rejected; use an explicit RFC3339 offset instead.
Dated times must be in the future. Date-only input, timezone abbreviations,
bare numbers and day/month duration units are unsupported.

The time is resolved once after prompt input and before remote preparation or
workspace capture. Preparation consumes the delay; durations do not start at
dependency completion. The resolved UTC instant is printed on stderr with
nanosecond precision, leaving JSON stdout unchanged. Workspace files are
captured during submission, so later edits do not enter a delayed job. All wait
flags conflict with `--replay`; replay preserves the original resolved request.

The portable CLI interval is `1677-09-21T00:12:43.145224192Z` through
`2262-04-11T23:47:16.854775807Z`, with the future check applied in addition.
Eligibility is an earliest start condition: host/database clocks, polling and
worker capacity can delay actual execution. Listings expose mutable scheduler
availability, rather than immutable submission history.

Submission returns immediately without a waiting CLI. With `--run`, the existing
runner retries every five seconds and waits up to fifteen minutes by default.
Prerequisites need another worker; timeout or interruption leaves the durable
submission pending and does not change the prerequisite job.

Time submissions require updated c2j brokers/workers that preserve
`available_at`. This checkout pins JobDB
`v0.0.94-0.20261119021921-f885723cc03c`: toy retains future availability after
dependencies clear and reports the stored time; SQLite rejects availability
outside its representable range before publishing executable work. Native and
HTTP acquisition, broker submission through native/HTTP leases and submit-only
delegation, workspace capture and retained replay are checked locally.

PostgreSQL deployments require pgjobdb revision
`456b2e25750ae4fa69c23e427b1bbd2772445fe6` or a containing revision, including
its installed SQL, for upward microsecond rounding, readable-range validation
and UTC-safe reads. `runtime.NewSQLDB` applies that SQL; native SQL users must
run the backend installer's Apply and Verify steps. Updating only the Go code
does not update an existing database's functions. The CLI's portable range does
not narrow PostgreSQL's native API interval. A valid handle cannot detect an
intermediary that strips or weakens constraints; arbitrary such intermediaries
remain outside the supported-route guarantee.

### Build input contract

Build submissions include `type: build` alongside the prompt:

```json
{"prompt": "Implement the new endpoint", "type": "build"}
```

`type` is fixed to `"build"` for build submissions; it does not select a recipe. A matching `type` in `--inputs-json` or `--inputs-file` is accepted; a conflicting or non-string value is rejected before submission. The same contract applies to the default shared build and explicit selection of the name `build`.

The build recipe must declare these inputs and bind them for recipe logic:

```yaml
input_schema:
  prompt:
    type: string
    required: true
  type:
    type: string
    required: true
inputs:
  prompt: "{{ inputs.prompt }}"
  type: "{{ inputs.type }}"
```

Custom recipe names, explicit Git selectors, and local recipe files do not receive an automatic `type`; their own input contracts apply and any supplied `type` is preserved.

### Advanced recipe selection

For a custom recipe, explicitly opt into advanced selection:

```bash
c2j submit "Review the changes" --advanced-recipe review --embed
c2j submit "Review the changes" --advanced-recipe-file ./recipes/review.yaml --embed
```

Submit and run immediately:

```bash
c2j submit "Review the changes" --advanced-recipe-file ./recipes/review.yaml --run --embed
```

`--advanced-recipe` accepts a target-cell recipe name or explicit git selector. `--advanced-recipe-file` embeds a local YAML file, including uncommitted changes. These flags are mutually exclusive. The old `--recipe`/`--recipe-file` flags remain hidden, deprecated aliases on `submit`; `c2j test` retains its existing flag names. Custom names and explicit selectors do not get a hosted fallback; only the name `build` does.

Every recipe submission may contain `title` and `prompt`, even when the recipe
does not declare them. Both remain in the recorded submission and eligible text
is stored in job metadata. The recipe receives each field only if it explicitly
declares that name in `input_schema`. Other undeclared inputs still fail
validation. A recipe that reads the prompt should declare it:

```yaml
input_schema:
  prompt:
    type: string
    required: true
```

This behavior requires upgraded workers (or the updated Go evaluator library).
An upgraded CLI alone cannot change validation on an older worker. Existing
declarations retain their types, required fields and defaults; no schema-version
bump is needed. Previously rejected jobs need an explicit submission restart or
a new submission. Historical replay remains read-only and can report a history
mismatch where the old worker rejected inputs before recording a recipe scope.

### Passing inputs

Inline JSON:

```bash
c2j submit "Run the requested task" \
  --advanced-recipe-file ./recipes/my-recipe.yaml \
  --inputs-json '{"message":"hello"}' \
  --run \
  --embed
```

Inputs file in JSON or YAML:

```bash
c2j submit "Run the requested task" \
  --advanced-recipe-file ./recipes/my-recipe.yaml \
  --inputs-file ./recipes/test-inputs.yaml \
  --run \
  --embed
```

Positional prompt shortcut:

```bash
c2j submit "Summarize the repo" --advanced-recipe my-prompt-recipe --embed
```

The positional argument is merged as `inputs.prompt`.

When provided as nonblank text, `inputs.prompt` is also stored verbatim in job
metadata as `prompt` and exposed in job and recipe listing JSON. Empty values,
non-string values, and secret references are omitted from this metadata field.
This records the submitted prompt; it does not evaluate recipe defaults or templates.

Optional job title:

```bash
c2j submit "Update the review interface" --title "Improve review UI" --embed
```

`--title` inserts the supplied text as `inputs.title`. You can also supply `title`
in `--inputs-json` or `--inputs-file`. Custom recipes should declare `title` in
their input schema when consuming it. Undeclared `title` and `prompt` are
removed before recipe evaluation, including input-dependent profile selection. A nonblank string title is stored
verbatim
in job metadata and exposed as optional `title` in job, recipe-job, child-job,
and goal-candidate responses. Empty or whitespace-only values, non-string values,
and secret references are omitted from title metadata. Responses preserve stored
titles verbatim and do not generate a title from the prompt or goal ID; display
fallbacks belong to the client. Metadata captures submitted text, not evaluated
recipe defaults or later changes to inputs.

Rules:

- `--inputs-json` and `--inputs-file` are mutually exclusive
- the positional prompt cannot also be provided as `inputs.prompt`
- `--title` cannot also be provided as `inputs.title`, even if either value is empty

### Attaching files

Attach local files as job artifacts with repeatable `--artifact` flags:

```bash
c2j submit "Run the requested task" \
  --advanced-recipe-file ./recipes/review-docs.yaml \
  --artifact ./docs/brief.md \
  --artifact requirements=./docs/requirements.md \
  --run \
  --embed
```

`--artifact <path>` uses the file basename as the artifact name.
`--artifact <name>=<path>` sets an explicit artifact name.

Recipes bind submitted artifacts into an op inbox explicitly:

```yaml
sequence:
  - id: inspect
    op: command_execution
    artifacts:
      brief.md: '${{ context.artifacts["brief.md"] }}'
    inputs:
      run: 'cat "${{ context.environment.op.inbox }}/brief.md"'
```

To create an inbox file from a string or JSON value, use a [value artifact](pkg/artifacts/guides/VALUES.md).

### Starting from workspace state

Inside a running c2j task, reuse the immutable workspace state from the start of
that task:

```bash
c2j submit "Review this task's starting state" --from-workspace
```

To include changes made during the task, or submit from a local Git worktree:

```bash
c2j submit "Continue with these changes" --from-workspace-now
```

`--from-workspace-now` includes local commits, staged and unstaged tracked changes,
deletions, and non-ignored new files. It reuses an unchanged incoming snapshot and
captures changed contents without modifying your index, HEAD, or branch refs.
Neither flag pushes changes. Submitted state stays fixed if you edit files later.

The flags are mutually exclusive. `--from-workspace` requires a running task with
workspace-aware worker support. With either flag, the default target is the active
workspace's cell; an explicit `--cell` must match it. Without these flags, submission
continues to use the target cell's configured ref. Upgrade workers along with the
CLI to use workspace submissions.

### Choosing the target cell

Use the current cell:

```bash
c2j submit "Implement the new endpoint" --self --embed
```

Use another cell explicitly:

```bash
c2j submit "Improve retry behavior" \
  --cell root \
  --embed
```

`--cell` accepts a JobDB cell name. Use `--cell-repo REPO` for an optional
repository assertion. Every cell must be created explicitly with
`c2j cell create NAME --repo REPO` before submission, including `root`.

Rules:

- `--self` and `--cell` are mutually exclusive
- if no `--cell` is given, `c2j` behaves as if you targeted `--self`

### Getting machine-readable output

If you only want the submitted job identity:

```bash
c2j submit "Implement the new endpoint" \
  --json \
  --embed
```

This emits:

```json
{
  "tenant_id": "0",
  "job_id": "job-...",
  "recipe": "build"
}
```

Note:

- `--json` and `--run` are mutually exclusive

See [Including recipes from Git](GUIDE-Includes.md) for eager includes and opt-in
`include: {bind: late, recipe: ...}` with immutable Git selectors, recovery and
unpublished validation commands.

## Node workspaces

Use `workspace: {cell: cellB}` on a recipe node to run against another cell's data. Every explicit declaration starts a fresh workspace; descendants share its durable Git snapshots. Cell and optional `ref` values accept runtime templates. When the node exits, execution resumes in the enclosing workspace without adopting its changes or publishing to the target cell.

```yaml
sequence:
  - id: inspect
    workspace: {cell: cellB, ref: main}
    op: command_execution
    inputs:
      working_directory: "{{ context.environment.op.worktree_path }}"
      run: "cat README.md"
```

`context.workflow.cell` remains the owning job's cell; `context.workspace.cell` and `context.git.*` describe the active workspace. See [Run a recipe node in another cell](GUIDE-Node-Workspaces.md) for scope, replay, child-job, and deployment details.

## Recipe status

Set optional `status` on the recipe root or a node to record a human-readable
phase in run history. Use a string, a JSON-shaped value, or existing CEL
templates. For example:

```yaml
status:
  phase: Checking results
  checks: '${{ inputs.check_count }}'
```

c2j records status beside the payload in its completion task's output envelope,
after accepting the logical node's output. Skipped nodes and failed attempts
without accepted output do not update status. An omitted declaration records
the prior value again if one exists; `status: null` explicitly sets it to `null`.
Shared and include calls can override the reused root's status. Descendants
retain their declarations, and separately submitted child jobs start with no
status. The encoded JSON value may be at most 1,024 bytes, including quotes and
escapes. Invalid or oversized values warn and leave the previous value in place.
Status is not a business output or a place to store secrets.

### Upgrading workers for recipe status

New c2j submitters mark the status history format automatically. The existing
`recipe` job route does not distinguish it from older history. Stage upgraded
workers and submitters without allowing them to run or submit work. Stop or
drain old workers and make sure they cannot poll or resume jobs in any affected
pool. Register the updated c2j submission contract for the affected tenants
using the existing schema registration path, and confirm its selector is
available. Then start upgraded workers and submitters. Workers that launch
parallel branches are also submitters. Upgraded workers replay unmarked runs
without adding status history. Unmarked parallel runs keep using the pre-status
submission contract for their branches so a retry can reuse an already-created
child. Keep that contract registered and active while unmarked runs can still
launch branches. Do not return old workers to pools that can lease marked jobs.

## Testing Recipes

`c2j test` compiles, validates, and runs recipe test suites locally. It does not call the old Colony2 API.

Compile a suite to canonical IR:

```bash
c2j test compile \
  --recipe-file ./recipes/my-recipe.yaml \
  --file ./recipes/my-recipe.test.yaml \
  --out ./tmp/compiled-test.json
```

Run a local suite:

```bash
c2j test run \
  --recipe-file ./recipes/my-recipe.yaml \
  --file ./recipes/my-recipe.test.yaml \
  --artifact-mode inline
```

Run one case:

```bash
c2j test case run \
  --recipe-file ./recipes/my-recipe.yaml \
  --file ./recipes/my-recipe.test.yaml \
  --case-id smoke
```

Useful flags:

- `--recipe <name-or-git-selector>` targets a current-cell recipe or explicit git selector
- `--recipe-file <path>` uses a local inline recipe file
- `--case <id>` filters suite mode to selected cases
- `--parallelism <n>` controls local case concurrency
- `--out-dir <dir>` defaults to `.c2/test-results/<timestamp>/`
- passthrough cases use a disposable embedded runtime automatically

## Running Jobs

`c2j run` executes or continues one existing job and prints live story progress
to stdout. `c2j run one` is the explicit form of the same command.

Basic usage:

```bash
c2j run --job-id <job-id> --embed
c2j run one --job-id <job-id> --embed
```

Common variants:

```bash
c2j run --job-id <job-id> --wait-timeout 30m --embed
c2j run --job-id <job-id> --input-mode fail --embed
c2j run --job-id <job-id> --ci --embed
```

Important behavior:

- completed jobs return successfully
- failed jobs return a non-zero exit code
- replay and classified infrastructure errors stop the worker while preserving the job; see [recovery and version diagnostics](GUIDE-Replay-Recovery.md)
- suspended jobs may wait, prompt, or fail depending on flags
- when input is pending, interactive terminals default to prompting
- in CI or non-terminal mode, input handling defaults to `ops`

### Worker health probes

`run`, `run one`, and `run with-lease` serve `GET /health` as JSON on
`0.0.0.0:8080` for the invocation's lifetime. Use `--health-port=9321` to
choose a port or `--health-port=0` to disable hosting. Concurrent workers in
one network namespace need distinct ports. A port conflict fails before work
is claimed or a supplied lease is imported.

```json
{
  "tenant_id": "example-tenant",
  "job_id": "example-job",
  "started_at": "2026-11-21T21:00:00Z",
  "observed_at": "2026-11-21T21:02:10Z",
  "task_type": "extension_execution:extension_execution",
  "extension_op": "./ops/check",
  "current_task_started_at": "2026-11-21T21:01:30Z",
  "lease_expires_at": "2026-11-21T21:03:00Z"
}
```

`started_at` is this worker invocation's start time; `observed_at` is the
snapshot time. An operation includes input loading, preparation and cleanup.
Outside live operations, including cached replay and waits, `task_type` is
`framework` and its start marks that continuous interval. Overlapping operations
report the newest still active attempt. `extension_op` is null for built-ins
and until extension inputs load; URL credentials are removed from selectors.

`lease_expires_at` is the latest locally known server expiry, or null without
a retained lease or known expiry. HTTP 200 means the worker served a snapshot;
providers should assess task age and expiry themselves. It does not establish
fresh authority or detect every hung operation. Probes make no backend requests.
The plain HTTP endpoint has no application authentication and exposes only these
fields. Providers connect using the worker's routable address. The listener
closes on exit; an unexpected serving failure cancels execution and fails the run.

### Execute a dispatched lease

When a dispatcher has already claimed work, use its protected capability file:

```bash
c2j run with-lease --jobdb https://jobdb.example.com/tenant --job-id JOB_ID --lease-file /run/secrets/job-lease.json
```

Use `--lease-file -` for redirected stdin. The command validates and renews the
supplied lease, runs the usual execution lifecycle, and exits on completion,
rescheduling, or lease loss without claiming another lease. The file must be
owned by the worker user with no group/other permissions. See the
[supplied-lease guide](GUIDE-Run-With-Lease.md) for dispatcher/library integration,
exit behavior, and the JobDB v0.0.22 server requirement.

### Deleting jobs

```bash
c2j delete --self --older-than 720h --dry-run
c2j delete --cell backend --cell frontend --recipe build
c2j delete --job-id JOB1 --job-id JOB2 --json
c2j delete --created-before 2026-10-01T00:00:00Z --dry-run
c2j delete --all --embed --dry-run
```

Use the usual `--jobdb`, environment, or project configuration to select a tenant;
`--embed` uses local JobDB. Deletion requires an explicit selector or `--all`.
It does not implicitly select the current cell: use `--self` for that.
`--cell` matches the owning registered cell across all refs, as `c2j list` does;
workspace overrides do not change job ownership. Repeat `--cell` or `--job-id`
to select any of those values. Different selectors intersect.

`--created-before` is an exclusive creation-time cutoff, not a completion-time
cutoff. Alternatively, `--older-than` takes a positive Go duration (`720h` is
30 days); the cutoff is calculated once per invocation. `--all` cannot combine
with selectors. Status filtering is not supported; matching unfinished jobs
are included.

`--dry-run` reports matches without deleting; it does not reserve those matches
for a later call. Both text and JSON output include resolved selection criteria
and matched/deleted counts. Missing and already-hidden jobs do not count.

Deletion hides jobs from normal job and schedule-run listings, cancels unfinished
jobs, and revokes their leases. Completed outcomes, history, and artifacts remain
accessible by direct lookup and to surviving clones. It does not reclaim disk
space, cascade to children/clones/schedules, undo external effects, or forcibly
stop worker processes. This uses JobDB's bulk deletion API; remote servers must
support it (JobDB `20269bd` / `v0.0.46` or later, with a compatible backend).
Unsupported backends return an error; c2j never falls back to listing and deleting
jobs individually.

### Secret inputs and delegated permissions

Secret references authored in the root recipe's repository can be resolved into
inputs without a `perms` grant. Defaults from ops in that repository are trusted
too. Foreign recipes and foreign op defaults require authorization.

Input resolution never adds a secret to the delegated lease. For example, a node
can receive `foo` through `${{ context.secrets.foo }}` while its `perms.jobdb`
grant allows only runtime retrieval of `bar`. On include nodes, `perms.jobdb`
authorizes the included recipe's input references and bounds its possible grants;
it does not give every descendant the corresponding lease capabilities.

See [recipe node permissions](GUIDE-Node-Permissions.md) for examples of explicit
inputs, foreign op defaults, include grants, and forwarding secret inputs.

Repository-local `cell://` includes resolve at hook entry and use per-hook JobDB
configuration for permissions. See [local recipe hooks](GUIDE-Local-Recipe-Hooks.md)
for contracts, snapshot behavior, and `c2j hooks perms` administration.

### Recipe timeouts and recovery

c2j does not set default job or built-in op timeouts. Set `timeout` on a recipe
or node to bound its execution. Command `inputs.timeout` and extension manifest
`timeout` remain supported; an enclosing deadline can end execution sooner.

For pending external input, a late response can be accepted until a worker claims
the timeout work. Once the timeout wins, later responses are rejected. Accepting
a late response does not extend an enclosing recipe or scope deadline.

Recipe and nested execution timeouts retain their original scope budget across
worker recovery. Cached completed tasks remain replayable; new work does not
receive a fresh budget merely because execution resumed. See
[timeout recovery](TIMEOUT_RECOVERY.md) for timing semantics, deployment
compatibility, and the remaining upstream JobDB timeout limitations.

### Input handling

`--input-mode` controls what happens when a job is blocked on user input:

- `prompt`
  Prompt on stdin/stdout and submit the response
- `ops`
  Emit machine-readable `input_required` JSON and exit non-zero
- `fail`
  Exit immediately when input is required

`--ci` enables machine-readable input-required behavior without prompting.

### Not-ready handling

`--on-not-ready` controls how `run` reacts when a job is not runnable yet:

- `wait`
- `fail`
- `fail-on-lease`
- `fail-on-pending-jobs`
- `fail-on-future`
- `fail-on-missing-capability`

With the default `wait`, `run` will print `waiting: ...` lines and poll until
the job becomes runnable or the wait timeout is reached.

### Exit codes

`c2j run` uses distinct exit codes:

- `1`: general failure or job failure
- `2`: wait timeout
- `3`: input required
- `4`: job not runnable under the selected policy
- `5`: invalid job identity or invalid run arguments

## Dispatching work

Run a known job with `c2j run --job-id <id>`, or let a dispatcher such as Pulse
claim a lease and launch [`c2j run with-lease`](GUIDE-Run-With-Lease.md).
`run any` and `run loop` are no longer supported.

`c2j ready` prints a read-only snapshot of the number of ready recipe jobs:

```bash
c2j ready --jobdb http://localhost:9047/<tenant-id>
```

The count is not a reservation and may change before a dispatcher claims work.

## Listing Jobs

Go applications can list remote jobs without invoking the CLI using the
supported [`pkg/joblist` API](pkg/joblist/README.md). See the
[standalone example](examples/listjobs/main.go) and
[implementation response](C2J_FEATURE_REQUESTS_RESPONSE.md).

List jobs for the current cell:

```bash
c2j list --self --embed
```

List as JSON:

```bash
c2j list --self --json --embed
```

Filter by status:

```bash
c2j list --self --status pending_jobs --status active --embed
```

List jobs for another cell:

```bash
c2j list --cell root --embed
```

Useful filters:

- `--job-id`
- `--job-type`
- `--status`
- `--waiting-for`
- `--created-after`
- `--created-before`
- `--page-size`
- `--page-token`
- `--all`

Filter by a pending task using a JSON route:

```bash
c2j list --self --waiting-for '{"jobType":"recipe","taskType":"input:collect_user_input"}' --embed
```

Repeat `--waiting-for` for multiple routes and `--job-type` for multiple job
types. These flags accept literal identifiers, not comma-separated lists;
`--waiting-for JOBTYPE:TASKTYPE` is no longer supported because either type may
contain colons. Identifiers are case-sensitive and are not trimmed or encoded.
List JSON exposes `next_route` (`jobType`, optional `taskType`) and `task_wait`
instead of the old `next_need` and flat `task_wait_*` fields. The human-readable
`NEXT` column also shows the route as JSON.

## Parent and child jobs

Commands and extensions can run nested `c2j submit` calls that automatically
record parentage through the current job's child-submission broker. Current-job
context requires that broker, including legacy context without a version marker.
If it is missing, submission fails before preparation or publication. Preserve
the worker-provided environment or upgrade CLI and worker together; direct
JobDB configuration and `--embed` cannot replace the broker. Valid worker
context supplies the tenant, so broker submission and prepared-request replay need
no direct JobDB configuration. Optional direct configuration must
still be valid and match that tenant. Broker failures return errors without
falling back to direct or embedded submission. `submit --run` requires matching
direct configuration so it can execute the submitted job. See the
[parent and child jobs guide](C2J_CHILD_JOBS_GUIDE.md) for setup, complete recipe
examples, child listing, result handling, environment variables, and limits.

## Embedded Runtime

`--embed` is shorthand for:

```bash
--jobdb embed:///
```

Use it when you want a local self-contained runtime instead of a remote JobDB server.

Behavior:

- starts embedded Postgres and Strata as needed
- uses a persistent runtime root on disk
- always uses tenant `0`
- works well for local recipe authoring and debugging

Defaults:

- runtime URL: `embed:///`
- runtime root: `~/.c2/embed/default`

Notes:

- only one `c2j` process can own a given embedded runtime root at a time

## JobDB Configuration

`c2j` reads these environment variables:

- `C2J_JOBDB`

JobDB URI forms:

- `https://jobdb.example.com/<tenant-id>`
- `http://localhost:9047/<tenant-id>`
- `embed:///`

Examples:

```bash
export C2J_JOBDB=http://localhost:9047/my-tenant
```

`--jobdb` overrides `C2J_JOBDB` for that command. Project config may also define:

```yaml
jobdb: https://jobdb.example.com/my-tenant
```

For local embedded mode in project config:

```yaml
jobdb: embed:///
```

## Common Workflows

### Local recipe authoring loop

```bash
c2j self
c2j submit "Run the requested task" --advanced-recipe-file ./recipes/my-recipe.yaml --run --embed
```

### Detached submit, then later run

```bash
c2j submit "Implement the new endpoint" --json --embed
c2j run --job-id <job-id> --embed
```

### Run against a remote runtime instead of embed

```bash
c2j submit "Run the requested task" \
  --advanced-recipe-file ./recipes/my-recipe.yaml \
  --jobdb http://localhost:9047/my-tenant \
  --run
```

### Target another cell explicitly

```bash
c2j submit "Run the requested task" \
  --advanced-recipe-file ./recipes/my-recipe.yaml \
  --cell root \
  --run \
  --embed
```

## Gotchas

- `--advanced-recipe` and `--advanced-recipe-file` are mutually exclusive on `submit`
- `--json` and `--run` are mutually exclusive on `submit`
- `--inputs-json` and `--inputs-file` are mutually exclusive
- `--self` and `--cell` are mutually exclusive
- `--artifact` names must be unique relative paths; directories are not supported yet
- implicit current-cell submission requires `self.cell` in project configuration
- cell names resolve through JobDB; repository URLs and local paths are not cell names
- `submit --advanced-recipe-file` is clearer than passing a local file path through `--advanced-recipe`

## Related Files

- Git authentication and URL routing: [Git profiles](GIT_PROFILES.md)
- separate Git operations: [squash, rebase, and fast-forward-only merge](GUIDE-Git-Ops.md)
- caught command failures: [diagnostic artifacts and forwarding](GUIDE-Command-Failure-Diagnostics.md)

- command entrypoint: [main.go](main.go)
- embedded runtime notes: [embed-swf-mode-spec.md](embed-swf-mode-spec.md)
- recipe schema versions and structured inputs: [v1 compatibility and v2 authoring](GUIDE-Recipe-Schema-Versions.md)
- recipe authoring docs: [RECIPE_AUTHORING_GUIDE.md](../../recipes/guides/RECIPE_AUTHORING_GUIDE.md)

## Op object checkpoints

Ops can publish immutable typed objects containing metadata and files, then accept an explicit reference to any earlier checkpoint. Each consumer receives a fresh writable copy. See [the API and Codex migration guide](GUIDE-Op-Object-Checkpoints.md) for recipe routing, extension manifests, native APIs, and compatibility details.

See [Named cells](GUIDE-Named-Cells.md) for cell creation, registry and dependency listings, and the JobDB storage cutover.

Repositories can declare literal worker requirements in `.c2/config.yaml`:

```yaml
base: go # project discovery, separate from execution.base
packages: [uv:ruff==0.11.2]
execution:
  base: linux*
  capabilities: [docker]
  resources:
    cpu: "2"
    memory: 8Gi
    ephemeral-storage: 10Gi
```

Execution defaults come from the exact restored consuming workspace. Each recipe
or active-node scalar overrides its corresponding default, even when lower;
omitted properties inherit. Recipe/node capability declarations suppress config
capability fallback, including `capabilities: []`. Recipe and node capabilities
still accumulate: an empty inner list does not clear an enclosing list. Submission
requirements and durable execution changes keep their stronger scalar precedence
and add capabilities. Top-level `base` and `packages` retain their existing meanings.
Execution values must be literals; commands, templates, unknown fields, and empty
scalar requirements are rejected. Config inspection exposes normalized defaults
as `repository_execution` in `c2j self --json`.

Upgraded workers enforce these defaults after restoring the workspace and before
installing tools or invoking the operation. A bootstrap worker can therefore yield
immediately with an environment-required handoff. Compatible workers resume through
the existing handoff protocol; this does not add provisioning behavior. Older
workers do not enforce this block. Recipe-test passthrough rejects constrained work
when execution-aware admission is unavailable; mocked operations do not read config.

Every live retry restores the workspace normally and reads its config again. A
floating branch can move between handoffs, causing another handoff for its new
requirements before tools run. Ordinary pinned revisions and accepted snapshots
retain their existing restoration behavior; observing config does not pin a ref.
Completed replay skips config reads and installation. Preparation failures and
late mismatches log the config path, digest, workspace and restored revision
when available.

Native recipe-test return mocks can opt into generated child identity bindings
and structured CEL responses with `bind` and `outputs_expr`. Build the checkout
and run the [self-contained example](pkg/recipetest/testdata/native-bindings/native-bindings.test.json):

```sh
go build -o /tmp/c2j-native-bindings ./cmd/c2j
/tmp/c2j-native-bindings test run --file pkg/recipetest/testdata/native-bindings/native-bindings.test.json --out-dir /tmp/c2j-native-bindings-results
```

See [native response semantics](GUIDE-Native-Recipe-Testing.md#scripted-responses-with-native-child-identities-unreleased)
for selectors, timing, scope, JSON encoding, retry receipts and actionable errors.
Bindings and ordering controls require a supporting release; a checkout build
establishes local behavior, not public release availability.

For deployments that require supported base selectors, see
[execution-base discovery and admission](GUIDE-Execution-Base-Catalog.md).
