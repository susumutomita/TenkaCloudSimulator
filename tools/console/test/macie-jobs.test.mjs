import assert from 'node:assert/strict';
import test from 'node:test';
import {createJob, errorMessage, findingRow, jobFindings, jobInput, listBuckets, listIdentifiers, listJobs, macieCall, macieOperations, maciePages, maciePanel, readBody, sectionLoader, validJobName} from '../src/macie-jobs.mjs';

// A fake request that records calls and answers by path.
function fake(answers) {
  const calls = [];
  const request = async (path, init) => {
    const input = init.body === undefined ? undefined : JSON.parse(init.body);
    calls.push({path, method: init.method, input, headers: init.headers, signal: init.signal});
    const answer = await answers[path](input, calls.length);
    return {ok: answer.status === undefined || answer.status < 400, status: answer.status ?? 200, text: async () => answer.text ?? JSON.stringify(answer.body ?? {})};
  };
  return {request, calls};
}

test('the panel needs the Macie model and every operation it calls', () => {
  const service = {model: 'macie2', operations: [...macieOperations, 'TagResource']};
  assert.equal(maciePanel(service), true);
  for (const operation of macieOperations) assert.equal(maciePanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(maciePanel({...service, model: 'inspector2'}), false);
  assert.equal(maciePanel(undefined), false);
});

test('a call is a REST-JSON request for the selected Region, and an empty or 204 body is an empty answer', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.equal(errorMessage(400, readBody('{"message":"No."}')), 'No.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  const {request, calls} = fake({'/jobs': () => ({body: {jobId: 'j1'}}), '/tags/x': () => ({status: 204, text: ''})});
  assert.deepEqual(await createJob(request, 'ap-northeast-1', {name: 'n'}), {jobId: 'j1'});
  assert.equal(calls[0].method, 'POST');
  assert.equal(calls[0].headers['X-Simulator-Service'], 'macie2');
  assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.deepEqual(calls[0].input, {name: 'n'});
  assert.deepEqual(await macieCall(request, 'us-east-1', 'POST', '/tags/x', {tags: {}}), {});
  const refused = fake({'/jobs': () => ({status: 400, body: {message: 'The bucket b does not exist in this Region.'}})});
  await assert.rejects(createJob(refused.request, 'us-east-1', {}), /The bucket b does not exist/);
  const html = fake({'/jobs': () => ({status: 200, text: '<html>'})});
  await assert.rejects(createJob(html.request, 'us-east-1', {}), /HTTP 200/);
  const unimplemented = fake({'/jobs': () => ({status: 501, text: ''})});
  await assert.rejects(createJob(unimplemented.request, 'us-east-1', {}), /HTTP 501/);
});

test('a list sends its first page without a token and follows every nextToken', async () => {
  const pages = {first: {items: [{jobId: 'a'}, {jobId: 'b'}], nextToken: 't1'}, t1: {items: [{jobId: 'c'}], nextToken: 't2'}, t2: {items: [{jobId: 'd'}]}};
  const {request, calls} = fake({'/jobs/list': input => ({body: pages[input.nextToken ?? 'first']})});
  assert.deepEqual((await listJobs(request, 'us-east-1')).map(job => job.jobId), ['a', 'b', 'c', 'd']);
  assert.deepEqual(calls.map(call => call.input), [{}, {nextToken: 't1'}, {nextToken: 't2'}]);
  const buckets = fake({'/datasources/s3': input => ({body: input.nextToken ? {buckets: [{bucketName: 'b2'}]} : {buckets: [{bucketName: 'b1'}], nextToken: 'n'}})});
  assert.deepEqual((await listBuckets(buckets.request, 'us-east-1')).map(b => b.bucketName), ['b1', 'b2']);
  const identifiers = fake({'/custom-data-identifiers/list': () => ({body: {items: [{id: 'i1', name: 'employee'}]}})});
  assert.deepEqual(await listIdentifiers(identifiers.request, 'us-east-1'), [{id: 'i1', name: 'employee'}]);
  const broken = fake({'/jobs/list': () => ({body: {items: 'none'}})});
  await assert.rejects(listJobs(broken.request, 'us-east-1'), /Unexpected response from \/jobs\/list/);
  const endless = fake({'/jobs/list': () => ({body: {items: [], nextToken: 'again'}})});
  await assert.rejects(listJobs(endless.request, 'us-east-1'), /did not finish within 200 pages/);
  assert.equal(endless.calls.length, 200);
  const failing = fake({'/jobs/list': input => input.nextToken ? {status: 500, body: {message: 'Storage failed.'}} : {body: {items: [{jobId: 'a'}], nextToken: 't'}}});
  await assert.rejects(maciePages(failing.request, 'us-east-1', '/jobs/list', {}, 'items'), /Storage failed\./);
});

test('the findings of a job are listed by job and fetched fifty at a time', async () => {
  const ids = Array.from({length: 120}, (_, i) => 'f' + i);
  const {request, calls} = fake({
    '/findings': input => ({body: input.nextToken ? {findingIds: ids.slice(100)} : {findingIds: ids.slice(0, 100), nextToken: 'more'}}),
    '/findings/describe': input => ({body: {findings: input.findingIds.map(id => ({id}))}}),
  });
  const findings = await jobFindings(request, 'us-east-1', 'job-1');
  assert.deepEqual(findings.map(f => f.id), ids);
  assert.deepEqual(calls[0].input, {findingCriteria: {criterion: {'classificationDetails.jobId': {eq: ['job-1']}}}});
  assert.equal(calls[1].input.nextToken, 'more');
  assert.deepEqual(calls.filter(call => call.path === '/findings/describe').map(call => call.input.findingIds.length), [50, 50, 20]);
  const none = fake({'/findings': () => ({body: {findingIds: []}})});
  assert.deepEqual(await jobFindings(none.request, 'us-east-1', 'job-2'), []);
  assert.equal(none.calls.length, 1);
  const broken = fake({'/findings': () => ({body: {findingIds: ['a']}}), '/findings/describe': () => ({body: {}})});
  await assert.rejects(jobFindings(broken.request, 'us-east-1', 'job-3'), /Unexpected response from \/findings\/describe/);
});

test('a finding row shows only what the API returned', () => {
  const finding = {id: 'f1', severity: {description: 'High', score: 3}, resourcesAffected: {s3Object: {path: 'reports/hr/staff.txt'}},
    classificationDetails: {result: {customDataIdentifiers: {totalCount: 4, detections: [
      {name: 'employee', count: 3, occurrences: {lineRanges: [{start: 2, end: 2, startColumn: 10}, {start: 5, end: 7, startColumn: 1}]}},
      {name: 'badge', count: 1}]}}}};
  assert.deepEqual(findingRow(finding), {id: 'f1', object: 'reports/hr/staff.txt', severity: 'High', occurrences: 4, identifiers: 'employee (3), badge (1)', lines: '2, 5-7'});
  assert.deepEqual(findingRow({}), {id: '', object: '', severity: '', occurrences: 0, identifiers: '', lines: ''});
  assert.deepEqual(findingRow(undefined), {id: '', object: '', severity: '', occurrences: 0, identifiers: '', lines: ''});
});

test('a job request is the one-time custom-identifier job the simulator runs', () => {
  assert.deepEqual(jobInput('scan', '000000000000', ['a', 'b'], ['i1'], 'token'), {clientToken: 'token', jobType: 'ONE_TIME', name: 'scan',
    managedDataIdentifierSelector: 'NONE', customDataIdentifierIds: ['i1'], s3JobDefinition: {bucketDefinitions: [{accountId: '000000000000', buckets: ['a', 'b']}]}});
  assert.equal(validJobName('x'.repeat(500)), true);
  for (const bad of ['', 'x'.repeat(501), undefined]) assert.equal(validJobName(bad), false, String(bad).length);
  assert.throws(() => jobInput('', '0', ['a'], ['i']), /1-500/);
  assert.throws(() => jobInput('n', '0', [], ['i']), /bucket/);
  assert.throws(() => jobInput('n', '0', ['a'], []), /1 to 30/);
  assert.throws(() => jobInput('n', '0', ['a'], Array.from({length: 31}, (_, i) => 'i' + i)), /1 to 30/);
  assert.equal(jobInput('n', '0', ['a'], Array.from({length: 30}, (_, i) => 'i' + i), 't').customDataIdentifierIds.length, 30);
});

// A load whose answer the test releases by hand.
function gate() {
  const waiting = new Map();
  const load = (signal, key) => new Promise((resolve, reject) => waiting.set(key, {resolve, reject, signal}));
  return {load, waiting};
}
const settle = () => new Promise(resolve => setImmediate(resolve));

test('when the selection changes, the answer for the earlier selection is dropped even if it arrives last', async () => {
  const {load, waiting} = gate();
  const states = [];
  const show = sectionLoader(load, state => states.push(state));
  show('job-old');
  show('job-new');
  assert.equal(waiting.get('job-old').signal.aborted, true, 'the earlier load is aborted');
  assert.equal(waiting.get('job-new').signal.aborted, false);
  // Selecting clears the previous selection's rows at once.
  assert.deepEqual(states.at(-1), {items: null, error: null, key: 'job-new'});
  waiting.get('job-new').resolve([{id: 'new'}]);
  await settle();
  waiting.get('job-old').resolve([{id: 'old'}]);
  await settle();
  assert.deepEqual(states.at(-1), {items: [{id: 'new'}], error: null, key: 'job-new'});
  assert.equal(states.some(state => state.items?.some(item => item.id === 'old')), false);
});

test('a late failure of the earlier selection does not replace the current rows', async () => {
  const {load, waiting} = gate();
  const states = [];
  const show = sectionLoader(load, state => states.push(state));
  show('job-old');
  show('job-new');
  waiting.get('job-new').resolve([{id: 'new'}]);
  await settle();
  waiting.get('job-old').reject(Error('The earlier request failed.'));
  await settle();
  assert.deepEqual(states.at(-1), {items: [{id: 'new'}], error: null, key: 'job-new'});
  // The current selection's own failure is shown, with no rows of another selection.
  show('job-broken');
  waiting.get('job-broken').reject(Error('Storage failed.'));
  await settle();
  assert.deepEqual(states.at(-1), {items: [], error: 'Storage failed.', key: 'job-broken'});
  // Clearing the selection keeps no key.
  show(undefined);
  assert.equal(states.at(-1).key, null);
});

test('each section keeps its own error and a stopped section changes nothing', async () => {
  const jobs = gate(), buckets = gate();
  let jobState, bucketState;
  const loadJobs = sectionLoader(signal => jobs.load(signal, 'jobs'), state => {jobState = state;});
  const loadBuckets = sectionLoader(signal => buckets.load(signal, 'buckets'), state => {bucketState = state;});
  loadJobs(); loadBuckets();
  jobs.waiting.get('jobs').reject(Error('Jobs failed.'));
  await settle();
  buckets.waiting.get('buckets').resolve([{bucketName: 'b'}]);
  await settle();
  assert.deepEqual(jobState, {items: [], error: 'Jobs failed.', key: null});
  assert.deepEqual(bucketState, {items: [{bucketName: 'b'}], error: null, key: null});
  // A later success in another section leaves the first section's failure in place.
  loadBuckets();
  buckets.waiting.get('buckets').resolve([]);
  await settle();
  assert.equal(jobState.error, 'Jobs failed.');
  loadJobs();
  const pending = jobs.waiting.get('jobs');
  loadJobs.stop();
  assert.equal(pending.signal.aborted, true);
  pending.resolve([{jobId: 'late'}]);
  await settle();
  assert.deepEqual(jobState, {items: null, error: null, key: null});
});
