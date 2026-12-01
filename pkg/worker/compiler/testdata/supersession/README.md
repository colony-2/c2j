# Supersession upgrade fixtures

`suspended.db.gz` was produced by `TestGeneratePreSupersessionWaitFixture`
in a Git archive of c2j `16a70af`, using its unmodified worker sources and
pinned JobDB `f1491c13eb50`. The harness uses SQLite's in-process permission
guard and inlines artifacts so the stopped database is portable. It captures
the parent after child submission, blocked on the first of three original
completion waits. `suspended.json` identifies that job and its wait registration.
`source.bundle` supplies the exact Git source under the original repo locator.
Set `C2J_PRE_SUPERSESSION_FIXTURE_FRONTIER=launched` to capture a separate run
after the launcher commits but before the first wait starts (`launched.*`).

`recorded.db.gz` starts from that database and uses the same old c2j sources
with SQLite JobDB `fe46fe5432a1`. `TestGenerateRecordedSupersessionWaitFixture`
links the first original to a pending replacement, then lets the old worker
finish. The replacement link remains visible, but the completed parent's
recorded result still binds to the original child.

For regeneration, copy `replacement_wait_fixture_test.go` to a `16a70af`
archive and run its generator with `C2J_GENERATE_PRE_SUPERSESSION_WAIT_FIXTURE`
set to the output directory. Copy the three resulting files into that archive's
`pkg/worker/compiler/testdata/supersession/`, copy the generator in
`replacement_wait_integration_test.go` (before the recorded-replay test), and
use the candidate JobDB pin. Run the recorded generator with
`C2J_GENERATE_RECORDED_SUPERSESSION_WAIT_FIXTURE` set to the output directory.
