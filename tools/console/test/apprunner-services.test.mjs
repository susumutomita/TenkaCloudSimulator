import assert from 'node:assert/strict';
import test from 'node:test';
import {appRunnerActions, appRunnerCall, appRunnerCreateInput, appRunnerImageType, appRunnerOperationRows, appRunnerPages, appRunnerRequest, appRunnerRows, appRunnerTime} from '../src/apprunner-services.mjs';

const arn = n => 'arn:aws:apprunner:us-east-1:000000000000:service/web-' + n + '/' + String(n).repeat(32).slice(0, 32);
const fake = pages => {
  const calls = [];
  const request = async (path, options) => {
    const body = JSON.parse(options.body); calls.push({path, options, body});
    const page = pages[calls.length - 1];
    return {ok: page.ok !== false, status: page.status || 200, text: async () => page.text ?? JSON.stringify(page.body)};
  };
  return {request, calls};
};

test('requests use the AppRunner target and refuse other operations', () => {
  const {path, options} = appRunnerRequest('us-east-1', 'ListServices', {});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'AppRunner.ListServices');
  assert.equal(options.headers['X-Simulator-Region'], 'us-east-1');
  assert.throws(() => appRunnerRequest('us-east-1', 'CreateVpcIngressConnection', {}), /Unknown/);
});

test('a created service is an image source; private ECR needs an access role and a port is bounded', () => {
  assert.equal(appRunnerImageType('public.ecr.aws/x/y:1'), 'ECR_PUBLIC');
  assert.deepEqual(appRunnerCreateInput({name: ' web ', image: 'public.ecr.aws/x/y:1', port: '3000', startCommand: ' python3 -c "serve()" '}),
    {ServiceName: 'web', SourceConfiguration: {ImageRepository: {ImageIdentifier: 'public.ecr.aws/x/y:1', ImageRepositoryType: 'ECR_PUBLIC', ImageConfiguration: {Port: '3000', StartCommand: 'python3 -c "serve()"'}}}});
  assert.throws(() => appRunnerCreateInput({name: 'web', image: '123456789012.dkr.ecr.us-east-1.amazonaws.com/a:1'}), /access role/);
  const input = appRunnerCreateInput({name: 'web', image: '123456789012.dkr.ecr.us-east-1.amazonaws.com/a:1', accessRole: 'arn:aws:iam::123456789012:role/r'});
  assert.equal(input.SourceConfiguration.AuthenticationConfiguration.AccessRoleArn, 'arn:aws:iam::123456789012:role/r');
  assert.throws(() => appRunnerCreateInput({name: 'web', image: 'public.ecr.aws/x/y', port: '70000'}), /port/);
  assert.throws(() => appRunnerCreateInput({name: '', image: 'public.ecr.aws/x/y'}), /name/);
  assert.throws(() => appRunnerCreateInput({name: 'web', image: ' '}), /image/);
});

test('actions follow the documented statuses', () => {
  assert.deepEqual(appRunnerActions('RUNNING'), {pause: true, resume: false, deploy: true, delete: true});
  assert.deepEqual(appRunnerActions('PAUSED'), {pause: false, resume: true, deploy: false, delete: true});
  assert.deepEqual(appRunnerActions('CREATE_FAILED'), {pause: false, resume: false, deploy: false, delete: true});
  for (const status of ['OPERATION_IN_PROGRESS', 'DELETED', '']) assert.deepEqual(appRunnerActions(status), {pause: false, resume: false, deploy: false, delete: false});
});

test('rows validate their shape and convert epoch seconds', () => {
  assert.equal(appRunnerTime(1793966400.5), '2026-11-06T12:00:00.500Z');
  assert.equal(appRunnerTime(undefined), '');
  assert.deepEqual(appRunnerRows({ServiceSummaryList: [{ServiceArn: arn(1), ServiceName: 'web-1', Status: 'RUNNING', ServiceUrl: 'u', CreatedAt: 1793966400}]}),
    [{arn: arn(1), name: 'web-1', status: 'RUNNING', url: 'u', created: '2026-11-06T12:00:00.000Z'}]);
  assert.throws(() => appRunnerRows({}), /Invalid service list/);
  assert.throws(() => appRunnerRows({ServiceSummaryList: [{ServiceArn: 'x', Status: 'RUNNING'}]}), /Invalid service entry/);
  assert.throws(() => appRunnerRows({ServiceSummaryList: [{ServiceArn: arn(1), Status: 'WRONG'}]}), /Invalid service entry/);
  assert.equal(appRunnerOperationRows({OperationSummaryList: [{Id: 'i', Type: 'CREATE_SERVICE', Status: 'SUCCEEDED', StartedAt: 1, EndedAt: 4}]})[0].ended, '1970-01-01T00:00:04.000Z');
  assert.throws(() => appRunnerOperationRows({}), /Invalid operation list/);
});

test('every page of a list is read by following NextToken, and an empty body is an empty answer', async () => {
  const page = (n, token) => ({body: {ServiceSummaryList: [{ServiceArn: arn(n), ServiceName: 'web-' + n, Status: 'RUNNING'}], ...(token ? {NextToken: token} : {})}});
  const {request, calls} = fake([page(1, 'a'), page(2, 'b'), page(3)]);
  const result = await appRunnerPages(request, 'us-east-1', 'ListServices', {}, appRunnerRows);
  assert.deepEqual(result.rows.map(row => row.name), ['web-1', 'web-2', 'web-3']);
  assert.equal(result.truncated, false);
  assert.deepEqual(calls.map(call => call.body.NextToken), [undefined, 'a', 'b']);
  assert.deepEqual(await appRunnerCall(fake([{status: 204, text: ''}]).request, 'us-east-1', 'PauseService', {ServiceArn: arn(1)}), {});
});

test('a repeated token, a truncated list and a refusal are reported', async () => {
  const loop = {body: {ServiceSummaryList: [], NextToken: 'same'}};
  await assert.rejects(appRunnerPages(fake([loop, loop]).request, 'us-east-1', 'ListServices', {}, appRunnerRows), /Repeated page token/);
  const long = Array.from({length: 3}, (_, n) => ({body: {ServiceSummaryList: [], NextToken: 't' + n}}));
  assert.equal((await appRunnerPages(fake(long).request, 'us-east-1', 'ListServices', {}, appRunnerRows, undefined, 3)).truncated, true);
  await assert.rejects(appRunnerCall(fake([{ok: false, status: 400, body: {__type: 'InvalidStateException', Message: 'Cannot pause.'}}]).request, 'us-east-1', 'PauseService', {}), /Cannot pause/);
  await assert.rejects(appRunnerCall(fake([{ok: false, status: 502, text: ''}]).request, 'us-east-1', 'PauseService', {}), /HTTP 502/);
});
