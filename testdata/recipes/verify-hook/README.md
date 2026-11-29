# Verify hook scenarios

From the repository root, run the focused hook tests:

```sh
GOPRIVATE='github.com/colony-2/*' go test ./pkg/recipetest ./pkg/worker/compiler -run '^Test(PnpmVerifyHook|VerifyHook)' -count=1 -v
```

The JSON suite is a native recipe suite (JSON is accepted alongside YAML).
Every runtime case uses isolated JobDB/Git fixtures. Task mocks assert exact
commands, limits, routing, explicit failure handling and native artifact maps.
The report-roundtrip case runs the actual reporting shell with bound artifacts;
the rejected-environment case runs the actual gate and reporting operations.
The other commands are mocked: those cases do not certify the repository suite
or the provisioned toolchain.

The production hook runs the full tagged Go suite separately on `ubuntu*arm64`,
`ubuntu*amd64`, and `macos*arm64`, then runs the existing targeted ARM Linux
checks. Each matrix row exports its own log. The Go harness checks the production
base selectors before removing them from the mocked fixture copy, because the
local harness has one synthetic worker. Its results do not prove native
scheduling or real pnpm payload acceptance. Use the managed candidate verify
run to confirm those, including packaged tools and optional coverage skips.

Missing required inputs are rejected. Check failures, launch failures, timeouts,
missing required artifacts and diagnostics export failures prevent a pass. The
compiler tests include a failing or missing-log AMD64 row followed by a successful
macOS row, and typed cancellation that stops later work. The report test checks
skip content from both text and Go JSON logs, missing evidence, and shell-safe
handling of candidate text.

Full source acceptance needs the three managed base families, Go 1.26.1, Node 24,
private-module and npm access, and applicable historical Git objects. The
`live.test.json` and `state-check.go` fixtures are from the earlier single-base
hook; they do not verify the current candidate on multiple workers.
