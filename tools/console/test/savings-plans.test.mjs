import test from 'node:test';
import assert from 'node:assert/strict';
import {canDeleteQueued, canReturn, hasNext, offeringOptions, pageRequest, parseBody, planRows, purchaseInput, statusType, storeNextToken} from '../src/savings-plans.mjs';

test('an empty success body is an empty object and a JSON body is parsed', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"savingsPlanId":"x"}'), {savingsPlanId: 'x'});
});

test('the first page is tokenless and each token is kept at the next page index through two Next steps', () => {
  let tokens = [];
  assert.deepEqual(pageRequest(tokens, 0, 5), {maxResults: 5});
  tokens = storeNextToken(tokens, 0, 'aaa');
  assert.equal(hasNext(tokens, 0), true);
  assert.deepEqual(pageRequest(tokens, 1, 5), {maxResults: 5, nextToken: 'aaa'});
  tokens = storeNextToken(tokens, 1, 'bbb');
  assert.deepEqual(pageRequest(tokens, 2, 5), {maxResults: 5, nextToken: 'bbb'});
  // Going back keeps the earlier tokens; the last page has no next token.
  assert.deepEqual(pageRequest(tokens, 1, 5), {maxResults: 5, nextToken: 'aaa'});
  tokens = storeNextToken(tokens, 2, undefined);
  assert.equal(hasNext(tokens, 2), false);
  assert.equal(hasNext(storeNextToken(tokens, 1, 'ccc'), 1), true);
  assert.deepEqual(storeNextToken(['', 'aaa', 'bbb'], 0, 'zzz'), ['', 'zzz']);
});

const all = {offeringId: '11111111-1111-4111-8111-111111111111', paymentOption: 'All Upfront'};
const partial = {offeringId: '22222222-2222-4222-8222-222222222222', paymentOption: 'Partial Upfront'};

test('a purchase needs an offering and a commitment of 0.001 to 1 million with at most five decimals', () => {
  assert.deepEqual(purchaseInput({offering: all, commitment: ' 1.5 '}), {input: {savingsPlanOfferingId: all.offeringId, commitment: '1.5'}});
  assert.equal(purchaseInput({commitment: '1'}).error, 'offering');
  for (const bad of ['', '0', '0.0009', '1000000.1', '1.000001', '1e3', '-1', 'x']) assert.equal(purchaseInput({offering: all, commitment: bad}).error, 'commitment', bad);
  assert.equal(purchaseInput({offering: all, commitment: '1000000'}).error, undefined);
  assert.equal(purchaseInput({offering: all, commitment: '0.001'}).error, undefined);
});

test('only Partial Upfront takes a whole-number upfront amount', () => {
  assert.equal(purchaseInput({offering: partial, commitment: '1'}).error, 'upfront');
  assert.equal(purchaseInput({offering: partial, commitment: '1', upfront: '5000.5'}).error, 'upfront');
  assert.equal(purchaseInput({offering: partial, commitment: '1', upfront: '5000'}).input.upfrontPaymentAmount, '5000');
  assert.equal(purchaseInput({offering: all, commitment: '1', upfront: '5000'}).error, 'upfront-unsupported');
});

test('a queued start time is a UTC timestamp sent as epoch seconds', () => {
  const stamp = Date.UTC(2026, 10, 8, 0, 0, 0) / 1000;
  assert.equal(purchaseInput({offering: all, commitment: '1', purchaseTime: '2026-11-08T00:00:00Z'}).input.purchaseTime, stamp);
  assert.equal(purchaseInput({offering: all, commitment: '1', purchaseTime: '2026-11-08T00:00:00.500Z'}).input.purchaseTime, stamp);
  for (const bad of ['tomorrow', '2026-11-08', '2026-11-08T00:00:00+09:00', '2026-13-40T00:00:00Z']) assert.equal(purchaseInput({offering: all, commitment: '1', purchaseTime: bad}).error, 'purchaseTime', bad);
});

test('only an active plan can be returned and only a queued purchase deleted', () => {
  assert.deepEqual(['queued', 'active', 'retired', 'returned', 'queued-deleted'].map(state => [canReturn({state}), canDeleteQueued({state})]),
    [[false, true], [true, false], [false, false], [false, false], [false, false]]);
  assert.deepEqual([canReturn(null), canDeleteQueued(undefined)], [false, false]);
  assert.deepEqual(['active', 'queued', 'returned', 'other'].map(statusType), ['success', 'pending', 'stopped', 'info']);
});

test('plan rows carry what the list shows and the allowed actions, and an empty response has none', () => {
  const rows = planRows({savingsPlans: [{savingsPlanId: 'a', savingsPlanArn: 'arn', state: 'queued', savingsPlanType: 'Compute', paymentOption: 'No Upfront', commitment: '1.0', currency: 'USD', start: 's', end: 'e', returnableUntil: 'r'}]});
  assert.deepEqual(rows, [{id: 'a', arn: 'arn', state: 'queued', type: 'Compute', payment: 'No Upfront', commitment: '1.0 USD/h', start: 's', end: 'e', returnableUntil: 'r', returnable: false, deletable: true}]);
  assert.deepEqual(planRows({}), []);
  assert.deepEqual(planRows(null), []);
});

test('offering options come from every page of the listing', () => {
  const page = id => ({searchResults: [{offeringId: id, description: 'Synthetic', paymentOption: 'No Upfront', durationSeconds: 94608000}]});
  assert.deepEqual(offeringOptions([page('a'), {}, page('b')]).map(o => [o.value, o.label]), [['a', 'Synthetic (No Upfront, 3y)'], ['b', 'Synthetic (No Upfront, 3y)']]);
});
