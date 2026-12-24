import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import test from 'node:test';
import {
  cloudTrailNativeDescriptor, cloudTrailReadSequence, cloudTrailTrailsAvailable,
  cloudTrailTrailsClient, cloudTrailTrailsHref, cloudTrailTrailsRoute,
} from '../src/cloudtrail-trails.mjs';

// Derive the mock descriptor from the pinned public model and reviewed Go
// bindings. This does not substitute for a mounted real simulator receipt.
const pinned = JSON.parse(readFileSync(new URL('../../../internal/aws/catalog/models/cloudtrail.json', import.meta.url), 'utf8'));
const bindings = readFileSync(new URL('../../../internal/aws/catalog/services_management.go', import.meta.url), 'utf8');
const descriptionSource = readFileSync(new URL('../../../internal/aws/catalog/describe.go', import.meta.url), 'utf8');
const descriptorPath = '/_simulator/v1/catalog/aws';
const origin = 'http://127.0.0.1:49123';
const east = 'us-east-1', west = 'us-west-2';
const admin = 'simulator-admin', account = '000000000000';
const media = 'application/x-amz-json-1.1';
const summary = {model:'cloudtrail', serviceId:pinned.metadata.serviceId, protocol:pinned.metadata.protocol, operations:6};
const catalog = {descriptors:descriptorPath, services:[summary]};
const caps = {principal:'', identitySelection:true, regions:[east, west], services:{catalog}};
const options = (patch = {}) => ({capabilities:caps, authenticationRequired:true, region:east, principal:admin, origin, ...patch});
const available = ({capabilities, authenticationRequired, region, principal, origin}) =>
  cloudTrailTrailsAvailable(capabilities, authenticationRequired, region, principal, origin);
const signal = () => new AbortController().signal;
const resource = (name = 'audit-trail', region = east, owner = account) =>
  ({TrailARN:`arn:aws:cloudtrail:${region}:${owner}:trail/${name}`, Name:name, HomeRegion:region});
const fixture = {S3BucketName:'fixture-s3', S3KeyPrefix:'saved-prefix', IsMultiRegionTrail:true, LogFileValidationEnabled:false};

function descriptor() {
  const section = /var cloudTrail = &Service\{([\s\S]*?)\n\}/.exec(bindings)?.[1];
  assert.ok(section);
  assert.match(section, /Kind: "trail", Shape: "Trail", Summary: "TrailInfo"/);
  const limit = Number(/ARNMember: "TrailARN", NameMember: "Name", Unique: true, Limit: (\d+)/.exec(section)?.[1]);
  assert.equal(limit, 5);
  const operations = [...section.matchAll(/\{Name: "([A-Za-z]+Trail[s]?)", Kind: (?:Create|Read|List|Update|Delete), Resource: "trail"/g)].map(match => match[1]);
  assert.equal(operations.length, summary.operations);
  assert.deepEqual(pinned.operations.ListTrails.paginator, {input_token:'NextToken', output_token:'NextToken', result_key:'Trails'});
  assert.equal(pinned.shapes.Trails.member.shape, 'TrailInfo');
  assert.deepEqual(Object.keys(pinned.shapes.TrailInfo.members), ['HomeRegion', 'Name', 'TrailARN']);
  assert.match(descriptionSource, /listRank\(b.spec, existing\) >= listRank\(b.spec, od\)/);
  assert.ok(operations.indexOf('DescribeTrails') < operations.indexOf('ListTrails'));
  function op(name) {
    const {input, http, output} = pinned.operations[name];
    const shape = pinned.shapes[input];
    const members = Object.entries(shape.members).map(([key, value]) => ({name:key, type:pinned.shapes[value.shape].type,
      required:shape.required?.includes(key) || undefined}));
    return {name, method:http.method, uri:http.requestUri, members, output};
  }
  const read = op('GetTrail'), wrapper = Object.keys(pinned.shapes[read.output].members).find(name => pinned.shapes[read.output].members[name].shape === 'Trail');
  assert.equal(wrapper, 'Trail');
  const describe = op('DescribeTrails');
  assert.equal(pinned.shapes[pinned.shapes[describe.output].members.trailList.shape].member.shape, 'Trail');
  return {services:[{...summary, apiVersion:pinned.metadata.apiVersion, jsonVersion:pinned.metadata.jsonVersion,
    account, targetPrefix:pinned.metadata.targetPrefix, source:pinned.source, operations,
    signingName:pinned.metadata.endpointPrefix, iamPrefix:'cloudtrail', resources:[{
      kind:'trail', nameWire:'Name', arnWire:'TrailARN', limit, operations:{
        list:{...describe, items:'trailList', itemName:'Name', itemArn:'TrailARN'},
        read:{...read, lookup:'Name', lookupKey:'name', wrapper},
      },
    }],
  }]};
}

const json = (value, status = 200, type = media) => new Response(JSON.stringify(value), {status, headers:{'Content-Type':type + '; charset=utf-8'}});
function mock(handler, config = options(), doc = () => descriptor()) {
  const calls = [];
  const request = async (...args) => {
    assert.equal(args.length, 2, 'native read cannot override selected identity');
    const [path, request] = args;
    assert.equal(request.credentials, 'same-origin');
    assert.equal(request.redirect, 'error');
    assert.ok(request.signal instanceof AbortSignal);
    assert.equal(request.signal.aborted, false);
    if (path === descriptorPath) {
      assert.equal(request.method, 'GET');
      assert.equal(request.headers, undefined);
      assert.equal(request.body, undefined);
      calls.push({path});
      return json(doc(), 200, 'application/json');
    }
    assert.equal(path, '/');
    assert.equal(request.method, 'POST');
    const action = request.headers['X-Amz-Target'].slice(pinned.metadata.targetPrefix.length + 1);
    assert.ok(['ListTrails', 'GetTrail'].includes(action));
    assert.deepEqual(request.headers, {'Content-Type':media, 'X-Amz-Target':`${pinned.metadata.targetPrefix}.${action}`,
      'X-Simulator-Service':'cloudtrail', 'X-Simulator-Region':config.region});
    const call = {path, action, input:JSON.parse(request.body), region:config.region};
    calls.push(call);
    return handler(call);
  };
  return {api:cloudTrailTrailsClient({...config, request}), calls};
}

const deferred = () => {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return {promise, resolve};
};

test('canonical CloudTrail bookmark is closed and unrelated legacy catalog stays unrelated', () => {
  for (const region of [east, west, 'ap-northeast-1', 'eu-west-1']) {
    const link = '#/cloudtrail?region=' + region;
    assert.equal(cloudTrailTrailsHref(region), link);
    assert.deepEqual(cloudTrailTrailsRoute(link), {region});
  }
  for (const hash of ['#/cloudtrail', '#/cloudtrail/', '#/cloudtrail?region=', '#/cloudtrail?region=us-west-1',
    '#/cloudtrail?region=us-east-1&region=us-east-1', '#/cloudtrail?region=%75s-east-1', '#/cloudtrail?region=us-east-1&arn=anything',
    '#/cloudtrail/trail/audit?region=us-east-1', '#/cloudtrail?region=us-east-1?extra']) assert.equal(cloudTrailTrailsRoute(hash), null, hash);
  assert.equal(cloudTrailTrailsHref('us-east-2'), null);
  assert.equal(cloudTrailTrailsRoute('#/catalog'), undefined);
  assert.equal(cloudTrailTrailsRoute('#/catalog?region=us-east-1&service=cloudtrail'), undefined);
  assert.equal(cloudTrailTrailsRoute('#/ssm-appconfig?region=us-east-1'), undefined);
});

test('normal authenticated session, its current identity and current numeric loopback Region only', () => {
  assert.ok(available(options()));
  assert.ok(available(options({region:west, origin:'http://[::1]:49123', capabilities:{...caps, principal:admin}})));
  // The server decides what an identity may read: one with LookupEvents alone still needs the page.
  const own = {...caps, principal:'reader', identitySelection:false};
  assert.ok(available(options({principal:'reader'})));
  assert.ok(available(options({principal:'reader', capabilities:own})));
  for (const patch of [{origin:'http://localhost:49123'}, {origin:'https://example.invalid'}, {origin:'http://127.0.0.1:49123/path'},
    {origin:'http://user@127.0.0.1:49123'}, {origin:'http://127.0.0.1:80'}, {authenticationRequired:false}, {authenticationRequired:'true'},
    {principal:''}, {principal:undefined}, {capabilities:own}, {principal:'reader', capabilities:{...own, principal:''}},
    {principal:'reader', capabilities:{...own, consoleScope:{region:east}}}, {principal:'reader', capabilities:{...own, identitySelection:undefined}},
    {region:'us-east-2'}, {capabilities:{...caps, consoleScope:{region:east}}},
    {capabilities:{...caps, identitySelection:false}}, {capabilities:{...caps, principal:'exercise'}}, {capabilities:{...caps, regions:[west]}},
    {capabilities:{...caps, services:{catalog:{...catalog, services:[summary, summary]}}}},
    {capabilities:{...caps, services:{catalog:{...catalog, descriptors:'/unexpected'}}}},
    {capabilities:{...caps, services:{catalog:{...catalog, services:[{...summary, protocol:'query'}]}}}},
  ]) {
    const config = options(patch);
    assert.equal(available(config), false);
    assert.equal(mock(() => assert.fail('unavailable session issued a native request'), config).api, null);
  }
});

test('narrow pinned descriptor requires exact GetTrail semantics and advertised ListTrails, not generic DescribeTrails', async () => {
  assert.deepEqual(cloudTrailNativeDescriptor(descriptor()), {account});
  for (const change of [s => s.global = true, s => s.account = 'not-an-account', s => s.jsonVersion = '1.0',
    s => s.targetPrefix += '.Other', s => s.source = {...s.source, sha256:'changed'}, s => s.operations.push('ListTrails'),
    s => s.operations = s.operations.filter(op => op !== 'ListTrails'), s => s.resources[0].limit = 6,
    s => s.resources[0].operations.read.lookup = 'TrailARN', s => s.resources[0].operations.read.wrapper = 'Results',
    s => s.resources[0].operations.read.members = undefined, s => s.resources[0].operations.read.members[0].locationName = 'other',
  ]) {
    const wrong = descriptor();
    change(wrong.services[0]);
    assert.equal(cloudTrailNativeDescriptor(wrong), null);
    const {api,calls} = mock(() => assert.fail('invalid descriptor reached provider'), options(), () => wrong);
    await assert.rejects(api.list(signal()), /not available/);
    assert.deepEqual(calls, [{path:descriptorPath}]);
  }
});

test('real-shaped List and Get wire atlas uses exactly selected full ARN for same-name East and West', async () => {
  for (const region of [east, west]) {
    const listed = resource('audit-trail', region);
    const {api, calls} = mock(call => json(call.action === 'ListTrails' ? {Trails:[listed]} :
      {Trail:{...listed, ...fixture, S3BucketName:region + '-saved', IncludeGlobalServiceEvents:region === west}}), options({region}));
    const rows = await api.list(signal());
    assert.deepEqual(rows, [{name:'audit-trail', arn:listed.TrailARN, homeRegion:region}]);
    await assert.rejects(api.open({...rows[0]}, signal()), /no longer current/);
    assert.equal(calls.length, 2);
    const details = await api.open(rows[0], signal());
    assert.deepEqual(calls, [
      {path:descriptorPath}, {path:'/', action:'ListTrails', input:{}, region},
      {path:'/', action:'GetTrail', input:{Name:listed.TrailARN}, region},
    ]);
    assert.equal(details.arn, listed.TrailARN);
    assert.equal(details.homeRegion, region);
    assert.equal(details.bucket, region + '-saved');
    assert.equal(details.multiRegion, true);
    assert.equal(details.logValidation, false);
    assert.equal(details.globalEvents, region === west);
    assert.ok(!Object.hasOwn(details, 'Logging') && !Object.hasOwn(details, 'IsLogging'));
  }
});

test('late inventory or exact detail is retired and every old row must be rediscovered after refresh', async () => {
  const first = resource(), second = resource('different-trail');
  const oldList = deferred(), oldDetail = deferred();
  const enteredList = deferred(), enteredDetail = deferred();
  let listCount = 0;
  const {api, calls} = mock(({action, input}) => {
    if (action === 'ListTrails') {
      listCount++;
      if (listCount === 1) { enteredList.resolve(); return oldList.promise; }
      return json({Trails:[second]});
    }
    assert.equal(input.Name, second.TrailARN);
    enteredDetail.resolve();
    return oldDetail.promise;
  });
  const failedList = assert.rejects(api.list(signal()), /no longer current/);
  await enteredList.promise;
  const [row] = await api.list(signal());
  oldList.resolve(json({Trails:[first]}));
  await failedList;
  const failedDetail = assert.rejects(api.open(row, signal()), /no longer current/);
  await enteredDetail.promise;
  const [fresh] = await api.list(signal());
  assert.equal(fresh.arn, row.arn);
  assert.notEqual(fresh, row);
  oldDetail.resolve(json({Trail:{...second, ...fixture}}));
  await failedDetail;
  await assert.rejects(api.open(row, signal()), /no longer current/);
  assert.equal(calls.filter(call => call.action === 'GetTrail').length, 1);
});

test('abort or back retires pending reads even if transport delivers its successful response', async () => {
  const delayed = deferred(), entered = deferred();
  const sequence = cloudTrailReadSequence(), current = sequence.begin();
  const {api} = mock(() => { entered.resolve(); return delayed.promise; });
  const pending = assert.rejects(api.list(current.signal), {name:'AbortError'});
  await entered.promise;
  const next = sequence.begin();
  assert.ok(!current.active() && current.signal.aborted && next.active());
  delayed.resolve(json({Trails:[resource()]}));
  await pending;
  sequence.cancel();
  assert.ok(next.signal.aborted && !next.active());
  await assert.rejects(api.list(next.signal), {name:'AbortError'});
});

test('refuses partial or wrong-home rows, mismatched exact results, and read errors without catalog fallback', async () => {
  for (const payload of [{}, {Trails:[resource('audit-trail', west)]}, {Trails:[resource('audit-trail', east, '999999999999')]},
    {Trails:[resource('192.168.1.1')]}, {Trails:[resource('invalid--name')]}, {Trails:[resource(), resource()]},
    {Trails:Array.from({length:6}, (_, i) => resource('audit-trail-' + i))}, {Trails:[resource()], NextToken:'unexpected'},
  ]) {
    const {api,calls} = mock(() => json(payload));
    await assert.rejects(api.list(signal()), /Invalid CloudTrail response/);
    assert.equal(calls.length, 2);
  }
  for (const response of [json({Trail:resource('other-trail')}), json({Trail:resource('audit-trail', west)}),
    json({Trail:{...resource(), LogFileValidationEnabled:'true'}}), json({Trail:{...resource(), S3BucketName:42}}),
    json({Trail:resource()}, 200, 'application/json'), json({message:'denied'}, 403), json({message:'removed'}, 400),
  ]) {
    const {api,calls} = mock(call => call.action === 'ListTrails' ? json({Trails:[resource()]}) : response);
    const [row] = await api.list(signal());
    await assert.rejects(api.open(row, signal()), /Invalid CloudTrail response|CloudTrail read was refused/);
    assert.deepEqual(calls.filter(call => call.action).map(call => call.action), ['ListTrails', 'GetTrail']);
  }
  const {api} = mock(() => json({Trails:[]}));
  assert.deepEqual(await api.list(signal()), []);
});

test('discovery advertises one CloudTrail product and keeps the generic catalog independently available', async () => {
  const {servicesForProvider, serviceFromHash, serviceAvailable}=await import('../src/console-navigation.mjs');
  const browser={authenticationRequired:true,principal:admin,origin};
  assert.deepEqual(servicesForProvider('aws',caps,'CloudTrail',west,browser).map(({id,category,href})=>[id,category,href]),
    [['cloudtrail','management','#/cloudtrail?region=us-west-2']]);
  assert.ok(servicesForProvider('aws',caps,'',west,browser).some(s=>s.id==='catalog'));
  assert.ok(!servicesForProvider('aws',caps,'',west,{...browser,principal:''}).some(s=>s.id==='cloudtrail'));
  assert.ok(servicesForProvider('aws',{...caps,principal:'reader',identitySelection:false},'',west,{...browser,principal:'reader'}).some(s=>s.id==='cloudtrail'));
  assert.deepEqual(servicesForProvider('gcp',caps,'CloudTrail',west,browser),[]);
  assert.equal(serviceFromHash('#/cloudtrail?region=us-west-2'),'cloudtrail');
  assert.equal(serviceFromHash('#/cloudtrail?region=invalid'),null);
  assert.equal(serviceAvailable('cloudtrail',caps),false);
});
