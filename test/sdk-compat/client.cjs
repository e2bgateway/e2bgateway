// Copyright The E2BGateway Authors
// SPDX-License-Identifier: Apache-2.0

const assert = require('node:assert/strict');
const { findPackageJSON } = require('node:module');
const { Sandbox, SandboxError, Template } = require('e2b');
const { Sandbox: Interpreter } = require('@e2b/code-interpreter');

class CommandOutputMismatch extends Error {
  constructor(actual, expected, tokens) {
    super('Unexpected fixture command output');
    this.name = 'CommandOutputMismatch';
    this.actual = actual.map(value => commandOutputPreview(value, tokens));
    this.expected = expected;
  }
}

function commandOutputPreview(value, tokens) {
  if (typeof value === 'number') return value;
  if (typeof value !== 'string') return null;
  for (const token of tokens) {
    if (token) value = value.replaceAll(token, '[redacted]');
  }
  return value.length > 120 ? `${value.slice(0, 120)}…` : value;
}

async function check(name, run) {
  try {
    const status = (await run()) ?? 'pass';
    console.log(JSON.stringify({ case: name, status }));
    return true;
  } catch (error) {
    const failure = { case: name, status: 'fail', detail: error.name };
    if (error instanceof CommandOutputMismatch) {
      failure.expected = error.expected;
      failure.actual = error.actual;
    }
    console.log(JSON.stringify(failure));
    return false;
  }
}

async function main() {
  const versions = process.argv.slice(2);
  const installed = ['e2b', '@e2b/code-interpreter'].map(name =>
    require(findPackageJSON(name, __filename)).version);
  assert.deepEqual(installed, versions);
  const options = { requestTimeoutMs: 5000 };
  let sandbox;
  if (!await check('create', async () => {
    sandbox = await Sandbox.create('base', options);
    assert.match(sandbox.sandboxId ?? '', /^mock-\d+$/);
  })) return 1;

  const results = [];
  try {
    results.push(await check('get_host', () => {
      assert.equal(sandbox.getHost(8080), `8080-${sandbox.sandboxId}.compat.invalid`);
    }));
    results.push(await check('connect', async () => {
      let connected;
      try {
        connected = await Sandbox.connect(sandbox.sandboxId, options);
      } catch (error) {
        if (error instanceof SandboxError) return 'unsupported';
        throw error;
      }
      assert.equal(connected.sandboxId, sandbox.sandboxId);
    }));
    results.push(await check('commands', async () => {
      const { stdout, stderr, exitCode } = await sandbox.commands.run('printf compat', { ...options, timeoutMs: 5000 });
      const actual = [stdout, stderr, exitCode];
      const expected = ['compat', '', 0];
      try {
        assert.deepEqual(actual, expected);
      } catch {
        throw new CommandOutputMismatch(actual, expected, [
          process.env.E2B_API_KEY, sandbox.envdAccessToken, sandbox.trafficAccessToken,
        ]);
      }
    }));
    results.push(await check('pty', async () => {
      const output = [];
      const handle = await sandbox.pty.create({ ...options, rows: 24, cols: 80, timeoutMs: 5000, onData: chunk => output.push(chunk) });
      assert.equal((await handle.wait()).exitCode, 0);
      assert.equal(Buffer.concat(output).toString(), 'compat');
    }));
    results.push(await check('files', async () => {
      await sandbox.files.write('/tmp/compat file.txt', 'example\n', options);
      assert.equal(await sandbox.files.read('/tmp/compat file.txt', options), 'example\n');
    }));
    results.push(await check('run_code', async () => {
      const interpreter = await Interpreter.create('code-interpreter', options);
      try {
        const result = await interpreter.runCode("print('compat')", { ...options, timeoutMs: 5000 });
        assert.equal(result.error, undefined);
        assert.deepEqual(result.logs.stdout, ['compat\n']);
      } finally {
        await interpreter.kill(options);
      }
    }));
    results.push(await check('template_list', async () => {
      const templates = await Template.list({ ...options, limit: 10 }).nextItems();
      assert.ok(templates.some(template => template.templateId === 'base'));
    }));
    results.push(await check('templates', async () => {
      assert.equal(await Template.delete('base', options), true);
      assert.equal(await Template.delete('base', options), false);
    }));
  } finally {
    results.push(await check('kill', async () => {
      assert.equal(await sandbox.kill(options), true);
      assert.equal(await sandbox.kill(options), false);
    }));
  }
  return results.every(Boolean) ? 0 : 1;
}

main().then(code => { process.exitCode = code; }).catch(error => {
  console.error(error.name);
  process.exitCode = 1;
});
