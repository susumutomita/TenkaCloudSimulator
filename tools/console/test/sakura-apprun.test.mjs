import assert from 'node:assert/strict';
import test from 'node:test';
import {appRunClient, sakuraAppRunEndpoint} from '../src/sakura-apprun.mjs';
import {serviceAvailable, serviceFromHash} from '../src/console-navigation.mjs';
import {requestFailure} from '../src/request-failure.mjs';

const endpoint = '/_simulator/providers/sakura/cloud/api/apprun/1.0/apprun/api/';
const capability = {console: true, service: 'AppRun (shared) configuration', endpoint};
const user = {limit: {application_count: 5}};
const id = '019a3ad6-0000-7123-8123-000000000001';
const row = {id, name: 'web', status: 'UnHealthy', created_at: '2026-12-27T12:00:00.000000Z'};
const version = {...row, id: id.slice(0, -1) + '2', name: 'web-2'};
const page = (...data) => ({data, meta: {object_total: data.length, page_num: 1}});
const settings = {timeout_seconds: 60, port: 8080, min_scale: 0, max_scale: 1, scale_target_concurrency: 100};
const draft = {name: row.name, ...settings, image: 'example.invalid/web:1', component: 'frontend', max_cpu: '1', max_memory: '2Gi'};
const create = {name: row.name, ...settings, components: [{name: draft.component, max_cpu: '1', max_memory: '2Gi',
  deploy_source: {container_registry: {image: draft.image}}}]};
const app = {...row, public_url: '', ...create};
const traffic = [{version_name: version.name, is_latest_version: true, percent: 100}];
const reply = (body, status = 200) => Response.json(body, {status});
const failure = status => requestFailure({status, text: '{"error":{"message":"Native refusal"}}'});

test('AppRun requires the exact local capability and only accepts literal application IDs', async () => {
  const capabilities = {providers: ['sakura'], sakuraAppRun: capability};
  const route = serviceFromHash('#/sakura-apprun');
  assert.equal(route, 'sakura-apprun');
  assert.equal(serviceAvailable(route, capabilities), true);
  assert.equal(serviceAvailable(route, {...capabilities, consoleScope: {instanceId: 'i-local'}}), false);
  assert.equal(serviceAvailable(route, {providers: ['sakura'], sakura: capability}), false);
  assert.equal(sakuraAppRunEndpoint(capabilities), endpoint);
  assert.equal(sakuraAppRunEndpoint({...capabilities, providers: ['aws']}), null);
  for (const change of [{console: false}, {service: 'IaaS Disk configuration'}, {endpoint: 'https://other.invalid' + endpoint},
    {endpoint: endpoint + '?zone=x'}, {endpoint: endpoint + '../'}]) {
    assert.equal(sakuraAppRunEndpoint({...capabilities, sakuraAppRun: {...capability, ...change}}), null);
  }
  const client = appRunClient(() => assert.fail('Unexpected request'));
  for (const invalid of [id + '/versions', id + '?x', id + '\n', '../user', [id]]) {
    await assert.rejects(client.remove(invalid), /Invalid AppRun/);
  }
  for (const changes of [{}, {port: NaN}, {port: 80, components: []}, {all_traffic_available: true}]) {
    await assert.rejects(client.update(id, changes), /Invalid AppRun/);
  }
});

test('only a missing user offers registration, never an owner refusal or missing list', async () => {
  const denied = failure(403), missing = failure(404);
  assert.equal(await appRunClient(async () => { throw missing; }).list(), null);
  await assert.rejects(appRunClient(async () => { throw denied; }).list(), e => e === denied);
  await assert.rejects(appRunClient(async path => {
    if (path === endpoint + 'user') return reply(user);
    throw missing;
  }).list(), e => e === missing);
  const client = appRunClient(async (path, options) => {
    assert.equal(path, endpoint + 'user');
    assert.equal(options.method, 'POST');
    assert.equal(options.body, undefined);
    return reply(user, 201);
  });
  await client.register();
});

test('application reads project display fields and writes send only the chosen settings', async () => {
  const signal = new AbortController().signal;
  const expected = [
    ['GET', 'user', reply(user)], ['GET', 'applications', reply(page(app))],
    ['POST', 'applications', reply(app, 201), create],
    ['GET', 'applications/' + id, reply({...app, components: [{...app.components[0], env: [{key: 'A', value: 'private'}]}]})],
    ['GET', 'applications/' + id + '/versions', reply(page(version))],
    ['GET', 'applications/' + id + '/traffics', reply({data: traffic})],
    ['PATCH', 'applications/' + id, reply({...app, updated_at: row.created_at, port: 9099}), {port: 9099}],
    ['DELETE', 'applications/' + id, new Response(null, {status: 204})]
  ];
  const client = appRunClient(async (...args) => {
    const [method, suffix, response, body] = expected.shift();
    const headers = {Authorization: 'Basic ' + btoa('TCSIMSAKURA:dummy-local-only')};
    if (body) headers['Content-Type'] = 'application/json';
    if (body) args[1].body = JSON.parse(args[1].body);
    assert.deepEqual(args, [endpoint + suffix, {method, signal, headers, redirect: 'error', ...(body ? {body} : {})}]);
    return response;
  }, signal);
  assert.deepEqual(await client.list(), {limit: 5, apps: [row]});
  assert.equal(await client.create({...draft, env: [], server: 'extra'}), id);
  assert.deepEqual(await client.detail(id), {app: {...row, ...draft}, versions: [version], traffic});
  await client.update(id, {port: 9099});
  await client.remove(id);
  assert.equal(expected.length, 0);
});

test('reject incomplete lists, mismatched details, unsupported runtime claims and unconfirmed writes', async () => {
  for (const invalid of [page(app, app), {...page(app), data: []}, page({...app, status: 'Healthy'}), page({...app, public_url: 'https://example.invalid'})]) {
    const client = appRunClient(async path => reply(path === endpoint + 'user' ? user : invalid));
    await assert.rejects(client.list(), /Invalid AppRun/);
  }
  const client = appRunClient(async () => reply({...app, id: version.id}));
  await assert.rejects(client.detail(id), /Invalid AppRun/);
  const stale = appRunClient(async path => reply(path.endsWith('/versions') ? page(version) :
    path.endsWith('/traffics') ? {data: [{...traffic[0], version_name: 'missing'}]} : app));
  await assert.rejects(stale.detail(id), /Invalid AppRun/);
  await assert.rejects(client.update(id, {port: 8080}), /Invalid AppRun/);
  await assert.rejects(client.remove(id), /Invalid AppRun/);
});
