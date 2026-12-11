import assert from 'node:assert/strict';
import test from 'node:test';
import {bundleTypes, codeDeployCall, codeDeployOperations, codeDeployPages, codeDeployPanel, createLatest, deploymentInput, deploymentPage, deploymentRow,
  errorMessage, groupInput, loadSection, pagerAdvance, readBody, runWrite, stopInput, timeText, validGroupName, validRevision, validRole} from '../src/codedeploy-deployments.mjs';

// A fake request that records calls and answers from a script.
function fake(answers) {
  const calls = [];
  const request = async (path, init) => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    const input = JSON.parse(init.body);
    calls.push({path, operation, input, headers: init.headers, signal: init.signal});
    const answer = await answers[operation](input, calls.length);
    return {ok: answer.status === undefined || answer.status < 400, status: answer.status ?? 200, text: async () => answer.text ?? JSON.stringify(answer.body ?? {})};
  };
  return {request, calls};
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => {resolve = yes; reject = no;});
  return {promise, resolve, reject};
}

test('the panel needs the model and every operation it calls', () => {
  const service = {model: 'codedeploy', operations: [...codeDeployOperations, 'TagResource']};
  assert.equal(codeDeployPanel(service), true);
  for (const operation of codeDeployOperations) assert.equal(codeDeployPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(codeDeployPanel({...service, model: 'codebuild'}), false);
  assert.equal(codeDeployPanel(undefined), false);
});

test('names, roles and revisions follow the rules the API enforces', () => {
  assert.equal(validGroupName('prod'), true);
  assert.equal(validGroupName('g'.repeat(100)), true);
  for (const bad of ['', 'a/b', 'a*', 'x?', 'g'.repeat(101), 'é'.repeat(101), '😀'.repeat(101), undefined]) assert.equal(validGroupName(bad), false, String(bad));
  // Lengths are Unicode characters: 100 two-byte or astral characters are one valid name.
  for (const good of ['é'.repeat(100), '😀'.repeat(100), 'a:b#c']) assert.equal(validGroupName(good), true, good);
  assert.equal(validRole('arn:aws:iam::000000000000:role/path/de+p=l,o.y@_-'), true);
  for (const bad of ['', 'role', 'arn:aws:iam::000000000000:user/x', 'arn:aws:iam:::role/x', 'arn:aws:iam::000000000000:role/a b', ' arn:aws:iam::000000000000:role/x', undefined]) assert.equal(validRole(bad), false, String(bad));
  assert.equal(validRevision('b'.repeat(63), 'k'.repeat(1024)), true);
  assert.equal(validRevision('b', '😀'.repeat(1024)), true);
  assert.equal(validRevision('b', '😀'.repeat(1025)), false);
  for (const [bucket, key] of [['', 'k'], ['b', ''], ['b'.repeat(64), 'k'], ['b', 'k'.repeat(1025)], [undefined, undefined]]) assert.equal(validRevision(bucket, key), false);
  assert.deepEqual(groupInput('web', 'prod', 'arn:aws:iam::000000000000:role/deploy'), {applicationName: 'web', deploymentGroupName: 'prod', serviceRoleArn: 'arn:aws:iam::000000000000:role/deploy'});
  assert.throws(() => groupInput('web', 'a/b', 'arn:aws:iam::000000000000:role/deploy'), /group name/);
  assert.throws(() => groupInput('web', 'prod', 'x'), /role/);
  assert.deepEqual(deploymentInput('web', 'prod', 'artifacts', 'web.zip', 'zip'),
    {applicationName: 'web', deploymentGroupName: 'prod', revision: {revisionType: 'S3', s3Location: {bucket: 'artifacts', key: 'web.zip', bundleType: 'zip'}}});
  assert.throws(() => deploymentInput('web', 'prod', '', 'web.zip', 'zip'), /revision/);
  assert.throws(() => deploymentInput('web', 'prod', 'artifacts', 'web.zip', 'YAML'), /bundle/);
  assert.deepEqual(bundleTypes, ['zip', 'tar', 'tgz']);
  assert.deepEqual(stopInput('d-000000001', false), {deploymentId: 'd-000000001'});
  assert.deepEqual(stopInput('d-000000001', true), {deploymentId: 'd-000000001', autoRollbackEnabled: true});
});

test('a call is a JSON 1.1 target request for the selected Region and an empty body is an empty answer', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.equal(errorMessage(400, readBody('{"__type":"X","message":"No."}')), 'No.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  const {request, calls} = fake({DeleteDeploymentGroup: () => ({status: 204, text: ''})});
  assert.deepEqual(await codeDeployCall(request, 'ap-northeast-1', 'DeleteDeploymentGroup', {applicationName: 'web', deploymentGroupName: 'prod'}), {});
  assert.equal(calls[0].path, '/');
  assert.equal(calls[0].headers['X-Amz-Target'], 'CodeDeploy_20141006.DeleteDeploymentGroup');
  assert.equal(calls[0].headers['X-Simulator-Service'], 'codedeploy');
  assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(calls[0].headers['Content-Type'], 'application/x-amz-json-1.1');
  const refused = fake({StopDeployment: () => ({status: 400, body: {__type: 'DeploymentAlreadyCompletedException', message: 'Already completed.'}})});
  await assert.rejects(codeDeployCall(refused.request, 'us-east-1', 'StopDeployment', {}), /Already completed\./);
  const html = fake({StopDeployment: () => ({status: 200, text: '<html>'})});
  await assert.rejects(codeDeployCall(html.request, 'us-east-1', 'StopDeployment', {}), /HTTP 200/);
});

test('a list follows every nextToken and stops when none is returned', async () => {
  const {request, calls} = fake({ListDeploymentGroups: input => input.nextToken === undefined ? {body: {deploymentGroups: ['a', 'b'], nextToken: 't1'}}
    : input.nextToken === 't1' ? {body: {deploymentGroups: ['c'], nextToken: 't2'}} : {body: {deploymentGroups: ['d']}}});
  assert.deepEqual(await codeDeployPages(request, 'us-east-1', 'ListDeploymentGroups', {applicationName: 'web'}, 'deploymentGroups'), ['a', 'b', 'c', 'd']);
  assert.deepEqual(calls.map(call => call.input), [{applicationName: 'web'}, {applicationName: 'web', nextToken: 't1'}, {applicationName: 'web', nextToken: 't2'}]);
  const broken = fake({ListApplications: () => ({body: {}})});
  await assert.rejects(codeDeployPages(broken.request, 'us-east-1', 'ListApplications', {}, 'applications'), /Unexpected ListApplications response/);
  const endless = fake({ListApplications: () => ({body: {applications: ['x'], nextToken: 'again'}})});
  await assert.rejects(codeDeployPages(endless.request, 'us-east-1', 'ListApplications', {}, 'applications'), /did not finish within 200 pages/);
  assert.equal(endless.calls.length, 200);
});

test('a deployment page reads the listed IDs 25 at a time and keeps the API order', async () => {
  const ids = Array.from({length: 60}, (_, i) => 'd-' + String(i).padStart(9, '0'));
  const {request, calls} = fake({
    ListDeployments: () => ({body: {deployments: ids, nextToken: 'more'}}),
    // The batch answers in another order and without one deployment that was deleted meanwhile.
    BatchGetDeployments: input => ({body: {deploymentsInfo: input.deploymentIds.filter(id => id !== ids[3]).reverse()
      .map(id => ({deploymentId: id, status: id === ids[0] ? 'InProgress' : 'Failed', createTime: 1794052800.123, errorInformation: {code: 'NO_INSTANCES'}}))}}),
  });
  const page = await deploymentPage(request, 'us-east-1', 'web', 'prod', 'from', undefined);
  assert.deepEqual(calls.map(call => call.operation), ['ListDeployments', 'BatchGetDeployments', 'BatchGetDeployments', 'BatchGetDeployments']);
  assert.deepEqual(calls[0].input, {applicationName: 'web', deploymentGroupName: 'prod', nextToken: 'from'});
  assert.deepEqual(calls.slice(1).map(call => call.input.deploymentIds.length), [25, 25, 10]);
  assert.deepEqual(page.items.map(item => item.id), ids.filter(id => id !== ids[3]));
  assert.equal(page.nextToken, 'more');
  assert.deepEqual(page.items[0], {id: ids[0], status: 'InProgress', created: '2026-11-07T12:00:00.123Z', completed: '', error: 'NO_INSTANCES', rollback: '', stoppable: true});
  const first = fake({ListDeployments: () => ({body: {deployments: []}})});
  assert.deepEqual(await deploymentPage(first.request, 'us-east-1', 'web', 'prod', '', undefined), {items: [], nextToken: ''});
  assert.deepEqual(first.calls.map(call => call.input), [{applicationName: 'web', deploymentGroupName: 'prod'}]);
  await assert.rejects(deploymentPage(fake({ListDeployments: () => ({body: {}})}).request, 'us-east-1', 'web', 'prod', ''), /Unexpected ListDeployments/);
  await assert.rejects(deploymentPage(fake({ListDeployments: () => ({body: {deployments: ['d-1']}}), BatchGetDeployments: () => ({body: {}})}).request, 'us-east-1', 'web', 'prod', ''), /Unexpected BatchGetDeployments/);
});

test('a deployment row shows epoch seconds as UTC and offers Stop only before completion', () => {
  assert.equal(timeText(Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000), '2026-11-06T12:00:00.123Z');
  for (const bad of [undefined, null, '2026-11-06T12:00:00Z', NaN, Infinity]) assert.equal(timeText(bad), '', String(bad));
  for (const [status, stoppable] of [['Created', true], ['InProgress', true], ['Failed', false], ['Stopped', false], ['Succeeded', false], [undefined, false]]) {
    assert.equal(deploymentRow({deploymentId: 'd-1', status}).stoppable, stoppable, String(status));
  }
  assert.deepEqual(deploymentRow({deploymentId: 'd-1', status: 'Stopped', createTime: 1, completeTime: 2.5, rollbackInfo: {rollbackMessage: 'Cannot roll back.'}}),
    {id: 'd-1', status: 'Stopped', created: '1970-01-01T00:00:01.000Z', completed: '1970-01-01T00:00:02.500Z', error: '', rollback: 'Cannot roll back.', stoppable: false});
});

test('the first page has no token and each returned token is stored at the next index, across two Next clicks and a refresh', () => {
  let tokens = pagerAdvance([''], 0, 't1');
  assert.deepEqual(tokens, ['', 't1']);
  tokens = pagerAdvance(tokens, 1, 't2');
  assert.deepEqual(tokens, ['', 't1', 't2']);
  tokens = pagerAdvance(tokens, 2, '');
  assert.deepEqual(tokens, ['', 't1', 't2']);
  // Back on the second page the list changed: its new token replaces the old third page.
  assert.deepEqual(pagerAdvance(tokens, 1, 't2b'), ['', 't1', 't2b']);
  // A refreshed first page that is now the last one forgets the later pages.
  assert.deepEqual(pagerAdvance(tokens, 0, ''), ['']);
});

test('a section shows only its newest load: the earlier selection is aborted, cleared and never reported, even when it answers last', async () => {
  const latest = createLatest();
  const states = [];
  const apply = state => states.push(state);
  const old = deferred(), fresh = deferred();
  let oldSignal;
  const first = loadSection(latest, 'web/prod', signal => {oldSignal = signal; return old.promise;}, apply);
  assert.deepEqual(states, [{key: 'web/prod', loading: true, items: [], nextToken: '', error: ''}]);
  const second = loadSection(latest, 'web/stage', () => fresh.promise, apply);
  assert.equal(oldSignal.aborted, true, 'the load of the earlier selection is aborted');
  // The new selection starts empty: nothing loaded for the old one stays.
  assert.deepEqual(states[1], {key: 'web/stage', loading: true, items: [], nextToken: '', error: ''});
  fresh.resolve({items: [{id: 'd-stage'}], nextToken: 'n'});
  await second;
  old.resolve({items: [{id: 'd-prod'}], nextToken: ''});
  await first;
  assert.deepEqual(states.at(-1), {key: 'web/stage', loading: false, items: [{id: 'd-stage'}], nextToken: 'n', error: ''});
  assert.equal(states.length, 3, 'the earlier selection reported nothing after it was replaced');

  // The same holds when the earlier load fails last, and when the newest load fails.
  const failing = deferred(), failed = deferred();
  const third = loadSection(latest, 'a', () => failing.promise, apply);
  const fourth = loadSection(latest, 'b', () => failed.promise, apply);
  failed.reject(Error('Access denied.'));
  await fourth;
  failing.reject(Error('aborted'));
  await third;
  assert.deepEqual(states.at(-1), {key: 'b', loading: false, items: [], nextToken: '', error: 'Access denied.'});
  // Cancelling (an emptied selection or an unmount) silences the load in flight.
  const pending = deferred();
  const count = states.length;
  const fifth = loadSection(latest, 'c', () => pending.promise, apply);
  latest.cancel();
  pending.resolve({items: [{id: 'late'}]});
  await fifth;
  assert.equal(states.length, count + 1);
  assert.equal(states.at(-1).loading, true);
});

test('each section has its own loader, so a success in one never replaces the error of another', async () => {
  const groups = createLatest(), deployments = createLatest();
  let groupState, deploymentState;
  await loadSection(groups, 'web', async () => {throw Error('Deployment groups are unavailable.');}, state => {groupState = state;});
  await loadSection(deployments, 'web/prod', async () => ({items: [{id: 'd-1'}]}), state => {deploymentState = state;});
  assert.equal(groupState.error, 'Deployment groups are unavailable.');
  assert.deepEqual(deploymentState, {key: 'web/prod', loading: false, items: [{id: 'd-1'}], nextToken: '', error: ''});
});

test('a write reports only against the selection it was started for', async () => {
  let selected = 'web/prod';
  const reports = [];
  const report = state => reports.push(state);
  assert.equal(await runWrite(() => selected, 'web/prod', async () => 'Deployment created', report), true);
  assert.deepEqual(reports, [{key: 'web/prod', busy: true, error: '', done: ''}, {key: 'web/prod', busy: false, error: '', done: 'Deployment created'}]);
  reports.length = 0;
  assert.equal(await runWrite(() => selected, 'web/prod', async () => {throw Error('DeploymentLimitExceededException');}, report), false);
  assert.deepEqual(reports.at(-1), {key: 'web/prod', busy: false, error: 'DeploymentLimitExceededException', done: ''});
  // The selection changes while the write is in flight: neither its success
  // nor its failure is shown for the new selection.
  for (const outcome of ['resolve', 'reject']) {
    selected = 'web/prod';
    reports.length = 0;
    const gate = deferred();
    const write = runWrite(() => selected, 'web/prod', () => gate.promise, report);
    selected = 'web/stage';
    gate[outcome](outcome === 'resolve' ? 'Deployment stopped' : Error('late failure'));
    assert.equal(await write, false);
    assert.deepEqual(reports, [{key: 'web/prod', busy: true, error: '', done: ''}]);
  }
});
