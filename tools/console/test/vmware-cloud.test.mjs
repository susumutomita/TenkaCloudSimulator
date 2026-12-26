import test from 'node:test';
import assert from 'node:assert/strict';
import {cell, fill, formBody, formFields, rowsOf, vmwareCloudScope} from '../src/vmware-cloud.mjs';
import {serviceAvailable, servicesForProvider, traceCapabilitiesForPrincipal} from '../src/console-navigation.mjs';

const scope = {console: true, endpoint: '/_simulator/providers/vmware-cloud', organization: '00000000-0000-4000-8000-000000000000', resources: [{id: 'sddcs'}], bounds: []};

test('the screen opens only for the owner that the host names', () => {
  assert.equal(vmwareCloudScope({vmwareCloud: scope}), scope);
  assert.equal(serviceAvailable('vmware-cloud', {vmwareCloud: scope}), true);
  assert.deepEqual(servicesForProvider('vmware', {vmwareCloud: scope}, 'SDDC').map(service => service.id), ['vmware-cloud']);
  for (const wrong of [{}, {vmwareCloud: {...scope, endpoint: 'https://example.com'}}, {vmwareCloud: {...scope, organization: '../x'}}, {vmwareCloud: scope, consoleScope: {region: 'us-east-1'}}]) {
    assert.equal(serviceAvailable('vmware-cloud', wrong), false);
  }
  // Another identity does not see what the one before it could.
  assert.equal(traceCapabilitiesForPrincipal({vmwareCloud: scope}, 1, 'other', {epoch: 1, principal: 'other'}).vmwareCloud, undefined);
});

test('rows, cells and paths come from the description', () => {
  assert.deepEqual(rowsOf({vpc_map: {a: {subnets: [{subnet_id: 's1'}]}, b: {subnets: [{subnet_id: 's2'}]}}}, 'vpc_map.*.subnets').map(row => row.subnet_id), ['s1', 's2']);
  assert.deepEqual(rowsOf({resource_config: {}}, 'resource_config.clusters'), []);
  assert.deepEqual(rowsOf([{id: 'x'}]), [{id: 'x'}]);
  assert.equal(cell({hosts: [1, 2]}, 'hosts.length'), '2');
  assert.equal(cell({compatible: false}, 'compatible'), 'false');
  assert.equal(cell({}, 'a.b'), '—');
  assert.equal(fill('/orgs/{org}/sddcs/{sddc}', {org: 'o', sddc: 'a/b'}), '/orgs/o/sddcs/a%2Fb');
});

test('a form keeps nested members, numbers and lists', () => {
  const fields = [{name: 'name', type: 'string', required: true}, {name: 'num_hosts', type: 'integer', required: true}, {name: 'skip', type: 'boolean'},
    {name: 'links', type: 'object', list: true, fields: [{name: 'account', type: 'string', required: true}, {name: 'subnets', type: 'string', list: true, required: true}]},
    {name: 'config', type: 'object', fields: [{name: 'delay', type: 'boolean'}]}];
  assert.deepEqual(formFields(fields).map(field => [field.key, !!field.required]), [['name', true], ['num_hosts', true], ['skip', false], ['links.account', false], ['links.subnets', false], ['config.delay', false]]);
  assert.deepEqual(formBody(fields, {name: 'one', num_hosts: '2', skip: false, 'links.account': 'a', 'links.subnets': 's1, s2', 'config.delay': true}),
    {name: 'one', num_hosts: 2, links: [{account: 'a', subnets: ['s1', 's2']}], config: {delay: true}});
  assert.deepEqual(formBody(fields, {name: 'one', num_hosts: ''}), {name: 'one'});
});
