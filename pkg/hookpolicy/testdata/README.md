# Portable hook-policy editor fixtures

`editor-v1.json` uses synthetic values and opaque revisions, not JobDB revision
hashes. `view` is a saved `PolicyView`; optional `current_tenant` and
`current_cell` replace individual snapshots in the simulated store. An omitted
`value` is absent; a present `null` is invalid policy. Compare policy JSON by
value rather than by formatting.

For edits, pass `view[scope]` and `edit` to `Editor.Apply`. `expected_write`
names the single admin call attempted, including a conditional call rejected
by the store. If omitted, no call is expected. Successful calls return
`next_revision` with `expected_value` (omitted for document removal). `conflict`
and `local-entry-required` identify the revision-mismatch and missing-local-entry
errors; other error expectations describe the invalid data. Neither scope
changes on error.

`source` and `entry` describe the effective entry for `hook` after a successful
edit or on read. `view_error` means there is no effective entry. In the
reassignment case the registry records are separate metadata: `cell-A` keeps
its existing snapshot and `cell-B` uses `other_cell` and `other_source`.

## Shared loopback JobDB fixture

From the candidate worktree, build the fixture and the CLI in a scratch
directory, then start the fixture in the foreground:

```sh
scratch=$(mktemp -d)
go test -mod=readonly -c -o "$scratch/hook-policy-admin" ./cmd/c2j/internal/cmd
go build -mod=readonly -o "$scratch/c2j" ./cmd/c2j
printf 'CLI: %s/c2j\n' "$scratch"
"$scratch/hook-policy-admin" -test.run '^TestServeHookPermissionAdminFixture$' \
  -test.timeout=0 -hook-policy-fixture
```

The fixture prints one JSON line with `jobdb` (the full CLI URI), `endpoint`
(the URL for the JobDB Go client), `tenant_id`, `cell_id`, `cell_name`, `hook`,
and `other_hook`. It listens only on loopback. Use this same process for Cortex
and the CLI so both observe the same in-memory JobDB toy store via the JobDB
consumer HTTP API. Start a fresh process to reset it; stop it with Ctrl-C.
The UI's server and the CLI must be able to reach the fixture's loopback address.
Do not configure Cortex or these commands against a live tenant.
Run the CLI from a standalone provisioning shell, not a recipe execution
context; the administration commands reject execution contexts.

The tenant has a submission grant on `check.yaml` and a synthetic secret grant
(`FIXTURE_TOKEN`, no backing secret) on `other.yaml`. Cell `service` explicitly
denies `check.yaml` and inherits `other.yaml`. The store also contains an
unrelated tenant setting and an empty legacy repository policy. Copy the
printed `jobdb` to `FIXTURE_JOBDB` and the printed CLI path to `C2J`:

```sh
"$C2J" hooks perms get other.yaml --cell service --jobdb "$FIXTURE_JOBDB" --json
"$C2J" hooks perms add check.yaml --cell service --secret CLI_FIXTURE_TOKEN \
  --trust-candidate-code --jobdb "$FIXTURE_JOBDB" --json
```

For Cortex's UI-to-CLI check, edit the tenant `other.yaml` entry in the UI and
read it with the first command. For CLI-to-UI, run the second command and
refresh the cell view for `check.yaml` in Cortex. For whole-entry removal,
delete tenant `check.yaml` in Cortex, refresh both scopes, and verify that
`other.yaml` and the cell's `check.yaml` entry remain. Then delete tenant
`other.yaml`; a tenant-wide CLI read should omit `tenant.value`. Re-read a
snapshot before each intentional new write; never retry a stale write silently.

The focused Go tests exercise both write paths, conflicts, invalid requests,
and existing CLI behavior with the same backend, transport, and seed helper:

```sh
go test -mod=readonly -count=1 -v -timeout=5m \
  ./pkg/hookpolicy ./cmd/c2j/internal/cmd -run '^Test(Editor|HookPermission)'
```
