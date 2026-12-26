import assert from 'node:assert/strict';
import test from 'node:test';
import {Pages, utc} from '../src/panel.mjs';

const settle = () => new Promise(resolve => setTimeout(resolve, 5));

test('pages follow the token, and going back uses the one that was kept', async () => {
  const asked = [], pages = new Pages(async token => { asked.push(token); return {items: [token ?? 'first'], next: {undefined: 'b', b: 'c'}[token]}; }, () => {});
  await pages.show();
  await pages.show(1);
  await pages.show(2);
  assert.deepEqual([pages.state.items, pages.state.index, pages.state.more], [['c'], 2, false]);
  await pages.show(1);
  await pages.show(0);
  assert.deepEqual(asked, [undefined, 'b', 'c', 'b', undefined]);
  assert.deepEqual([pages.state.items, pages.state.more], [['first'], true]);
});

test('a late answer or failure of an earlier read changes nothing', async () => {
  const waiting = [], pages = new Pages((token, signal) => new Promise((resolve, reject) => waiting.push({resolve, reject, signal})), () => {});
  pages.show(); pages.show(); pages.show();
  waiting[2].resolve({items: ['new']});
  await settle();
  waiting[0].resolve({items: ['old'], next: 'x'});
  waiting[1].reject(Error('old'));
  await settle();
  assert.deepEqual([pages.state.items, pages.state.more, pages.state.error], [['new'], false, null]);
  assert.deepEqual(waiting.map(({signal}) => signal.aborted), [true, true, false]);
  pages.show();
  pages.dispose();
  waiting[3].resolve({items: ['gone']});
  await settle();
  assert.deepEqual(pages.state.items, ['new']);
});

test('a failure keeps the page, and a list is read again only while it changes', async () => {
  const answers = [{items: ['running'], next: 'b'}, Error('403: no'), {items: ['running']}, {items: ['ended']}, {items: ['never read']}], seen = [];
  const pages = new Pages(async () => { const answer = answers.shift(); if (answer instanceof Error) throw answer; return answer; }, state => seen.push(state), items => items.includes('running'), 1);
  await pages.show();
  await pages.show(1);
  assert.deepEqual([pages.state.items, pages.state.index, pages.state.error.message], [['running'], 0, '403: no']);
  await settle(); await settle(); await settle();
  assert.deepEqual([pages.state.items, pages.state.error, answers.length], [['ended'], null, 1]);
  // The reads that repeat do not show that they load, so a button keeps its focus.
  assert.equal(seen.filter(state => state.loading).length, 2);
});

test('times are text for the reader', () => {
  assert.equal(utc(1798279200), '2026-12-26 10:00:00 UTC');
  assert.equal(utc('2026-12-26T10:00:00.123456+00:00'), '2026-12-26 10:00:00 UTC');
  assert.deepEqual([utc(null), utc(undefined), utc('x')], ['—', '—', '—']);
});
