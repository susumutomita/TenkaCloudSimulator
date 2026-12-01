// Scoped mounted ARM view using authenticated reads from a real local vault.
// Set ARM_NATIVE_BINARY, ARM_NATIVE_BINARY_SHA256, ARM_NATIVE_REVISION and JSDOM_MODULE.
const assert = require('node:assert/strict');
const {spawn} = require('node:child_process');
const {createHash, randomBytes} = require('node:crypto');
const {createReadStream} = require('node:fs');
const {mkdtemp, rm, writeFile} = require('node:fs/promises');
const {createRequire} = require('node:module');
const {tmpdir} = require('node:os');
const {join, resolve} = require('node:path');
const {test} = require('node:test');
const {setTimeout: sleep} = require('node:timers/promises');
const {JSDOM, VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');

const consoleRoot = resolve(process.env.ARM_CONSOLE_ROOT || join(__dirname, '../../tools/console'));
const {build} = createRequire(join(consoleRoot, 'package.json'))('esbuild');
const endpoint = '/_simulator/providers/azure-arm', descriptors = '/_simulator/v1/catalog/azure';
const subscription = '00000000-0000-4000-8000-000000000001', tenantId = '00000000-0000-4000-8000-000000000000';
const owner = 'simulator-admin', reader = 'reader';
const groups = ['Security-East', 'Security-West'];
const first = 'Vault-East', peer = 'Vault-West', unset = 'Vault-Sparse';
const groupID = group => '/subscriptions/' + subscription + '/resourceGroups/' + group;
const groupURL = group => endpoint + groupID(group) + '?api-version=2025-04-01';
const vaults = group => groupID(group) + '/providers/Microsoft.KeyVault/vaults';
const vaultURL = (group, name = '') => endpoint + vaults(group) + (name ? '/' + name : '') + '?api-version=2026-05-15';
const firstURL = vaultURL(groups[0], first), peerURL = vaultURL(groups[1], peer), unsetURL = vaultURL(groups[0], unset);
const readOperation = 'Microsoft.KeyVault/Vaults_Get';

async function until(check, why) {
  for (const limit = Date.now() + 6500; Date.now() < limit;) {
    const value = check();
    if (value) return value;
    await sleep(15);
  }
  assert.fail(why);
}

async function verifiedBinary() {
  const {ARM_NATIVE_BINARY, ARM_NATIVE_BINARY_SHA256, ARM_NATIVE_REVISION} = process.env;
  assert.ok(ARM_NATIVE_BINARY && /^[a-f0-9]{64}$/.test(ARM_NATIVE_BINARY_SHA256 ?? '') &&
    /^[a-f0-9]{40}$/.test(ARM_NATIVE_REVISION ?? ''));
  const executable = resolve(ARM_NATIVE_BINARY), hash = createHash('sha256');
  let tail = '', clean = false, exact = false;
  for await (const chunk of createReadStream(executable)) {
    hash.update(chunk);
    const bytes = tail + chunk.toString('latin1');
    clean ||= bytes.includes('build\tvcs.modified=false\n');
    exact ||= bytes.includes('build\tvcs.revision=' + ARM_NATIVE_REVISION + '\n');
    tail = bytes.slice(-128);
  }
  assert.ok(clean && exact);
  assert.equal(hash.digest('hex'), ARM_NATIVE_BINARY_SHA256);
  return executable;
}

test('Key Vault reads only declared settings of the selected vault on ordinary ARM authority', {timeout: 45000}, async t => {
  const executable = await verifiedBinary();
  const bundle = await build({absWorkingDir: consoleRoot, bundle: true, platform: 'browser', format: 'iife', write: false,
    loader: {'.css': 'empty'}, define: {'process.env.NODE_ENV': '"production"'}, stdin: {resolveDir: consoleRoot, contents: `
      import React from 'react'; import {createRoot} from 'react-dom/client';
      import {LocaleProvider} from './src/i18n.jsx'; import View from './src/azure-arm.jsx';
      const root = createRoot(document.getElementById('root'));
      window.mount = (actor, request, catalog) => root.render(React.createElement(LocaleProvider, {},
        React.createElement(View, {key: 'azure-arm:' + actor, request, catalog})));
      window.unmount = () => root.unmount();`},
  });

  const dir = await mkdtemp(join(tmpdir(), 'tenka-key-vault-config-'));
  const token = randomBytes(32).toString('hex'), tokenPath = join(dir, 'fixture-token');
  let native, transport, child, exited, dom, release;
  async function stop() {
    if (!child) return;
    child.kill();
    if (!await Promise.race([exited.then(() => true), sleep(2200, false, {ref: false})])) {
      child.kill('SIGKILL');
      await exited;
    }
    child = undefined;
  }
  t.after(async () => {
    release?.(); dom?.window.unmount?.(); dom?.window.close();
    try {
      if (native) for (const group of groups) {
        const reply = await native(groupURL(group), {method: 'DELETE'});
        assert.ok([200, 202, 204, 404].includes(reply.status), 'clean fixture group');
        await reply.arrayBuffer();
      }
    } finally { await stop(); await rm(dir, {recursive: true, force: true}); }
  });
  await writeFile(tokenPath, token + '\n', {mode: 0o600});

  async function start() {
    let output = '', failure;
    child = spawn(executable, ['--listen', '127.0.0.1:0', '--state', join(dir, 'state.sqlite'),
      '--token-file', tokenPath], {cwd: dir, env: {PATH: '/usr/bin:/bin', HOME: dir, TMPDIR: dir, LANG: 'C.UTF-8'},
      stdio: ['ignore', 'pipe', 'pipe']});
    exited = new Promise(done => {
      child.once('exit', done); child.once('error', error => { failure = error; done(); });
    });
    for (const pipe of [child.stdout, child.stderr]) pipe.on('data', data => { output = (output + data).slice(-8192); });
    const origin = await until(() => {
      if (failure) throw failure;
      assert.equal(child.exitCode, null);
      return /Console (http:\/\/127\.0\.0\.1:[1-9][0-9]*)\//.exec(output)?.[1];
    }, 'native HTTP adapter not on numeric loopback');
    transport = (path, opts = {}) => {
      assert.ok(['/_simulator/login', descriptors, '/_simulator/v1/capabilities'].includes(path) ||
        path.startsWith(endpoint + '/subscriptions/' + subscription + '/'));
      const url = new URL(path, origin);
      assert.equal(url.href, origin + path);
      const headers = new Headers(opts.headers); headers.set('Origin', origin);
      return fetch(url, {...opts, headers, redirect: opts.redirect ?? 'error', signal: AbortSignal.timeout(6000)});
    };
    const login = await transport('/_simulator/login', {method: 'POST', redirect: 'manual', body: new URLSearchParams({token})});
    assert.equal(login.status, 303);
    const [cookie] = login.headers.getSetCookie();
    assert.match(cookie, /; HttpOnly(?:;|$)/i);
    await login.arrayBuffer();
    native = (path, opts = {}, actor = owner) => {
      const headers = new Headers(opts.headers);
      headers.set('Cookie', cookie.split(';', 1)[0]); headers.set('X-Simulator-Principal', actor);
      return transport(path, {...opts, headers});
    };
    return origin;
  }

  async function arm(path, operation, status, options, actor) {
    const reply = await native(path, options, actor), body = await reply.text();
    assert.equal(reply.status, status, operation + (reply.ok ? '' : ': ' + body));
    assert.equal(reply.headers.get('X-Simulator-Azure-Operation'), operation);
    return body ? JSON.parse(body) : null;
  }

  const json = (method, body) => ({method, body: JSON.stringify(body), headers: {'Content-Type': 'application/json'}});
  const save = (path, properties) => arm(path, 'Microsoft.KeyVault/Vaults_CreateOrUpdate', 201,
    json('PUT', {location: 'eastus', properties: {tenantId, sku: {family: 'A', name: 'standard'}, ...properties}}));
  const read = (path, status = 200, actor = owner) => arm(path, readOperation, status, {}, actor);

  await start();
  for (const group of groups) await arm(groupURL(group), 'Microsoft.Resources/ResourceGroups_CreateOrUpdate', 201, json('PUT', {location: 'eastus'}));
  await save(firstURL, {publicNetworkAccess: 'SecuredByPerimeter', networkAcls: {defaultAction: 'Deny', bypass: 'None'}});
  await save(unsetURL, {});
  await save(peerURL, {publicNetworkAccess: 'Enabled', networkAcls: {defaultAction: 'Allow', bypass: 'AzureServices'}});
  await stop(); native = undefined;
  const origin = await start(); // The same real SQLite state across process restart.
  const saved = await read(firstURL), other = await read(peerURL), sparse = await read(unsetURL);
  assert.equal(saved.id, vaults(groups[0]) + '/' + first);
  assert.equal(saved.type, 'Microsoft.KeyVault/vaults');
  assert.deepEqual(saved.properties.networkAcls, {defaultAction: 'Deny', bypass: 'None'});
  assert.equal(saved.properties.publicNetworkAccess, 'SecuredByPerimeter');
  assert.equal(Object.hasOwn(sparse.properties, 'publicNetworkAccess'), false);
  assert.equal(Object.hasOwn(sparse.properties, 'networkAcls'), false);
  assert.equal(Object.hasOwn(saved.properties, 'vaultUri'), false);
  assert.equal((await read(firstURL, 403, reader)).error.code, 'AuthorizationFailed');
  const noSession = await transport(firstURL);
  assert.equal(noSession.status, 401);
  assert.equal((await noSession.json()).error.code, 'AuthenticationFailed');
  const capabilities = await native('/_simulator/v1/capabilities');
  assert.equal(capabilities.status, 200);
  const catalog = (await capabilities.json()).azureCatalog;
  assert.equal(catalog.descriptors, descriptors);
  assert.equal(catalog.subscription, subscription);

  const calls = [], faults = [];
  dom = new JSDOM('<div id="root"></div>', {url: origin + '/_simulator/console/', runScripts: 'outside-only',
    pretendToBeVisual: true, virtualConsole: new VirtualConsole().on('jsdomError', e => faults.push(e.message))
      .on('error', () => faults.push('React console error'))});
  const w = dom.window, d = w.document;
  Object.assign(w, {TextEncoder, TextDecoder, matchMedia: query => ({matches: false, media: query,
    addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}})});
  if (!w.HTMLDialogElement.prototype.showModal) w.HTMLDialogElement.prototype.showModal = function () { this.open = true; };
  if (!w.HTMLDialogElement.prototype.close) w.HTMLDialogElement.prototype.close = function () { this.open = false; };
  w.eval(bundle.outputFiles[0].text);
  let hold, held, replace;
  function defer(path) {
    assert.ok(!release && !hold);
    held = undefined;
    hold = {path, promise: new Promise(done => { release = done; })};
  }
  function resume() { release(); release = undefined; }
  const mount = actor => w.mount(actor, async (path, opts = {}) => {
    assert.equal(opts.method ?? 'GET', 'GET', 'the view must not write');
    assert.equal(new Headers(opts.headers).has('X-Simulator-Principal'), false);
    assert.equal(new Headers(opts.headers).has('X-Simulator-Token'), false);
    const reply = await native(path, opts, actor);
    calls.push({path, status: reply.status, operation: reply.headers.get('X-Simulator-Azure-Operation')});
    if (!reply.ok) throw Error(reply.status + ': ' + (await reply.json()).error.message);
    if (hold?.path === path) {
      const {promise} = hold;
      hold = undefined; held = reply;
      await promise;
    }
    if (replace?.path === path) {
      await reply.arrayBuffer();
      return new Response(JSON.stringify(replace.body), {status: 200});
    }
    return reply;
  }, catalog);

  const find = (selector, text, site = d) => [...(site?.querySelectorAll(selector) ?? [])].find(n => n.textContent.trim() === text);
  const ready = (text, site = d) => { const b = find('button', text, site); return b && !b.disabled && b; };
  const pane = () => d.querySelector('dialog[open]'), raw = () => pane()?.querySelector('pre');
  const groupControl = () => d.querySelector('.azure-arm-scope select');
  const names = ['Configured network settings', '構成済みのネットワーク設定'];
  const network = () => [...(pane()?.querySelectorAll('section') ?? [])].find(s =>
    names.includes(d.getElementById(s.getAttribute('aria-labelledby'))?.textContent));
  const fields = () => Object.fromEntries([...(network()?.querySelectorAll('dt') ?? [])].map(dt => [dt.textContent, dt.nextElementSibling.textContent]));
  const reads = () => calls.filter(c => c.operation === readOperation);
  const click = async (label, site = d) => (await until(() => ready(label, site), 'no enabled ' + label)).click();
  const choose = (select, value) => {
    assert.ok(select && !select.disabled);
    select.value = value;
    select.dispatchEvent(new w.Event('change', {bubbles: true}));
  };
  const waitRaw = () => until(() => pane()?.querySelector('[aria-busy=false]') && raw(), 'no signed vault response');
  const close = async () => { await click('Close', pane()); await until(() => !pane(), 'viewport did not close'); };
  async function openVaults() {
    await until(() => find('a.azure-row-link', groups[0]), 'Resource groups did not load');
    await click('Key vaults');
    await until(() => ready(first) && ready(peer) && !groupControl().disabled && groupControl().value === '',
      'subscription-wide Key vaults list did not settle');
  }

  mount(owner); await openVaults();
  const initial = calls.length;
  await click(first);
  assert.deepEqual(JSON.parse((await waitRaw()).textContent), saved);
  assert.ok(network(), 'authentic vault JSON has settings but no Configured network settings section');
  assert.deepEqual(fields(), {'Public network access': 'SecuredByPerimeter', 'Firewall default action': 'Deny', 'Firewall bypass': 'None'});
  assert.match(network().textContent, /does not evaluate network access/);
  assert.equal(network().querySelector('a,button,input,select'), null);
  const lang = pane().querySelector('header select');
  choose(lang, 'ja');
  await until(() => find('h3', names[1], pane()), 'localized heading did not appear');
  assert.equal(fields()['パブリック ネットワーク アクセス'], 'SecuredByPerimeter');
  choose(lang, 'en');
  await until(() => find('h3', names[0], pane()), 'English did not return');
  assert.deepEqual(calls.slice(initial), [{path: firstURL, status: 200, operation: readOperation}]);
  await close();

  await click(unset); await waitRaw();
  assert.deepEqual(Object.values(fields()), Array(3).fill('Not set'));
  await close();

  await arm(unsetURL, 'Microsoft.KeyVault/Vaults_Update', 200, json('PATCH', {properties: {publicNetworkAccess: ''}}));
  assert.equal((await read(unsetURL)).properties.publicNetworkAccess, '');
  await click(unset); await waitRaw();
  assert.deepEqual(Object.values(fields()), ['Empty', 'Not set', 'Not set']);
  await close();

  // Simulate a client miscorrelation using the genuine other saved vault response.
  replace = {path: firstURL, body: other};
  await click(first);
  await until(() => pane()?.textContent.includes('did not match the selected key vault'), 'wrong resource response displayed');
  assert.equal(network(), undefined); assert.equal(raw(), null);
  replace = undefined;
  await close();

  const oldGetCount = reads().length;
  defer(vaultURL(groups[1]));
  choose(groupControl(), groups[1]);
  await until(() => held, 'new group list did not reach native ARM');
  const stale = find('button.azure-row-link', first);
  assert.ok(stale?.disabled, 'retired vault row must not open while another group is loading');
  stale.click();
  assert.equal(pane(), null); assert.equal(reads().length, oldGetCount);
  resume();
  await until(() => !find('button.azure-row-link', first) && ready(peer), 'new group never settled');
  await click(peer); await waitRaw();
  assert.deepEqual(reads().slice(oldGetCount).map(c => c.path), [peerURL]);
  assert.deepEqual(fields(), {'Public network access': 'Enabled', 'Firewall default action': 'Allow', 'Firewall bypass': 'AzureServices'});
  await close();

  defer(peerURL); await click(peer);
  await until(() => held, 'old owner vault read was not held');
  mount(reader);
  await until(() => [...d.querySelectorAll('[role=alert]')].some(n => n.textContent.includes('403:')), 'reader should be denied');
  resume(); await until(() => held.bodyUsed, 'retired owner response was not consumed');
  assert.equal(pane(), null); assert.equal(network(), undefined);

  mount(owner); await openVaults();
  await arm(firstURL, 'Microsoft.KeyVault/Vaults_Delete', 200, {method: 'DELETE'});
  await click(first);
  await until(() => pane()?.textContent.includes('404:'), 'deleted vault must not produce settings');
  assert.equal(network(), undefined); assert.equal(raw(), null);
  assert.equal((await read(firstURL, 404)).error.code, 'ResourceNotFound');
  assert.deepEqual(await read(peerURL), other);
  assert.deepEqual(faults, []);
});
