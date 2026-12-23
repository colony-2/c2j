# Execution-aware JobDB runtime

Wrap a persistent JobDB runtime with `executionruntime.New(runtime, allocation,
onHandoff)`. Pass the same normalized allocation and callback to
`compiler.RecipeJobWorkerOptions`, with `StageExecution: wrapped.Stage`,
`StagePackageAdvice: wrapped.StagePackageAdvice` and
`WrapTaskWorker: wrapped.WrapTaskWorker`, and
build the engine using the wrapped runtime. Register schemas using the original
runtime. The CLI performs this wiring for all execution entry points.

The compiler's registered workers automatically retain task metrics after
admission. The compiler adds accumulated totals under `c2j_metrics` in successful
job outputs. This runtime also adds snapshots to existing recipe success/failure final
chapter metadata, preserving business fields and error outcomes. Use the same wrapper for acquired,
supplied-lease and embedded runs. See [task metrics](../../GUIDE-Task-Metrics.md)
for measurement boundaries, producer reports, coverage and upgrade requirements.

The recipe reconstructs requirements from its input and retained activity results
on every invocation. It never restores execution state from client payload.
The compiler stages effective requirements before each task call. Guarded task
workers check them only after JobDB decides the task is unfinished. Satisfied
requirements allow execution; a mismatch publishes the requirements and yields.
Cached tasks never request historical environments, including when recovery
starts through a stale task route.

Wrap every task worker with `WrapTaskWorker` and supply that same function in
the recipe worker options. Capability, resource, and base constraints require this guard;
staging alone cannot enforce a live-task boundary.

Node scopes are ephemeral. An ordinary task/time reschedule publishes the staged
effective requirements if they differ from the saved scheduling hint. Submission
overrides and durable activity changes take precedence over recipe and node
declarations. Replaying directives only rebuilds in-memory state; it never
unconditionally yields. Publication uses JobDB's payload revision for concurrency
and preserves unrelated client JSON. No separate checkpoints or demand revision
are needed.

The same reschedule may set `/c2j/package_advice` beside `/c2j/execution` in
JobDB `ClientPayload`. It carries a bare `c2j-packages.Block` for the next
selected base, for example `{"refs":["uv:ruff","uv:ruff"],"python":{"dependencies":[]}}`.
The hint can include known later work on that base even when the immediate task
needs no packages, including work after the job leaves and returns to the same
base. It is not a whole-job inventory or a promise that the same worker will
run that later work. As JobDB replays the recipe, the hint excludes sequence
steps the recipe has already passed, including work inside completed sequences.
For a concrete receiving base, a templated placement does not hide other work
whose placement is known. The hint does not assume that the templated placement
will run on that base.
State machine steps that might be revisited remain eligible. A catch on a
passed sequence step does not make its target eligible unless the step can
run again. A legacy package declaration from completed sequence work cannot
suppress the hint.

Refs retain literal order and repeats; an absent `python` differs from an
explicit empty environment. An absent, ambiguous, or oversized block clears
the field. A selected legacy `pnpm:` requirement also clears the whole field,
even if Python could otherwise be sent. This does not change required demand,
create a handoff, or change how legacy packages are prepared. Neither the
advice nor `PULSE_PREINSTALLED_PACKAGES` authorizes setup or proves local readiness.

Stop or redirect an incompatible worker after `OnHandoff` to avoid a tight
reacquisition loop. The event is a handoff, not completion. Admission errors
stop keepalive for rejected leases; ordinary lease-expiry recovery applies.

Use `ops.SuspendExecution` at a successful durable activity boundary to request
a change. Read-only replay must use `ReadOnlyReplay: true` and must not publish.
Extensions can instead return `execution_required` and exit 75 to publish demand
and yield their unfinished task. The extension checks fresh allocation facts on
its next invocation; there is no separate recovery state. An already-satisfied
request is an error. See [extension negotiation](../../GUIDE-Extension-Execution-Negotiation.md).
See the [design](../../C2J_PORTABLE_EXECUTION_REQUIREMENTS_DESIGN.md) and
[user guide](../../GUIDE-Execution-Tracking.md) for lifecycle and failure semantics.

## Supplied leases

`Runtime.RunWithLease(ctx, lease, request, listener)` uses JobDB's supplied-lease
runner and checks live tasks after authoritative lease validation/renewal.
It never calls acquisition APIs. Keep the same `StageExecution`,
`WrapTaskWorker`, allocation, and callback wiring described above. The method
returns after one lease lifecycle, including a normal reschedule or handoff.

Renewable lease wrappers retain shared invocation state across refreshed snapshots,
so a heartbeat cannot drop staged requirements before rescheduling. They forward
current token, owner, expiry, and schema metadata. See the
[run-with-lease guide](../../GUIDE-Run-With-Lease.md) for usage and deployment details.

Repository defaults in `.c2/config.yaml` are read with packages from the restored
consuming workspace, immediately before tool installation. Per-property recipe/node
values override these defaults; explicit capability lists (including `[]`) disable
config capability fallback while lexical capability accumulation remains additive.
Submission and durable directives retain their stronger scalar and additive capability
semantics. Defaults are task-local and are never negotiated into durable overrides.

A late mismatch stages full effective demand and uses the existing environment-required
yield. Replay reconstructs requirements rather than treating scheduling snapshots as
state. Completed tasks skip workspace config reads and historical admission. This needs
an upgraded worker; older workers do not enforce repository execution defaults. The
runtime supplies no new provisioning or provider selection. Passthrough consumers
without an admission bridge reject constrained work before tools run.

Each unfinished attempt restores normally and recomputes defaults from that
workspace. A moved floating ref can therefore yield again with a changed demand;
there is no preparation checkpoint or ref-pinning guarantee. Ordinary pinned
revisions and accepted snapshots keep their existing restoration semantics.
Late preparation failures log config provenance, including the digest, workspace
scope and restored revision when available, without changing handoff schemas.

## Extension wait gates

Exit-76 extension waits discard the invocation before yielding its unfinished
task. The guard reads `c2j.extension_wait` in client payload before Git, tools,
configuration or process setup. Its versioned gate binds normalized prerequisites,
a fixed earliest launch time and retained absolute deadline to `InvocationID` and
`AttemptNumber`. It contains no extension progress or business inputs.

The lease wrapper atomically composes this gate, execution demand and unrelated
client JSON under the current renewable lease's payload revision. Dependencies
use a fresh binding ID for each response. Once satisfied, a separate timed
reschedule enforces the timestamp; structured dependencies are never combined
with legacy timing. Resume uses the enclosing job route and clears stale task
coordinates. A released gate remains until its bound outcome commits, protecting
its original deadline across another crash, then is removed at a later
reschedule or completion. Completed replay never reads mutable gate conditions.

Deadline extraction understands the pinned JobDB execution version 4 chapters
and `__execution_prefix_v3` declaration metadata, including continuation budgets.
Unreadable active history, unsupported gates and unexplained identity or binding
mismatches fail closed. Check this integration when upgrading JobDB's compact
history format. See the [extension contract](../../EXTENSION_OPS.md#discard-an-attempt-and-wait).

## Resource backoff

Recognized EAGAIN failures during workspace resolution/restore and eligible
extension preparation or first process startup return an internal restart marker.
Only designated failed creation diagnostics are recognized; an ordinary command
body's resource-looking output does not authorize replay. Negotiated extension
controls carry affirmative restart evidence; see [the extension contract](../../EXTENSION_OPS.md#temporary-resource-shortages).

The guarded worker returns JobDB's `workflow.EAGAINWait` after cleanup, before
failure formatting or output publication. Its optional lease port forwards the
request and atomically publishes staged execution demand using the existing
payload revision check. JobDB owns durable counts, scheduling gates, crash
credit, original deadlines and continuation checkpoints. Uncertain or rejected
acknowledgments stop through the infrastructure-error path. Neither arbitrary
recipe errors nor post-action extension failures become resource waits.

Durability protocol version 1 is required; unsupported backends fail closed.
HTTP servers must retain stable lease-token signing authority to advertise this
support. The in-memory toy backend does not advertise restart durability.
Existing SQLite stores require JobDB's offline migration to format 14, with all
writers stopped and a backup. This JobDB version also requires explicit project
catalog installation and admission. Fresh embedded roots explicitly install the
catalog with the local `0` and `c2` projects before opening providers. Existing
embedded roots remain fenced until the owner completes offline migration and
installation, including inventory of independent secrets, blobs, backups, keys
and writers. Remote installations remain the server owner’s responsibility.
Recipe authors need no retry settings, and already failed jobs require an
explicit restart.

For an existing embedded database at `~/.c2/embed/default/swf.db`, stop every
writer and back up all participants. Use the pinned JobDB CLI's `sqlite
check-migrate --db PATH` and `sqlite migrate --db PATH` for older goal formats.
Then use `project installation inspect --database PATH --participants-sha256
SHA256`, review its inventory, and `project installation install --database PATH
--inventory FILE --seed 0` (also `--seed c2` when inventoried). The SHA-256 must
describe the owner's verified independent providers, backups and keys; c2j
cannot infer it for an existing installation. An empty or partially initialized
database is also fenced for explicit recovery.

The dependency enforces atomic goal admission: a new job in an existing goal
requires prior members to be terminal. An independent restart while its source
is active must explicitly select a new goal. c2j preserves these backend errors.
