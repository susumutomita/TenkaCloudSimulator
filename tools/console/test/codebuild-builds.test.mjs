import assert from 'node:assert/strict';
import test from 'node:test';
import {buildTime, codeBuildCall, codeBuildOperations, codeBuildPages, codeBuildPanel, deleteBuild, errorMessage, listBuilds, listProjects, phaseSummary, readBody, sectionLoader, writeTarget} from '../src/codebuild-builds.mjs';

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

// A promise the test settles by hand.
function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return {promise, resolve, reject};
}

test('the panel needs the model and every operation it calls', () => {
  const service = {model: 'codebuild', operations: [...codeBuildOperations, 'CreateProject']};
  assert.equal(codeBuildPanel(service), true);
  for (const operation of codeBuildOperations) assert.equal(codeBuildPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(codeBuildPanel({...service, model: 'codecommit'}), false);
  assert.equal(codeBuildPanel(undefined), false);
});

test('a call is a JSON 1.1 target request for the selected Region and an empty body is an empty answer', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody(' \n'), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.deepEqual(readBody('null'), {unreadable: true});
  assert.equal(errorMessage(400, readBody('{"__type":"InvalidInputException","message":"No."}')), 'No.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  const {request, calls} = fake({StopBuild: () => ({status: 200, text: ''})});
  const signal = new AbortController().signal;
  assert.deepEqual(await codeBuildCall(request, 'ap-northeast-1', 'StopBuild', {id: 'p:1'}, signal), {});
  assert.equal(calls[0].path, '/');
  assert.equal(calls[0].headers['X-Amz-Target'], 'CodeBuild_20161006.StopBuild');
  assert.equal(calls[0].headers['X-Simulator-Service'], 'codebuild');
  assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(calls[0].headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.equal(calls[0].signal, signal);
  const refused = fake({StartBuild: () => ({status: 400, body: {message: 'source.type must be NO_SOURCE.'}})});
  await assert.rejects(codeBuildCall(refused.request, 'us-east-1', 'StartBuild', {projectName: 'p'}), /source\.type must be NO_SOURCE\./);
  const html = fake({StartBuild: () => ({status: 200, text: '<html>'})});
  await assert.rejects(codeBuildCall(html.request, 'us-east-1', 'StartBuild', {}), /HTTP 200/);
});

test('a list follows every nextToken, twice and more, and stops when none is returned', async () => {
  const pages = {first: ['a', 'b'], t1: ['c'], t2: ['d'], t3: []};
  const {request, calls} = fake({ListProjects: input => {
    const key = input.nextToken ?? 'first';
    const next = {first: 't1', t1: 't2', t2: 't3'}[key];
    return {body: {projects: pages[key], ...(next && {nextToken: next})}};
  }});
  assert.deepEqual(await listProjects(request, 'us-east-1'), ['a', 'b', 'c', 'd']);
  assert.deepEqual(calls.map(call => call.input.nextToken), [undefined, 't1', 't2', 't3']);
  const broken = fake({ListProjects: () => ({body: {}})});
  await assert.rejects(listProjects(broken.request, 'us-east-1'), /Unexpected ListProjects response/);
  const endless = fake({ListProjects: () => ({body: {projects: [], nextToken: 'again'}})});
  await assert.rejects(codeBuildPages(endless.request, 'us-east-1', 'ListProjects', {}, 'projects'), /did not finish within 200 pages/);
});

test('the builds of a project are every listed ID, fetched a hundred at a time in the listed order', async () => {
  const ids = Array.from({length: 230}, (_, i) => 'demo:' + String(230 - i).padStart(4, '0'));
  const {request, calls} = fake({
    ListBuildsForProject: input => {
      assert.equal(input.projectName, 'demo');
      const start = input.nextToken ? Number(input.nextToken) : 0;
      return {body: {ids: ids.slice(start, start + 100), ...(start + 100 < ids.length && {nextToken: String(start + 100)})}};
    },
    BatchGetBuilds: input => ({body: {builds: input.ids.map(id => ({id, projectName: 'demo'}))}}),
  });
  const builds = await listBuilds(request, 'us-east-1', 'demo');
  assert.deepEqual(builds.map(build => build.id), ids);
  assert.deepEqual(calls.filter(call => call.operation === 'ListBuildsForProject').map(call => call.input.nextToken), [undefined, '100', '200']);
  assert.deepEqual(calls.filter(call => call.operation === 'BatchGetBuilds').map(call => call.input.ids.length), [100, 100, 30]);
  const none = fake({ListBuildsForProject: () => ({body: {ids: []}}), BatchGetBuilds: () => { throw Error('not called'); }});
  assert.deepEqual(await listBuilds(none.request, 'us-east-1', 'demo'), []);
  const odd = fake({ListBuildsForProject: () => ({body: {ids: ['demo:1']}}), BatchGetBuilds: () => ({body: {}})});
  await assert.rejects(listBuilds(odd.request, 'us-east-1', 'demo'), /Unexpected BatchGetBuilds response/);
});

test('times are epoch seconds and phases read as one line', () => {
  assert.equal(buildTime(Date.UTC(2026, 10, 6, 12, 0, 0, 137) / 1000), '2026-11-06T12:00:00.137Z');
  assert.equal(buildTime(undefined), '-');
  assert.equal(buildTime('2026'), '-');
  assert.equal(buildTime(Infinity), '-');
  assert.equal(phaseSummary({phases: [{phaseType: 'SUBMITTED', phaseStatus: 'SUCCEEDED', durationInSeconds: 0}, {phaseType: 'BUILD', phaseStatus: 'IN_PROGRESS'}, {phaseType: 'COMPLETED'}]}),
    'SUBMITTED SUCCEEDED 0s / BUILD IN_PROGRESS / COMPLETED');
  assert.equal(phaseSummary({}), '');
  assert.equal(phaseSummary(undefined), '');
});

test('a build that BatchDeleteBuilds kept is an error, not a success', async () => {
  const kept = fake({BatchDeleteBuilds: () => ({body: {buildsNotDeleted: [{id: 'arn', statusCode: 'BUILD_IN_PROGRESS'}]}})});
  await assert.rejects(deleteBuild(kept.request, 'us-east-1', 'demo:1'), /not deleted: BUILD_IN_PROGRESS/);
  const bare = fake({BatchDeleteBuilds: () => ({body: {buildsNotDeleted: [{id: 'arn'}]}})});
  await assert.rejects(deleteBuild(bare.request, 'us-east-1', 'demo:1'), /unknown reason/);
  const gone = fake({BatchDeleteBuilds: () => ({body: {buildsDeleted: ['arn']}})});
  assert.deepEqual(await deleteBuild(gone.request, 'us-east-1', 'demo:1'), {buildsDeleted: ['arn']});
  assert.deepEqual(gone.calls[0].input, {ids: ['demo:1']});
});

test('the answer for an earlier selection that arrives last never replaces the current one', async () => {
  const states = [];
  const loader = sectionLoader(state => states.push(state));
  const first = deferred();
  const second = deferred();
  let firstSignal;
  const one = loader.load('first', signal => { firstSignal = signal; return first.promise; });
  // Choosing again clears the detail of the earlier selection at once and aborts its load.
  const two = loader.load('second', () => second.promise);
  assert.deepEqual(states.at(-1), {key: 'second', loading: true, items: null, error: null});
  assert.equal(firstSignal.aborted, true);
  second.resolve([{id: 'second:1'}]);
  await two;
  first.resolve([{id: 'first:1'}]);
  await one;
  assert.deepEqual(states.at(-1), {key: 'second', loading: false, items: [{id: 'second:1'}], error: null});
  assert.equal(states.some(state => state.items?.some(build => build.id === 'first:1')), false);
});

test('a late failure of an earlier selection does not replace the current list, and a section keeps its own error', async () => {
  const projectStates = [];
  const buildStates = [];
  const projects = sectionLoader(state => projectStates.push(state));
  const builds = sectionLoader(state => buildStates.push(state));
  const stale = deferred();
  const old = builds.load('first', () => stale.promise);
  await builds.load('second', async () => [{id: 'second:1'}]);
  stale.reject(Error('late failure'));
  await old;
  assert.deepEqual(buildStates.at(-1), {key: 'second', loading: false, items: [{id: 'second:1'}], error: null});
  // A failed project list stays failed while the build section succeeds, and the other way round.
  await projects.load('us-east-1', async () => { throw Error('ListProjects denied'); });
  await builds.load('second', async () => [{id: 'second:2'}]);
  assert.equal(projectStates.at(-1).error, 'ListProjects denied');
  assert.equal(buildStates.at(-1).error, null);
  await builds.load('second', async () => { throw Error('BatchGetBuilds denied'); });
  await projects.load('us-east-1', async () => ['second']);
  assert.deepEqual(buildStates.at(-1), {key: 'second', loading: false, items: null, error: 'BatchGetBuilds denied'});
  assert.deepEqual(projectStates.at(-1), {key: 'us-east-1', loading: false, items: ['second'], error: null});
  // Clearing aborts the load in flight and publishes nothing from it afterwards.
  const pending = deferred();
  let signal;
  const last = builds.load('third', s => { signal = s; return pending.promise; });
  builds.clear();
  pending.resolve([{id: 'third:1'}]);
  await last;
  assert.equal(signal.aborted, true);
  assert.deepEqual(buildStates.at(-1), {key: null, loading: false, items: null, error: null});
});

test('a write button acts only on a build loaded for the project selected now', () => {
  const build = {id: 'first:1', projectName: 'first'};
  const loaded = {key: 'first', loading: false, items: [build], error: null};
  assert.equal(writeTarget(loaded, 'first', 'first:1'), build);
  // The selection moved to another project while the old list is still shown.
  assert.equal(writeTarget(loaded, 'second', 'first:1'), null);
  assert.equal(writeTarget({...loaded, key: 'second'}, 'second', 'first:1'), null);
  assert.equal(writeTarget({...loaded, loading: true}, 'first', 'first:1'), null);
  assert.equal(writeTarget({...loaded, items: null}, 'first', 'first:1'), null);
  assert.equal(writeTarget(loaded, 'first', 'first:2'), null);
  assert.equal(writeTarget(loaded, '', 'first:1'), null);
  assert.equal(writeTarget(undefined, 'first', 'first:1'), null);
});
