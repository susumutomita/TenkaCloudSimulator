import test from 'node:test';
import assert from 'node:assert/strict';
import {controlListPath, controlOptions, enableInput, enabledRows, hasNext, loadAllControls, operationRows, pageRequest, parseBody, sectionGate, statusType, storeNextToken} from '../src/control-tower.mjs';

const OU = 'arn:aws:organizations::000000000000:ou/o-0123456789ab/ou-abcdef-0123456789';
const CONTROL = 'arn:aws:controlcatalog:::control/synthetic1';

test('an empty success body such as a 204 is an empty object and a JSON body is parsed', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"arn":"x"}'), {arn: 'x'});
});

test('the first enabled-control page is tokenless and each token is kept at the next page index through two Next steps', () => {
  let tokens = [];
  assert.deepEqual(pageRequest(tokens, 0, 10), {maxResults: 10});
  tokens = storeNextToken(tokens, 0, 'aaa');
  assert.equal(hasNext(tokens, 0), true);
  assert.deepEqual(pageRequest(tokens, 1, 10), {maxResults: 10, nextToken: 'aaa'});
  tokens = storeNextToken(tokens, 1, 'bbb');
  assert.deepEqual(pageRequest(tokens, 2, 10), {maxResults: 10, nextToken: 'bbb'});
  tokens = storeNextToken(tokens, 2, undefined);
  assert.equal(hasNext(tokens, 2), false);
  assert.deepEqual(pageRequest(tokens, 1, 10), {maxResults: 10, nextToken: 'aaa'});
});

test('the control list follows every NextToken of ListControls in the query string', async () => {
  const paths = [];
  const pages = {'/list-controls': {Controls: [{Arn: 'a', Name: 'A'}], NextToken: 't 1'},
    '/list-controls?nextToken=t%201': {Controls: [{Arn: 'b', Name: 'B'}], NextToken: 't2'},
    '/list-controls?nextToken=t2': {Controls: [{Arn: 'c', Name: 'C'}]}};
  const controls = await loadAllControls(async path => { paths.push(path); return pages[path]; });
  assert.deepEqual(paths, ['/list-controls', '/list-controls?nextToken=t%201', '/list-controls?nextToken=t2']);
  assert.deepEqual(controlOptions(controls).map(o => o.value), ['a', 'b', 'c']);
  assert.equal(controlListPath(''), '/list-controls');
  await assert.rejects(loadAllControls(async () => ({Controls: [], NextToken: 'again'}), 3));
  assert.deepEqual(await loadAllControls(async () => ({})), []);
});

test('an enable needs a control, an OU ARN and parameters given as a JSON object', () => {
  assert.deepEqual(enableInput({control: CONTROL, target: ' ' + OU + ' '}), {input: {controlIdentifier: CONTROL, targetIdentifier: OU}});
  assert.equal(enableInput({target: OU}).error, 'control');
  for (const bad of ['', 'ou-abcdef-0123456789', OU.replace(':ou/', ':root/'), OU.replace('000000000000', '0'), OU + '/x']) {
    assert.equal(enableInput({control: CONTROL, target: bad}).error, 'target', bad);
  }
  assert.deepEqual(enableInput({control: CONTROL, target: OU, parameters: '{"AllowedRegions":["us-east-1"],"Flag":true}'}).input.parameters,
    [{key: 'AllowedRegions', value: ['us-east-1']}, {key: 'Flag', value: true}]);
  assert.equal(enableInput({control: CONTROL, target: OU, parameters: '{}'}).input.parameters, undefined);
  for (const bad of ['[1]', '"x"', 'null', '{', '3']) assert.equal(enableInput({control: CONTROL, target: OU, parameters: bad}).error, 'parameters', bad);
});

test('rows show the recorded status, the unknown drift and the operation fields', () => {
  assert.deepEqual(enabledRows({enabledControls: [{arn: 'e', controlIdentifier: CONTROL, targetIdentifier: OU,
    statusSummary: {status: 'SUCCEEDED', lastOperationIdentifier: 'op'}, driftStatusSummary: {driftStatus: 'UNKNOWN'}}]}),
  [{arn: 'e', control: CONTROL, target: OU, status: 'SUCCEEDED', drift: 'UNKNOWN', lastOperation: 'op'}]);
  assert.deepEqual(enabledRows({}), []);
  assert.deepEqual(operationRows({controlOperations: [{operationIdentifier: 'op', operationType: 'ENABLE_CONTROL', status: 'SUCCEEDED',
    controlIdentifier: CONTROL, targetIdentifier: OU, enabledControlIdentifier: 'e', startTime: '2026-11-06T12:00:00.123Z'}]}),
  [{id: 'op', type: 'ENABLE_CONTROL', status: 'SUCCEEDED', control: CONTROL, target: OU, enabled: 'e', at: '2026-11-06T12:00:00.123Z'}]);
  assert.equal(statusType('SUCCEEDED'), 'success');
  assert.equal(statusType('FAILED'), 'error');
  assert.equal(statusType('other'), 'info');
});

test('a slower earlier request of a section never overwrites the later one, and sections are independent', async () => {
  const list = sectionGate();
  const ops = sectionGate();
  let shown = null;
  const load = async (gate, id, value, delay) => {
    await new Promise(resolve => setTimeout(resolve, delay));
    if (gate.isCurrent(id)) shown = value;
  };
  const first = list.begin();
  const second = list.begin();
  const opsID = ops.begin();
  await Promise.all([load(list, first, 'page 0', 20), load(list, second, 'page 1', 1)]);
  assert.equal(shown, 'page 1');
  assert.equal(ops.isCurrent(opsID), true);
});
