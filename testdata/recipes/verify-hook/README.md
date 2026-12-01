# Verify hook checks

Run the focused hook checks from the repository root:

```sh
GOPRIVATE='github.com/colony-2/*' go test -count=1 \
  ./pkg/recipe ./pkg/worker/compiler ./pkg/recipetest ./pkg/executionruntime \
  -run '^(TestParallel|TestVerifyHook|TestPnpmVerifyHook|TestExtensionWaitVerifyHookGate)'
node --test testdata/recipes/verify-hook/matrix.test.cjs
```

`verify.test.json` is the case table for the supplied-lease test in
`pkg/executionruntime`, not a `c2j test` suite. It exercises an exact candidate
through real JobDB child launches, both `wait_all` joins, and the actual artifact
report. The fixture deliberately withholds leases at both joins and then completes
the remaining children. It substitutes short commands for native test runs;
passing it does not certify the provisioned workers or native test parity.

The hook runs six native matrix shards plus a targeted Ubuntu arm64 branch. The
Ubuntu arm64 matrix is intact, Ubuntu amd64 splits at `pkg/worker/compiler`, and
macOS arm64 further splits compiler tests using exact top-level names. The two
targeted blocks use separate workers and scratch directories. An environment
failure stops that chain, but a module failure does not. Every required shard
must finish and supply valid evidence; a queued shard is not skipped, and no
serial fallback re-runs it. A successful hook exports the same eight files as
before, with shard headings in composite logs.

If a launch is rejected, check the summary for the branch ID and available
sibling evidence. A terminal launch-task error can stop the join before it
collects any branch results. Use `c2j job log JOB --json` to identify the failed
launch and `c2j job dag JOB --subtree --json` to find each `Parallel branch: <id>`
with the expected immediate parent. The hook owns outer branches; the `targeted`
branch owns the nested pair. Check DAG coverage before concluding a child is
absent. A visible child can still be running. Use its exact task occurrence from
`c2j job log CHILD --json` to list/download any retained log with
`c2j job artifacts CHILD --task TASK --json` and
`c2j job artifact CHILD --task TASK --name LOG --output FILE`.

## Native timing

Use a non-publishing wrapper around the pinned shared `verify-candidate.yaml`
entry point. First prove exact and saved workspace routing, native bases, child
log retrieval and forced failure. Then run alternating, noncompeting serial and
sharded trials on the same source content. If separate hook sources cannot be
pinned on the same candidate, record the two verified candidate SHAs and compare
only revisions that differ by this orchestration and its fixtures. Capture the
caller start before hook resolution and end after its verdict and evidence are
available, including queue time. Keep partial runs separate. Compare coverage,
worker intervals and all eight exported files before reporting a speedup.
Thirty minutes is a target, not a deadline. The historical `live.test.json`
fixture covers the earlier single-base hook, not this native benchmark.
