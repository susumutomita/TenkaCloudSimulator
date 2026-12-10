import assert from 'node:assert/strict';
import test from 'node:test';
import {createInput, deleteApplication, errorMessage, flinkCall, flinkOperations, flinkPages, flinkRuntimes, flinkPanel, readBody, updateRole, validApplicationName, validRole} from '../src/flink-applications.mjs';

// A fake request that records calls and answers from a script.
function fake(answers) {
  const calls = [];
  const request = async (path, init) => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    const input = JSON.parse(init.body);
    calls.push({path, operation, input, headers: init.headers});
    const answer = answers[operation](input, calls.length);
    return {ok: answer.status === undefined || answer.status < 400, status: answer.status ?? 200, text: async () => answer.text ?? JSON.stringify(answer.body ?? {})};
  };
  return {request, calls};
}

test('the panel needs the model and every operation it calls', () => {
  const service = {model: 'kinesisanalyticsv2', operations: [...flinkOperations, 'TagResource']};
  assert.equal(flinkPanel(service), true);
  for (const operation of flinkOperations) assert.equal(flinkPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(flinkPanel({...service, model: 'kinesis'}), false);
  assert.equal(flinkPanel(undefined), false);
});

test('names and roles follow the official patterns', () => {
  assert.equal(validApplicationName('orders_1.v-2'), true);
  for (const bad of ['', 'a b', 'a/b', 'x'.repeat(129), undefined]) assert.equal(validApplicationName(bad), false, String(bad));
  assert.equal(validRole('arn:aws:iam::000000000000:role/r'), true);
  for (const bad of ['', 'role', undefined]) assert.equal(validRole(bad), false, String(bad));
  assert.deepEqual(createInput('a', 'FLINK-1_20', ' arn:aws:iam::000000000000:role/r '), {ApplicationName: 'a', RuntimeEnvironment: 'FLINK-1_20', ServiceExecutionRole: 'arn:aws:iam::000000000000:role/r'});
  assert.throws(() => createInput('a b', 'FLINK-1_20', 'arn:x'));
  assert.throws(() => createInput('a', 'FLINK-9', 'arn:x'));
  for (const closed of ['SQL-1_0', 'FLINK-1_6', 'FLINK-1_8', 'FLINK-1_11']) {
    assert.equal(flinkRuntimes.includes(closed), false, closed);
    assert.throws(() => createInput('a', closed, 'arn:aws:iam::000000000000:role/r'), /Unknown runtime/, closed);
  }
  assert.throws(() => createInput('a', 'FLINK-1_20', 'x'));
});

test('a call is a JSON 1.1 target request for the selected Region and an empty body is an empty answer', () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.equal(errorMessage(400, readBody('{"__type":"X","message":"No."}')), 'No.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  return (async () => {
    const {request, calls} = fake({DeleteApplication: () => ({status: 200, text: ''})});
    assert.deepEqual(await flinkCall(request, 'ap-northeast-1', 'DeleteApplication', {ApplicationName: 'a', CreateTimestamp: 1}), {});
    assert.equal(calls[0].headers['X-Amz-Target'], 'KinesisAnalytics_20180523.DeleteApplication');
    assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
    assert.equal(calls[0].headers['Content-Type'], 'application/x-amz-json-1.1');
    const refused = fake({DeleteApplication: () => ({status: 400, body: {message: 'Stale timestamp.'}})});
    await assert.rejects(flinkCall(refused.request, 'us-east-1', 'DeleteApplication', {}), /Stale timestamp\./);
    const html = fake({DeleteApplication: () => ({status: 200, text: '<html>'})});
    await assert.rejects(flinkCall(html.request, 'us-east-1', 'DeleteApplication', {}), /HTTP 200/);
  })();
});

test('a list follows every NextToken and stops when none is returned', async () => {
  const pages = {first: ['a', 'b'], t1: ['c'], t2: []};
  const {request, calls} = fake({ListApplications: input => {
    const key = input.NextToken ?? 'first';
    const next = {first: 't1', t1: 't2'}[key];
    return {body: {ApplicationSummaries: pages[key].map(ApplicationName => ({ApplicationName})), ...(next && {NextToken: next})}};
  }});
  const items = await flinkPages(request, 'us-east-1', 'ListApplications', {}, 'ApplicationSummaries');
  assert.deepEqual(items.map(item => item.ApplicationName), ['a', 'b', 'c']);
  assert.deepEqual(calls.map(call => call.input.NextToken), [undefined, 't1', 't2']);
  const broken = fake({ListApplications: () => ({body: {}})});
  await assert.rejects(flinkPages(broken.request, 'us-east-1', 'ListApplications', {}, 'ApplicationSummaries'), /Unexpected ListApplications response/);
  const endless = fake({ListApplications: () => ({body: {ApplicationSummaries: [], NextToken: 'again'}})});
  await assert.rejects(flinkPages(endless.request, 'us-east-1', 'ListApplications', {}, 'ApplicationSummaries'), /did not finish/);
});

test('delete sends the create timestamp that describe reported and update sends the current version', async () => {
  const {request, calls} = fake({
    DescribeApplication: () => ({body: {ApplicationDetail: {CreateTimestamp: 1700000000.123, ApplicationVersionId: 3}}}),
    DeleteApplication: () => ({text: ''}),
    UpdateApplication: input => ({body: {ApplicationDetail: {ApplicationVersionId: input.CurrentApplicationVersionId + 1}}}),
  });
  await deleteApplication(request, 'us-east-1', 'a');
  assert.deepEqual(calls.map(call => call.operation), ['DescribeApplication', 'DeleteApplication']);
  assert.deepEqual(calls[1].input, {ApplicationName: 'a', CreateTimestamp: 1700000000.123});
  assert.deepEqual(await updateRole(request, 'us-east-1', 'a', ' arn:aws:iam::000000000000:role/new '), {ApplicationVersionId: 4});
  assert.deepEqual(calls[3].input, {ApplicationName: 'a', CurrentApplicationVersionId: 3, ServiceExecutionRoleUpdate: 'arn:aws:iam::000000000000:role/new'});
  await assert.rejects(deleteApplication(request, 'us-east-1', 'a b'));
  await assert.rejects(updateRole(request, 'us-east-1', 'a', 'role'));
  const odd = fake({DescribeApplication: () => ({body: {ApplicationDetail: {}}})});
  await assert.rejects(deleteApplication(odd.request, 'us-east-1', 'a'), /Invalid application detail/);
  await assert.rejects(updateRole(odd.request, 'us-east-1', 'a', 'arn:x'), /Invalid application detail/);
});
