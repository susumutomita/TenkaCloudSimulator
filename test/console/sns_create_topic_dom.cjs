// Authenticated SNS Query and the original mounted console component. No real AWS.
// SNS_NATIVE_BINARY=... SNS_NATIVE_BINARY_SHA256=... SNS_NATIVE_REVISION=...
// JSDOM_MODULE=... node --test test/console/sns_create_topic_dom.cjs
const assert = require('node:assert/strict');
const test = require('node:test');
const {spawn} = require('node:child_process');
const {createHash, randomBytes} = require('node:crypto');
const {createReadStream} = require('node:fs');
const {mkdtemp, rm, writeFile} = require('node:fs/promises');
const {createRequire} = require('node:module');
const {join, resolve} = require('node:path');
const {tmpdir} = require('node:os');
const {setTimeout: sleep} = require('node:timers/promises');
const {JSDOM, VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const consoleRoot = resolve(__dirname, '../../tools/console');
const {build} = createRequire(join(consoleRoot, 'package.json'))('esbuild');
const ns = 'http://sns.amazonaws.com/doc/2010-03-31/';
const form = 'application/x-www-form-urlencoded';
const east = 'us-east-1', west = 'us-west-2';
const arn = (region, name) => 'arn:aws:sns:' + region + ':000000000000:' + name;
const fixtureName = 'console-sns_topic-1', otherName = 'unrelated-topic', limitedName = 'create-only-topic';
const savedName = '  Ops & 雪 😀  ';
const outputFor = reply => reply.getElementsByTagNameNS(ns, 'TopicArn')[0]?.textContent;
const attributesFor = reply => Object.fromEntries([...reply.getElementsByTagNameNS(ns, 'entry')].map(entry => [
  entry.getElementsByTagNameNS(ns, 'key')[0].textContent, entry.getElementsByTagNameNS(ns, 'value')[0].textContent,
]));

async function until(check, message) {
  for (const deadline = Date.now() + 6500; Date.now() < deadline;) {
    const found = check();
    if (found) return found;
    await sleep(15);
  }
  assert.fail(message);
}

async function checkedExecutable() {
  const {SNS_NATIVE_BINARY, SNS_NATIVE_BINARY_SHA256, SNS_NATIVE_REVISION} = process.env;
  assert.ok(SNS_NATIVE_BINARY && /^[a-f0-9]{64}$/.test(SNS_NATIVE_BINARY_SHA256 ?? '') && /^[a-f0-9]{40}$/.test(SNS_NATIVE_REVISION ?? ''));
  const executable = resolve(SNS_NATIVE_BINARY);
  const hash = createHash('sha256');
  let tail = '', clean = false, expected = false;
  for await (const chunk of createReadStream(executable)) {
    hash.update(chunk);
    const data = tail + chunk.toString('latin1');
    clean ||= data.includes('build\tvcs.modified=false\n');
    expected ||= data.includes('build\tvcs.revision=' + SNS_NATIVE_REVISION + '\n');
    tail = data.slice(-128);
  }
  assert.ok(clean && expected, 'verified clean native revision required');
  assert.equal(hash.digest('hex'), SNS_NATIVE_BINARY_SHA256);
  return executable;
}

test('SNS console creates one Standard topic, reads back idempotency and preserves per-request authority', {timeout: 45000}, async () => {
  const executable = await checkedExecutable();
  const bundle = await build({absWorkingDir:consoleRoot, bundle:true, platform:'browser', format:'iife', write:false,
    loader:{'.css':'empty'}, define:{'process.env.NODE_ENV':'"production"'},
    stdin:{resolveDir:consoleRoot, contents:`
      import React from 'react'; import {createRoot} from 'react-dom/client'; import {LocaleProvider} from './src/i18n.jsx';
      import View from './src/sns.jsx';
      const root = createRoot(document.getElementById('root'));
      window.mount = (region, session, request) => root.render(React.createElement(LocaleProvider, {},
        React.createElement(View, {key:region+'|'+session, region, request, onSaving:window.saving})));
      window.unmount = () => root.unmount();`},
  });
  const dir = await mkdtemp(join(tmpdir(), 'tcs-sns-standard-dom-'));
  const token = randomBytes(32).toString('hex'), tokenFile = join(dir, 'fixture-token');
  const cleanup = [[east, fixtureName], [east, otherName], [west, fixtureName], [east, limitedName]];
  let dom, native, child, exit, releaseHeld;
  function parse(body) { return new dom.window.DOMParser().parseFromString(body, 'application/xml'); }
  async function stop() {
    if (!child) return;
    child.kill();
    if (!await Promise.race([exit.then(() => true), sleep(2500, false, {ref:false})])) {
      child.kill('SIGKILL');
      await exit;
    }
    child = undefined;
  }
  async function start() {
    let output = '', spawnFailure;
    child = spawn(executable, ['--listen', '127.0.0.1:0', '--state', join(dir, 'state.sqlite'), '--token-file', tokenFile],
      {cwd:dir, env:{PATH:'/usr/bin:/bin', HOME:dir, TMPDIR:dir, LANG:'C.UTF-8'}, stdio:['ignore', 'pipe', 'pipe']});
    exit = new Promise(done => {
      child.once('exit', done);
      child.once('error', error => {spawnFailure=error; done();});
    });
    for (const stream of [child.stdout, child.stderr]) stream.on('data', data => {output=(output+data).slice(-8000);});
    const origin = await until(() => {
      if (spawnFailure) throw spawnFailure;
      assert.equal(child.exitCode, null);
      return /Console (http:\/\/127\.0\.0\.1:[1-9][0-9]*)\//.exec(output)?.[1];
    }, 'native simulator did not listen on numeric loopback');
    async function request(path, init, session) {
      const url = new URL(path, origin);
      assert.equal(url.origin, origin);
      assert.equal(url.href, origin + path);
      assert.match(path, /^\/(?:$|_simulator\/(?:login|v1\/(?:access|iam\/principals\/sns-create-fixture\/policy))$)/);
      const headers = new Headers(init.headers);
      headers.set('Origin', origin);
      if (session) headers.set('Cookie', session);
      return fetch(url, {...init, headers, redirect:init.redirect ?? 'error',
        signal:AbortSignal.any([AbortSignal.timeout(6000), ...(init.signal ? [init.signal] : [])])});
    }
    async function login(accessToken) {
      const reply = await request('/_simulator/login', {method:'POST', redirect:'manual', body:new URLSearchParams({token:accessToken})});
      assert.equal(reply.status, 303);
      const cookies = reply.headers.getSetCookie();
      assert.equal(cookies.length, 1);
      assert.match(cookies[0], /; HttpOnly(?:;|$)/i);
      await reply.arrayBuffer();
      return cookies[0].split(';',1)[0];
    }
    async function control(path, method, value, expected) {
      const reply = await request(path, {method, body:JSON.stringify(value),
        headers:{'Content-Type':'application/json', 'X-Simulator-Token':token}});
      assert.equal(reply.status, expected, path);
      const body = await reply.text();
      return body ? JSON.parse(body) : null;
    }
    native = async (region, op, fields={}, status=200) => {
      const reply = await request('/', {method:'POST', headers:{
        'Content-Type':form, 'X-Simulator-Service':'sns', 'X-Simulator-Region':region, 'X-Simulator-Token':token,
      }, body:new URLSearchParams({...fields, Action:op, Version:'2010-03-31'})});
      assert.equal(reply.status, status, [op, region]);
      const xml = parse(await reply.text());
      assert.equal(xml.documentElement.namespaceURI, ns);
      return xml;
    };
    return {request, login, control, origin};
  }
  async function seed(region, name, display) {
    assert.equal(outputFor(await native(region, 'CreateTopic', {Name:name, 'Attributes.entry.1.key':'DisplayName',
      'Attributes.entry.1.value':display})), arn(region, name));
  }
  async function assertSaved(region, name, display) {
    const fresh = attributesFor(await native(region, 'GetTopicAttributes', {TopicArn:arn(region, name)}));
    assert.equal(fresh.TopicArn, arn(region, name));
    assert.equal(fresh.DisplayName, display);
    assert.equal(fresh.FifoTopic, undefined);
  }
  try {
    await writeFile(tokenFile, token + '\n', {mode:0o600});
    const service = await start(), owner = await service.login(token);
    const faults = [], calls = [], saving = [];
    dom = new JSDOM('<div id="root"></div>', {url:service.origin + '/_simulator/console/', runScripts:'outside-only',
      pretendToBeVisual:true, virtualConsole:new VirtualConsole()
        .on('jsdomError', err => faults.push(err.message)).on('error', () => faults.push('browser console error'))});
    const w = dom.window, d = w.document;
    Object.assign(w, {TextEncoder, TextDecoder,
      matchMedia: query => ({matches:false, media:query, addEventListener(){}, removeEventListener(){}, addListener(){}, removeListener(){}}),
      ResizeObserver:class {observe(){} unobserve(){} disconnect(){}}, saving:value=>saving.push(value), scrollTo(){}});
    w.HTMLElement.prototype.scrollIntoView = () => {};
    w.eval(bundle.outputFiles[0].text);
    const pick = (selector, text) => [...d.querySelectorAll(selector)].find(el => el.textContent.trim() === text);
    const button = text => pick('button', text);
    const ready = text => button(text) && !button(text).disabled;
    const has = text => d.body.textContent.includes(text);
    function set(label, value) {
      const control = pick('label', label)?.control;
      assert.ok(control instanceof w.HTMLInputElement, 'missing labeled input: '+label);
      Object.getOwnPropertyDescriptor(w.HTMLInputElement.prototype, 'value').set.call(control, value);
      control.dispatchEvent(new w.Event('input', {bubbles:true}));
    }
    let hold, heldSignal;
    const viewRequest = (session, actor, role) => async (path, init) => {
      assert.equal(path, '/'); assert.equal(init.method, 'POST');
      assert.equal(init.redirect, 'error'); assert.equal(init.credentials, 'same-origin');
      const headers = new Headers(init.headers);
      const fields = Object.fromEntries(init.body);
      assert.equal(headers.get('X-Simulator-Service'), 'sns');
      assert.ok([east, west].includes(headers.get('X-Simulator-Region')));
      assert.equal(headers.get('X-Simulator-Principal'), null);
      assert.equal(headers.get('X-Simulator-Token'), null);
      assert.equal(headers.get('Authorization'), null);
      headers.set('X-Simulator-Principal', actor);
      const bridge = new AbortController();
      // Keep the UI's browser signal in its own DOM realm; bridge it only at the Node transport edge.
      if (init.signal.aborted) bridge.abort();
      else init.signal.addEventListener('abort', () => bridge.abort(), {once:true});
      const result = await service.request(path, {...init, headers, body:init.body.toString(), signal:bridge.signal}, session);
      const evidence = {role, region:headers.get('X-Simulator-Region'), fields, status:result.status};
      calls.push(evidence);
      if (hold?.(evidence)) {
        heldSignal = init.signal;
        await new Promise(done => {releaseHeld=done;});
      }
      return result;
    };
    const ownerRequest = viewRequest(owner, 'simulator-admin', 'owner');
    const submit = async (name, display) => {
      await until(() => ready('Create topic'), 'native topic create entry point');
      button('Create topic').click();
      await until(() => pick('h1', 'Create topic'), 'topic form opened');
      set('Topic name', name);
      set('Display name', display);
      await until(() => ready('Create topic'), 'topic form submit ready');
      button('Create topic').click();
    };
    const savedTopicNotice = 'Topic verified in this simulator.';
    const unverified = 'Create request accepted, but saved topic details could not be verified.';
    await seed(east, otherName, 'unchanged');
    await seed(west, fixtureName, 'west version');
    w.mount(east, 'owner', ownerRequest);
    await until(() => calls.some(x => x.region===east && x.fields.Action==='ListTopics') && ready('Create topic'),
      'standard topic create action is present');
    let before = calls.length;
    await submit('forbidden.fifo', '');
    await until(() => has('Enter 1–256 letters'), 'unsupported topic name refused');
    set('Topic name', fixtureName); set('Display name', '😀'.repeat(101)); button('Create topic').click();
    await until(() => has('at most 100 characters without unsupported controls'), 'oversized display name refused');
    assert.deepEqual(calls.slice(before), [], 'invalid form must not make any SNS request');
    await native(east, 'GetTopicAttributes', {TopicArn:arn(east, fixtureName)}, 404);
    button('Cancel').click();

    before = calls.length;
    await submit(fixtureName, savedName);
    await until(() => has(savedTopicNotice) && ready('Refresh topic details'), 'exact native topic read-back');
    assert.ok(has(arn(east, fixtureName)) && has(savedName));
    assert.deepEqual(calls.slice(before), [
      {role:'owner', region:east, status:200, fields:{Action:'CreateTopic', Version:'2010-03-31',
        Name:fixtureName, 'Attributes.entry.1.key':'DisplayName', 'Attributes.entry.1.value':savedName}},
      {role:'owner', region:east, status:200, fields:{Action:'GetTopicAttributes', Version:'2010-03-31', TopicArn:arn(east, fixtureName)}},
    ]);
    assert.deepEqual(saving.splice(0), [true,false]);
    await assertSaved(east, fixtureName, savedName);
    await assertSaved(west, fixtureName, 'west version');
    await assertSaved(east, otherName, 'unchanged');

    before = calls.length;
    await submit(fixtureName, 'ignored candidate display');
    await until(() => has('The saved display name differs.') && ready('Open topic'), 'idempotent result is explained');
    assert.ok(has(savedName) && !has('ignored candidate display') && !has('Topic created.'));
    assert.deepEqual(calls.slice(before).map(x=>[x.fields.Action,x.status]), [['CreateTopic',200],['GetTopicAttributes',200]]);
    await assertSaved(east, fixtureName, savedName);
    const savedEast = await native(east, 'ListTopics');
    assert.deepEqual([...savedEast.getElementsByTagNameNS(ns,'TopicArn')].map(node=>node.textContent).sort(),
      [arn(east,fixtureName), arn(east,otherName)].sort());
    button('Open topic').click();
    await until(() => has('No subscriptions for this topic.') && ready('Refresh topic details'), 'existing topic workflow remains reachable');
    assert.deepEqual(saving.splice(0), [true,false]);

    hold = claim => claim.region===east && claim.fields.Action==='GetTopicAttributes';
    button('Refresh topic details').click();
    await until(() => releaseHeld, 'real completed read remains in flight on previous view');
    assert.equal(heldSignal.aborted, false);
    w.mount(west,'owner',ownerRequest);
    await until(() => calls.some(x=>x.region===west&&x.fields.Action==='ListTopics') && ready('Create topic'), 'West scope mounted');
    assert.equal(heldSignal.aborted, true, 'unmounted East request is retired');
    releaseHeld(); releaseHeld=undefined; hold=undefined;
    await new Promise(done => w.requestAnimationFrame(done));
    assert.ok(!has(savedTopicNotice) && !has(savedName), 'retired East read cannot populate West');
    await assertSaved(west, fixtureName, 'west version');

    const principal = 'sns-create-fixture';
    await service.control('/_simulator/v1/iam/principals/'+principal+'/policy', 'PUT', {
      Version:'2012-10-17', Statement:[{Effect:'Allow', Action:'sns:CreateTopic', Resource:arn(east, limitedName)}],
    }, 200);
    const participant = await service.control('/_simulator/v1/access','POST',{Principal:principal},200);
    assert.equal(participant.Principal, principal);
    const visitor = await service.login(participant.AccessToken);
    w.mount(east, 'limited', viewRequest(visitor, principal, 'limited'));
    await until(() => has('Topic listing is unavailable') && ready('Create topic'), 'native list authorization denial');
    before=calls.length;
    await submit(limitedName, '');
    await until(() => has(unverified) && has('AuthorizationError') && ready('Refresh topic details'), 'native acknowledgement is distinct from independent GET denial');
    assert.ok(!has(savedTopicNotice) && has(arn(east, limitedName)));
    assert.deepEqual(calls.slice(before).map(x=>[x.role, x.region, x.fields, x.status]), [
      ['limited', east, {Action:'CreateTopic', Version:'2010-03-31', Name:limitedName}, 200],
      ['limited', east, {Action:'GetTopicAttributes', Version:'2010-03-31', TopicArn:arn(east, limitedName)}, 403],
    ]);
    before=calls.length;
    button('Refresh topic details').click();
    await until(() => calls.length===before+1 && has(unverified) && ready('Refresh topic details'), 'manual read-only verification retry');
    assert.deepEqual(calls.slice(before).map(x=>[x.fields.Action,x.status]), [['GetTopicAttributes',403]]);
    await assertSaved(east, limitedName, '');

    before=calls.length;
    await submit('out-of-scope-topic', '');
    await until(() => has('AuthorizationError') && pick('h1', 'Create topic') && ready('Create topic'), 'native create authorization denial');
    assert.deepEqual(calls.slice(before).map(x=>[x.fields.Action,x.status]), [['CreateTopic',403]]);
    await native(east, 'GetTopicAttributes', {TopicArn:arn(east, 'out-of-scope-topic')},404);
    assert.deepEqual(faults, []);

    w.unmount();
    await stop();
    await start();
    await assertSaved(east, fixtureName, savedName);
    await assertSaved(west, fixtureName, 'west version');
    await assertSaved(east, otherName, 'unchanged');
    await assertSaved(east, limitedName, '');
    for (const [region,name] of cleanup) {
      await native(region,'DeleteTopic',{TopicArn:arn(region,name)});
      await native(region,'GetTopicAttributes',{TopicArn:arn(region,name)},404);
    }
    cleanup.length = 0;
  } finally {
    releaseHeld?.();
    let failedCleanup;
    try {
      if (native && dom && child) for (const [region,name] of cleanup) {
        try {
          await native(region,'DeleteTopic',{TopicArn:arn(region,name)});
          await native(region,'GetTopicAttributes',{TopicArn:arn(region,name)},404);
        } catch (error) {failedCleanup ??= error;}
      }
    } finally {
      dom?.window.close();
      await stop();
      await rm(dir,{recursive:true,force:true});
    }
    if (failedCleanup) throw failedCleanup;
  }
});
