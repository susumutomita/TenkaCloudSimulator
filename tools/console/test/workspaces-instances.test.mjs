import assert from 'node:assert/strict';
import test from 'node:test';
import {detailLoader, errorMessage, readFailure, formatTags, listInstances, parseTags, readBody, wsiCall, wsiOperations, wsiPanel} from '../src/workspaces-instances.mjs';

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

test('the panel needs the workspaces-instances model and every operation it calls', () => {
  const service = {model: 'workspaces-instances', operations: [...wsiOperations, 'TagResource']};
  assert.equal(wsiPanel(service), true);
  for (const operation of wsiOperations) assert.equal(wsiPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(wsiPanel({...service, model: 'workspaces'}), false);
  assert.equal(wsiPanel(undefined), false);
});

test('a call is a JSON 1.0 target request for the selected Region; an empty body is an empty answer', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.deepEqual(readBody('<html>'), {unreadable: true});
  assert.equal(errorMessage(409, readBody('{"__type":"ConflictException","Message":"In use."}')), 'ConflictException: In use.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  const {request, calls} = fake({AssociateVolume: () => ({text: ''}), DeleteVolume: () => ({status: 409, body: {__type: 'ConflictException', Message: 'Associated.'}})});
  assert.deepEqual(await wsiCall(request, 'eu-west-1', 'AssociateVolume', {VolumeId: 'vol-1'}), {});
  assert.equal(calls[0].headers['X-Amz-Target'], 'EUCMIFrontendAPIService.AssociateVolume');
  assert.equal(calls[0].headers['X-Simulator-Region'], 'eu-west-1');
  assert.equal(calls[0].headers['Content-Type'], 'application/x-amz-json-1.0');
  await assert.rejects(wsiCall(request, 'eu-west-1', 'DeleteVolume', {VolumeId: 'vol-1'}), error => error.code === 'ConflictException' && error.message === 'ConflictException: Associated.');
  const html = fake({ListWorkspaceInstances: () => ({text: '<html>'})});
  await assert.rejects(listInstances(html.request, 'us-east-1'), /HTTP 200/);
});

test('the list follows NextToken from a tokenless first page and stores each token for the next page', async () => {
  const pages = {'': {WorkspaceInstances: [{WorkspaceInstanceId: 'wsinst-a'}], NextToken: 't1'},
    t1: {WorkspaceInstances: [{WorkspaceInstanceId: 'wsinst-b'}], NextToken: 't2'}, t2: {WorkspaceInstances: [{WorkspaceInstanceId: 'wsinst-c'}]}};
  const {request, calls} = fake({ListWorkspaceInstances: input => ({body: pages[input.NextToken || '']})});
  const items = await listInstances(request, 'us-east-1');
  assert.deepEqual(items.map(item => item.WorkspaceInstanceId), ['wsinst-a', 'wsinst-b', 'wsinst-c']);
  assert.deepEqual(calls.map(call => call.input), [{}, {NextToken: 't1'}, {NextToken: 't2'}]);
  const broken = fake({ListWorkspaceInstances: () => ({body: {}})});
  await assert.rejects(listInstances(broken.request, 'us-east-1'), /Unexpected ListWorkspaceInstances/);
  const endless = fake({ListWorkspaceInstances: () => ({body: {WorkspaceInstances: [], NextToken: 'again'}})});
  await assert.rejects(listInstances(endless.request, 'us-east-1'), /did not finish/);
});

test('tags are entered as key=value lines and shown back', () => {
  assert.deepEqual(parseTags('team=vdi\n\n  empty  \ncost=a=b'), [{Key: 'team', Value: 'vdi'}, {Key: 'empty'}, {Key: 'cost', Value: 'a=b'}]);
  assert.deepEqual(parseTags(''), []);
  assert.equal(formatTags([{Key: 'team', Value: 'vdi'}, {Key: 'empty'}]), 'team=vdi, empty');
  assert.equal(formatTags(undefined), '');
});

test('a detail answer for an instance that is no longer selected is dropped, even when it resolves last', async () => {
  const first = deferred();
  const {request, calls} = fake({
    GetWorkspaceInstance: input => input.WorkspaceInstanceId === 'wsinst-a' ? first.promise : {body: {WorkspaceInstanceId: 'wsinst-b', ProvisionState: 'ALLOCATED'}},
    ListTagsForResource: input => ({body: {Tags: [{Key: 'owner', Value: input.WorkspaceInstanceId}]}}),
  });
  const loader = detailLoader(request);
  const stale = loader.select('us-east-1', 'wsinst-a');
  const fresh = await loader.select('us-east-1', 'wsinst-b');
  assert.deepEqual(fresh, {id: 'wsinst-b', state: 'ALLOCATED', tags: [{Key: 'owner', Value: 'wsinst-b'}]});
  assert.equal(calls[0].signal.aborted, true);
  first.resolve({body: {WorkspaceInstanceId: 'wsinst-a', ProvisionState: 'ALLOCATING'}});
  assert.equal(await stale, null);
  assert.equal(loader.current(), 'wsinst-b');
  // A failure for the selected instance is reported; one for an earlier selection is not.
  const failing = fake({GetWorkspaceInstance: () => ({status: 404, body: {__type: 'ResourceNotFoundException', Message: 'Gone.'}}), ListTagsForResource: () => ({body: {Tags: []}})});
  const other = detailLoader(failing.request);
  await assert.rejects(other.select('us-east-1', 'wsinst-x'), /ResourceNotFoundException: Gone./);
  assert.equal(await other.select('us-east-1', ''), null);
  other.cancel();
});

test('a refusal thrown by the shared console request is read for its code and Message', async () => {
  const shared = async () => {throw Error('409: {"__type":"ConflictException","Message":"Device xvdf is in use.","ResourceId":"wsinst-a"}');};
  await assert.rejects(wsiCall(shared, 'us-east-1', 'AssociateVolume', {}), error => error.code === 'ConflictException' && error.message === 'ConflictException: Device xvdf is in use.');
  const plain = Error('502: <html>');
  assert.equal(readFailure(plain), plain);
  const aborted = Object.assign(Error('aborted'), {name: 'AbortError'});
  assert.equal(readFailure(aborted), aborted);
  const untyped = Error('400: {"message":"No."}');
  assert.equal(readFailure(untyped), untyped);
});
