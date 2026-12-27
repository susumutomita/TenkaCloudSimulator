import assert from 'node:assert/strict';
import test from 'node:test';
import {batchAPI, parameters, unfinished} from '../src/m2-batch.mjs';
import {Pages} from '../src/panel.mjs';

const answer = body => ({ok: true, text: async () => JSON.stringify(body)});

test('deployment and job actions target the selected application and carry only the AWS request fields', async () => {
  const calls = [], signal = new AbortController().signal;
  const app = {applicationId: 'app1', status: 'Running', environmentId: 'env1', deployedVersion: {applicationVersion: 2}};
  const api = batchAPI(async (path, options) => {
    if (options.method === 'GET') {
      assert.equal(path, '/applications/app1');
      return answer(app);
    }
    assert.equal(options.method, 'POST');
    assert.equal(options.headers['X-Simulator-Service'], 'm2');
    assert.equal(options.headers['X-Simulator-Region'], 'us-east-1');
    assert.equal(options.headers['Content-Type'], 'application/json');
    assert.equal(options.signal, signal);
    calls.push([path, JSON.parse(options.body)]);
    return answer({});
  }, 'us-east-1', 'app1');
  assert.equal(await api.current(app, signal), true);
  for (const edit of [{applicationId: 'app2'}, {status: 'Stopped'}, {environmentId: 'env2'}, {deployedVersion: {applicationVersion: 1}}])
    assert.equal(await api.current({...app, ...edit}, signal), false);
  await api.deploy(2, 'env1', signal);
  await api.start(signal);
  await api.run('file.jcl', parameters('{"OUT":"RESULT"}'), signal);
  await api.cancel('job1', signal);
  await api.stop(signal);
  assert.deepEqual(calls, [
    ['/applications/app1/deployments', {applicationVersion: 2, environmentId: 'env1'}],
    ['/applications/app1/start', {}],
    ['/applications/app1/batch-job', {batchJobIdentifier: {fileBatchJobIdentifier: {fileName: 'file.jcl'}}, jobParams: {OUT: 'RESULT'}}],
    ['/applications/app1/batch-job-executions/job1/cancel', {}],
    ['/applications/app1/stop', {}],
  ]);
  assert.deepEqual(parameters('  '), {});
  for (const invalid of ['[]', 'null', 'false', '{"OUT":1}', '{']) assert.equal(parameters(invalid), null);
});

test('job definitions follow tokens, a late execution list is discarded and a denied write shows the service error', async () => {
  let resolve;
  const api = batchAPI(async (path, options) => {
    if (options.method === 'POST') return {ok: false, status: 403, text: async () => '{"message":"Access denied"}'};
    switch (path) {
      case '/applications/a/batch-job-definitions': return answer({batchJobDefinitions: [1], nextToken: 'a+b'});
      case '/applications/a/batch-job-definitions?nextToken=a%2Bb': return answer({batchJobDefinitions: [2]});
      case '/applications/a/batch-job-executions?maxResults=10': return new Promise(done => { resolve = done; });
      default: throw new Error(path);
    }
  }, 'us-west-2', 'a');
  assert.deepEqual((await api.files()).items, [1, 2]);
  await assert.rejects(api.start(), /Access denied/);
  const pages = new Pages(api.executions, () => assert.fail('late result'));
  const pending = pages.show(0, true);
  pages.dispose();
  resolve(answer({batchJobExecutions: [{status: 'Running'}]}));
  await pending;
  assert.equal(unfinished({status: 'Submitting'}), true);
  assert.equal(unfinished({status: 'Running'}), true);
  assert.equal(unfinished({status: 'Succeeded With Warning'}), false);
});
