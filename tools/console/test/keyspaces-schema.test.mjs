import test from 'node:test';
import assert from 'node:assert/strict';
import {addColumnInput, collectPages, nextFeedback, columnRows, formatTime, parseBody, reloadAfterColumn, selectionLoader, targetFor, validName, writableTable} from '../src/keyspaces-schema.mjs';

test('the signed JSON target names the KeyspacesService operation', () => {
  assert.equal(targetFor('ListKeyspaces'), 'KeyspacesService.ListKeyspaces');
});

test('an empty or 204 body is an empty object and other bodies are parsed', () => {
  assert.deepEqual([parseBody(''), parseBody(' \n'), parseBody(undefined), parseBody('{"resourceArn":"a"}')], [{}, {}, {}, {resourceArn: 'a'}]);
  assert.throws(() => parseBody('{'));
});

test('keyspace and table names follow the pattern of the official model', () => {
  for (const good of ['a', 'Shop', '1st', 'a_b', 'a'.repeat(48)]) assert.equal(validName(good), true, good);
  for (const bad of ['', '_a', 'a-b', 'a b', 'a.b', 'a'.repeat(49), 'arn:aws:cassandra:us-east-1:000000000000:/keyspace/a/', null]) assert.equal(validName(bad), false, String(bad));
});

test('paging keeps the first request tokenless, sends each returned token next and reports a long list as truncated', async () => {
  const seen = [];
  const pages = {undefined: {keyspaces: [1, 2], nextToken: 'a'}, a: {keyspaces: [3], nextToken: 'b'}, b: {keyspaces: [4]}};
  const done = await collectPages(async token => { seen.push(token); return pages[token]; }, page => page.keyspaces);
  assert.deepEqual(seen, [undefined, 'a', 'b']);
  assert.deepEqual(done, {items: [1, 2, 3, 4], truncated: false});
  let calls = 0;
  const endless = await collectPages(async () => { calls++; return {types: [calls], nextToken: 't' + calls}; }, page => page.types);
  assert.deepEqual([endless.truncated, endless.items.length], [true, 50]);
  assert.deepEqual(await collectPages(async () => ({}), page => page.tables), {items: [], truncated: false});
});

test('columns keep schema order and show their role without regard to case', () => {
  const rows = columnRows({allColumns: [{name: 'Id', type: 'uuid'}, {name: 'at', type: 'timestamp'}, {name: 'note', type: 'text'}, {name: 'qty', type: 'int'}],
    partitionKeys: [{name: 'id'}], clusteringKeys: [{name: 'AT', orderBy: 'DESC'}], staticColumns: [{name: 'note'}]});
  assert.deepEqual(rows.map(r => [r.name, r.type, r.role]), [['Id', 'uuid', 'partition key'], ['at', 'timestamp', 'clustering key DESC'], ['note', 'text', 'static'], ['qty', 'int', 'regular']]);
  assert.deepEqual([columnRows(undefined), columnRows({})], [[], []]);
});

test('timestamps are epoch seconds rendered in UTC and an absent time is blank', () => {
  assert.equal(formatTime(Date.UTC(2026, 10, 6, 12) / 1000 + 0.123), '2026-11-06T12:00:00.123Z');
  assert.equal(formatTime(undefined), '');
});

test('adding a column needs a keyspace, a table, a name and a type', () => {
  assert.deepEqual(addColumnInput('shop', 'orders', {name: ' qty ', type: ' int '}), {keyspaceName: 'shop', tableName: 'orders', addColumns: [{name: 'qty', type: 'int'}]});
  for (const [k, t, form] of [['', 'orders', {name: 'a', type: 'int'}], ['shop', '', {name: 'a', type: 'int'}], ['shop', 'orders', {name: ' ', type: 'int'}], ['shop', 'orders', {name: 'a', type: ''}], ['shop', 'orders', undefined]]) {
    assert.equal(addColumnInput(k, t, form), null);
  }
});

test('a write targets the selected table only when the detail on screen belongs to it', () => {
  const data = {keyspaceName: 'shop', tableName: 'orders'};
  const detail = {key: 'shop/orders', loading: false, data, error: ''};
  assert.deepEqual(writableTable('shop', 'orders', detail), {keyspaceName: 'shop', tableName: 'orders'});
  // The selection moved on while the old table's detail is still shown.
  assert.equal(writableTable('shop', 'items', detail), null);
  assert.equal(writableTable('other', 'orders', detail), null);
  assert.equal(writableTable('shop', 'items', {...detail, key: 'shop/items'}), null);
  assert.equal(writableTable('shop', 'orders', {...detail, loading: true}), null);
  assert.equal(writableTable('shop', 'orders', {...detail, error: 'denied'}), null);
  assert.equal(writableTable('shop', 'orders', {...detail, data: null}), null);
  assert.equal(writableTable('shop', '', detail), null);
  assert.equal(writableTable('shop', 'orders', undefined), null);
});

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return {promise, resolve, reject};
}

test('a new selection aborts the previous load, clears its detail and drops its late result', async () => {
  const pending = {}, signals = {}, published = [];
  const select = selectionLoader((key, signal) => { pending[key] = deferred(); signals[key] = signal; return pending[key].promise; }, state => published.push(state));
  const first = select('orders');
  await Promise.resolve();
  const second = select('items');
  await Promise.resolve();
  assert.equal(signals.orders.aborted, true);
  assert.equal(signals.items.aborted, false);
  assert.deepEqual(published, [{key: 'orders', loading: true, data: null, error: ''}, {key: 'items', loading: true, data: null, error: ''}]);
  pending.items.resolve({tableName: 'items'});
  await second;
  // The old selection's response resolves last and must not replace the new one.
  pending.orders.resolve({tableName: 'orders'});
  await first;
  assert.deepEqual(published.at(-1), {key: 'items', loading: false, data: {tableName: 'items'}, error: ''});
  assert.equal(published.length, 3);
});

test('a late failure of the previous selection does not become the new selection\'s error', async () => {
  const pending = {}, published = [];
  const select = selectionLoader(key => { pending[key] = deferred(); return pending[key].promise; }, state => published.push(state));
  const first = select('orders');
  await Promise.resolve();
  const second = select('items');
  await Promise.resolve();
  pending.orders.reject(new Error('orders failed'));
  await first;
  assert.deepEqual(published.at(-1), {key: 'items', loading: true, data: null, error: ''});
  pending.items.reject(new Error('IAM evaluation: implicitDeny'));
  await second;
  assert.deepEqual(published.at(-1), {key: 'items', loading: false, data: null, error: 'IAM evaluation: implicitDeny'});
});

test('clearing the selection aborts the load, shows nothing and ignores the late result', async () => {
  const published = [];
  let signal;
  const gate = deferred();
  const select = selectionLoader((_, s) => { signal = s; return gate.promise; }, state => published.push(state));
  const first = select('orders');
  await Promise.resolve();
  await select('');
  assert.equal(signal.aborted, true);
  gate.resolve({tableName: 'orders'});
  await first;
  assert.deepEqual(published.at(-1), {key: '', loading: false, data: null, error: ''});
  // A loader that throws before returning a promise is reported like a rejection.
  const failing = selectionLoader(() => { throw new Error('offline'); }, state => published.push(state));
  await failing('orders');
  assert.deepEqual(published.at(-1), {key: 'orders', loading: false, data: null, error: 'offline'});
});

test('a later success in one form leaves the earlier failure of another form on screen', () => {
  const failed = nextFeedback({}, 'column', {type: 'error', message: 'The user-defined type nothing does not exist'});
  const both = nextFeedback(failed, 'keyspace', {type: 'success', message: 'Keyspace created'});
  assert.deepEqual(both, {column: {type: 'error', message: 'The user-defined type nothing does not exist'}, keyspace: {type: 'success', message: 'Keyspace created'}});
  assert.deepEqual(nextFeedback(both, 'keyspace', null), failed);
  assert.deepEqual(nextFeedback(both, 'column', {type: 'success', message: 'Column added'}).column.type, 'success');
  assert.deepEqual(failed, {column: {type: 'error', message: 'The user-defined type nothing does not exist'}});
});

test('adding a column reloads the table and the selected type of the same keyspace only', () => {
  const input = {keyspaceName: 'shop', tableName: 'orders', addColumns: [{name: 'c', type: 'frozen<address>'}]};
  assert.deepEqual(reloadAfterColumn(input, {keyspace: 'shop', table: 'orders', type: 'address'}), {table: 'shop/orders', type: 'shop/address'});
  assert.deepEqual(reloadAfterColumn(input, {keyspace: 'shop', table: 'orders', type: ''}), {table: 'shop/orders', type: ''});
});

test('a selection changed while UpdateTable ran is not replaced by the one selected at the click', () => {
  const input = {keyspaceName: 'shop', tableName: 'orders', addColumns: [{name: 'c', type: 'frozen<address>'}]};
  // Another type of the same keyspace: that type is reloaded, not address.
  assert.deepEqual(reloadAfterColumn(input, {keyspace: 'shop', table: 'orders', type: 'person'}), {table: 'shop/orders', type: 'shop/person'});
  // Another table: neither the old table nor its form is touched.
  assert.deepEqual(reloadAfterColumn(input, {keyspace: 'shop', table: 'items', type: 'address'}), {table: '', type: 'shop/address'});
  // Another keyspace, or nothing selected: nothing of shop is loaded.
  assert.deepEqual(reloadAfterColumn(input, {keyspace: 'other', table: 'orders', type: 'address'}), {table: '', type: ''});
  assert.deepEqual(reloadAfterColumn(input, {keyspace: '', table: '', type: ''}), {table: '', type: ''});
});
