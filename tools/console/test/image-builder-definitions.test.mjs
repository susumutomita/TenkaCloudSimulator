import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import test from 'node:test';
import {imageBuilderDefinitionsAvailable, imageBuilderDefinitionsClient, imageBuilderDefinitionsHref,
  imageBuilderDefinitionsRoute, imageBuilderNativeDescriptor, imageBuilderReadSequence} from '../src/image-builder-definitions.mjs';

// Exact public model and Go binding drive the mock descriptor. The Node
// responses do not count as a mounted or real SQLite acceptance result.
const pinned = JSON.parse(readFileSync(new URL('../../../internal/aws/catalog/models/imagebuilder.json', import.meta.url), 'utf8'));
const go = readFileSync(new URL('../../../internal/aws/catalog/services_compute.go', import.meta.url), 'utf8');
const model = 'imagebuilder', descriptorPath = '/_simulator/v1/catalog/aws';
const east = 'us-east-1', west = 'us-west-2', account = '000000000000', admin = 'simulator-admin';
const summary = {model, serviceId:pinned.metadata.serviceId, protocol:pinned.metadata.protocol, operations:13};
const catalog = {descriptors:descriptorPath, services:[summary]};
const caps = {principal:'', identitySelection:true, regions:[east, west], services:{catalog}};
const options = (patch = {}) => ({capabilities:caps, authenticationRequired:true, region:east,
  principal:admin, origin:'http://127.0.0.1:49123', ...patch});
const available = ({capabilities, authenticationRequired, region, principal, origin}) =>
  imageBuilderDefinitionsAvailable(capabilities, authenticationRequired, region, principal, origin);
const signal = () => new AbortController().signal;
const kinds = {
  distribution: {resource:'distributionConfiguration', list:'ListDistributionConfigurations', get:'GetDistributionConfiguration', arn:'distribution-configuration',
    shape:'DistributionConfiguration', description:'saved distribution marker', extras:{distributions:[{region:'ap-northeast-1'}]}},
  policy: {resource:'lifecyclePolicy', list:'ListLifecyclePolicies', get:'GetLifecyclePolicy', arn:'lifecycle-policy',
    shape:'LifecyclePolicy', description:'saved lifecycle marker', extras:{status:'DISABLED', resourceType:'AMI_IMAGE',
      executionRole:'arn:aws:iam::000000000000:role/demo', policyDetails:[{action:{type:'DEPRECATE'}, filter:{type:'COUNT', value:7}}]}},
};
for (const kind of Object.values(kinds)) {
  kind.items = pinned.operations[kind.list].paginator.result_key;
  kind.key = kind.resource + 'Arn';
}
const row = (scope, name = 'shared-name', region = east, owner = account) =>
  ({name, arn:`arn:aws:imagebuilder:${region}:${owner}:${scope.arn}/${name}`, description:scope.description});
const page = (scope, offset, count, region = east) => Array.from({length:count}, (_, index) => row(scope, 'fixture-name-' + (offset + index), region));
const detail = (scope, saved) => ({[scope.resource]:{...saved, ...scope.extras}});
const reply = (value, status = 200, contentType = 'application/json') => new Response(JSON.stringify(value),
  {status, headers:{'Content-Type':contentType + '; charset=utf-8'}});

function descriptor() {
  const section = /var imageBuilder = &Service\{([\s\S]*?)\n\}/.exec(go)?.[1];
  assert.ok(section);
  const operations = [...section.matchAll(/\{Name: "([A-Za-z]+)", Kind: /g)].map(match => match[1]);
  assert.equal(operations.length, summary.operations);
  function op(name) {
    const definition = pinned.operations[name], input = pinned.shapes[definition.input];
    const members = Object.entries(input.members).map(([key, value]) => {
      const shape = pinned.shapes[value.shape];
      return {name:key, type:shape.type, min:shape.min, max:shape.max, required:input.required?.includes(key) || undefined,
        location:value.location, locationName:value.locationName};
    });
    return {name, method:definition.http.method, uri:definition.http.requestUri, members};
  }
  const resources = Object.values(kinds).map(kind => {
    const block = section.split(`Kind: "${kind.resource}", Shape: "${kind.shape}"`)[1];
    const limit = Number(/ARNMember: "arn", NameMember: "name", Unique: true, Limit: (\d+)/.exec(block)?.[1]);
    assert.equal(limit, 100);
    const definition = pinned.operations[kind.list], paging = definition.paginator;
    assert.equal(pinned.shapes[pinned.shapes[definition.output].members[paging.result_key].shape].member.shape, kind.shape + 'Summary');
    assert.equal(pinned.shapes[pinned.operations[kind.get].output].members[kind.resource].shape, kind.shape);
    return {kind:kind.resource, arnWire:'arn', nameWire:'name', limit, operations:{
      list:{...op(kind.list), items:kind.items, itemArn:'arn', itemName:'name', inputToken:paging.input_token, outputToken:paging.output_token},
      read:{...op(kind.get), lookup:kind.key, lookupKey:'arn', wrapper:kind.resource},
    }};
  });
  return {services:[{...summary, account, source:pinned.source, apiVersion:pinned.metadata.apiVersion,
    jsonVersion:pinned.metadata.jsonVersion, signingName:pinned.metadata.signingName, iamPrefix:model, operations, resources}]};
}
function mock(handler, config = options(), describe = descriptor) {
  const calls = [];
  const request = async (...args) => {
    assert.equal(args.length, 2, 'never replace the existing selected identity');
    const [path, init] = args;
    assert.equal(init.credentials, 'same-origin');
    assert.equal(init.redirect, 'error');
    assert.ok(init.signal instanceof AbortSignal && !init.signal.aborted);
    if (path === descriptorPath) {
      assert.equal(init.method, 'GET');
      assert.equal(init.headers, undefined);
      assert.equal(init.body, undefined);
      calls.push({path});
      return reply(describe());
    }
    const url = new URL(path, config.origin), op = url.pathname.slice(1);
    assert.equal(url.origin, config.origin);
    const scope = Object.values(kinds).find(item => [item.list,item.get].includes(op));
    assert.ok(scope, 'only four fixed native reads');
    const list = op === scope.list;
    assert.equal(init.method, list ? 'POST' : 'GET');
    assert.deepEqual(init.headers, {'X-Simulator-Service':model, 'X-Simulator-Region':config.region,
      ...(list ? {'Content-Type':'application/json'} : {})});
    assert.equal(url.searchParams.size, list ? 0 : 1);
    if (!list) {assert.ok(url.searchParams.has(scope.key)); assert.equal(init.body, undefined);}
    const input = list ? JSON.parse(init.body) : Object.fromEntries(url.searchParams);
    if (list) assert.equal(input.maxResults, 25);
    const call = {op, scope, region:config.region, input};
    calls.push(call);
    return handler(call);
  };
  return {api:imageBuilderDefinitionsClient({...config, request}), calls};
}
const deferred = () => {let resolve; const promise = new Promise(done => {resolve = done;}); return {promise, resolve};};

test('dedicated exact regional Image Builder bookmark does not intercept the legacy catalog', () => {
  for (const region of [east, west, 'ap-northeast-1', 'eu-west-1']) {
    assert.equal(imageBuilderDefinitionsHref(region), '#/imagebuilder?region=' + region);
    assert.deepEqual(imageBuilderDefinitionsRoute(imageBuilderDefinitionsHref(region)), {region});
  }
  for (const malformed of ['#/imagebuilder', '#/imagebuilder/', '#/imagebuilder?region=', '#/imagebuilder?region=us-east-2',
    '#/imagebuilder?region=%75s-east-1', '#/imagebuilder?region=us-east-1&region=us-east-1', '#/imagebuilder?region=us-east-1&name=extra',
    '#/imagebuilder/ignored?region=us-east-1']) assert.equal(imageBuilderDefinitionsRoute(malformed), null, malformed);
  assert.equal(imageBuilderDefinitionsHref('us-east-2'), null);
  assert.equal(imageBuilderDefinitionsRoute('#/catalog?region=us-east-1&service=imagebuilder'), undefined);
  assert.equal(imageBuilderDefinitionsRoute('#/ec2'), undefined);
});

test('normal authenticated local operator and one advertised model in the chosen Region', () => {
  assert.ok(available(options()));
  assert.ok(available(options({region:west, origin:'http://[::1]:49123', capabilities:{...caps, principal:admin}})));
  for (const patch of [{principal:'selected-learner'}, {authenticationRequired:false}, {authenticationRequired:'true'},
    {region:'us-east-2'}, {origin:'http://localhost:49123'}, {origin:'http://127.0.0.1:49123/other'},
    {origin:'https://example.invalid'}, {origin:'http://someone@127.0.0.1:49123'}, {capabilities:{...caps, identitySelection:false}},
    {capabilities:{...caps, consoleScope:{region:east}}}, {capabilities:{...caps, principal:'learner'}},
    {capabilities:{...caps, regions:[west]}}, {capabilities:{...caps, services:{catalog:{...catalog, services:[summary, summary]}}}},
    {capabilities:{...caps, services:{catalog:{...catalog, descriptors:'/other'}}}},
    {capabilities:{...caps, services:{catalog:{...catalog, services:[{...summary, operations:3}]}}}},
  ]) {
    assert.equal(available(options(patch)), false);
    assert.equal(mock(() => assert.fail('unavailable view reached the provider'), options(patch)).api, null);
  }
});

test('all four exact pinned operations are verified before any native read; drift never falls back', async () => {
  assert.deepEqual(imageBuilderNativeDescriptor(descriptor()), {account});
  for (const mutate of [s => s.operations.push('GetLifecyclePolicy'), s => s.operations = s.operations.filter(x => x !== 'GetLifecyclePolicy'),
    s => s.resources[0].limit = 101, s => s.resources[0].operations.list.outputToken = 'NextToken',
    s => s.resources[0].operations.list.members.find(m => m.name === 'maxResults').max = 100,
    s => s.resources[1].operations.read.members = undefined,
    s => s.resources[1].operations.read.members[0].location = 'uri', s => s.resources[1].operations.read.lookupKey = 'name',
    s => s.resources[1].operations.read.uri = '/other', s => s.jsonVersion = '1.0', s => s.global = true, s => s.source = {sha256:'unexpected'},
  ]) {
    const wrong = descriptor(); mutate(wrong.services[0]);
    assert.equal(imageBuilderNativeDescriptor(wrong), null);
    const {api, calls} = mock(() => assert.fail('changed descriptor issued native read'), options(), () => wrong);
    await assert.rejects(api.list('policy', signal()), /not available/);
    assert.deepEqual(calls, [{path:descriptorPath}]);
  }
});

test('complete 25 + 1 inventory and an exact listed ARN read in each tab in East and West', async () => {
  for (const [kind, scope] of Object.entries(kinds)) for (const region of [east, west]) {
    const selected = row(scope, 'shared-name', region);
    const {api,calls} = mock(({op,input}) => {
      if (op === scope.get) {
        assert.deepEqual(input, {[scope.key]:selected.arn});
        return reply(detail(scope, selected));
      }
      if (!input.nextToken) return reply({[scope.items]:page(scope,0,25,region), nextToken:'opaque-cursor'});
      assert.deepEqual(input, {maxResults:25, nextToken:'opaque-cursor'});
      return reply({[scope.items]:[selected]});
    }, options({region}));
    const rows = await api.list(kind, signal());
    assert.equal(rows.length, 26);
    assert.equal(rows.at(-1).arn, selected.arn);
    await assert.rejects(api.open({...rows.at(-1)}, signal()), /no longer current/);
    const saved = await api.open(rows.at(-1), signal());
    assert.deepEqual(calls.filter(x => x.op).map(x => x.op), [scope.list, scope.list, scope.get]);
    assert.equal(saved.description, scope.description);
    if (kind === 'distribution') assert.deepEqual(saved.destinationRegions, ['ap-northeast-1']);
    else { assert.equal(saved.status, 'DISABLED'); assert.deepEqual(saved.rules, [{action:'DEPRECATE', type:'COUNT', value:7, unit:undefined, retainAtLeast:undefined}]); }
    assert.ok(!Object.hasOwn(saved, 'dateLastRun'));
  }
});

test('complete four-page capacity only; duplicate, extra or prematurely empty page fails before detail', async () => {
  const scope = kinds.distribution;
  for (const mode of ['complete','overflow','repeated','duplicate','empty']) {
    let count = 0;
    const {api,calls} = mock(() => {
      const index = count++;
      const data = {[scope.items]:page(scope,25 * index,25)};
      if (index < 3 || mode === 'overflow') data.nextToken = 'token-' + index;
      if (index === 1 && mode === 'repeated') data.nextToken = 'token-0';
      if (index === 1 && mode === 'duplicate') data[scope.items] = page(scope,0,25);
      if (index === 1 && mode === 'empty') {data[scope.items] = []; delete data.nextToken;}
      return reply(data);
    });
    if (mode === 'complete') assert.equal((await api.list('distribution', signal())).length, 100);
    else await assert.rejects(api.list('distribution', signal()), /Invalid Image Builder response/);
    assert.equal(calls.filter(x => x.op).length, ['complete','overflow'].includes(mode) ? 4 : 2);
  }
});

test('late previous tab/page and previous inventory detail retire without follow-up or old row selection', async () => {
  const dist = kinds.distribution, policy = kinds.policy;
  const oldList = deferred(), oldDetail = deferred(), listStarted = deferred(), detailStarted = deferred();
  let old = true;
  const {api,calls} = mock(({op}) => {
    if (op === dist.list && old) {old = false; listStarted.resolve(); return oldList.promise;}
    if (op === policy.get) {detailStarted.resolve(); return oldDetail.promise;}
    return reply(op === dist.list ? {[dist.items]:[row(dist)]} : {[policy.items]:[row(policy)]});
  });
  const staleList = assert.rejects(api.list('distribution', signal()), /no longer current/);
  await listStarted.promise;
  const [previousPolicy] = await api.list('policy', signal());
  oldList.resolve(reply({[dist.items]:page(dist,0,25), nextToken:'never-follow'}));
  await staleList;
  const staleGet = assert.rejects(api.open(previousPolicy, signal()), /no longer current/);
  await detailStarted.promise;
  await api.list('distribution', signal());
  oldDetail.resolve(reply(detail(policy,row(policy))));
  await staleGet;
  await assert.rejects(api.open(previousPolicy, signal()), /no longer current/);
  assert.deepEqual(calls.filter(call => call.op).map(call => call.op), [dist.list, policy.list, policy.get, dist.list]);

  const seq = imageBuilderReadSequence(), before = seq.begin();
  const hold = deferred(), started = deferred();
  const replacement = mock(() => {started.resolve(); return hold.promise;}, options({region:west}));
  const canceled = assert.rejects(replacement.api.list('distribution', before.signal), {name:'AbortError'});
  await started.promise;
  const next = seq.begin();
  assert.ok(!before.active() && next.active());
  hold.resolve(reply({[dist.items]:[row(dist,'shared-name',west)]}));
  await canceled;
  seq.cancel();
  assert.ok(!next.active());
});

test('wrong region/account/kind or exact response, typed faults and unsupported data never masquerade as an empty inventory', async () => {
  const dist = kinds.distribution, policy = kinds.policy;
  for (const item of [row(dist,'shared-name',west), row(dist,'shared-name',east,'123456789012'), row(policy), row(dist,'X-Uppercase')]) {
    const {api} = mock(() => reply({[dist.items]:[item]}));
    await assert.rejects(api.list('distribution', signal()), /Invalid Image Builder response/);
  }
  for (const res of [reply(detail(dist,row(dist,'a-different-name'))), reply(detail(dist,row(dist)),403),
    reply(detail(dist,row(dist)),200,'text/plain'), reply({[dist.resource]:{...row(dist), distributions:[{region:5}]}}),
  ]) {
    const {api,calls} = mock(({op}) => op === dist.list ? reply({[dist.items]:[row(dist)]}) : res);
    const [saved] = await api.list('distribution', signal());
    await assert.rejects(api.open(saved,signal()), /Invalid Image Builder response|Image Builder read was refused/);
    assert.deepEqual(calls.filter(x => x.op).map(x => x.op), [dist.list, dist.get]);
  }
  const onlyEmpty = mock(() => reply({[dist.items]:[]}));
  assert.deepEqual(await onlyEmpty.api.list('distribution', signal()), []);
});


// AWS exposes an optional name on each AmiDistributionConfiguration, not on
// the configuration summary. The native fixture stores a buildDate template;
// the distribution details show the saved name, not a simulated build result.
test('exact selected Get pairs only saved literal AMI names with their own destinations', async () => {
  const scope = kinds.distribution, selected = row(scope);
  const literal = 'fixture-{{imagebuilder:buildDate}}', spaced = 'West {{ imagebuilder:buildDate }}';
  const destinations = [
    {region:east, amiDistributionConfiguration:{name:literal, description:'not-projected', targetAccountIds:[account]}},
    {region:west, amiDistributionConfiguration:{name:spaced}},
    {region:east, amiDistributionConfiguration:{description:'no-name'}},
    {region:'eu-west-1', containerDistributionConfiguration:{containerTags:['not-an-ami-name']}},
  ];
  const response = {[scope.resource]:{...selected, distributions:destinations, nameFromSummary:'not-projected'}};
  const {api,calls} = mock(({op}) => op === scope.list
    ? reply({[scope.items]:[{...selected, distributions:destinations}]}) : reply(response));
  const [listed] = await api.list('distribution',signal());
  assert.ok(!Object.hasOwn(listed,'destinations'));
  const result = await api.open(listed,signal());
  assert.deepEqual(result.destinationRegions,[east,west,'eu-west-1']);
  assert.deepEqual(result.destinations,[
    {region:east,amiName:literal}, {region:west,amiName:spaced}, {region:east,amiName:undefined}, {region:'eu-west-1',amiName:undefined},
  ]);
  assert.ok(Object.isFrozen(result.destinations) && result.destinations.every(Object.isFrozen));
  assert.deepEqual(calls.filter(c => c.op).map(c => c.op),[scope.list,scope.get]);
});

test('one malformed optional AMI field never erases saved details or a valid neighboring destination', async () => {
  const scope = kinds.distribution, selected = row(scope), valid = 'keep-{{imagebuilder:buildDate}}';
  for (const ami of [null, [], 'invalid', {name:null}, {name:{}}, {name:42}, {name:''}, {name:'<ignored>'}, {name:'a'.repeat(128)}]) {
    const full = {...selected,distributions:[
      {region:west,amiDistributionConfiguration:ami},
      {region:east,amiDistributionConfiguration:{name:valid}},
      {region:'eu-west-1'},
    ]};
    const {api,calls} = mock(({op}) => op === scope.list ? reply({[scope.items]:[selected]}) : reply({[scope.resource]:full}));
    const [listed] = await api.list('distribution',signal());
    const result = await api.open(listed,signal());
    assert.deepEqual(result.destinationRegions,[west,east,'eu-west-1']);
    assert.deepEqual(result.destinations,[{region:west,amiName:null},{region:east,amiName:valid},{region:'eu-west-1',amiName:undefined}]);
    assert.equal(result.description,selected.description);
    assert.deepEqual(calls.filter(c => c.op).map(c => c.op),[scope.list,scope.get]);
  }
});

test('denied detail and stale distribution reads cannot return a saved template', async () => {
  const scope=kinds.distribution, selected=row(scope);
  const nativeDetail={[scope.resource]:{...selected,distributions:[{region:west,amiDistributionConfiguration:{name:'held-{{imagebuilder:buildDate}}'}}]}};
  const started=deferred(), held=deferred();
  const {api,calls} = mock(({op}) => op === scope.list ? reply({[scope.items]:[selected]})
    : op === kinds.policy.list ? reply({[kinds.policy.items]:[]}) : (started.resolve(), held.promise));
  const [listed]=await api.list('distribution',signal());
  const rejected=assert.rejects(api.open(listed,signal()),/no longer current/);
  await started.promise; await api.list('policy',signal()); held.resolve(reply(nativeDetail)); await rejected;
  assert.deepEqual(calls.filter(c => c.op).map(c => c.op),[scope.list,scope.get,kinds.policy.list]);

  for (const status of [401,403]) {
    const refused = mock(({op}) => op === scope.list ? reply({[scope.items]:[selected]}) : reply(nativeDetail,status));
    const [listed] = await refused.api.list('distribution',signal());
    await assert.rejects(refused.api.open(listed,signal()),new RegExp(status + ': Image Builder read was refused'));
  }
});

test('policy view summarizes saved rule metadata without interpreting it as execution', async () => {
  const policy = kinds.policy, selected = row(policy);
  const response = detail(policy, selected);
  response.lifecyclePolicy.policyDetails = [{action:{type:'DISABLE'}, filter:{type:'AGE', value:5, unit:'DAYS', retainAtLeast:3}}];
  response.lifecyclePolicy.dateLastRun = 1;
  delete response.lifecyclePolicy.status;
  const {api} = mock(({op}) => op === policy.list ? reply({[policy.items]:[selected]}) : reply(response));
  const [listed] = await api.list('policy', signal());
  const settings = await api.open(listed, signal());
  assert.deepEqual(settings.rules, [{action:'DISABLE', type:'AGE', value:5, unit:'DAYS', retainAtLeast:3}]);
  assert.equal(settings.status, undefined);
  assert.ok(!Object.hasOwn(settings, 'dateLastRun'));
  response.lifecyclePolicy.policyDetails[0].filter.retainAtLeast = 11;
  await assert.rejects(api.open(listed, signal()), /Invalid Image Builder response/);
});

test('one independent Compute product in search and All services; the generic catalog and EC2 stay distinct', async () => {
  const {servicesForProvider, serviceFromHash, serviceAvailable, serviceDescriptor} = await import('../src/console-navigation.mjs');
  const browser = {authenticationRequired:true, principal:admin, origin:options().origin};
  const withEC2 = {...caps, services:{...caps.services, ec2:{console:true,operations:['DescribeInstances','DescribeVpcs']}}};
  const all = servicesForProvider('aws', withEC2, '', west, browser);
  assert.equal(all.filter(item => item.id === 'imagebuilder').length, 1);
  assert.ok(all.some(item => item.id === 'ec2') && all.some(item => item.id === 'catalog'));
  for (const search of ['EC2 Image Builder','image builder','imagebuilder','イメージビルダー']) {
    assert.deepEqual(servicesForProvider('aws', caps, search, west, browser).map(({id,category,href}) => [id,category,href]),
      [['imagebuilder','compute','#/imagebuilder?region=us-west-2']]);
  }
  assert.equal(serviceDescriptor('imagebuilder').label,'EC2 Image Builder');
  assert.deepEqual(servicesForProvider('gcp',caps,'image builder',west,browser), []);
  assert.ok(!servicesForProvider('aws',caps,'',west,{...browser,principal:'reader'}).some(item => item.id === 'imagebuilder'));
  assert.ok(!servicesForProvider('aws',caps,'',west,{...browser,authenticationRequired:false}).some(item => item.id === 'imagebuilder'));
  assert.equal(serviceFromHash('#/imagebuilder?region=us-west-2'),'imagebuilder');
  assert.equal(serviceFromHash('#/imagebuilder?region=invalid'),null);
  assert.equal(serviceFromHash('#/catalog'),'catalog');
  assert.equal(serviceAvailable('imagebuilder',caps),false);
});
