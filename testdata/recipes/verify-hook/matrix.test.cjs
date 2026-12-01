'use strict';

const { test } = require('node:test');
const assert = require('node:assert/strict');
const { spawnSync } = require('node:child_process');
const { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } = require('node:fs');
const { tmpdir } = require('node:os');
const { delimiter, join } = require('node:path');
const { compiler, recipe, recipejob, heavy, plan, goTestArgs, verifier } = require('../../../.c2/recipes/hooks/build/verify-matrix.cjs');
const noTests = 'github.com/colony-2/c2j/pkg/no-tests';
const packages = [compiler, recipe, recipejob, noTests];
const launch = 'TestChildLaunchRejectsMissingInheritedSnapshot';
const inherit = 'TestChildInheritsScopedSnapshotAndKeepsIndependentLineage';
const exact = 'TestWorkspaceExactRevisionHookLaunchesChildrenWithoutSnapshot';
const restore = 'TestWorkspaceExplicitChildrenRestoreSnapshotWithoutAdoptingChildChanges';
const suspended = 'TestPreSupersessionWaitResumesOnSameRegistration';
const projection = 'TestSupersededProjectionAndExactPrecedence';
const requiredCompiler = [exact, restore, suspended, 'TestSupersessionRunAndGetDownstreamResult',
  'TestSupersessionManyOrderedHandoffsSurviveReplay', 'TestSupersessionWaitingChildGroup', 'TestSupersessionReplayRetainsRecordedOutput'];
const complementNames = [...requiredCompiler.filter(name => !heavy.includes(name)), `${heavy[0]}SimilarPrefix`, 'TestNew', 'ExampleDemo', 'FuzzSeed'];
const registered = [...heavy, ...complementNames];

test('native plans cover all packages and compiler tests exactly once', () => {
  assert.deepEqual(plan('all', packages).packages, packages);
  const selected = plan('compiler', packages).packages;
  const remaining = plan('packages', packages).packages;
  assert.deepEqual([...selected, ...remaining], packages);
  assert.ok(remaining.includes(noTests));
  const focused = plan('heavy', packages, registered);
  const complement = plan('complement', packages, registered);
  assert.deepEqual(focused.tests, heavy);
  assert.deepEqual(complement.tests, complementNames);
  assert.deepEqual(focused.flags, ['-run', complement.flags[1]]);
  assert.equal(complement.flags[0], '-skip');
  const regex = new RegExp(focused.flags[1]);
  assert.ok(heavy.every(name => regex.test(name)));
  assert.ok(complementNames.every(name => !regex.test(name)));
  assert.throws(() => plan('heavy', packages, registered.slice(1)), /Missing explicit compiler test/);
  assert.throws(() => plan('packages', [...packages, compiler]), /Invalid package inventory/);
  assert.throws(() => plan('packages', packages.filter(pkg => pkg !== recipejob)), /Invalid package inventory/);
  assert.throws(() => plan('complement', packages, registered.filter(name => name !== suspended)), /Missing required compiler test/);
});

test('Go invocation keeps integration flags and applies the selected package timeout', () => {
  const common = ['test', '-count=1', '-json', '-tags=integration', '-p', '2'];
  assert.deepEqual(goTestArgs(plan('all', packages), '30m'), [...common, '-timeout=30m', ...packages]);
  for (const shard of ['heavy', 'complement', 'packages']) {
    const selection = plan(shard, packages, registered);
    assert.deepEqual(goTestArgs(selection, '35m'), [...common, '-timeout=35m', ...selection.flags, ...selection.packages]);
  }
  assert.throws(() => goTestArgs(plan('all', packages)), /Invalid Go test package timeout/);
});

test('the native compiler runner forwards 45m and rejects invalid timeouts before starting tests', context => {
  const directory = mkdtempSync(join(tmpdir(), 'verify-timeout-'));
  context.after(() => rmSync(directory, { recursive: true, force: true }));
  writeFileSync(join(directory, 'go'), `#!/usr/bin/env node
const { writeFileSync } = require('node:fs');
const args = process.argv.slice(2);
if (args[0] === 'list') {
  console.log(${JSON.stringify(packages)}.join('\\n'));
} else if (args.includes('-list')) {
  console.log(${JSON.stringify(registered)}.join('\\n'));
} else if (args[0] === 'test' && args.includes('-json')) {
  writeFileSync(process.env.VERIFY_GO_ARGS, JSON.stringify(args));
  const include = args.indexOf('-run');
  const exclude = args.indexOf('-skip');
  const pattern = new RegExp(args[(include >= 0 ? include : exclude) + 1]);
  const Package = args.at(-1);
  const emit = (Action, Test) => console.log(JSON.stringify({ Action, Package, Test }));
  emit('start');
  for (const name of ${JSON.stringify(registered)}) {
    if (pattern.test(name) !== (include >= 0)) continue;
    emit('run', name);
    emit('pass', name);
  }
  emit('pass');
} else {
  process.exitCode = 1;
}
`, { mode: 0o700 });

  const runner = require.resolve('../../../.c2/recipes/hooks/build/verify-matrix.cjs');
  function run(shard, timeout) {
    const argsFile = join(directory, `${shard}-${timeout}.json`);
    const env = { ...process.env, PATH: `${directory}${delimiter}${process.env.PATH}`,
      TEST_SHARD: shard, TEST_GO_TIMEOUT: timeout, VERIFY_GO_ARGS: argsFile };
    const result = spawnSync(process.execPath, [runner], { env, encoding: 'utf8', timeout: 10_000 });
    assert.ifError(result.error);
    return { ...result, argsFile };
  }

  for (const [shard, filter] of [['heavy', '-run'], ['complement', '-skip']]) {
    const accepted = run(shard, '45m');
    assert.equal(accepted.status, 0, accepted.stderr);
    assert.match(accepted.stdout, /Go test package timeout: 45m/);
    assert.deepEqual(JSON.parse(readFileSync(accepted.argsFile, 'utf8')), [
      'test', '-count=1', '-json', '-tags=integration', '-p', '2', '-timeout=45m',
      filter, `^(${heavy.join('|')})$`, compiler,
    ]);

    for (const timeout of ['', '60m', 'invalid']) {
      const rejected = run(shard, timeout);
      assert.equal(rejected.status, 1);
      assert.match(rejected.stderr, /Invalid Go test package timeout:/);
      assert.equal(existsSync(rejected.argsFile), false);
    }
  }
});

function evidence(mode, witness = launch) {
  const check = verifier(plan('all', packages));
  const emit = (Package, Action, Test, Output) => check.record({ Package, Action, Test, Output });
  for (const [pkg, names] of [[recipe, [launch, inherit, 'TestSupersessionLimitAndRepeatedIDs']],
    [compiler, requiredCompiler], [recipejob, [projection]]]) {
    emit(pkg, 'start');
    for (const name of names) {
      if (name === witness && mode === 'missing') continue;
      const actualPackage = name === witness && mode === 'wrong-package' ? (pkg === compiler ? recipe : compiler) : pkg;
      if (name !== witness || mode !== 'no-run') emit(actualPackage, 'run', name);
      if (name === witness) {
        emit(actualPackage, 'run', `${name}/case`);
        if (mode !== 'unfinished') emit(actualPackage, mode === 'subtest-skip' ? 'skip' : 'pass', `${name}/case`);
      }
      emit(actualPackage, name === witness && ['skip', 'fail'].includes(mode) ? mode : 'pass', name);
    }
    emit(pkg, 'pass');
  }
  if (mode !== 'missing-package') {
    emit(noTests, 'start');
    emit(noTests, 'output', undefined, '? package [no test files]');
    emit(noTests, 'skip');
  }
  check.finish();
}

test('requires real, non-skipped completion for workspace and supersession regressions', () => {
  evidence('success');
  for (const witness of [launch, suspended, projection]) {
    for (const mode of ['missing', 'wrong-package', 'no-run', 'skip', 'fail', 'subtest-skip', 'unfinished', 'missing-package']) {
      assert.throws(() => evidence(mode, witness), Error, `${witness}: ${mode}`);
    }
  }
});

test('each compiler cohort requires its own witnesses without requiring the other cohort', () => {
  for (const [shard, witness] of [['heavy', restore], ['complement', suspended]]) {
    const selection = plan(shard, packages, registered);
    assert.ok(selection.tests.includes(witness));
    function cohort(action) {
      const check = verifier(selection);
      for (const Test of selection.tests) {
        check.record({ Package: compiler, Action: 'run', Test });
        check.record({ Package: compiler, Action: Test === witness ? action : 'pass', Test });
      }
      check.record({ Package: compiler, Action: 'pass' });
      check.finish();
    }
    cohort('pass');
    assert.throws(() => cohort('skip'), /Required acceptance test missing, skipped or failed/);
  }
});

test('requires actual results for the selected compiler cohort', () => {
  const check = verifier(plan('complement', packages, registered));
  check.record({ Package: compiler, Action: 'start' });
  check.record({ Package: compiler, Action: 'pass' });
  assert.throws(() => check.finish(), /Missing compiler test/);
});
