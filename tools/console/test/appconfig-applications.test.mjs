import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import test from 'node:test';
import {
  appConfigApplicationLabel, appConfigApplicationsAvailable, appConfigApplicationsClient, appConfigApplicationsHref, appConfigApplicationsRoute,
  appConfigNativeDescriptor, appConfigReadSequence, appendAppConfigPage,
} from '../src/appconfig-applications.mjs';

// Unit fixtures are built from the pinned Botocore model and reviewed Go
// bindings, not claimed as a mounted browser/SQLite acceptance result.
const pinned = JSON.parse(readFileSync(new URL('../../../internal/aws/catalog/models/appconfig.json', import.meta.url), 'utf8'));
const bindings = readFileSync(new URL('../../../internal/aws/catalog/services_management.go', import.meta.url), 'utf8');
const descriptorPath = '/_simulator/v1/catalog/aws';
const origin = 'http://127.0.0.1:49123';
const east = 'us-east-1', west = 'us-west-2';
const admin = 'simulator-admin';
const summary = {model:'appconfig', serviceId:'AppConfig', protocol:'rest-json', operations:23};
const caps = {principal:'', identitySelection:true, regions:[east, west], services:{catalog:{descriptors:descriptorPath, services:[summary]}}};
const available = (patch = {}) => ({
  capabilities:caps, authenticationRequired:true, region:east, principal:admin, origin, ...patch,
});
const isAvailable = ({capabilities, authenticationRequired, region, principal, origin}) =>
  appConfigApplicationsAvailable(capabilities, authenticationRequired, region, principal, origin);

function descriptorFixture() {
  const add = (name, fields) => {
    const definition = pinned.operations[name];
    assert.match(bindings, new RegExp(`\\{Name: "${name}", Kind: (Read|List), Resource:`));
    const shape = pinned.shapes[definition.input];
    const members = Object.entries(shape.members).map(([key, value]) => ({
      name:key, location:value.location, locationName:value.locationName, ...pinned.shapes[value.shape],
      required:shape.required?.includes(key) || undefined,
    }));
    const paging = definition.paginator;
    if (paging) {
      const listShape = pinned.shapes[pinned.shapes[definition.output].members[paging.result_key].shape];
      const rowShape = pinned.shapes[listShape.member.shape];
      assert.ok(rowShape.members.Id && rowShape.members.Name);
    }
    return {name, method:definition.http.method, uri:definition.http.requestUri, members,
      ...(paging ? {items:paging.result_key, itemId:'Id', itemName:'Name',
        inputToken:paging.input_token, outputToken:paging.output_token} : {}), ...fields};
  };
  const resource = (kind, list, read) => ({kind, nameWire:'Name', idWire:'Id', ...(read ? {} : {parent:'application'}),
    operations:{list:add(list, read ? {} : {parent:'ApplicationId'}),
      ...(read ? {read:add(read, {lookup:'ApplicationId', lookupKey:'id'})} : {})}});
  return {services:[{model:'appconfig', serviceId:pinned.metadata.serviceId, apiVersion:pinned.metadata.apiVersion,
    protocol:pinned.metadata.protocol, signingName:pinned.metadata.signingName, iamPrefix:'appconfig',
    operations:['ListApplications', 'GetApplication', 'ListEnvironments', 'ListConfigurationProfiles'],
    resources:[resource('application','ListApplications','GetApplication'),
      resource('environment','ListEnvironments'), resource('configurationProfile','ListConfigurationProfiles')],
  }]};
}

const json = (value, options = {}) => new Response(JSON.stringify(value), {
  headers:{'content-type':'application/json; charset=utf-8'}, ...options,
});
const signal = () => new AbortController().signal;
const application = (Id, Name = 'Order service', Description = '') => ({Id, Name, Description});
const environment = (Id, ApplicationId) => ({Id, ApplicationId, Name:'QA', State:'READY_FOR_DEPLOYMENT'});
const profile = (Id, ApplicationId) => ({Id, ApplicationId, Name:'Release flags', Type:'AWS.AppConfig.FeatureFlags', LocationUri:'hosted'});

function fakeTransport(resolve, base = available()) {
  const calls = [];
  const request = async (...args) => {
    assert.equal(args.length, 2, 'no principal override');
    const [path, options] = args;
    assert.equal(options.method, 'GET');
    assert.equal(options.body, undefined);
    assert.equal(options.credentials, 'same-origin');
    assert.equal(options.redirect, 'error');
    assert.ok(options.signal instanceof AbortSignal);
    assert.equal(options.signal.aborted, false);
    const native = path !== descriptorPath;
    assert.deepEqual(options.headers, native ? {'X-Simulator-Service':'appconfig', 'X-Simulator-Region':base.region} : {});
    calls.push(path);
    return resolve(path, options);
  };
  return {calls, api:appConfigApplicationsClient({...base, request})};
}

test('canonical regional AppConfig bookmarks have one exact scope and do not replace the old catalog route', () => {
  for (const region of [east, west, 'ap-northeast-1', 'eu-west-1']) {
    const href = `#/ssm-appconfig?region=${region}`;
    assert.equal(appConfigApplicationsHref(region), href);
    assert.deepEqual(appConfigApplicationsRoute(href), {region});
  }
  for (const hash of ['#/ssm-appconfig', '#/ssm-appconfig/', '#/ssm-appconfig?region=',
    '#/ssm-appconfig?region=us-east-1&region=us-east-1', '#/ssm-appconfig?region=us-west-1',
    '#/ssm-appconfig?region=us-east-1&application=own1111', '#/ssm-appconfig?region=%75s-east-1',
    '#/ssm-appconfig?region=us-east-1?foo', '#/ssm-appconfig/own1111?region=us-east-1']) {
    assert.equal(appConfigApplicationsRoute(hash), null, hash);
  }
  assert.equal(appConfigApplicationsHref(''), null);
  assert.equal(appConfigApplicationsRoute('#/catalog?service=appconfig'), undefined);
  assert.equal(appConfigApplicationsRoute('#/ssm-documents?region=us-east-1'), undefined);
});

test('AppConfig discovery requires the actual authenticated local operator and an advertised regional model', () => {
  assert.equal(isAvailable(available()), true);
  assert.equal(isAvailable(available({capabilities:{...caps, principal:admin}, region:west, origin:'http://[::1]:49123'})), true);
  for (const patch of [
    {authenticationRequired:false}, {authenticationRequired:'true'}, {principal:'exercise'}, {principal:''},
    {origin:'https://example.test'}, {origin:'http://localhost:49123'}, {origin:'http://127.0.0.1:49123/foo'},
    {origin:'ftp://127.0.0.1'}, {origin:'http://127.0.0.1:80'}, {region:'us-west-1'},
    {capabilities:{...caps, identitySelection:false}}, {capabilities:{...caps, principal:'exercise'}},
    {capabilities:{...caps, principal:undefined}}, {capabilities:{...caps, regions:[west]}},
    {capabilities:{...caps, consoleScope:{parameterName:'/assigned', region:east}}},
    {capabilities:{...caps, consoleScope:{inventoryInstanceId:'i-00000000000000000', region:east}}},
    {capabilities:{...caps, consoleScope:{instanceId:'i-00000000000000000', region:east}}},
    {capabilities:{...caps, consoleScope:false}},
    {capabilities:{...caps, services:{catalog:{descriptors:descriptorPath, services:[summary, summary]}}}},
    {capabilities:{...caps, services:{catalog:{descriptors:'/unexpected', services:[summary]}}}},
    {capabilities:{...caps, services:{catalog:{descriptors:descriptorPath, services:[{...summary, operations:3}]}}}},
  ]) {
    const options = available(patch);
    assert.equal(isAvailable(options), false, JSON.stringify(patch));
    assert.equal(fakeTransport(() => assert.fail('restricted scope issued a read'),options).api, null);
  }
});

test('the exact modeled regional REST operations are required before any native AppConfig read', async () => {
  const good = descriptorFixture();
  assert.equal(appConfigNativeDescriptor(good), true);
  for (const change of [
    data => data.services.push(data.services[0]),
    data => data.services[0].global = true,
    data => data.services[0].apiVersion = '2020-01-01',
    data => data.services[0].signingName = 'appconfigdata',
    data => data.services[0].operations.push('ListApplications'),
    data => data.services[0].resources.push(data.services[0].resources[0]),
    data => data.services[0].resources[0].operations.read.lookupKey = 'name',
    data => data.services[0].resources[1].parent = 'environment',
    data => data.services[0].resources[1].operations.list.parent = 'EnvironmentId',
    data => data.services[0].resources[2].operations.list.method = 'POST',
    data => data.services[0].resources[2].operations.list.uri = '/applications/{ApplicationId}/profiles',
    data => data.services[0].resources[2].operations.list.members.find(x => x.name === 'NextToken').locationName = 'marker',
  ]) {
    const invalid = structuredClone(good);
    change(invalid);
    assert.equal(appConfigNativeDescriptor(invalid), false);
    const {api,calls} = fakeTransport(path => {
      assert.equal(path, descriptorPath);
      return json(invalid);
    });
    await assert.rejects(api.applications('',signal()),/not available/);
    assert.deepEqual(calls,[descriptorPath]);
  }
});

test('same display names stay distinct and detail validates the read ID before loading same-parent child definitions', async () => {
  const base = available({region:west});
  const first = 'owa1111', second = 'owa2222', env = 'env2222', conf = 'prf2222';
  const transport = fakeTransport(path => {
    if (path === descriptorPath) return json(descriptorFixture());
    if (path === '/applications?max_results=20') return json({Items:[application(first), application(second)]});
    if (path === '/applications/' + second) return json(application(second, 'Renamed by another owner read'));
    if (path === '/applications/' + second + '/environments?max_results=20') return json({Items:[environment(env,second)]});
    if (path === '/applications/' + second + '/configurationprofiles?max_results=20') return json({Items:[profile(conf,second)]});
    assert.fail(path);
  },base);
  const {api,calls} = transport;
  const listed = await api.applications('',signal());
  assert.deepEqual(listed.items.map(row => [row.name,row.id]), [['Order service',first], ['Order service',second]]);
  await assert.rejects(api.open({...listed.items[1]},signal()),/Invalid AppConfig/);
  const detail = await api.open(listed.items[1],signal());
  assert.equal(detail.application.id,second);
  assert.equal(detail.application.name,'Renamed by another owner read');
  assert.deepEqual(detail.environments.items.map(row => [row.id,row.state]), [[env,'READY_FOR_DEPLOYMENT']]);
  assert.deepEqual(detail.profiles.items.map(row => [row.id,row.type,row.location]), [[conf,'AWS.AppConfig.FeatureFlags','hosted']]);
  assert.throws(() => api.childPage({...detail.application},'environments','page-2',signal()),/Invalid AppConfig/);
  assert.throws(() => api.childPage(detail.application,'deployments','page-2',signal()),/Invalid AppConfig/);
  assert.deepEqual(calls,[descriptorPath,'/applications?max_results=20','/applications/'+second,
    '/applications/'+second+'/environments?max_results=20','/applications/'+second+'/configurationprofiles?max_results=20']);
});

test('whitespace-only saved application names get a visible ID without changing the native value', () => {
  for (const name of [' ', ' \t ', '\u00a0\u3000']) {
    const app = Object.freeze({name, id:'abc1234'});
    assert.deepEqual(appConfigApplicationLabel(app), {text:'abc1234', identity:'(abc1234)'});
    assert.equal(app.name, name);
  }
  const named = Object.freeze({name:'  候補 app  ', id:'def5678'});
  assert.deepEqual(appConfigApplicationLabel(named), {text:named.name, identity:named.name + ' (' + named.id + ')'});
  const peer = Object.freeze({name:'  ', id:'ghi9012'});
  assert.deepEqual(appConfigApplicationLabel(peer), {text:'ghi9012', identity:'(ghi9012)'});
});

test('a missing application, mismatched application ID or wrong parent cannot become a detail result', async () => {
  const id = 'app1111';
  for (const wrong of ['missing', 'id', 'environment', 'profile']) {
    const {api,calls} = fakeTransport(path => {
      if (path === descriptorPath) return json(descriptorFixture());
      if (path === '/applications?max_results=20') return json({Items:[application(id)]});
      if (path === '/applications/' + id) {
        if (wrong === 'missing') return json({Message:'Missing native AppConfig application'},{status:404});
        return json(application(wrong === 'id' ? 'abc1234' : id));
      }
      if (path.endsWith('/environments?max_results=20')) return json({Items:[environment('env1234', wrong === 'environment' ? 'abc1234' : id)]});
      if (path.endsWith('/configurationprofiles?max_results=20')) return json({Items:[profile('prf1234', wrong === 'profile' ? 'abc1234' : id)]});
      assert.fail(path);
    });
    const {items} = await api.applications('',signal());
    await assert.rejects(api.open(items[0],signal()), wrong === 'missing' ? /404: AppConfig request refused/ : /Invalid AppConfig/);
    assert.equal(calls.length, ['missing','id'].includes(wrong) ? 3 : 5);
  }
});

test('opaque cursors stay in their Region and do not duplicate or loop result rows', async () => {
  const app = 'app1234', continuation = 'next /?+=%';
  const param = new URLSearchParams({max_results:'20', next_token:continuation}).toString();
  const {api,calls} = fakeTransport(path => {
    if (path === descriptorPath) return json(descriptorFixture());
    if (path === '/applications?max_results=20') return json({Items:[application(app)], NextToken:continuation});
    if (path === '/applications?' + param) return json({Items:[application('app5678')]});
    if (path === '/applications/' + app) return json(application(app));
    if (path === '/applications/' + app + '/configurationprofiles?max_results=20') return json({Items:[]});
    if (path === '/applications/' + app + '/environments?max_results=20') return json({Items:[environment('env1234',app)], NextToken:continuation});
    if (path === '/applications/' + app + '/environments?' + param) return json({Items:[environment('env5678',app)]});
    assert.fail(path);
  });
  const first = appendAppConfigPage(null,await api.applications('',signal()));
  const next = await api.applications(first.next,signal());
  const combined = appendAppConfigPage(first,next);
  assert.deepEqual(combined.items.map(row => row.id),[app,'app5678']);
  assert.equal(combined.next,'');
  assert.throws(() => appendAppConfigPage(first,{items:next.items,next:first.next}),/inventory changed/);
  assert.throws(() => appendAppConfigPage(first,{items:first.items,next:''}),/inventory changed/);
  const detail = await api.open(first.items[0],signal());
  const child = await api.childPage(detail.application,'environments',detail.environments.next,signal());
  assert.deepEqual(child.items.map(row => row.id), ['env5678']);
  assert.equal(calls.filter(path => path === descriptorPath).length,1);
  for (const body of [{}, {Items:null}, {Items:[application(app),application(app)]}, {Items:[],NextToken:'more'}, {Items:[],NextToken:''}]) {
    const malformed = fakeTransport(path => path === descriptorPath ? json(descriptorFixture()) : json(body));
    await assert.rejects(malformed.api.applications('',signal()),/Invalid AppConfig/);
  }
});

test('out-of-order completions cannot issue follow-up reads or restore a retired scope', async () => {
  const retirement = appConfigReadSequence();
  const detailRequest = Promise.withResolvers();
  const id = 'app1234';
  const before = fakeTransport(path => {
    if (path === descriptorPath) return json(descriptorFixture());
    if (path === '/applications?max_results=20') return json({Items:[application(id,'East name')]});
    if (path === '/applications/' + id) return detailRequest.promise;
    assert.fail('retired detail issued a child read: ' + path);
  });
  const {items} = await before.api.applications('',retirement.begin().signal);
  const first = retirement.begin();
  const pending = before.api.open(items[0],first.signal);
  const after = fakeTransport(path => path === descriptorPath ? json(descriptorFixture()) : json({Items:[application(id,'West name')]}),
    available({region:west}));
  const current = retirement.begin();
  assert.equal(first.active(),false);
  assert.equal(first.signal.aborted,true);
  assert.equal(current.active(),true);
  assert.equal((await after.api.applications('',current.signal)).items[0].name,'West name');
  detailRequest.resolve(json(application(id,'Late East name')));
  await assert.rejects(pending,{name:'AbortError'});
  assert.deepEqual(before.calls,[descriptorPath,'/applications?max_results=20','/applications/'+id]);
  retirement.cancel();
  assert.equal(current.active(),false);
  assert.equal(current.signal.aborted,true);
});
