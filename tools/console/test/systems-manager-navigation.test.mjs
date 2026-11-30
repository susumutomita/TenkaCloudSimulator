import {systemsManagerRouteRegion} from '../src/console-navigation.mjs';
import assert from 'node:assert/strict';
import {test} from 'node:test';
import {
  hashForService, isSystemsManagerRoute, serviceAvailable, serviceFromHash, serviceProduct,
  servicesForProvider, systemsManagerHref, systemsManagerSections,
} from '../src/console-navigation.mjs';
import {normalizeFavorites, toggleFavorite} from '../src/console-favorites.mjs';

const east = 'us-east-1', west = 'us-west-2';
const documents = {definitionOnly: true, execution: false, operations: ['ListDocuments', 'ListDocumentVersions', 'GetDocument']};
const services = {
  ssm: {operations: ['DescribeParameters', 'GetParameter', 'PutParameter', 'DeleteParameter'], documentManagement: documents,
    customInventory: {enabled: true, operations: ['PutInventory', 'ListInventoryEntries']}},
  catalog: {descriptors: '/_simulator/v1/catalog/aws', services: [
    {model: 'ssm-incidents', title: 'AWS Systems Manager Incident Manager', serviceId: 'SSM Incidents', operations: 8},
    {model: 'appconfig', title: 'AWS AppConfig', serviceId: 'AppConfig', operations: 23},
  ]},
  ec2: {console: true, operations: ['DescribeInstances', 'DescribeVpcs']},
};
const caps = {services};
const ids = entries => entries.map(entry => entry.id);
const browse = (options = caps, query = '') => servicesForProvider('aws', options, query);
const links = (options, region = west) => systemsManagerSections(options, region).map(({id, href}) => [id, href]);

test('ordinary Home and Services browse one Systems Manager product with actual available leaf targets', () => {
  const menu = browse().filter(entry => serviceProduct(entry.id) === 'ssm');
  assert.deepEqual(menu.map(({id, category, targetId, route}) => [id, category, targetId, route]),
    [['ssm', 'management', 'ssm', '/parameters']]);
  assert.equal(menu[0].label, 'Systems Manager');
  assert.deepEqual(links(caps), [['ssm', '#/parameters?region=us-west-2'], ['ssm-documents', '#/ssm-documents?region=us-west-2']]);
  assert.deepEqual(links({services: {ssm: {}}}), [['ssm', '#/parameters?region=us-west-2']]);
  assert.deepEqual(links({services: {ssm: {...services.ssm, documentManagement: {...documents, execution: true}}}}),
    [['ssm', '#/parameters?region=us-west-2']]);
  assert.deepEqual(links({services: {}}), []);
  assert.equal(serviceAvailable('ssm-inventory', caps), false);
  assert.equal(serviceAvailable('ssm-session', caps), false);
});

test('exact AWS product and document terms select one product without swallowing explicit Incident Manager search', () => {
  for (const search of ['Systems Manager', 'AWS Systems Manager', 'ＳＳＭ', 'システムマネージャー', 'Parameter Store', 'パラメータ']) {
    assert.deepEqual(browse(caps, search).map(({id, targetId}) => [id, targetId]), [['ssm', 'ssm']], search);
  }
  for (const search of ['Documents', 'SSM Documents', 'AWS Systems Manager Documents', 'ドキュメント']) {
    assert.deepEqual(browse(caps, search).map(({id, targetId}) => [id, targetId]), [['ssm', 'ssm-documents']], search);
  }
  assert.deepEqual(ids(browse(caps, 'AWS Systems Manager Incident Manager')), ['catalog']);
  assert.deepEqual(ids(browse(caps, 'Incident Manager')), ['catalog']);
  assert.deepEqual(ids(browse(caps, 'AppConfig')), ['catalog']);
  assert.deepEqual(browse(caps, 'Inventory'), []);
  assert.deepEqual(browse(caps, 'Session Manager'), []);
  assert.deepEqual(browse({services: {ssm: {}}}, 'SSM Documents'), []);
  assert.deepEqual(servicesForProvider('gcp', caps, 'Systems Manager'), []);
});

test('bound inventory, instance and parameter handoffs keep their existing selectors and direct paths', () => {
  const instance = 'i-0123456789abcdef0';
  for (const [scope, expectedMenu, route] of [
    [{inventoryInstanceId: instance, region: east}, ['ssm-inventory'], '/ssm-inventory'],
    [{instanceId: instance, region: east}, ['ec2', 'ssm-session'], '/session-manager'],
    [{parameterName: '/assigned', region: east}, ['ssm'], '/parameters'],
  ]) {
    const allowed = expectedMenu.at(-1), scoped = {...caps, consoleScope: scope};
    assert.deepEqual(ids(browse(scoped)), expectedMenu);
    assert.deepEqual(ids(browse(scoped, 'AWS Systems Manager')), [allowed]);
    assert.deepEqual(links(scoped, west), [[allowed, `#${route}?region=${east}`]]);
    assert.equal(serviceFromHash(`#${route}?region=${east}`), allowed);
    assert.equal(serviceAvailable('ssm-documents', scoped), false);
    assert.equal(systemsManagerHref('ssm-documents', scoped, west), null);
    assert.equal(serviceAvailable('catalog', scoped), false);
  }
  const disabledInventory = {consoleScope: {inventoryInstanceId: instance, region: east},
    services: {...services, ssm: {...services.ssm, customInventory: {enabled: false, operations: ['PutInventory', 'ListInventoryEntries']}}}};
  assert.deepEqual(browse(disabledInventory), []);
  assert.deepEqual(links(disabledInventory), []);
});

test('bookmarked direct routes and exact Parameter Store coordinates survive grouping', () => {
  for (const [id, path] of [['ssm', '/parameters'], ['ssm-documents', '/ssm-documents'],
    ['ssm-inventory', '/ssm-inventory'], ['ssm-session', '/session-manager']]) {
    assert.ok(isSystemsManagerRoute(id));
    assert.equal(hashForService(id), path);
    for (const hash of [`#${path}`, `#${path}?region=${west}`, `#/${id}`]) assert.equal(serviceFromHash(hash), id, hash);
  }
  assert.equal(serviceFromHash('#/parameters?region=us-west-2&parameter=%2Fassigned%2Fnote'), 'ssm');
  assert.equal(systemsManagerHref('ssm', caps), '#/parameters');
  assert.equal(systemsManagerHref('ssm', caps, west), '#/parameters?region=us-west-2');
  assert.equal(systemsManagerHref('ssm-documents', caps, east), '#/ssm-documents?region=us-east-1');
  assert.equal(systemsManagerHref('ssm-session', caps, west), null);
  assert.equal(systemsManagerHref('ssm-inventory', caps, west), null);
  assert.equal(systemsManagerHref('ssm-appconfig', caps, west), null);
  assert.equal(systemsManagerHref('logs', caps, west), null);
});

test('saved child shortcuts collapse to the product without granting any scope', () => {
  assert.deepEqual(normalizeFavorites(['ssm-documents', 's3', 'ssm-inventory', 'ssm-session', 'ssm', 'gcp-dns']), ['ssm', 's3']);
  assert.deepEqual(toggleFavorite(['ssm-inventory', 's3'], 'ssm-documents'), ['s3']);
  assert.deepEqual(toggleFavorite(['s3'], 'ssm-session'), ['s3', 'ssm']);
  assert.equal(systemsManagerHref('ssm-session', caps, west), null);
});

test('legacy Systems Manager bookmarks restore the same Region during startup and history traversal', () => {
  assert.equal(systemsManagerRouteRegion('#/parameters'), 'us-east-1');
  assert.equal(systemsManagerRouteRegion('#/ssm'), 'us-east-1');
  assert.equal(systemsManagerRouteRegion('#/session-manager'), 'us-east-1');
  assert.equal(systemsManagerRouteRegion('#/ssm-documents?region=us-west-2'), 'us-west-2');
  assert.equal(systemsManagerRouteRegion('#/cloudwatch/logs'), null);
});
