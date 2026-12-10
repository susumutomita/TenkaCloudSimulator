import assert from 'node:assert/strict';
import {test} from 'node:test';
import {associationRows, consumptionFacts, limitLabel, lmAll, lmCall, lmPage, lmPageLimit, lmPageSize, lmRequest, pagerNext, pagerPrevious,
  pagerStart, panelReduce, panelStart, readSpecifications, specificationInput, specificationRows, updateSpecifications, usageRows} from '../src/license-associations.mjs';

// answering returns a fake fetch that serves each output in turn. A number is
// an HTTP status with an empty body; an object with __status fails with it.
function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const output = outputs.shift();
    if (typeof output === 'number') return {ok: output < 300, status: output, text: async () => ''};
    const status = output?.__status || 200;
    const body = {...output};
    delete body.__status;
    return {ok: status < 300, status, text: async () => JSON.stringify(body)};
  };
  return {request, calls};
}

const config = 'arn:aws:license-manager:us-east-1:000000000000:license-configuration:lic-0123456789abcdef0123456789abcdef';
const vm = 'arn:aws:ec2:us-east-1:000000000000:instance/i-0123456789abcdef0';

test('a request names the License Manager target, the Region and the service header', () => {
  const {path, options} = lmRequest('ListUsageForLicenseConfiguration', 'ap-northeast-1', {LicenseConfigurationArn: config});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'AWSLicenseManager.ListUsageForLicenseConfiguration');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.equal(options.headers['X-Simulator-Service'], 'license-manager');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.deepEqual(JSON.parse(options.body), {LicenseConfigurationArn: config});
});

test('an empty successful body is an empty output and a failure raises the service message', async () => {
  const {request} = answering(200, 204, {__status: 400, __type: 'LicenseUsageException', message: 'The license configuration enforces a hard limit of 2 licenses.'}, 500);
  assert.deepEqual(await lmCall(request, 'us-east-1', 'UpdateLicenseSpecificationsForResource', {}), {});
  assert.deepEqual(await lmCall(request, 'us-east-1', 'UpdateLicenseSpecificationsForResource', {}), {});
  await assert.rejects(lmCall(request, 'us-east-1', 'UpdateLicenseSpecificationsForResource', {}), /hard limit of 2/);
  await assert.rejects(lmCall(request, 'us-east-1', 'GetLicenseConfiguration', {}), /HTTP 500/);
});

test('the first page is tokenless and Next sends back exactly the token of the page before, twice', async () => {
  const {request, calls} = answering(
    {LicenseConfigurationAssociations: [{ResourceArn: 'a'}], NextToken: 't1'},
    {LicenseConfigurationAssociations: [{ResourceArn: 'b'}], NextToken: 't2'},
    {LicenseConfigurationAssociations: [{ResourceArn: 'c'}]});
  let pager = pagerStart();
  const read = () => lmPage(request, 'us-east-1', 'ListAssociationsForLicenseConfiguration', 'LicenseConfigurationAssociations',
    {LicenseConfigurationArn: config}, pager.tokens[pager.index]);
  let page = await read();
  assert.deepEqual(JSON.parse(calls[0].options.body), {LicenseConfigurationArn: config, MaxResults: lmPageSize});
  pager = pagerNext(pager, page.next);
  page = await read();
  assert.equal(JSON.parse(calls[1].options.body).NextToken, 't1');
  pager = pagerNext(pager, page.next);
  page = await read();
  assert.equal(JSON.parse(calls[2].options.body).NextToken, 't2');
  assert.equal(page.next, '');
  assert.equal(pagerNext(pager, page.next), pager);
  assert.deepEqual(pager, {tokens: ['', 't1', 't2'], index: 2});
  pager = pagerPrevious(pagerPrevious(pager));
  assert.deepEqual(pager, {tokens: ['', 't1', 't2'], index: 0});
  assert.equal(pagerPrevious(pager), pager);
  // Moving forward from an earlier page drops the tokens after it.
  assert.deepEqual(pagerNext(pager, 'other'), {tokens: ['', 'other'], index: 1});
});

test('a page without its list member or with an empty token is refused', async () => {
  const {request} = answering({}, {LicenseSpecifications: [], NextToken: ''});
  await assert.rejects(lmPage(request, 'us-east-1', 'ListLicenseSpecificationsForResource', 'LicenseSpecifications', {ResourceArn: vm}, ''), /Invalid/);
  await assert.rejects(lmPage(request, 'us-east-1', 'ListLicenseSpecificationsForResource', 'LicenseSpecifications', {ResourceArn: vm}, ''), /token/);
});

test('lmAll follows every NextToken and reports a list that never ends as truncated', async () => {
  const done = answering({LicenseSpecifications: [{LicenseConfigurationArn: 'x'}], NextToken: 'n'}, {LicenseSpecifications: [{LicenseConfigurationArn: 'y'}]});
  const all = await lmAll(done.request, 'us-east-1', 'ListLicenseSpecificationsForResource', 'LicenseSpecifications', {ResourceArn: vm});
  assert.deepEqual(all.items.map(item => item.LicenseConfigurationArn), ['x', 'y']);
  assert.equal(all.truncated, false);
  const endless = answering(...Array.from({length: lmPageLimit}, () => ({LicenseSpecifications: [], NextToken: 'more'})));
  const cut = await lmAll(endless.request, 'us-east-1', 'ListLicenseSpecificationsForResource', 'LicenseSpecifications', {ResourceArn: vm});
  assert.equal(cut.truncated, true);
  assert.equal(endless.calls.length, lmPageLimit);
});

test('association, usage and specification rows keep the wire facts', () => {
  const items = [{ResourceArn: vm, ResourceType: 'EC2_INSTANCE', ResourceOwnerId: '000000000000', AssociationTime: Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000, ConsumedLicenses: 1}];
  assert.deepEqual(associationRows(items), [{resource: vm, type: 'EC2_INSTANCE', owner: '000000000000', scope: '', time: '2026-11-06T12:00:00.123Z'}]);
  assert.equal(usageRows(items)[0].consumed, 1);
  assert.deepEqual(associationRows([{ResourceArn: 'ami', ResourceType: 'EC2_AMI', AmiAssociationScope: 'cross-account', AssociationTime: 0}])[0].scope, 'cross-account');
  assert.throws(() => associationRows([{ResourceArn: vm, ResourceType: 'EC2_INSTANCE', AssociationTime: '2026'}]), /Invalid/);
  assert.throws(() => associationRows([{ResourceArn: vm, ResourceType: 'LAPTOP', AssociationTime: 0}]), /Invalid/);
  assert.throws(() => usageRows([{ResourceArn: vm, ResourceType: 'EC2_INSTANCE', AssociationTime: 0}]), /usage/);
  assert.deepEqual(specificationRows([{LicenseConfigurationArn: config}]), [{configuration: config, scope: ''}]);
  assert.throws(() => specificationRows([{}]), /specification/);
});

test('consumption facts show the count, the limit and a soft limit that was exceeded', () => {
  const base = {LicenseConfigurationArn: config, Name: 'windows', LicenseCountingType: 'Instance', Status: 'AVAILABLE', ConsumedLicenses: 3};
  assert.deepEqual(consumptionFacts({...base, LicenseCount: 2}), {arn: config, name: 'windows', counting: 'Instance', status: 'AVAILABLE', consumed: 3, limit: 2, hard: false, exceeded: true});
  assert.equal(consumptionFacts({...base, LicenseCount: 5, LicenseCountHardLimit: true}).hard, true);
  assert.equal(consumptionFacts(base).limit, null);
  assert.equal(consumptionFacts(base).exceeded, false);
  assert.throws(() => consumptionFacts({LicenseConfigurationArn: config}), /Invalid/);
});

test('an association change names one configuration and the trimmed resource', () => {
  assert.deepEqual(specificationInput('add', ' ' + vm + ' ', config), {ResourceArn: vm, AddLicenseSpecifications: [{LicenseConfigurationArn: config}]});
  assert.deepEqual(specificationInput('remove', vm, config), {ResourceArn: vm, RemoveLicenseSpecifications: [{LicenseConfigurationArn: config}]});
});

test('a hard limit whose count was lowered below consumption is reported as over the hard limit, not as a soft limit', () => {
  const base = {LicenseConfigurationArn: config, ConsumedLicenses: 3};
  assert.equal(limitLabel(consumptionFacts({...base, LicenseCount: 2, LicenseCountHardLimit: true})), 'hard-exceeded');
  assert.equal(limitLabel(consumptionFacts({...base, LicenseCount: 2})), 'soft-exceeded');
  assert.equal(limitLabel(consumptionFacts({...base, LicenseCount: 5, LicenseCountHardLimit: true})), 'hard');
  assert.equal(limitLabel(consumptionFacts({...base, LicenseCount: 5})), 'soft');
  assert.equal(limitLabel(consumptionFacts(base)), 'none');
});

test('each panel section keeps its own error and a failed lookup clears the configurations it showed', () => {
  let state = panelReduce(panelStart, {type: 'specs', resource: vm, rows: [{configuration: config, scope: ''}], truncated: false});
  state = panelReduce(state, {type: 'failed', section: 'details', message: 'details failed'});
  state = panelReduce(state, {type: 'failed', section: 'write', message: 'write failed'});
  assert.deepEqual(state.errors, {list: '', details: 'details failed', write: 'write failed', lookup: ''});
  assert.equal(state.specs.resource, vm, 'a failure elsewhere keeps the lookup result');
  state = panelReduce(state, {type: 'failed', section: 'lookup', message: 'lookup failed'});
  assert.equal(state.specs, null);
  assert.equal(state.errors.details, 'details failed');
  assert.equal(state.errors.lookup, 'lookup failed');
  state = panelReduce(state, {type: 'cleared', section: 'details'});
  assert.equal(state.errors.details, '');
  assert.equal(state.errors.write, 'write failed');
});

test('a successful write clears only the write error, and the lookup table belongs to one resource', () => {
  const other = 'arn:aws:ec2:us-east-1::image/ami-0123456789abcdef0';
  let state = panelReduce(panelStart, {type: 'failed', section: 'lookup', message: 'lookup failed'});
  state = panelReduce(state, {type: 'failed', section: 'write', message: 'write failed'});
  state = panelReduce(state, {type: 'written', message: 'Associated'});
  assert.deepEqual(state.errors, {list: '', details: '', write: '', lookup: 'lookup failed'});
  assert.equal(state.notice, 'Associated');
  state = panelReduce(state, {type: 'specs', resource: vm, rows: [], truncated: false});
  assert.equal(state.errors.lookup, '');
  assert.equal(panelReduce(state, {type: 'resource', resource: ' ' + vm + ' '}).specs.resource, vm);
  assert.equal(panelReduce(state, {type: 'resource', resource: other}).specs, null, 'another resource never shows these configurations');
  assert.equal(panelReduce(state, {type: 'unknown'}), state);
  assert.equal(panelReduce(panelReduce(state, {type: 'failed', section: 'write', message: 'x'}), {type: 'failed', section: 'list', message: 'y'}).notice, '');
});

test('Associate and Disassociate write, then re-read the configurations of the trimmed resource for the lookup table', async () => {
  for (const mode of ['add', 'remove']) {
    const {request, calls} = answering(200, {LicenseSpecifications: mode === 'add' ? [{LicenseConfigurationArn: config}] : []});
    const actions = [];
    let written = 0;
    // The table showed the resource's configurations from before the write.
    let state = panelReduce(panelStart, {type: 'specs', resource: vm, rows: mode === 'add' ? [] : [{configuration: config, scope: ''}], truncated: false});
    await updateSpecifications({request, region: 'us-east-1', mode, resource: ' ' + vm + ' ', configuration: config,
      dispatch: action => { actions.push(action.type); state = panelReduce(state, action); }, notice: 'done', written: () => { written += 1; assert.equal(calls.length, 1); }});
    assert.deepEqual(calls.map(call => call.options.headers['X-Amz-Target']),
      ['AWSLicenseManager.UpdateLicenseSpecificationsForResource', 'AWSLicenseManager.ListLicenseSpecificationsForResource']);
    assert.deepEqual(JSON.parse(calls[0].options.body), specificationInput(mode, vm, config));
    assert.deepEqual(JSON.parse(calls[1].options.body), {ResourceArn: vm, MaxResults: lmPageSize});
    assert.deepEqual(actions, ['written', 'specs']);
    assert.equal(written, 1);
    assert.equal(state.notice, 'done');
    assert.deepEqual(state.specs, {resource: vm, rows: mode === 'add' ? [{configuration: config, scope: ''}] : [], truncated: false});
  }
});

test('a failed re-read after a write clears the old configurations, and a failed write reports nothing and reads nothing', async () => {
  const {request, calls} = answering(200, {__status: 500, message: 'storage'});
  let state = panelReduce(panelStart, {type: 'specs', resource: vm, rows: [], truncated: false});
  await updateSpecifications({request, region: 'us-east-1', mode: 'add', resource: vm, configuration: config, notice: 'Associated',
    dispatch: action => { state = panelReduce(state, action); }});
  assert.equal(calls.length, 2);
  assert.equal(state.notice, 'Associated');
  assert.equal(state.specs, null, 'the table from before the write is not shown');
  assert.equal(state.errors.lookup, 'storage');
  const refused = answering({__status: 400, message: 'The license configuration enforces a hard limit of 1 licenses.'});
  const actions = [];
  await assert.rejects(updateSpecifications({request: refused.request, region: 'us-east-1', mode: 'add', resource: vm, configuration: config, notice: 'Associated',
    dispatch: action => actions.push(action), written: () => assert.fail('no refresh after a failed write')}), /hard limit of 1/);
  assert.deepEqual(actions, []);
  assert.equal(refused.calls.length, 1);
  const lookup = answering({LicenseSpecifications: [{LicenseConfigurationArn: config, AmiAssociationScope: 'cross-account'}]});
  const found = [];
  await readSpecifications(lookup.request, 'us-east-1', vm, undefined, action => found.push(action));
  assert.deepEqual(found, [{type: 'specs', resource: vm, rows: [{configuration: config, scope: 'cross-account'}], truncated: false}]);
});
