import assert from 'node:assert/strict';
import test from 'node:test';
import {detailLoader, detailRows, errorMessage, evsCall, evsOperations, evsPanel, formatTime, hostsAnswer, listEnvironments, readBody} from '../src/evs-environments.mjs';

// A fake request that records calls and answers from a script; an answer may
// be a promise so a test decides the order in which responses resolve.
function fake(answers) {
  const calls = [];
  const request = async (path, init) => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    const input = JSON.parse(init.body);
    calls.push({path, operation, input, headers: init.headers, signal: init.signal});
    const answer = await answers[operation](input, calls.length);
    if (init.signal?.aborted) throw Object.assign(new Error('aborted'), {name: 'AbortError'});
    return {ok: answer.status === undefined || answer.status < 400, status: answer.status ?? 200, text: async () => answer.text ?? JSON.stringify(answer.body ?? {})};
  };
  return {request, calls};
}

function deferred() {
  let resolve;
  const promise = new Promise(done => {resolve = done;});
  return {promise, resolve};
}

test('the panel needs the evs model and every operation it calls', () => {
  const service = {model: 'evs', operations: [...evsOperations, 'TagResource']};
  assert.equal(evsPanel(service), true);
  for (const operation of evsOperations) assert.equal(evsPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(evsPanel({...service, model: 'ec2'}), false);
  assert.equal(evsPanel(undefined), false);
});

test('a call is a JSON 1.0 target request for the selected Region; an empty body is an empty answer', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.deepEqual(readBody('<html>'), {unreadable: true});
  assert.equal(errorMessage(400, readBody('{"__type":"ValidationException","message":"No."}')), 'ValidationException: No.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  const {request, calls} = fake({DeleteEnvironment: () => ({status: 204, text: ''})});
  assert.deepEqual(await evsCall(request, 'ap-northeast-1', 'DeleteEnvironment', {environmentId: 'env-abcdefghij'}), {});
  assert.equal(calls[0].path, '/');
  assert.equal(calls[0].headers['X-Amz-Target'], 'AmazonElasticVMwareService.DeleteEnvironment');
  assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(calls[0].headers['X-Simulator-Service'], 'evs');
  assert.equal(calls[0].headers['Content-Type'], 'application/x-amz-json-1.0');
  const refused = fake({DeleteEnvironment: () => ({status: 400, body: {__type: 'ResourceNotFoundException', message: 'Gone.'}})});
  await assert.rejects(evsCall(refused.request, 'us-east-1', 'DeleteEnvironment', {}), /ResourceNotFoundException: Gone\./);
  const html = fake({DeleteEnvironment: () => ({status: 200, text: '<html>'})});
  await assert.rejects(evsCall(html.request, 'us-east-1', 'DeleteEnvironment', {}), /HTTP 200/);
});

test('the list follows every nextToken: the first page is tokenless and each token goes to the next page', async () => {
  const pages = [{body: {environmentSummaries: [{environmentId: 'env-a'}], nextToken: 't1'}},
    {body: {environmentSummaries: [{environmentId: 'env-b'}], nextToken: 't2'}},
    {body: {environmentSummaries: [{environmentId: 'env-c'}]}}];
  const {request, calls} = fake({ListEnvironments: (_, n) => pages[n - 1]});
  const items = await listEnvironments(request, 'us-east-1');
  assert.deepEqual(items.map(item => item.environmentId), ['env-a', 'env-b', 'env-c']);
  assert.deepEqual(calls.map(call => call.input), [{}, {nextToken: 't1'}, {nextToken: 't2'}]);
  const broken = fake({ListEnvironments: () => ({body: {}})});
  await assert.rejects(listEnvironments(broken.request, 'us-east-1'), /Unexpected ListEnvironments response/);
  const endless = fake({ListEnvironments: () => ({body: {environmentSummaries: [], nextToken: 'again'}})});
  await assert.rejects(listEnvironments(endless.request, 'us-east-1'), /did not finish within 200 pages/);
});

test('an answer for an earlier selection that resolves last is dropped and its request aborted', async () => {
  const slow = deferred();
  const fast = deferred();
  const {request, calls} = fake({GetEnvironment: input => input.environmentId === 'env-old' ? slow.promise : fast.promise});
  const loader = detailLoader(request);
  const old = loader.select('us-east-1', 'env-old');
  const fresh = loader.select('us-east-1', 'env-new');
  assert.equal(calls[0].signal.aborted, true);
  assert.equal(calls[1].signal.aborted, false);
  fast.resolve({body: {environment: {environmentId: 'env-new'}}});
  assert.deepEqual(await fresh, {id: 'env-new', environment: {environmentId: 'env-new'}});
  slow.resolve({body: {environment: {environmentId: 'env-old'}}});
  assert.equal(await old, null);
});

test('an earlier answer is dropped even when the transport ignores the abort', async () => {
  const slow = deferred();
  const request = async (_, init) => {
    const input = JSON.parse(init.body);
    const answer = input.environmentId === 'env-old' ? await slow.promise : {environment: {environmentId: 'env-new'}};
    return {ok: true, status: 200, text: async () => JSON.stringify(answer)};
  };
  const loader = detailLoader(request);
  const old = loader.select('us-east-1', 'env-old');
  assert.deepEqual(await loader.select('us-east-1', 'env-new'), {id: 'env-new', environment: {environmentId: 'env-new'}});
  slow.resolve({environment: {environmentId: 'env-old'}});
  assert.equal(await old, null);
});

test('a failure of an earlier selection is dropped, a failure of the current one is reported', async () => {
  const slow = deferred();
  const {request} = fake({GetEnvironment: input => input.environmentId === 'env-old' ? slow.promise : {status: 400, body: {__type: 'ResourceNotFoundException', message: 'Missing.'}}});
  const loader = detailLoader(request);
  const old = loader.select('us-east-1', 'env-old');
  await assert.rejects(loader.select('us-east-1', 'env-new'), /Missing\./);
  slow.resolve({status: 500, body: {message: 'late failure'}});
  assert.equal(await old, null);
  assert.equal(await loader.select('us-east-1', ''), null);
});

test('clearing the selection aborts a pending load and drops its answer', async () => {
  const slow = deferred();
  const {request, calls} = fake({GetEnvironment: () => slow.promise});
  const loader = detailLoader(request);
  const pending = loader.select('us-east-1', 'env-a');
  loader.cancel();
  assert.equal(calls[0].signal.aborted, true);
  slow.resolve({body: {environment: {environmentId: 'env-a'}}});
  assert.equal(await pending, null);
});

test('the host list shows the documented refusal for an environment that is still initializing', async () => {
  const refused = fake({ListEnvironmentHosts: () => ({status: 400, body: {__type: 'ValidationException', reason: 'other', message: 'Environment env-a is still initializing.'}})});
  assert.deepEqual(await hostsAnswer(refused.request, 'us-east-1', 'env-a'), {refused: 'ValidationException: Environment env-a is still initializing.'});
  const listed = fake({ListEnvironmentHosts: () => ({body: {environmentHosts: [{hostName: 'esx1'}]}}), ListEnvironmentVlans: () => ({body: {environmentVlans: [{vlanId: 10}]}})});
  assert.deepEqual(await hostsAnswer(listed.request, 'us-east-1', 'env-a'), {hosts: [{hostName: 'esx1'}], vlans: [{vlanId: 10}]});
  const empty = fake({ListEnvironmentHosts: () => ({status: 200, text: ''}), ListEnvironmentVlans: () => ({status: 200, text: ''})});
  assert.deepEqual(await hostsAnswer(empty.request, 'us-east-1', 'env-a'), {hosts: [], vlans: []});
  const controller = new AbortController();
  controller.abort();
  const aborted = fake({ListEnvironmentHosts: () => ({body: {}})});
  await assert.rejects(hostsAnswer(aborted.request, 'us-east-1', 'env-a', controller.signal), {name: 'AbortError'});
});

test('only the documented ValidationException is a notice; every other host-list failure is an error', async () => {
  const denied = fake({ListEnvironmentHosts: () => ({status: 403, body: {__type: 'AccessDeniedException', message: 'IAM evaluation: explicit-deny'}})});
  await assert.rejects(hostsAnswer(denied.request, 'us-east-1', 'env-a'), /AccessDeniedException: IAM evaluation/);
  const missing = fake({ListEnvironmentHosts: () => ({status: 400, body: {__type: 'ResourceNotFoundException', message: 'Environment env-a was not found.'}})});
  await assert.rejects(hostsAnswer(missing.request, 'us-east-1', 'env-a'), /ResourceNotFoundException/);
  const broken = fake({ListEnvironmentHosts: () => ({status: 500, text: '<html>'})});
  await assert.rejects(hostsAnswer(broken.request, 'us-east-1', 'env-a'), /HTTP 500/);
  const offline = async () => {throw new TypeError('Failed to fetch');};
  await assert.rejects(hostsAnswer(offline, 'us-east-1', 'env-a'), /Failed to fetch/);
  // The shared console request throws with code taken from X-Amzn-ErrorType.
  const shared = async () => {throw Object.assign(new Error('400: Environment env-a is still initializing.'), {code: 'ValidationException', reason: 'other'});};
  assert.deepEqual(await hostsAnswer(shared, 'us-east-1', 'env-a'), {refused: '400: Environment env-a is still initializing.'});
  const sharedDenied = async () => {throw Object.assign(new Error('403: denied'), {code: 'AccessDeniedException'});};
  await assert.rejects(hostsAnswer(sharedDenied, 'us-east-1', 'env-a'), /403: denied/);
});

test('a ValidationException that refuses the input is an error, not the initializing notice', async () => {
  // A malformed environment ID is refused by the input decoder with reason fieldValidationFailed.
  const malformed = fake({ListEnvironmentHosts: () => ({status: 400, body: {__type: 'ValidationException', reason: 'fieldValidationFailed', message: 'environmentId does not match the pattern.'}})});
  await assert.rejects(hostsAnswer(malformed.request, 'us-east-1', 'bad id'), {code: 'ValidationException', reason: 'fieldValidationFailed', message: /does not match the pattern/});
  const noReason = fake({ListEnvironmentHosts: () => ({status: 400, body: {__type: 'ValidationException', message: 'Something else.'}})});
  await assert.rejects(hostsAnswer(noReason.request, 'us-east-1', 'env-a'), /Something else/);
  const shared = async () => {throw Object.assign(new Error('400: environmentId does not match the pattern.'), {code: 'ValidationException', reason: 'fieldValidationFailed'});};
  await assert.rejects(hostsAnswer(shared, 'us-east-1', 'bad id'), /does not match the pattern/);
  // The shared console request keeps the reason of the JSON body, so the notice still appears through it.
  const {requestFailure} = await import('../src/request-failure.mjs');
  const initializing = async () => {throw requestFailure({status: 400, errorType: 'ValidationException', text: JSON.stringify({message: 'Environment env-a is still initializing.', reason: 'other'})});};
  assert.deepEqual(await hostsAnswer(initializing, 'us-east-1', 'env-a'), {refused: '400: Environment env-a is still initializing.'});
  const refusedInput = async () => {throw requestFailure({status: 400, errorType: 'ValidationException', text: JSON.stringify({message: 'bad', reason: 'fieldValidationFailed'})});};
  await assert.rejects(hostsAnswer(refusedInput, 'us-east-1', 'bad id'), /400: bad/);
});

test('detail rows keep a fixed order, leave out absent members and render epoch seconds', () => {
  assert.equal(formatTime(1793966400.123), '2026-11-06T12:00:00.123Z');
  assert.equal(formatTime(undefined), '');
  assert.deepEqual(detailRows(null), []);
  const rows = detailRows({environmentId: 'env-a', environmentState: 'CREATING', vcfVersion: 'VCF-5.2.1', createdAt: 1793966400,
    connectivityInfo: {privateRouteServerPeerings: ['rsp-1', 'rsp-2']}, serviceAccessSecurityGroups: {securityGroups: []}, vcfHostnames: {vCenter: 'vc'}});
  assert.deepEqual(rows.map(row => row.label), ['ID', 'State', 'VCF version', 'Route server peers', 'vCenter', 'Created']);
  assert.equal(rows.find(row => row.label === 'Route server peers').value, 'rsp-1, rsp-2');
  assert.equal(rows.find(row => row.label === 'Created').value, '2026-11-06T12:00:00.000Z');
});
