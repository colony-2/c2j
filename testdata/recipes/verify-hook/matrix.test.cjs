'use strict';

const { test } = require('node:test');
const assert = require('node:assert/strict');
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
