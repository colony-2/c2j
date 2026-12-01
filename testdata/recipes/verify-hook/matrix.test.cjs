'use strict';

const { test } = require('node:test');
const assert = require('node:assert/strict');
const { compiler, recipe, heavy, plan, verifier } = require('../../../.c2/recipes/hooks/build/verify-matrix.cjs');
const noTests = 'github.com/colony-2/c2j/pkg/no-tests';
const packages = [compiler, recipe, noTests];
const complementNames = [`${heavy[0]}SimilarPrefix`, 'TestNew', 'ExampleDemo', 'FuzzSeed'];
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
});

const launch = 'TestChildLaunchRejectsMissingInheritedSnapshot';
const inherit = 'TestChildInheritsScopedSnapshotAndKeepsIndependentLineage';
const exact = 'TestWorkspaceExactRevisionHookLaunchesChildrenWithoutSnapshot';
const restore = 'TestWorkspaceExplicitChildrenRestoreSnapshotWithoutAdoptingChildChanges';
function evidence(mode) {
  const check = verifier(plan('all', packages));
  const emit = (Package, Action, Test, Output) => check.record({ Package, Action, Test, Output });
  for (const [pkg, names] of [[recipe, [launch, inherit]], [compiler, [exact, restore]]]) {
    emit(pkg, 'start');
    for (const name of names) {
      if (name === launch && mode === 'missing') continue;
      const actualPackage = name === launch && mode === 'wrong-package' ? compiler : pkg;
      if (name !== launch || mode !== 'no-run') emit(actualPackage, 'run', name);
      if (name === launch) {
        emit(actualPackage, 'run', `${name}/case`);
        if (mode !== 'unfinished') emit(actualPackage, mode === 'subtest-skip' ? 'skip' : 'pass', `${name}/case`);
      }
      emit(actualPackage, name === launch && ['skip', 'fail'].includes(mode) ? mode : 'pass', name);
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

test('requires real, non-skipped completion for all four regressions and their subtests', () => {
  evidence('success');
  for (const mode of ['missing', 'wrong-package', 'no-run', 'skip', 'fail', 'subtest-skip', 'unfinished', 'missing-package']) {
    assert.throws(() => evidence(mode), Error, mode);
  }
});

test('requires actual results for the selected compiler cohort', () => {
  const check = verifier(plan('complement', packages, registered));
  check.record({ Package: compiler, Action: 'start' });
  check.record({ Package: compiler, Action: 'pass' });
  assert.throws(() => check.finish(), /Missing compiler test/);
});
