// Mount the actual zone view. This regression uses an in-memory HTTP fixture;
// it makes no network requests and is not cloud or browser compatibility evidence.
const assert = require('node:assert/strict');
const {createRequire} = require('node:module');
const path = require('node:path');
const test = require('node:test');
const {JSDOM} = require(process.env.JSDOM_MODULE || 'jsdom');
const root = path.resolve(__dirname, '../../tools/console');
const {build} = createRequire(path.join(root, 'package.json'))('esbuild');
const controls = 'gcp-storage-table-scroll';
const project = 'team-project';
const zones = [1, 2].map(id => ({
  id: String(id), name: 'zone-' + id, dnsName: 'zone-' + id + '.test.',
  nameServers: ['ns1.tenkacloud.invalid.'],
}));
const record = (zone, suffix) => ({
  kind: 'dns#resourceRecordSet', name: 'app.' + zone.dnsName, type: 'A', ttl: 60, rrdatas: ['192.0.2.' + suffix],
});
const receipt = (zone, id, prev) => ({
  kind: 'dns#change', id: String(id), startTime: '2026-11-29T02:14:40Z', status: 'done', isServing: false,
  additions: [record(zone, id)], deletions: prev ? [record(zone, prev)] : [],
});
const defer = () => { let release; const promise = new Promise(resolve => { release = resolve; }); return {promise, release}; };
const pause = () => new Promise(resolve => setTimeout(resolve, 10));
async function until(check, label) {
  for (let i = 0; i < 250; i++) { const value = check(); if (value) return value; await pause(); }
  assert.fail(label);
}

test('opt-in history uses scoped GETs, follows one marker per click, and clears on denial and navigation', async () => {
  const {outputFiles} = await build({
    absWorkingDir: root, bundle: true, platform: 'browser', format: 'iife', write: false,
    loader: {'.css':'empty'}, define: {'process.env.NODE_ENV':'"production"'},
    stdin: {resolveDir: root, contents: `import React from 'react';import {createRoot} from 'react-dom/client';
      import View from './src/gcp-dns.jsx';
      const root=createRoot(document.querySelector('#root'));
      window.render=(canReadHistory, key)=>root.render(React.createElement(View,{key,
        request:window.localRequest,project:'${project}',canReadHistory}));`},
  });
  const {window:w} = new JSDOM('<main id="root"></main>', {
    url:'http://127.0.0.1/', runScripts:'outside-only', pretendToBeVisual:true,
  });
  const d = w.document, pending = defer(), calls = [];
  let outcome = 'visible', pendingSignal;
  const button = name => [...d.querySelectorAll('button')].find(node => node.textContent.trim() === name);
  const click = async name => (await until(() => button(name), name)).click();
  const contains = text => d.querySelector('#root').textContent.includes(text);
  const history = () => d.querySelector('section[id]:not([hidden])');
  const ids = () => [...(history()?.querySelectorAll('tbody th') ?? [])].map(node => node.textContent);
  const next = () => button('Next history page');
  const collection = '/_simulator/providers/gcp/dns/v1/projects/' + project + '/managedZones';
  try {
    w.localRequest = async (raw, opts) => {
      const url = new URL(raw, w.location.href), rest = url.pathname.slice(collection.length);
      assert.equal(url.origin, w.location.origin);
      assert.ok(url.pathname.startsWith(collection) && opts.method === 'GET');
      let result;
      if (!rest) result = {managedZones: zones};
      else {
        assert.match(rest, /^\/[12](?:\/(rrsets|changes))?$/);
        const zone = zones[Number(rest[1]) - 1];
        if (rest.endsWith('/rrsets')) result = {rrsets:[]};
        else if (!rest.endsWith('/changes')) result = zone;
        else {
          const marker = url.searchParams.get('pageToken') || '';
          calls.push([zone.id, marker]);
          assert.equal(opts.redirect, 'error');
          assert.equal(url.searchParams.get('maxResults'), '10');
          assert.equal(url.searchParams.get('sortOrder'), 'descending');
          assert.equal(url.searchParams.get('sortBy'), 'changeSequence');
          if (zone.id === '2') result = {changes:[]};
          else if (outcome === 'denied') return {status:403, json() { assert.fail('denied body'); }};
          else if (outcome === 'pending') { pendingSignal = opts.signal; await pending.promise; result = {changes:[receipt(zone, 30)]}; }
          else if (marker === 'first+/') result = {changes:[receipt(zone, 10)]};
          else { assert.equal(marker, ''); result = {changes:[receipt(zone, 11, 10)], nextPageToken:'first+/'}; }
        }
      }
      return {ok:true, json:async () => result};
    };
    w.eval(outputFiles[0].text);
    w.render(false,'legacy');
    await click('zone-1');
    await until(() => d.querySelector('.' + controls + ' table:not([aria-busy])'), 'legacy zone details');
    assert.equal(button('Show change history'), undefined);
    assert.deepEqual(calls, []);
    w.render(true,'advertised');
    await click('zone-1');
    await until(() => button('Show change history'), 'advertised disclosure');
    assert.deepEqual(calls, []); // Listing a zone is not permission to poll history.
    await click('Show change history');
    await until(() => ids().join() === '11', 'real change row');
    assert.ok(contains('192.0.2.11') && contains('192.0.2.10') && contains('does not serve or propagate'));
    assert.equal(next().disabled, false);
    await click('Next history page');
    await until(() => ids().join() === '10', 'page two');
    assert.equal(next().disabled, true);
    assert.deepEqual(calls, [['1',''], ['1','first+/']]);
    outcome = 'denied';
    await click('Refresh history');
    await until(() => history()?.querySelector('[role=alert]'), 'denial');
    assert.match(history().textContent, /cannot read/);
    assert.deepEqual(ids(), []);
    assert.equal(next().disabled, true);
    outcome = 'pending';
    await click('Refresh history');
    await until(() => pendingSignal, 'delayed read in first zone');
    assert.equal(pendingSignal.aborted, false);
    await click('Back to zones');
    await click('zone-2');
    await until(() => button('Show change history'), 'second zone without residual history disclosure state');
    assert.equal(pendingSignal.aborted, true);
    await click('Show change history');
    await until(() => contains('No changes recorded.'), 'second zone empty');
    pending.release();
    await pause();
    assert.deepEqual(calls, [['1',''], ['1','first+/'], ['1',''], ['1',''], ['2','']]);
    assert.ok(!contains('192.0.2.30'));
    assert.deepEqual(ids(), []);
  } finally { pending.release(); w.close(); }
});
