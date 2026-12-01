'use strict';

const { spawn, execFileSync } = require('node:child_process');
const { createInterface } = require('node:readline');
const { once } = require('node:events');

const compiler = 'github.com/colony-2/c2j/pkg/worker/compiler';
const recipe = 'github.com/colony-2/c2j/pkg/ops/recipe';
const recipejob = 'github.com/colony-2/c2j/pkg/recipejob';
const heavy = [
  'TestExtensionWaitCompilerBeyond64',
  'TestExtensionWaitCompilerReadiness',
  'TestExtensionEAGAINRecoverySQLite',
  'TestExtensionEAGAINTimedLocalSelector',
  'TestWorkspaceDiffCompilerS11S21F03ParallelChildren',
  'TestWorkspaceExplicitChildrenRestoreSnapshotWithoutAdoptingChildChanges',
];
const required = new Map([
  [recipe, [
    'TestChildInheritsScopedSnapshotAndKeepsIndependentLineage',
    'TestChildLaunchRejectsMissingInheritedSnapshot',
    'TestSupersessionLimitAndRepeatedIDs',
  ]],
  [compiler, [
    'TestWorkspaceExactRevisionHookLaunchesChildrenWithoutSnapshot',
    'TestWorkspaceExplicitChildrenRestoreSnapshotWithoutAdoptingChildChanges',
    'TestPreSupersessionWaitResumesOnSameRegistration',
    'TestSupersessionRunAndGetDownstreamResult',
    'TestSupersessionManyOrderedHandoffsSurviveReplay',
    'TestSupersessionWaitingChildGroup',
    'TestSupersessionReplayRetainsRecordedOutput',
  ]],
  [recipejob, ['TestSupersededProjectionAndExactPrecedence']],
]);

function go(...args) {
  return execFileSync('go', args, { encoding: 'utf8', stdio: ['ignore', 'pipe', 'inherit'] }).trim().split(/\r?\n/);
}

function plan(shard, inventory, registered = []) {
  if ([...required.keys()].some(pkg => !inventory.includes(pkg)) || inventory.some(name => !name) || new Set(inventory).size !== inventory.length) {
    throw new Error('Invalid package inventory');
  }
  switch (shard) {
    case 'all': return { packages: inventory, flags: [] };
    case 'compiler': return { packages: [compiler], flags: [] };
    case 'packages': return { packages: inventory.filter(name => name !== compiler), flags: [] };
    case 'heavy':
    case 'complement': {
      for (const name of heavy) if (!registered.includes(name)) throw new Error(`Missing explicit compiler test: ${name}`);
      for (const name of required.get(compiler)) if (!registered.includes(name)) throw new Error(`Missing required compiler test: ${name}`);
      const pattern = `^(${heavy.join('|')})$`;
      return {
        packages: [compiler],
        flags: [shard === 'heavy' ? '-run' : '-skip', pattern],
        tests: registered.filter(name => heavy.includes(name) === (shard === 'heavy')),
      };
    }
    default: throw new Error(`Unknown matrix shard: ${shard}`);
  }
}

function goTestArgs({ flags, packages }, timeout) {
  if (!['30m', '35m', '45m'].includes(timeout)) throw new Error(`Invalid Go test package timeout: ${timeout}`);
  return ['test', '-count=1', '-json', '-tags=integration', '-p', '2', `-timeout=${timeout}`, ...flags, ...packages];
}

function verifier({ packages, tests }) {
  const pending = new Set(packages);
  const runs = new Set();
  const finished = new Map();
  const witnesses = new Set(packages.flatMap(pkg => (required.get(pkg) ?? [])
    .filter(name => pkg !== compiler || tests === undefined || tests.includes(name)).map(name => `${pkg}/${name}`)));
  const expectedTests = tests && new Set(tests);
  return {
    record({ Action, Package, Test, Output }) {
      if (Action === 'fail' || Action === 'build-fail') throw new Error(`Failed Go test: ${Package}/${Test ?? ''}`);
      if (!Package) return;
      if (!packages.includes(Package)) throw new Error(`Unexpected package: ${Package}`);
      if (!Test) {
        if (Action === 'pass' || Action === 'skip') {
          if (Action === 'skip' && !/\[no test files\]/.test(Output ?? '')) {
            // Go emits the no-test-files output in its own event, before skip.
            if (!finished.has(`${Package}/[no test files]`)) throw new Error(`Skipped Go package: ${Package}`);
          }
          if (!pending.delete(Package)) throw new Error(`Duplicate terminal event: ${Package}`);
        } else if (Action === 'output' && /\[no test files\]/.test(Output ?? '')) {
          finished.set(`${Package}/[no test files]`, Action);
        }
        return;
      }
      const name = `${Package}/${Test}`;
      if (Action === 'run') {
        if (expectedTests && !expectedTests.has(Test.split('/')[0])) throw new Error(`Unexpected compiler test: ${Test}`);
        runs.add(name);
      }
      if (Action === 'pass' || Action === 'skip') {
        if (!runs.has(name) || finished.has(name)) throw new Error(`Unexpected terminal event: ${name}`);
        finished.set(name, Action);
      }
    },
    finish() {
      if (pending.size) throw new Error(`Missing Go package results: ${[...pending].join(', ')}`);
      for (const name of runs) if (!finished.has(name)) throw new Error(`Unfinished test: ${name}`);
      for (const name of expectedTests ?? []) if (!finished.has(`${compiler}/${name}`)) throw new Error(`Missing compiler test: ${name}`);
      for (const name of witnesses) {
        if (finished.get(name) !== 'pass' || [...finished].some(([test, action]) => test.startsWith(`${name}/`) && action !== 'pass')) {
          throw new Error(`Required acceptance test missing, skipped or failed: ${name}`);
        }
      }
    },
  };
}

async function main() {
  const shard = process.env.TEST_SHARD;
  const inventory = go('list', '-tags=integration', './...').sort();
  const registered = ['heavy', 'complement'].includes(shard)
    ? go('test', '-tags=integration', '-list', '.', compiler).filter(line => /^(Test|Example|Fuzz)\w*$/.test(line)).sort() : [];
  const selection = plan(shard, inventory, registered);
  console.log(`Verify inventory: ${JSON.stringify({ inventory, registered, ...selection })}`);
  const validation = verifier(selection);
  const timeout = process.env.TEST_GO_TIMEOUT;
  const args = goTestArgs(selection, timeout);
  console.log(`Go test package timeout: ${timeout}`);
  const child = spawn('go', args, { stdio: ['ignore', 'pipe', 'inherit'] });
  const closed = once(child, 'close');
  let invalid;
  for await (const line of createInterface({ input: child.stdout, crlfDelay: Infinity })) {
    if (!process.stdout.write(`${line}\n`)) await once(process.stdout, 'drain');
    if (!line.startsWith('{') || invalid) continue;
    try {
      validation.record(JSON.parse(line));
    } catch (error) {
      invalid = error;
    }
  }
  const [status, signal] = await closed;
  if (invalid) throw invalid;
  if (status !== 0) throw new Error(`Go test failed: ${signal ?? status}`);
  validation.finish();
}

if (require.main === module) main().catch(error => { console.error(error.message); process.exitCode = 1; });
module.exports = { compiler, recipe, recipejob, heavy, plan, goTestArgs, verifier };
