import assert from 'node:assert/strict';
import {test} from 'node:test';
import fs from 'node:fs';
import {attachmentRows, coreRows, cwanAll, cwanCall, cwanErrorMessages, cwanErrorState, cwanKeep, cwanLoadList, cwanPageLimit, cwanRequest,
  routeRows, segmentEdges, versionRows} from '../src/cloud-wan.mjs';

const core = 'core-network-0123456789abcdef0';
const global = 'global-network-0123456789abcdef0';
const attachment = 'attachment-0123456789abcdef0';

function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const output = outputs.shift();
    if (output?.status) return {ok: false, status: output.status, text: async () => JSON.stringify(output.body)};
    return {ok: true, status: 200, text: async () => JSON.stringify(output ?? {})};
  };
  return {request, calls};
}

test('a request names the Network Manager service, the Region, the path and the query', () => {
  const {path, options} = cwanRequest('GET', '/attachments', 'us-east-1', {coreNetworkId: core, nextToken: ''});
  assert.equal(path, '/attachments?coreNetworkId=' + core);
  assert.equal(options.method, 'GET');
  assert.equal(options.headers['X-Simulator-Service'], 'networkmanager');
  assert.equal(options.headers['X-Simulator-Region'], 'us-east-1');
  assert.equal(options.body, undefined);
  const post = cwanRequest('POST', '/global-networks/g/network-routes', 'us-east-1', {}, {RouteTableIdentifier: {}});
  assert.equal(post.options.headers['Content-Type'], 'application/json');
  assert.deepEqual(JSON.parse(post.options.body), {RouteTableIdentifier: {}});
});

test('cwanAll keeps the first page tokenless and sends each NextToken as nextToken', async () => {
  const {request, calls} = answering({CoreNetworks: [{CoreNetworkId: 'a'}], NextToken: 't 1'}, {CoreNetworks: [{CoreNetworkId: 'b'}]});
  const result = await cwanAll(request, 'us-east-1', '/core-networks', 'CoreNetworks', {}, undefined);
  assert.deepEqual(result.items.map(item => item.CoreNetworkId), ['a', 'b']);
  assert.equal(result.truncated, false);
  assert.deepEqual(calls.map(call => call.path), ['/core-networks', '/core-networks?nextToken=t+1']);
});

test('a list that never stops sending tokens is reported as truncated', async () => {
  const pages = Array.from({length: cwanPageLimit}, () => ({Attachments: [], NextToken: 'more'}));
  const {request, calls} = answering(...pages);
  const result = await cwanAll(request, 'us-east-1', '/attachments', 'Attachments', {}, undefined);
  assert.equal(result.truncated, true);
  assert.equal(calls.length, cwanPageLimit);
});

test('an error carries the service message and a list without its member is refused', async () => {
  const {request} = answering({status: 409, body: {Message: 'still has attachments'}}, {status: 500, body: null}, {CoreNetworks: 'x'});
  await assert.rejects(cwanCall(request, 'us-east-1', 'DELETE', '/core-networks/' + core, {}), /still has attachments/);
  await assert.rejects(cwanCall(request, 'us-east-1', 'GET', '/core-networks', {}), /HTTP 500/);
  await assert.rejects(cwanAll(request, 'us-east-1', '/core-networks', 'CoreNetworks', {}), /CoreNetworks is missing/);
});

test('rows show what the API returned and refuse other shapes', () => {
  assert.deepEqual(coreRows([{CoreNetworkId: core, GlobalNetworkId: global, State: 'AVAILABLE'}]),
    [{id: core, global, state: 'AVAILABLE', description: ''}]);
  assert.deepEqual(versionRows([{PolicyVersionId: 2, Alias: 'LATEST', ChangeSetState: 'READY_TO_EXECUTE'}]),
    [{id: 2, alias: 'LATEST', state: 'READY_TO_EXECUTE', description: ''}]);
  assert.deepEqual(attachmentRows([{AttachmentId: attachment, CoreNetworkId: core, AttachmentType: 'VPC', State: 'AVAILABLE', EdgeLocation: 'us-east-1',
    SegmentName: 'prod', ResourceArn: 'arn:aws:ec2:us-east-1:000000000000:vpc/vpc-1'}], core),
    [{id: attachment, type: 'VPC', state: 'AVAILABLE', edge: 'us-east-1', segment: 'prod', resource: 'arn:aws:ec2:us-east-1:000000000000:vpc/vpc-1'}]);
  assert.throws(() => coreRows([{CoreNetworkId: 'x', GlobalNetworkId: global}]), /Invalid core network/);
  assert.throws(() => versionRows([{PolicyVersionId: '1'}]), /Invalid policy version/);
  // An attachment of another core network is never shown under this one.
  assert.throws(() => attachmentRows([{AttachmentId: attachment, CoreNetworkId: 'core-network-00000000000000000'}], core), /Invalid attachment/);
  assert.deepEqual(segmentEdges({Segments: [{Name: 'prod', EdgeLocations: ['us-east-1', 'ap-northeast-1']}, {Name: 'dev'}, {EdgeLocations: ['x']}]}).map(p => p.value),
    ['prod@us-east-1', 'prod@ap-northeast-1']);
  assert.deepEqual(segmentEdges(null), []);
  assert.deepEqual(routeRows({NetworkRoutes: [{DestinationCidrBlock: '10.1.0.0/16', Type: 'PROPAGATED', State: 'ACTIVE',
    Destinations: [{ResourceId: 'vpc-1', EdgeLocation: 'us-east-1'}]}, {DestinationCidrBlock: '192.0.2.0/24', Type: 'STATIC', State: 'BLACKHOLE'}]}),
    [{key: 0, cidr: '10.1.0.0/16', type: 'PROPAGATED', state: 'ACTIVE', destinations: 'vpc-1 @ us-east-1'},
      {key: 1, cidr: '192.0.2.0/24', type: 'STATIC', state: 'BLACKHOLE', destinations: ''}]);
  assert.throws(() => routeRows({}), /NetworkRoutes is missing/);
});

test('each list keeps its own named error and only that list clears it', () => {
  let errors = cwanErrorState({}, 'versions', 'version list failed');
  errors = cwanErrorState(errors, 'routes', 'route read failed');
  errors = cwanErrorState(errors, 'cores', '');
  assert.deepEqual(cwanErrorMessages(errors).map(item => [item.source, item.label[0], item.message]),
    [['versions', 'Policy versions', 'version list failed'], ['routes', 'Routes', 'route read failed']]);
  errors = cwanErrorState(errors, 'versions', '');
  assert.deepEqual(cwanErrorMessages(errors).map(item => item.source), ['routes']);
  assert.throws(() => cwanErrorState(errors, 'other', 'x'), /Unknown error source/);
});

// failing answers every list read and fails only the named path.
function failing(broken) {
  const calls = [];
  const lists = {
    '/core-networks': {CoreNetworks: [{CoreNetworkId: core, GlobalNetworkId: global}]},
    ['/core-networks/' + core + '/core-network-policy-versions']: {CoreNetworkPolicyVersions: [{PolicyVersionId: 1}]},
    '/attachments': {Attachments: [{AttachmentId: attachment, CoreNetworkId: core}]},
  };
  const request = async (path, options) => {
    const base = path.split('?')[0];
    calls.push({path, region: options.headers['X-Simulator-Region']});
    if (base === broken) return {ok: false, status: 400, text: async () => JSON.stringify({Message: base + ' failed'})};
    return {ok: true, status: 200, text: async () => JSON.stringify(lists[base])};
  };
  return {request, calls};
}

test('each list is read with its own path and parent, and its failure is reported under that list only', async () => {
  const sources = {cores: ['/core-networks', '', '/core-networks'], versions: ['/core-networks/' + core + '/core-network-policy-versions', core,
    '/core-networks/' + core + '/core-network-policy-versions'], attachments: ['/attachments', core, '/attachments?coreNetworkId=' + core]};
  for (const [broken, [path]] of Object.entries(sources)) {
    const {request, calls} = failing(path);
    let errors = {cores: 'old', versions: 'old', attachments: 'old', change: 'kept'};
    const published = {};
    for (const [source, [, parent]] of Object.entries(sources))
      await cwanLoadList(request, 'ap-northeast-1', source, parent, undefined, {report: (from, message) => { errors = cwanErrorState(errors, from, message); },
        publish: found => { published[source] = found.rows.map(row => row.id); }});
    assert.deepEqual(calls.map(call => [call.path, call.region]), Object.values(sources).map(([, , sent]) => [sent, 'ap-northeast-1']));
    assert.deepEqual(cwanErrorMessages(errors).map(item => [item.source, item.message]), [[broken, path + ' failed'], ['change', 'kept']]);
    const rows = {cores: [core], versions: [1], attachments: [attachment]};
    delete rows[broken];
    assert.deepEqual(published, rows);
  }
});

test('a list whose core network is not chosen reads nothing; a read aborted by a new selection publishes and reports nothing', async () => {
  const reports = [];
  const published = [];
  const sink = {report: (source, message) => reports.push([source, message]), publish: found => published.push(found.rows.map(row => row.id))};
  const {request, calls} = failing('');
  await cwanLoadList(request, 'us-east-1', 'versions', '', undefined, sink);
  await cwanLoadList(request, 'us-east-1', 'attachments', '', undefined, sink);
  assert.deepEqual(calls, []);
  assert.deepEqual(reports, [['versions', ''], ['attachments', '']]);
  // The answer for the first selection arrives after the user chose another core network.
  let release;
  const slow = async () => { await new Promise(resolve => { release = resolve; });
    return {ok: true, status: 200, text: async () => JSON.stringify({Attachments: [{AttachmentId: attachment, CoreNetworkId: core}]})}; };
  const first = new AbortController();
  const stale = cwanLoadList(slow, 'us-east-1', 'attachments', core, first.signal, sink);
  first.abort();
  release();
  await stale;
  const failed = new AbortController();
  const refused = cwanLoadList(async () => { failed.abort(); return {ok: false, status: 400, text: async () => '{"Message":"late"}'}; },
    'us-east-1', 'attachments', core, failed.signal, sink);
  await refused;
  assert.deepEqual(published, []);
  assert.deepEqual(reports, [['versions', ''], ['attachments', ''], ['attachments', ''], ['attachments', '']]);
  await assert.rejects(cwanLoadList(request, 'us-east-1', 'other', '', undefined, sink), /Unknown list/);
  assert.equal(cwanKeep([{id: 'a'}, {id: 'b'}], 'b'), 'b');
  assert.equal(cwanKeep([{id: 'a'}, {id: 'b'}], 'gone'), 'a');
  assert.equal(cwanKeep([], 'gone'), '');
});

test('every read of the panel is cancelled when its selection changes or the panel closes', () => {
  const source = fs.readFileSync(new URL('../src/cloud-wan.jsx', import.meta.url), 'utf8');
  const effects = source.split('useEffect(').slice(1);
  assert.equal(effects.length, 4);
  for (const effect of effects.slice(1)) assert.match(effect, /return \(\) => controller\.abort\(\);/);
  assert.match(effects[0], /pending\.current\.abort\(\)/);
  assert.match(source, /if \(!controller\.signal\.aborted\) setDetail/);
  assert.match(source, /if \(!controller\.signal\.aborted\) setRoutes/);
  const catalog = fs.readFileSync(new URL('../src/catalog.jsx', import.meta.url), 'utf8');
  assert.match(catalog, /service\.model==='networkmanager' && cwanOperations\.every\(op=>service\.operations\.includes\(op\)\) && <CloudWANPanel key=\{region\}/);
});
