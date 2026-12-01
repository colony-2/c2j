'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { createInterface } = require('node:readline');
const { pipeline } = require('node:stream/promises');

const { INBOX, OUTBOX, CANDIDATE, BASE, API_VERSION, JOIN_ERROR } = process.env;
const branches = JSON.parse(process.env.CHECKS);
const targeted = branches.targeted?.outputs ?? {};
const groups = [
  ['environment.log', [['check_environment', 'environment.log', targeted.checks]]],
  ['modules.log', [['check_modules', 'modules.log', targeted.checks]]],
  ['tests.log', [['target_runtime', 'target_runtime.log', targeted.blocks], ['target_scenarios', 'target_scenarios.log', targeted.blocks]]],
  ['skills.log', [['check_skills', 'skills.log', targeted.checks]]],
  ['ubuntu-arm64.log', [['ubuntu_arm64', 'ubuntu_arm64.log', branches]]],
  ['ubuntu-amd64.log', [['ubuntu_amd64_compiler', 'ubuntu_amd64_compiler.log', branches], ['ubuntu_amd64_packages', 'ubuntu_amd64_packages.log', branches]]],
  ['macos-arm64.log', [['macos_arm64_heavy', 'macos_arm64_heavy.log', branches], ['macos_arm64_complement', 'macos_arm64_complement.log', branches], ['macos_arm64_packages', 'macos_arm64_packages.log', branches]]],
];
const diagnoses = [];
const skipped = [];
const plans = new Map();

async function inspect(file, collectSkips, matrix) {
  let last = '', head;
  for await (const line of createInterface({ input: fs.createReadStream(file), crlfDelay: Infinity })) {
    last = line;
    if (line.startsWith('Candidate HEAD: ') || line.startsWith('Observed HEAD: ')) head ??= line.split(': ')[1];
    if (matrix && line.startsWith('Verify inventory: ')) plans.set(path.basename(file, '.log'), JSON.parse(line.slice(18)));
    if (collectSkips && /"Action":"skip".*"Test":|--- SKIP:|[Ss]kipping/.test(line)) skipped.push(line);
  }
  return head === CANDIDATE && last === 'Verify evidence complete';
}

function partition(ids) {
  const selections = ids.map(id => plans.get(id));
  if (selections.some(result => !result)) return false;
  const expected = selections[0].inventory;
  if (selections.some(result => JSON.stringify(result.inventory) !== JSON.stringify(expected))) return false;
  const packages = selections.flatMap((result, index) => index === 1 && ids.length === 3 ? [] : result.packages).sort();
  if (JSON.stringify(packages) !== JSON.stringify(expected)) return false;
  if (ids.length === 3) {
    const [heavy, complement] = selections;
    return JSON.stringify(heavy.packages) === JSON.stringify(complement.packages)
      && JSON.stringify(heavy.registered) === JSON.stringify(complement.registered)
      && JSON.stringify([...heavy.tests, ...complement.tests].sort()) === JSON.stringify(heavy.registered);
  }
  return true;
}

async function main() {
  if (API_VERSION !== 'c2.build-hook/v1') diagnoses.push('Unsupported hook API version.');
  for (const error of [JOIN_ERROR, targeted.error].filter(Boolean)) {
    diagnoses.push(`Parallel join failed: ${error}`);
  }
  const details = [];
  for (const [name, parts] of groups) {
    const available = [];
    for (const [id, filename, results] of parts) {
      const file = path.join(INBOX, filename);
      const { outputs = {}, status, error, job_id } = results?.[id] ?? {};
      const completeCommand = (!status || status === 'completed') && outputs.success === true && outputs.exit_code === 0
        && outputs.timed_out === false && !(outputs.diagnostic_errors ?? []).length;
      const present = fs.existsSync(file);
      let valid = false;
      if (present) {
        available.push([id, file]);
        try {
          valid = await inspect(file, name === 'tests.log' || name.startsWith('ubuntu-') || name.startsWith('macos-'), plans.has(id) || id.startsWith('ubuntu_') || id.startsWith('macos_'));
        } catch (readError) {
          diagnoses.push(`${id}: unreadable evidence: ${readError.message}`);
        }
      }
      if (!completeCommand || !valid) diagnoses.push(`${id}: ${status ?? (completeCommand ? 'incomplete evidence' : 'failed or not run')} (${present ? 'log retained' : 'log unavailable'})`);
      details.push(`- ${id}: ${JSON.stringify({ status, error, job_id, success: outputs.success, exit_code: outputs.exit_code, timed_out: outputs.timed_out, error_message: outputs.error_message, diagnostic_errors: outputs.diagnostic_errors })}`);
    }
    const out = path.join(OUTBOX, name);
    if (parts.length === 1 && available.length === 1) fs.copyFileSync(available[0][1], out);
    if (parts.length > 1 && available.length) {
      const stream = fs.createWriteStream(out);
      for (const [id, file] of available) {
        stream.write(`\n=== ${id} ===\n`);
        await pipeline(fs.createReadStream(file), stream, { end: false });
      }
      if (available.length !== parts.length) stream.write('\nIncomplete composite: one or more shard logs unavailable.\n');
      await new Promise((resolve, reject) => stream.once('error', reject).end(resolve));
    }
  }
  for (const [, parts] of groups.slice(4)) {
    const ids = parts.map(([id]) => id);
    if (!partition(ids)) diagnoses.push(`${ids.join(', ')}: incomplete or inconsistent native inventory`);
  }
  const verdict = diagnoses.length ? 'failed' : 'passed';
  const sections = [`# Local candidate verification: ${verdict}`, `Candidate: ${CANDIDATE}\n\nBase commit: ${BASE}`];
  if (diagnoses.length) sections.push(`## Failures\n\n${diagnoses.map(line => `- ${line}`).join('\n')}`);
  sections.push(`## Checks\n\n${details.join('\n')}`, `## Observed test skips\n\n${skipped.join('\n') || 'None observed in available logs.'}`);
  if (JOIN_ERROR || targeted.error) sections.push('Inspect launch tasks and `c2j job dag JOB --subtree --json`. Match each `Parallel branch: <id>` by immediate parent (hook job for outer checks, targeted job for nested checks). Use the child job log to locate the exact task occurrence, then list and download retained artifacts. A branch may still be running.');
  fs.writeFileSync(path.join(OUTBOX, 'summary.md'), `${sections.join('\n\n')}\n`);
  console.log(`Local verification ${verdict}: see summary.md and per-check logs.`);
}

main().catch(error => { console.error(error.message); process.exitCode = 1; });
