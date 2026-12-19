import assert from 'node:assert/strict';
import {test} from 'node:test';
import {attackFacts, groupRows, protectionRows, shieldAll, shieldPageLimit, shieldRequest, subscriptionFacts} from '../src/shield-subscription.mjs';

function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const output = outputs.shift();
    if (output instanceof Error) throw output;
    return {text: async () => output === undefined ? '' : JSON.stringify(output)};
  };
  return {request, calls};
}

const cf = 'arn:aws:cloudfront::000000000000:distribution/EDFDVBD6EXAMPLE';

test('a request names the Shield target, the Region and the service header', () => {
  const {path, options} = shieldRequest('ListProtections', 'us-east-1', {MaxResults: 5});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'AWSShield_20160616.ListProtections');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.equal(options.headers['X-Simulator-Region'], 'us-east-1');
  assert.deepEqual(JSON.parse(options.body), {MaxResults: 5});
});

test('shieldAll follows every NextToken and sends it back on the next call', async () => {
  const {request, calls} = answering({Protections: [{Id: 'a'}], NextToken: 't1'}, {Protections: [{Id: 'b'}]});
  const result = await shieldAll(request, 'us-east-1', 'ListProtections', 'Protections', {}, undefined);
  assert.deepEqual(result.items.map(item => item.Id), ['a', 'b']);
  assert.equal(result.truncated, false);
  assert.deepEqual(JSON.parse(calls[1].options.body), {NextToken: 't1'});
});

test('a list that never stops sending tokens is reported as truncated', async () => {
  const pages = Array.from({length: shieldPageLimit}, () => ({ProtectionGroups: [{ProtectionGroupId: 'g'}], NextToken: 'more'}));
  const {request, calls} = answering(...pages);
  const result = await shieldAll(request, 'us-east-1', 'ListProtectionGroups', 'ProtectionGroups', {}, undefined);
  assert.equal(result.truncated, true);
  assert.equal(calls.length, shieldPageLimit);
});

test('a response without the list member is refused', async () => {
  const {request} = answering({});
  await assert.rejects(shieldAll(request, 'us-east-1', 'ListProtections', 'Protections', {}, undefined), /Invalid AWS Shield ListProtections response/);
});

test('subscription facts convert epoch seconds and derive the term in days', () => {
  const facts = subscriptionFacts({Subscription: {StartTime: 1793966400, EndTime: 1793966400 + 31536000, AutoRenew: 'ENABLED',
    SubscriptionArn: 'arn:aws:shield::000000000000:subscription/x', Limits: [{Type: 'CLOUDFRONT_DISTRIBUTION', Max: 1000}]}});
  assert.equal(facts.start, '2026-11-06T12:00:00.000Z');
  assert.equal(facts.termDays, 365);
  assert.equal(facts.proactive, '');
  assert.deepEqual(facts.limits, [{type: 'CLOUDFRONT_DISTRIBUTION', max: 1000}]);
  assert.throws(() => subscriptionFacts({}), /Invalid AWS Shield subscription response/);
});

test('protection and group rows keep the resource type and refuse malformed items', () => {
  assert.deepEqual(protectionRows([{Id: 'p1', Name: 'edge', ResourceArn: cf}]), [{id: 'p1', name: 'edge', resource: cf, type: 'CloudFront distribution'}]);
  assert.equal(protectionRows([{Id: 'p2', ResourceArn: 'arn:aws:route53:::hostedzone/Z1'}])[0].type, 'Route 53 hosted zone');
  assert.throws(() => protectionRows([{Name: 'x'}]), /Invalid AWS Shield protection/);
  assert.deepEqual(groupRows([{ProtectionGroupId: 'g', Pattern: 'ARBITRARY', Aggregation: 'SUM', Members: [cf]}]),
    [{id: 'g', pattern: 'ARBITRARY', aggregation: 'SUM', resourceType: '', members: 1}]);
  assert.throws(() => groupRows([{}]), /Invalid AWS Shield protection group/);
});

test('attack facts report the documented range and the number of attacks', () => {
  const facts = attackFacts({TimeRange: {FromInclusive: 1762387200, ToExclusive: 1793923200}, DataItems: [{AttackCount: 0}]});
  assert.deepEqual(facts, {from: '2025-11-06', to: '2026-11-06', count: 0});
  assert.throws(() => attackFacts({DataItems: []}), /Invalid AWS Shield attack statistics response/);
});
