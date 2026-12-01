// The actual React view, mounted in JSDOM, uses an authenticated local native
// API. This does not test Chromium or the built-in console bundle.
const assert = require('node:assert/strict');
const {spawn} = require('node:child_process');
const {once} = require('node:events');
const {mkdtemp, readFile, realpath, rm} = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const {createRequire} = require('node:module');

const root = path.resolve(__dirname, '../../tools/console');
const {build} = createRequire(path.join(root, 'package.json'))('esbuild');
const {JSDOM} = require(process.env.JSDOM_MODULE || 'jsdom');
const version = '2023-11-03';
const account = '/_simulator/providers/azure/tenkacloudlocal';
const container = account + '/metadata-test';
const containerURI = container + '?restype=container';
const blob = container + '/report.txt';
const pause = ms => new Promise(resolve => setTimeout(resolve, ms));
async function waitFor(check, label, milliseconds = 4000) {
  const until = Date.now() + milliseconds;
  do { const result = check(); if (result) return result; await pause(20); } while (Date.now() < until);
  assert.fail(label);
}
async function withSimulator(run) {
  assert.ok(path.isAbsolute(process.env.SIMULATOR_BINARY || ''), 'Use an explicit absolute SIMULATOR_BINARY');
  const binary = await realpath(process.env.SIMULATOR_BINARY);
  const temp = await mkdtemp(path.join(os.tmpdir(), 'azure-blob-metadata-'));
  let child, exit;
  try {
    child = spawn(binary, ['--listen', '127.0.0.1:0', '--state', 'state.sqlite', '--token-file', 'operator-token'],
      {cwd: temp, env: {PATH: '/nonexistent'}, stdio: ['ignore', 'pipe', 'ignore']});
    exit = once(child, 'exit');
    // A launch failure must not become an unhandled rejection while polling.
    exit.catch(() => {});
    let banner = '';
    child.stdout.setEncoding('utf8').on('data', chunk => { banner = (banner + chunk).slice(-8192); });
    const endpoint = await waitFor(() => {
      assert.equal(child.exitCode, null, 'Local simulator exited at startup');
      return /^AWS simulation endpoint (http:\/\/127\.0\.0\.1:[1-9][0-9]*)$/m.exec(banner)?.[1];
    }, 'Local numeric-loopback endpoint not reported', 10000);
    const token = (await readFile(path.join(temp, 'operator-token'), 'utf8')).trim();
    assert.ok(token.length > 0);
    const native = async (resource, options = {}) => {
      const url = new URL(resource, endpoint);
      assert.equal(url.origin, endpoint);
      assert.ok(url.pathname === account || url.pathname.startsWith(account + '/'), 'Only the test storage account is reachable');
      const signal = AbortSignal.timeout(4000);
      return fetch(url, {...options, redirect: 'error',
        signal: options.signal ? AbortSignal.any([signal, options.signal]) : signal,
        headers: {...options.headers, 'X-Simulator-Token': token, 'x-ms-version': version}});
    };
    await run(endpoint, native);
  } finally {
    try {
      if (child?.pid) {
        if (child.exitCode === null) child.kill('SIGTERM');
        const killer = setTimeout(() => child.kill('SIGKILL'), 6000);
        try {
          const [code] = await exit;
          assert.equal(code, 0, 'Local simulator graceful shutdown');
        } finally { clearTimeout(killer); }
      }
    } finally { await rm(temp, {recursive: true, force: true}); }
  }
}

test('Blob upload stores metadata with the selected file, protects existing data, and renders exact saved headers', {timeout: 30000}, async () => {
  const bundle = await build({absWorkingDir: root, platform: 'browser', format: 'iife', bundle: true, write: false,
    define: {'process.env.NODE_ENV': '"production"'}, loader: {'.css': 'empty'},
    stdin: {resolveDir: root, contents: "import React from 'react'; import {createRoot} from 'react-dom/client';" +
      "import View from './src/azure-blob.jsx'; createRoot(document.querySelector('#root')).render(React.createElement(View,{request:window.localRequest}));"}});
  await withSimulator(async (endpoint, native) => {
    assert.equal((await native(containerURI, {method: 'PUT'})).status, 201);
    const dom = new JSDOM('<div id="root"></div>', {url: endpoint, runScripts: 'outside-only', pretendToBeVisual: true});
    const w = dom.window, d = w.document, browserCalls = [];
    const dialog = () => d.querySelector('dialog[open]');
    const button = (label, scope = d) => [...scope.querySelectorAll('button')].find(n => n.textContent.trim() === label);
    const submit = () => dialog().querySelector('button[type=submit]');
    const rows = () => dialog().querySelectorAll('.azure-blob-metadata-row');
    const write = (node, value) => {
      Object.getOwnPropertyDescriptor(w.HTMLInputElement.prototype, 'value').set.call(node, value);
      node.dispatchEvent(new w.Event('input', {bubbles: true}));
    };
    async function uploadPane(body) {
      button('Upload').click();
      await waitFor(dialog, 'Upload pane is open');
      const picker = dialog().querySelector('input[type=file]');
      Object.defineProperty(picker, 'files', {value: [new File([body], 'report.txt', {type: 'text/plain'})], configurable: true});
      picker.dispatchEvent(new w.Event('change', {bubbles: true}));
      await waitFor(() => submit()?.disabled === false, 'Upload with file and valid name is enabled');
      const summary = dialog().querySelector('.azure-blob-metadata summary');
      assert.ok(summary, 'The actual upload pane has a collapsible metadata editor');
      summary.click();
    }
    async function add(name, value) {
      const index = rows().length;
      button('Add metadata', dialog()).click();
      await waitFor(() => rows().length === index + 1, 'Metadata row added');
      const [key, entry] = rows()[index].querySelectorAll('input');
      write(key, name);
      write(entry, value);
    }
    async function expectHead(expected) {
      const response = await native(blob, {method: 'HEAD'});
      assert.equal(response.status, 200);
      const saved = Object.fromEntries([...response.headers].filter(([key]) => key.startsWith('x-ms-meta-')));
      assert.deepEqual(saved, expected);
      return response.headers.get('etag');
    }
    try {
      w.TextDecoder = TextDecoder;
      w.TextEncoder = TextEncoder;
      w.AbortController = AbortController;
      // JSDOM 30 lacks modal mechanics; only their open/close state is simulated.
      w.HTMLDialogElement.prototype.showModal = function () { this.open = true; };
      w.HTMLDialogElement.prototype.close = function () { this.open = false; };
      w.localRequest = async (relative, options) => {
        const result = await native(relative, options);
        browserCalls.push([options.method || 'GET', relative, result.status]);
        if (result.ok) return result;
        const code = new w.DOMParser().parseFromString(await result.text(), 'application/xml').querySelector('Code')?.textContent;
        throw Error((code || result.status) + ': Local native request failed');
      };
      w.eval(bundle.outputFiles[0].text);
      await waitFor(() => d.querySelector('tbody .azure-row-link'), 'Container is listed');
      d.querySelector('tbody .azure-row-link').click();
      await waitFor(() => button('Upload') && !button('Upload').disabled, 'Container opens');
      await uploadPane('original bytes');
      await add('Stage', 'QA & <phase>');
      await add('sTAGE', 'other');
      await waitFor(() => submit().disabled && /already used/i.test(dialog().textContent), 'Case-insensitive duplicates refused');
      assert.equal(browserCalls.filter(([verb]) => verb === 'PUT').length, 0);
      assert.equal((await native(blob, {method: 'HEAD'})).status, 404);
      rows()[1].querySelector('button').click();
      await waitFor(() => rows().length === 1 && !submit().disabled, 'Duplicate removed');
      await add('Optional', '');
      await waitFor(() => !submit().disabled, 'An explicitly empty ASCII value is usable');
      submit().click();
      await waitFor(() => !dialog() && button('report.txt'), 'Upload succeeded and was listed');
      assert.ok(browserCalls.some(call => call.join(' ') === 'PUT ' + blob + ' 201'));
      const first = {'x-ms-meta-optional': '', 'x-ms-meta-stage': 'QA & <phase>'};
      const originalETag = await expectHead(first);
      assert.equal(await (await native(blob)).text(), 'original bytes');

      button('report.txt').click();
      await waitFor(() => dialog()?.textContent.includes('QA & <phase>'), 'Properties show actual stored value as text');
      assert.equal(dialog().querySelector('phase'), null);
      assert.ok(browserCalls.some(call => call.join(' ') === 'HEAD ' + blob + ' 200'));
      button('Close', dialog()).click();
      await waitFor(() => !dialog(), 'Properties pane closes');

      await uploadPane('replacement bytes');
      assert.equal(rows().length, 0, 'Previous upload metadata is not reused');
      await add('Release', '2');
      submit().click();
      await waitFor(() => dialog()?.querySelector('[role=alert]') && !submit().disabled, 'Create-only write is refused on an existing blob');
      assert.ok(browserCalls.some(call => call.join(' ') === 'PUT ' + blob + ' 412'));
      assert.equal(await expectHead(first), originalETag);
      assert.equal(await (await native(blob)).text(), 'original bytes');

      const replace = [...dialog().querySelectorAll('label')].find(n => n.textContent.startsWith('Replace existing blob')).querySelector('input');
      write(replace, 'replace');
      await waitFor(() => replace.value === 'replace' && !submit().disabled, 'Explicit replacement enabled');
      submit().click();
      await waitFor(() => !dialog(), 'Explicit replacement succeeds');
      assert.notEqual(await expectHead({'x-ms-meta-release': '2'}), originalETag);
      assert.equal(await (await native(blob)).text(), 'replacement bytes');
      assert.equal((await native(containerURI, {method: 'DELETE'})).status, 202);
      assert.equal((await native(blob, {method: 'HEAD'})).status, 404);
    } finally { w.close(); }
  });
});
