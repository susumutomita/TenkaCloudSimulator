import assert from 'node:assert/strict';
import test from 'node:test';
import {networkClient, sakuraNetworkEndpoint} from '../src/sakura-network.mjs';
import {requestFailure} from '../src/request-failure.mjs';

const endpoint = '/_simulator/providers/sakura/cloud/zone/tk1a/api/cloud/1.1';
const resources = ['switch', 'interface', 'packetfilter', 'bridge'];
const scope = {console: true, apiVersion: '1.1', zone: 'tk1a', service: 'IaaS network and shared resource configuration',
  endpoint, resources: [...resources, 'note', 'icon', 'sshkey']};
const capabilities = {providers: ['sakura'], sakuraNetwork: scope};
const invalid = /Invalid Sakura network/;
const lan = {ID: '100000000001', Name: 'local'};
const bridge = {ID: '100000000002', Name: 'branch'};
const nic = {ID: '100000000003', MACAddress: '02:17:48:76:E8:03', UserIPAddress: null,
  Server: {ID: '1', Name: 'web'}, Switch: null, PacketFilter: null};
const filter = {ID: '100000000004', Name: 'web ports'};
const rule = {Protocol: 'tcp', SourceNetwork: '10.0.0.0/24', SourcePort: '1024-65535',
  DestinationPort: '443', Action: 'allow', Description: '受信'};
const hash = 'a'.repeat(32);
const reply = (data, status = 200) => Response.json({is_ok: true, ...data}, {status});
const page = rows => ({From: 0, Count: rows.length, Total: rows.length, Interfaces: rows});
const success = {Success: true};

test('only the local network scope and literal resource operations can dispatch', async () => {
  assert.equal(sakuraNetworkEndpoint(capabilities), endpoint);
  for (const change of [{console: 1}, {apiVersion: '1.0'}, {zone: 'is1a'}, {service: 'Object Storage'},
    {resources: resources.slice(1)}, {endpoint: 'https://example.invalid' + endpoint}]) {
    assert.equal(sakuraNetworkEndpoint({...capabilities, sakuraNetwork: {...scope, ...change}}), null);
  }
  assert.equal(sakuraNetworkEndpoint({...capabilities, providers: ['aws']}), null);
  assert.equal(sakuraNetworkEndpoint({...capabilities, consoleScope: {instanceId: 'local'}}), null);
  const unexpected = () => assert.fail('Unexpected request');
  for (const bad of [endpoint + '?q', endpoint.replace('tk1a', '..'), '//' + endpoint, [endpoint]]) {
    await assert.rejects(networkClient(unexpected, bad).list('switch'), invalid);
  }
  const api = networkClient(unexpected, endpoint);
  for (const kind of ['sshkey', 'constructor', 'interface/1', ['switch']]) await assert.rejects(api.list(kind), invalid);
  for (const id of [1, '01', ['1'], '0', '1/to/bridge', '9223372036854775808']) {
    await assert.rejects(api.remove('switch', id), invalid);
    await assert.rejects(api.connect('interface', nic.ID, 'switch', id), invalid);
  }
  await assert.rejects(api.connect('switch', lan.ID, 'bridge', 'shared'), invalid);
  await assert.rejects(api.disconnect('interface', nic.ID, 'bridge'), invalid);
  await assert.rejects(api.create('interface', {}), invalid);
  await assert.rejects(api.update('interface', nic.ID, {Server: {ID: '2'}}), invalid);
  await assert.rejects(api.update('switch', lan.ID, {Name: 'a', Tags: []}), invalid);
  await assert.rejects(api.update('packetfilter', filter.ID, {Expression: []}), invalid);
});

test('management operations project native fields, pin the saved hash and send bodyless link changes', async () => {
  const signal = new AbortController().signal;
  const shared = {ID: '100000000000', Scope: 'shared'};
  const iface = {...nic, Switch: shared, PacketFilter: filter};
  const unbound = {...nic, ID: '100000000005', Server: null, MACAddress: '02:17:48:76:E8:05'};
  const sw = {...lan, Description: '', ServerCount: 1, Bridge: bridge};
  const fields = {Expression: [rule]};
  const saved = {...filter, Description: '', ...fields, ExpressionHash: 'b'.repeat(32)};
  const expected = [
    ['GET', 'interface', reply(page([{...iface, HostName: null, Switch: {...shared, Subnet: null}}, unbound]))],
    ['GET', 'switch/' + lan.ID, reply({Switch: {...sw, Tags: ['other'], Icon: {ID: '22'}}})],
    ['GET', 'bridge/' + bridge.ID, reply({Bridge: {...bridge, Description: '', SwitchInZone: {...lan, Scope: 'user'}}})],
    ['POST', 'interface', reply({...success, Interface: nic}, 201), {Interface: {Server: {ID: '1'}}}],
    ['PUT', 'interface/' + nic.ID, reply({...success, Interface: nic}), {Interface: {UserIPAddress: ''}}],
    ['PUT', 'packetfilter/' + filter.ID, reply({...success, PacketFilter: saved}), {PacketFilter: fields, OriginalExpressionHash: hash}],
    ['PUT', 'switch/' + lan.ID + '/to/bridge/' + bridge.ID, reply(success)],
    ['PUT', 'interface/' + nic.ID + '/to/switch/shared', reply(success)],
    ['PUT', 'interface/' + nic.ID + '/to/packetfilter/' + filter.ID, reply(success)],
    ['DELETE', 'interface/' + nic.ID + '/to/switch', reply(success)],
    ['DELETE', 'interface/' + nic.ID, reply(success)],
  ];
  const api = networkClient(async (path, options) => {
    const [method, suffix, response, body] = expected.shift();
    const headers = {Authorization: 'Basic ' + btoa('TCSIMSAKURA:dummy-local-only')};
    if (body) headers['Content-Type'] = 'application/json';
    assert.equal(path, endpoint + '/' + suffix);
    assert.equal(options.signal, signal);
    assert.deepEqual(options, {method, signal, headers, redirect: 'error', ...(body ? {body: JSON.stringify(body)} : {})});
    return response;
  }, endpoint, signal);
  assert.deepEqual(await api.list('interface'), [iface, unbound]);
  assert.deepEqual(await api.get('switch', lan.ID), sw);
  assert.deepEqual(await api.get('bridge', bridge.ID), {...bridge, Description: '', SwitchInZone: lan});
  assert.deepEqual(await api.create('interface', {Server: {ID: '1'}}), nic);
  assert.deepEqual(await api.update('interface', nic.ID, {UserIPAddress: ''}), nic);
  assert.deepEqual(await api.update('packetfilter', filter.ID, fields, hash), saved);
  await api.connect('switch', lan.ID, 'bridge', bridge.ID);
  await api.connect('interface', nic.ID, 'switch', 'shared');
  await api.connect('interface', nic.ID, 'packetfilter', filter.ID);
  await api.disconnect('interface', nic.ID, 'switch');
  await api.remove('interface', nic.ID);
  assert.equal(expected.length, 0);
});

test('partial lists, stale replies and failed changes never count as success', async () => {
  const client = data => networkClient(async () => reply(data), endpoint);
  for (const bad of [page([nic, nic]), {...page([nic]), Total: 2}, page([{...nic, Switch: {Scope: 'user'}}])]) {
    await assert.rejects(client(bad).list('interface'), invalid);
  }
  await assert.rejects(client({Interface: nic}).get('interface', '2'), invalid);
  await assert.rejects(client({...success, Interface: nic}).update('interface', nic.ID, {UserIPAddress: '10.0.0.1'}), invalid);
  await assert.rejects(client({Success: false}).remove('switch', lan.ID), invalid);
  const conflict = requestFailure({status: 409, text: 'changed'});
  const api = networkClient(async () => { throw conflict; }, endpoint);
  await assert.rejects(api.update('packetfilter', filter.ID, {Expression: []}, hash), e => e === conflict);
});
