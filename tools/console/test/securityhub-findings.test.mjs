import test from 'node:test';
import assert from 'node:assert/strict';
import {findingRows, hubAll, hubCall, hubFacts, hubPageLimit, hubRequest, latestOnly, memberRows, query, readBody, standardRows, storeToken,
  updateOutcome, validAccount, workflowUpdate} from '../src/securityhub-findings.mjs';

const answer = (status, text, type) => ({ok: status >= 200 && status < 300, status, text: async () => text,
  headers: {get: name => name === 'X-Amzn-ErrorType' ? type : null}});

test('a request names the service and Region and sends a body only when there is one', () => {
  assert.deepEqual(hubRequest('GET', '/accounts', 'ap-northeast-1'), {path: '/accounts', options: {method: 'GET',
    headers: {'X-Simulator-Service': 'securityhub', 'X-Simulator-Region': 'ap-northeast-1'}}});
  const post = hubRequest('POST', '/findings', 'us-east-1', {});
  assert.equal(post.options.body, '{}');
  assert.equal(post.options.headers['Content-Type'], 'application/json');
});

test('an empty or 204 body is an empty answer and a non-object body is unreadable', () => {
  for (const text of ['', '  \n', undefined]) assert.deepEqual(readBody(text), {});
  assert.deepEqual(readBody('{"Members":[]}'), {Members: []});
  for (const text of ['<html>Bad Gateway</html>', '"text"', '[1]', 'null']) assert.equal(readBody(text).unreadable, true, text);
});

test('a call returns the parsed output, accepts 204 without content and passes the abort signal', async () => {
  const seen = [];
  const request = async (path, options) => { seen.push([path, options.method, options.signal]); return answer(seen.length === 1 ? 204 : 200, seen.length === 1 ? '' : '{"HubArn":"a"}'); };
  const signal = new AbortController().signal;
  assert.deepEqual(await hubCall(request, 'us-east-1', 'PATCH', '/standards/control/x', {ControlStatus: 'ENABLED'}, signal), {});
  assert.deepEqual(await hubCall(request, 'us-east-1', 'GET', '/accounts', undefined, signal), {HubArn: 'a'});
  assert.deepEqual(seen.map(call => call.slice(0, 2)), [['/standards/control/x', 'PATCH'], ['/accounts', 'GET']]);
  assert.equal(seen[0][2], signal);
});

test('a failure carries the error code, the status and the message of the service', async () => {
  const denied = await hubCall(async () => answer(401, '{"Message":"Account 000000000000 is not subscribed"}', 'InvalidAccessException:http://internal/'), 'us-east-1', 'GET', '/accounts').catch(error => error);
  assert.deepEqual([denied.code, denied.status, denied.message], ['InvalidAccessException', 401, 'Account 000000000000 is not subscribed']);
  const typed = await hubCall(async () => answer(400, '{"__type":"InvalidInputException","message":"bad"}'), 'us-east-1', 'GET', '/accounts').catch(error => error);
  assert.deepEqual([typed.code, typed.message], ['InvalidInputException', 'bad']);
  const proxy = await hubCall(async () => answer(502, '<html>Bad Gateway</html>'), 'us-east-1', 'GET', '/accounts').catch(error => error);
  assert.deepEqual([proxy.code, proxy.message], ['', 'HTTP 502']);
  const garbled = await hubCall(async () => answer(200, 'not json'), 'us-east-1', 'GET', '/accounts').catch(error => error);
  assert.equal(garbled.message, 'HTTP 200');
});

test('paging keeps the first request tokenless, sends each returned token next and reports a long list as truncated', async () => {
  const tokens = [];
  const pages = {'': {Members: [1], NextToken: 'a'}, a: {Members: [2], NextToken: 'b'}, b: {Members: [3]}};
  assert.deepEqual(await hubAll(async token => { tokens.push(token); return pages[token]; }, 'Members'), {items: [1, 2, 3], truncated: false});
  assert.deepEqual(tokens, ['', 'a', 'b']);
  let calls = 0;
  const endless = await hubAll(async () => { calls += 1; return {Members: [calls], NextToken: 't' + calls}; }, 'Members');
  assert.equal(calls, hubPageLimit);
  assert.equal(endless.items.length, hubPageLimit);
  assert.equal(endless.truncated, true);
  await assert.rejects(hubAll(async () => ({Findings: []}), 'Members'), /Members is missing/);
  assert.equal(query('/members?OnlyAssociated=false', ''), '/members?OnlyAssociated=false');
  assert.equal(query('/members?OnlyAssociated=false', 'a+b/c'), '/members?OnlyAssociated=false&NextToken=a%2Bb%2Fc');
  assert.equal(query('/standards', 't'), '/standards?NextToken=t');
});

test('table tokens keep page one tokenless and store each NextToken at the next index', () => {
  let tokens = [''];
  tokens = storeToken(tokens, 0, 'p2');
  assert.deepEqual(tokens, ['', 'p2']);
  tokens = storeToken(tokens, 1, 'p3');
  assert.deepEqual(tokens, ['', 'p2', 'p3']);
  // Reloading page one with a new token forgets the tokens that followed the old one.
  assert.deepEqual(storeToken(tokens, 0, 'q2'), ['', 'q2']);
  // The last page stores nothing, so there is no next page.
  assert.deepEqual(storeToken(tokens, 2, undefined), ['', 'p2', 'p3']);
  assert.deepEqual(storeToken(tokens, 1, ''), ['', 'p2']);
});

test('a result of an older load that resolves last is stale and the older load is aborted', async () => {
  const section = latestOnly();
  let releaseOld, oldSignal;
  const old = section.run(signal => { oldSignal = signal; return new Promise(resolve => { releaseOld = resolve; }); });
  const fresh = section.run(async () => 'new selection');
  assert.equal(oldSignal.aborted, true);
  assert.deepEqual(await fresh, {value: 'new selection'});
  releaseOld('old selection');
  assert.deepEqual(await old, {stale: true});
});

test('a failure of an older load is stale too, and the failure of the latest load is reported', async () => {
  const section = latestOnly();
  let rejectOld;
  const old = section.run(() => new Promise((_, reject) => { rejectOld = reject; }));
  const fresh = section.run(async () => { throw Error('latest failed'); });
  assert.equal((await fresh).error.message, 'latest failed');
  rejectOld(Error('old failed'));
  assert.deepEqual(await old, {stale: true});
});

test('two sections do not share state: a success in one leaves the failure of the other reported', async () => {
  const findings = latestOnly(), members = latestOnly();
  const failed = await findings.run(async () => { throw Error('findings failed'); });
  const loaded = await members.run(async () => 'members');
  assert.equal(failed.error.message, 'findings failed');
  assert.deepEqual(loaded, {value: 'members'});
});

test('cancelling a section aborts its load and makes its result stale', async () => {
  const section = latestOnly();
  let signalSeen, release;
  const pending = section.run(signal => { signalSeen = signal; return new Promise(resolve => { release = resolve; }); });
  section.cancel();
  assert.equal(signalSeen.aborted, true);
  release('late');
  assert.deepEqual(await pending, {stale: true});
});

test('hub facts need the ARN and the subscription time', () => {
  assert.deepEqual(hubFacts({HubArn: 'arn', SubscribedAt: '2026-11-06T12:00:00.123Z', ControlFindingGenerator: 'SECURITY_CONTROL', AutoEnableControls: true}),
    {arn: 'arn', subscribedAt: '2026-11-06T12:00:00.123Z', generator: 'SECURITY_CONTROL', autoEnable: true});
  assert.throws(() => hubFacts({HubArn: 'arn'}), /DescribeHub/);
  assert.throws(() => hubFacts(undefined), /DescribeHub/);
});

test('standards are joined with their subscriptions by standard ARN', () => {
  const rows = standardRows([{StandardsArn: 'a', Name: 'A', EnabledByDefault: true}, {StandardsArn: 'b', Name: 'B'}],
    [{StandardsArn: 'b', StandardsSubscriptionArn: 'sub-b', StandardsStatus: 'READY'}]);
  assert.deepEqual(rows, [{arn: 'a', name: 'A', byDefault: true, subscriptionArn: '', status: ''}, {arn: 'b', name: 'B', byDefault: false, subscriptionArn: 'sub-b', status: 'READY'}]);
  assert.throws(() => standardRows([{Name: 'A'}], []), /standard/);
  assert.throws(() => standardRows([], [{StandardsArn: 'a'}]), /subscription/);
});

test('member and finding rows keep what the API returned and refuse malformed items', () => {
  assert.deepEqual(memberRows([{AccountId: '111111111111', MemberStatus: 'Created', UpdatedAt: '2026-11-06T12:00:00.123Z'}]),
    [{account: '111111111111', email: '', status: 'Created', updatedAt: '2026-11-06T12:00:00.123Z'}]);
  assert.throws(() => memberRows([{AccountId: '111111111111'}]), /member/);
  const product = 'arn:aws:securityhub:us-east-1:000000000000:product/000000000000/default';
  assert.deepEqual(findingRows([{Id: 'f', ProductArn: product, Title: 'T', Severity: {Label: 'HIGH'}, Workflow: {Status: 'NEW'}, RecordState: 'ACTIVE', UpdatedAt: 'u'}]),
    [{key: product + '\nf', id: 'f', productArn: product, title: 'T', severity: 'HIGH', workflow: 'NEW', recordState: 'ACTIVE', updatedAt: 'u'}]);
  assert.throws(() => findingRows([{Id: 'f', Title: 'T'}]), /finding/);
});

test('a workflow update names only the selected finding and reports an unprocessed finding as a failure', () => {
  const row = {id: 'f', productArn: 'p', title: 'T'};
  assert.deepEqual(workflowUpdate(row, 'RESOLVED'), {FindingIdentifiers: [{Id: 'f', ProductArn: 'p'}], Workflow: {Status: 'RESOLVED'}});
  assert.throws(() => workflowUpdate(row, 'ASSIGNED'), /Unknown workflow status/);
  assert.equal(updateOutcome({ProcessedFindings: [{Id: 'f', ProductArn: 'p'}], UnprocessedFindings: []}), undefined);
  assert.throws(() => updateOutcome({ProcessedFindings: [], UnprocessedFindings: [{ErrorCode: 'FindingNotFound', ErrorMessage: 'Finding Not Found'}]}), /FindingNotFound: Finding Not Found/);
  assert.throws(() => updateOutcome({ProcessedFindings: [], UnprocessedFindings: []}), /not updated/);
  assert.throws(() => updateOutcome({}), /BatchUpdateFindings/);
});

test('member account IDs are twelve digits', () => {
  assert.equal(validAccount(' 111111111111 '), true);
  for (const bad of ['', '11111111111', '1111111111111', '11111111111a']) assert.equal(validAccount(bad), false, bad);
});
