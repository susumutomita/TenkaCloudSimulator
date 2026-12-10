import test from 'node:test';
import assert from 'node:assert/strict';
import {accountRows, collectPages, detailPath, errorMessage, formatTime, keptSelection, latestOnly, listPath, parseBody, phoneRows} from '../src/social-messaging.mjs';

test('list and detail paths escape tokens and identifiers', () => {
  assert.equal(listPath(undefined), '/v1/whatsapp/waba/list');
  assert.equal(listPath('1.ab+c/='), '/v1/whatsapp/waba/list?nextToken=1.ab%2Bc%2F%3D');
  assert.equal(detailPath('arn:aws:social-messaging:us-east-1:000000000000:waba/ab'), '/v1/whatsapp/waba/details?id=arn%3Aaws%3Asocial-messaging%3Aus-east-1%3A000000000000%3Awaba%2Fab');
});

test('an empty or 204 body is an empty object and errors name the message', () => {
  assert.deepEqual([parseBody(''), parseBody(' \n'), parseBody(undefined), parseBody('{"a":1}')], [{}, {}, {}, {a: 1}]);
  assert.throws(() => parseBody('{'));
  assert.equal(errorMessage({message: 'no'}, 400), 'no');
  assert.equal(errorMessage({}, 404), 'HTTP 404');
});

test('paging keeps the first request tokenless and sends each returned token next', async () => {
  const seen = [];
  const pages = {undefined: {linkedAccounts: [{id: 'a'}], nextToken: 't1'}, t1: {linkedAccounts: [{id: 'b'}], nextToken: 't2'}, t2: {linkedAccounts: [{id: 'c'}]}};
  const done = await collectPages(async token => { seen.push(token); return pages[token]; });
  assert.deepEqual(seen, [undefined, 't1', 't2']);
  assert.deepEqual(done, {items: [{id: 'a'}, {id: 'b'}, {id: 'c'}], truncated: false});
  let calls = 0;
  const endless = await collectPages(async () => ({linkedAccounts: [{id: String(++calls)}], nextToken: 'x' + calls}));
  assert.equal(endless.truncated, true);
  assert.equal(endless.items.length, 50);
  assert.deepEqual(await collectPages(async () => ({})), {items: [], truncated: false});
});

test('rows show the wire epoch link date and the single event destination', () => {
  const at = Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000;
  const [row] = accountRows([{id: 'waba-1', arn: 'arn:w', wabaId: 'local-waba-1', registrationStatus: 'COMPLETE', linkDate: at,
    eventDestinations: [{eventDestinationArn: 'arn:aws:sns:us-east-1:000000000000:t'}]}]);
  assert.deepEqual(row, {id: 'waba-1', arn: 'arn:w', metaId: 'local-waba-1', status: 'COMPLETE', linked: '2026-11-06T12:00:00.123Z', destination: 'arn:aws:sns:us-east-1:000000000000:t'});
  assert.equal(formatTime(undefined), '');
  assert.equal(formatTime(0), '1970-01-01T00:00:00.000Z');
  assert.equal(accountRows([{id: 'w', eventDestinations: []}])[0].destination, '');
});

test('phone rows tolerate an account without numbers and missing optional members', () => {
  assert.deepEqual(phoneRows(null), []);
  assert.deepEqual(phoneRows({phoneNumbers: [{phoneNumberId: 'phone-number-id-1', phoneNumber: '+12065550101', metaPhoneNumberId: 'local-phone-1'}]}),
    [{id: 'phone-number-id-1', number: '+12065550101', display: '', metaId: 'local-phone-1', localization: ''}]);
});

test('a slower answer for an earlier selection is dropped and its request aborted', async () => {
  const tracker = latestOnly();
  const applied = [];
  let releaseFirst;
  const first = tracker.begin();
  const slow = new Promise(resolve => { releaseFirst = resolve; }).then(value => { if (tracker.isCurrent(first)) applied.push(value); });
  const second = tracker.begin();
  assert.equal(first.signal.aborted, true);
  assert.equal(second.signal.aborted, false);
  if (tracker.isCurrent(second)) applied.push('second');
  releaseFirst('first');
  await slow;
  assert.deepEqual(applied, ['second']);
  tracker.cancel();
  assert.equal(second.signal.aborted, true);
  assert.equal(tracker.isCurrent(second), false);
});

test('a refreshed list keeps the selection only while its account is still linked', () => {
  const rows = [{id: 'waba-a'}, {id: 'waba-b'}];
  assert.equal(keptSelection(rows, 'waba-b'), 'waba-b');
  assert.equal(keptSelection(rows, 'waba-gone'), '');
  assert.equal(keptSelection([], 'waba-a'), '');
  assert.equal(keptSelection(rows, ''), '');
});
