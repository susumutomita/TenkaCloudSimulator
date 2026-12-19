import assert from 'node:assert/strict';
import test from 'node:test';
import {configCall, configOperations, configPages, configPanel, configTypes, createConfigModel, errorMessage, formatTime, readBody, resourceKey, ruleInput, setupInput} from '../src/config-recording.mjs';

// A fake request that records calls and answers from a script. An answer may
// be a promise, so a test decides the order in which responses arrive, and a
// request whose signal is aborted rejects like fetch does.
function fake(answers) {
  const calls = [];
  const request = async (path, init) => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    const input = JSON.parse(init.body);
    calls.push({path, operation, input, headers: init.headers, signal: init.signal});
    const answer = await answers[operation](input, calls.length);
    if (init.signal?.aborted) throw Object.assign(Error('The operation was aborted.'), {name: 'AbortError'});
    return {ok: answer.status === undefined || answer.status < 400, status: answer.status ?? 200, text: async () => answer.text ?? JSON.stringify(answer.body ?? {})};
  };
  return {request, calls};
}

function deferred() {
  let resolve;
  const promise = new Promise(done => {resolve = done;});
  return {promise, resolve};
}

const empty = {
  DescribeConfigurationRecorders: () => ({body: {ConfigurationRecorders: []}}),
  DescribeDeliveryChannels: () => ({body: {DeliveryChannels: []}}),
  ListDiscoveredResources: () => ({body: {resourceIdentifiers: []}}),
  DescribeConfigRules: () => ({body: {ConfigRules: []}}),
  DescribeComplianceByConfigRule: () => ({body: {ComplianceByConfigRules: []}}),
};

test('the panel needs the model and every operation it calls', () => {
  const service = {model: 'config', operations: [...configOperations, 'TagResource']};
  assert.equal(configPanel(service), true);
  for (const operation of configOperations) assert.equal(configPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(configPanel({...service, model: 'cloudtrail'}), false);
  assert.equal(configPanel(undefined), false);
  assert.equal(configTypes.length, 8);
});

test('a call is a JSON 1.1 target request for the selected Region, and an empty body is an empty answer', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.deepEqual(readBody('<html>'), {unreadable: true});
  assert.equal(errorMessage(400, readBody('{"__type":"X","message":"No."}')), 'No.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  for (const answer of [{status: 200, text: ''}, {status: 204, text: ''}]) {
    const {request, calls} = fake({StartConfigurationRecorder: () => answer});
    assert.deepEqual(await configCall(request, 'ap-northeast-1', 'StartConfigurationRecorder', {ConfigurationRecorderName: 'default'}), {});
    assert.equal(calls[0].headers['X-Amz-Target'], 'StarlingDoveService.StartConfigurationRecorder');
    assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
    assert.equal(calls[0].headers['X-Simulator-Service'], 'config');
    assert.equal(calls[0].headers['Content-Type'], 'application/x-amz-json-1.1');
    assert.deepEqual(calls[0].input, {ConfigurationRecorderName: 'default'});
  }
  await assert.rejects(configCall(fake({PutConfigRule: () => ({status: 400, body: {message: 'Refused.'}})}).request, 'us-east-1', 'PutConfigRule', {}), /Refused\./);
  await assert.rejects(configCall(fake({PutConfigRule: () => ({status: 200, text: '<html>'})}).request, 'us-east-1', 'PutConfigRule', {}), /HTTP 200/);
});

test('a list follows every continuation token under the name the operation uses', async () => {
  for (const token of ['nextToken', 'NextToken']) {
    const pages = {first: ['a', 'b'], t1: ['c'], t2: []};
    const {request, calls} = fake({ListDiscoveredResources: input => {
      const key = input[token] ?? 'first';
      const next = {first: 't1', t1: 't2'}[key];
      return {body: {resourceIdentifiers: pages[key].map(resourceId => ({resourceId})), ...(next && {[token]: next})}};
    }});
    const items = await configPages(request, 'us-east-1', 'ListDiscoveredResources', {resourceType: 'T'}, 'resourceIdentifiers', token);
    assert.deepEqual(items.map(item => item.resourceId), ['a', 'b', 'c']);
    assert.deepEqual(calls.map(call => call.input[token]), [undefined, 't1', 't2']);
    assert.ok(calls.every(call => call.input.resourceType === 'T'));
  }
  await assert.rejects(configPages(fake({DescribeConfigRules: () => ({body: {}})}).request, 'us-east-1', 'DescribeConfigRules', {}, 'ConfigRules', 'NextToken'), /Unexpected DescribeConfigRules response/);
  await assert.rejects(configPages(fake({DescribeConfigRules: () => ({body: {ConfigRules: [], NextToken: 'again'}})}).request, 'us-east-1', 'DescribeConfigRules', {}, 'ConfigRules', 'NextToken'), /did not finish/);
});

test('inputs are built only from valid form values, and timestamps are epoch seconds', () => {
  assert.deepEqual(ruleInput(' cost ', 'CostCenter', ''), {ConfigRule: {ConfigRuleName: 'cost', Source: {Owner: 'AWS', SourceIdentifier: 'REQUIRED_TAGS'}, InputParameters: '{"tag1Key":"CostCenter"}'}});
  assert.equal(ruleInput('cost', 'Cost "Center"', '42, 43').ConfigRule.InputParameters, JSON.stringify({tag1Key: 'Cost "Center"', tag1Value: '42, 43'}));
  assert.throws(() => ruleInput('', 'k', ''), /rule name/);
  assert.throws(() => ruleInput('x'.repeat(129), 'k', ''), /rule name/);
  assert.throws(() => ruleInput('cost', '', ''), /tag key/);
  assert.throws(() => ruleInput('cost', 'k'.repeat(1020), ''), /1024/);
  assert.deepEqual(setupInput(' arn:aws:iam::000000000000:role/r ', ' logs '), {recorder: {ConfigurationRecorder: {roleARN: 'arn:aws:iam::000000000000:role/r'}}, channel: {DeliveryChannel: {s3BucketName: 'logs'}}});
  assert.throws(() => setupInput('', 'logs'), /role/);
  assert.throws(() => setupInput('arn', ' '), /bucket/);
  assert.equal(formatTime(Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000), '2026-11-06T12:00:00.123Z');
  assert.equal(formatTime(undefined), '');
  assert.equal(formatTime('2026'), '');
  assert.notEqual(resourceKey('A', {resourceId: 'x'}), resourceKey('B', {resourceId: 'x'}));
});

test('the model loads the recorder with its status, every page of resources and the rules with their compliance', async () => {
  const {request, calls} = fake({
    DescribeConfigurationRecorders: () => ({body: {ConfigurationRecorders: [{name: 'default', roleARN: 'arn:r'}]}}),
    DescribeConfigurationRecorderStatus: () => ({body: {ConfigurationRecordersStatus: [{name: 'default', recording: true, lastStatus: 'Success'}]}}),
    DescribeDeliveryChannels: () => ({body: {DeliveryChannels: [{name: 'default', s3BucketName: 'logs'}]}}),
    ListDiscoveredResources: input => input.nextToken ? {body: {resourceIdentifiers: [{resourceId: 'b'}]}} : {body: {resourceIdentifiers: [{resourceId: 'a'}], nextToken: 'more'}},
    DescribeConfigRules: input => input.NextToken ? {body: {ConfigRules: [{ConfigRuleName: 'two', ConfigRuleId: 'config-rule-2'}]}}
      : {body: {ConfigRules: [{ConfigRuleName: 'one', ConfigRuleId: 'config-rule-1', InputParameters: '{"tag1Key":"a"}'}], NextToken: 'more'}},
    DescribeComplianceByConfigRule: () => ({body: {ComplianceByConfigRules: [{ConfigRuleName: 'one', Compliance: {ComplianceType: 'NON_COMPLIANT'}}]}}),
  });
  let changes = 0;
  const model = createConfigModel({request, region: 'us-east-1', onChange: () => {changes++;}});
  await model.start();
  assert.deepEqual(model.state.recorder, {loading: false, error: null, value: {name: 'default', roleARN: 'arn:r', recording: true, lastStatus: 'Success'}, channel: {name: 'default', s3BucketName: 'logs'}});
  assert.deepEqual(model.state.resources.items.map(item => item.resourceId), ['a', 'b']);
  assert.deepEqual(model.state.rules.items, [{name: 'one', id: 'config-rule-1', parameters: '{"tag1Key":"a"}', compliance: 'NON_COMPLIANT'}, {name: 'two', id: 'config-rule-2', parameters: '', compliance: ''}]);
  const listed = calls.filter(call => call.operation === 'ListDiscoveredResources');
  assert.deepEqual(listed.map(call => call.input), [{resourceType: configTypes[0], includeDeletedResources: true}, {resourceType: configTypes[0], includeDeletedResources: true, nextToken: 'more'}]);
  assert.ok(changes > 0);
  // Without a recorder no status is requested and the panel offers the setup form.
  const none = fake(empty);
  const fresh = createConfigModel({request: none.request, region: 'us-east-1'});
  await fresh.start();
  assert.deepEqual(fresh.state.recorder, {loading: false, error: null, value: null, channel: null});
  assert.equal(none.calls.some(call => call.operation === 'DescribeConfigurationRecorderStatus'), false);
});

test('every section keeps its own error, and a later success elsewhere does not hide it', async () => {
  const {request} = fake({...empty,
    DescribeConfigRules: () => ({status: 403, body: {message: 'Rules denied.'}}),
    ListDiscoveredResources: () => ({status: 500, body: {message: 'Resources failed.'}}),
    DescribeConfigurationRecorders: () => ({body: {ConfigurationRecorders: [{name: 'default'}]}}),
    DescribeConfigurationRecorderStatus: () => ({body: {ConfigurationRecordersStatus: [{name: 'default', recording: false}]}}),
    DescribeDeliveryChannels: () => ({body: {DeliveryChannels: [{name: 'default', s3BucketName: 'b'}]}}),
    StartConfigurationRecorder: () => ({status: 200, text: ''}),
    PutConfigRule: () => ({status: 400, body: {message: 'Rule refused.'}}),
  });
  const model = createConfigModel({request, region: 'us-east-1'});
  await model.start();
  assert.equal(model.state.rules.error, 'Rules denied.');
  assert.equal(model.state.resources.error, 'Resources failed.');
  assert.equal(model.state.recorder.error, null);
  // A successful write reports in the action section; the two failed
  // sections reload, fail again and still say so.
  assert.equal(await model.setRecording('default', true, 'Started'), true);
  assert.deepEqual(model.state.action, {busy: false, error: null, notice: 'Started'});
  assert.equal(model.state.rules.error, 'Rules denied.');
  assert.equal(model.state.resources.error, 'Resources failed.');
  // A refused write reports its own error and leaves the section errors alone.
  assert.equal(await model.putRule('cost', 'CostCenter', '', 'Saved'), false);
  assert.deepEqual(model.state.action, {busy: false, error: 'Rule refused.', notice: null});
  assert.equal(model.state.rules.error, 'Rules denied.');
  // An invalid form value is refused before any request.
  assert.equal(await model.putRule('', 'CostCenter', '', 'Saved'), false);
  assert.match(model.state.action.error, /rule name/);
});

test('a selection change aborts the previous history load and never shows its answer', async () => {
  const first = deferred(), second = deferred();
  const {request, calls} = fake({...empty,
    ListDiscoveredResources: () => ({body: {resourceIdentifiers: [{resourceId: 'old'}, {resourceId: 'new'}]}}),
    GetResourceConfigHistory: input => (input.resourceId === 'old' ? first : second).promise,
  });
  const model = createConfigModel({request, region: 'us-east-1'});
  await model.start();
  const loadingOld = model.selectResource({resourceId: 'old'});
  assert.equal(model.state.history.key, resourceKey(configTypes[0], {resourceId: 'old'}));
  const loadingNew = model.selectResource({resourceId: 'new'});
  // The previous selection's request is aborted and its detail is cleared at once.
  assert.equal(calls.find(call => call.input.resourceId === 'old').signal.aborted, true);
  assert.deepEqual(model.state.history.items, []);
  assert.equal(model.state.history.resource.resourceId, 'new');
  // The new selection answers first, the old one last.
  second.resolve({body: {configurationItems: [{configurationStateId: '2', configurationItemStatus: 'OK'}]}});
  await loadingNew;
  first.resolve({body: {configurationItems: [{configurationStateId: '1', configurationItemStatus: 'ResourceDiscovered'}]}});
  await loadingOld;
  assert.deepEqual(model.state.history.items.map(item => item.configurationStateId), ['2']);
  assert.equal(model.state.history.key, resourceKey(configTypes[0], {resourceId: 'new'}));
  assert.equal(model.state.history.error, null);
  assert.equal(model.state.history.loading, false);
});

test('an old selection that fails last does not report its error on the new selection', async () => {
  const first = deferred();
  const {request} = fake({...empty,
    GetResourceConfigHistory: input => input.resourceId === 'old' ? first.promise : {body: {configurationItems: [{configurationStateId: '9'}]}},
  });
  const model = createConfigModel({request, region: 'us-east-1'});
  const loadingOld = model.selectResource({resourceId: 'old'});
  await model.selectResource({resourceId: 'new'});
  first.resolve({status: 500, body: {message: 'Old failed.'}});
  await loadingOld;
  assert.equal(model.state.history.error, null);
  assert.deepEqual(model.state.history.items.map(item => item.configurationStateId), ['9']);
});

test('changing the resource type clears the selected resource and drops its pending history', async () => {
  const pending = deferred(), slowList = deferred();
  const {request, calls} = fake({...empty,
    ListDiscoveredResources: input => input.resourceType === configTypes[0] ? {body: {resourceIdentifiers: [{resourceId: 'cert'}]}} : slowList.promise,
    GetResourceConfigHistory: () => pending.promise,
  });
  const model = createConfigModel({request, region: 'us-east-1'});
  await model.start();
  const history = model.selectResource({resourceId: 'cert'});
  const list = model.selectType(configTypes[1]);
  assert.deepEqual(model.state.history, {key: null, resource: null, loading: false, error: null, items: []});
  assert.deepEqual(model.state.resources.items, []);
  assert.equal(model.state.resources.type, configTypes[1]);
  assert.equal(calls.find(call => call.operation === 'GetResourceConfigHistory').signal.aborted, true);
  // The history of the previous type answers after the type changed.
  pending.resolve({body: {configurationItems: [{configurationStateId: '1'}]}});
  await history;
  assert.deepEqual(model.state.history.items, []);
  assert.equal(model.state.history.key, null);
  // Switching back while the second list is pending shows the first type's list, not the late answer.
  const back = model.selectType(configTypes[0]);
  slowList.resolve({body: {resourceIdentifiers: [{resourceId: 'late-workgroup'}]}});
  await Promise.all([list, back]);
  assert.equal(model.state.resources.type, configTypes[0]);
  assert.deepEqual(model.state.resources.items.map(item => item.resourceId), ['cert']);
  await model.selectType('AWS::Not::Recorded');
  assert.equal(model.state.resources.type, configTypes[0]);
  await model.selectResource(undefined);
  assert.equal(model.state.history.key, null);
});

test('rule details follow the selected rule, and deleting uses the rule named at the click', async () => {
  const slow = deferred();
  let rules = ['one', 'two'];
  const {request, calls} = fake({...empty,
    DescribeConfigRules: () => ({body: {ConfigRules: rules.map(ConfigRuleName => ({ConfigRuleName}))}}),
    GetComplianceDetailsByConfigRule: input => input.ConfigRuleName === 'one' ? slow.promise
      : input.NextToken ? {body: {EvaluationResults: [{ComplianceType: 'COMPLIANT'}]}} : {body: {EvaluationResults: [{ComplianceType: 'NON_COMPLIANT'}], NextToken: 'more'}},
    DeleteConfigRule: input => {rules = rules.filter(name => name !== input.ConfigRuleName); return {status: 200, text: ''};},
  });
  const model = createConfigModel({request, region: 'us-east-1'});
  await model.start();
  const one = model.selectRule('one');
  const two = model.selectRule('two');
  assert.equal(calls.find(call => call.input.ConfigRuleName === 'one').signal.aborted, true);
  await two;
  slow.resolve({body: {EvaluationResults: [{ComplianceType: 'OLD'}]}});
  await one;
  assert.equal(model.state.details.rule, 'two');
  assert.deepEqual(model.state.details.items.map(item => item.ComplianceType), ['NON_COMPLIANT', 'COMPLIANT']);
  // Deleting another rule keeps the selected rule's details.
  assert.equal(await model.deleteRule('one', 'Deleted'), true);
  assert.deepEqual(calls.filter(call => call.operation === 'DeleteConfigRule').map(call => call.input), [{ConfigRuleName: 'one'}]);
  assert.equal(model.state.details.rule, 'two');
  assert.deepEqual(model.state.rules.items.map(rule => rule.name), ['two']);
  // Deleting the selected rule clears its details. The empty 200 body is a success.
  assert.equal(await model.deleteRule('two', 'Deleted'), true);
  assert.deepEqual(model.state.details, {rule: null, loading: false, error: null, items: []});
  assert.deepEqual(model.state.rules.items, []);
  assert.equal(model.state.action.notice, 'Deleted');
  await model.selectRule(undefined);
  assert.equal(model.state.details.rule, null);
});

test('setting up sends the recorder, the channel and the start in order, one write at a time', async () => {
  const gate = deferred();
  const {request, calls} = fake({...empty,
    PutConfigurationRecorder: () => gate.promise,
    PutDeliveryChannel: () => ({status: 200, text: ''}),
    StartConfigurationRecorder: () => ({status: 204, text: ''}),
    StopConfigurationRecorder: () => ({status: 200, text: ''}),
  });
  const model = createConfigModel({request, region: 'us-east-1'});
  const first = model.setUp('arn:aws:iam::000000000000:role/r', 'logs', 'Started');
  assert.equal(model.state.action.busy, true);
  // A second write while one is running is not sent.
  assert.equal(await model.setRecording('default', false, 'Stopped'), false);
  gate.resolve({status: 200, text: ''});
  assert.equal(await first, true);
  const writes = calls.filter(call => ['PutConfigurationRecorder', 'PutDeliveryChannel', 'StartConfigurationRecorder', 'StopConfigurationRecorder'].includes(call.operation));
  assert.deepEqual(writes.map(call => [call.operation, call.input]), [
    ['PutConfigurationRecorder', {ConfigurationRecorder: {roleARN: 'arn:aws:iam::000000000000:role/r'}}],
    ['PutDeliveryChannel', {DeliveryChannel: {s3BucketName: 'logs'}}],
    ['StartConfigurationRecorder', {ConfigurationRecorderName: 'default'}]]);
  assert.equal(model.state.action.notice, 'Started');
  assert.equal(await model.setRecording('default', false, 'Stopped'), true);
  assert.deepEqual(calls.filter(call => call.operation === 'StopConfigurationRecorder').map(call => call.input), [{ConfigurationRecorderName: 'default'}]);
  // After dispose nothing is reported and running requests are aborted.
  const late = deferred();
  const disposed = fake({...empty, DescribeConfigRules: () => late.promise});
  let reported = 0;
  const gone = createConfigModel({request: disposed.request, region: 'us-east-1', onChange: () => {reported++;}});
  const loading = gone.loadRules();
  gone.dispose();
  const before = reported;
  late.resolve({body: {ConfigRules: []}});
  await loading;
  assert.equal(reported, before);
  assert.equal(disposed.calls[0].signal.aborted, true);
});
