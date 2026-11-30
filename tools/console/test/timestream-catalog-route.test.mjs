import assert from 'node:assert/strict';
import test from 'node:test';

import {
  TIMESTREAM_CATALOG_PRODUCT, timestreamCatalogAdmission, timestreamCatalogInitialSelection,
  timestreamCatalogModelFromHash, timestreamCatalogProduct, timestreamCatalogRegionFromHash,
  timestreamCatalogTableAvailable, timestreamCatalogTableFromHash, timestreamCatalogTableHref,
} from '../src/timestream-catalog-route.mjs';

const east = 'us-east-1', west = 'us-west-2';
const write = 'timestream-write', query = 'timestream-query';
const product = 'Amazon Timestream for LiveAnalytics';
const descriptorsPath = '/_simulator/v1/catalog/aws';
const type = (name, required) => ({name, type: 'string', ...(required && {required})});
const databaseName = 'DatabaseName', tableName = 'TableName';
const tableHash = (region, model = write) => `#/catalog?region=${region}&resource=table&service=${model}`;
const caps = fixture => fixture.capabilities.services.catalog;

// Bounded descriptor projection patterned on the simulator's native output.
// It exercises guards without a browser, SDK request or service invocation.
function fixture(region = east) {
  const base = {apiVersion: '2018-11-01', protocol: 'json', jsonVersion: '1.0',
    targetPrefix: 'Timestream_20181101', signingName: 'timestream', iamPrefix: 'timestream', account: '000000000000'};
  const list = (name, items, itemName, parent) => ({name, items, itemName, itemArn: 'Arn', method: 'POST', uri: '/',
    inputToken: 'NextToken', outputToken: 'NextToken', ...(parent && {parent}),
    members: [...(parent ? [type(parent)] : []), {name: 'MaxResults', type: 'integer', min: 1, max: 20}, type('NextToken')]});
  const descriptors = [{...base, model: query, title: product + ' Query', serviceId: 'Timestream Query',
    operations: ['DescribeEndpoints', 'Query'], resources: null},
  {...base, model: write, title: product, serviceId: 'Timestream Write',
    operations: ['CreateDatabase', 'CreateTable', 'DeleteDatabase', 'DeleteTable', 'DescribeDatabase', 'DescribeEndpoints',
      'DescribeTable', 'ListDatabases', 'ListTables', 'ListTagsForResource', 'TagResource', 'UntagResource', 'UpdateDatabase',
      'UpdateTable', 'WriteRecords'], resources: [
      {kind: 'database', nameWire: databaseName, arnWire: 'Arn', operations: {list: list('ListDatabases', 'Databases', databaseName)}},
      {kind: 'table', parent: 'database', nameWire: tableName, arnWire: 'Arn', operations: {
        list: list('ListTables', 'Tables', tableName, databaseName),
        read: {name: 'DescribeTable', method: 'POST', uri: '/', parent: databaseName, wrapper: 'Table',
          lookup: tableName, lookupKey: 'name', members: [type(databaseName, true), type(tableName, true)]},
      }},
    ]}];
  const services = descriptors.map(({model, title, serviceId, protocol, operations}) =>
    ({model, title, serviceId, protocol, operations: operations.length}));
  return {capabilities: {regions: [east, west, 'ap-northeast-1', 'eu-west-1'], services: {catalog: {descriptors: descriptorsPath, services}}},
    descriptors, region};
}

test('the genuine pair exposes one canonical Database product for whole LiveAnalytics and SDK aliases', () => {
  const current = fixture();
  assert.deepEqual(TIMESTREAM_CATALOG_PRODUCT, {model: write, title: product, category: 'database'});
  assert.equal(timestreamCatalogProduct(current), TIMESTREAM_CATALOG_PRODUCT);
  for (const search of ['Timestream', 'AWS Timestream', '  LIVEANALYTICS  ', 'Ｔｉｍｅｓｔｒｅａｍ', product, product + ' Query',
    'Timestream Write', 'Timestream Query', write, query]) {
    assert.equal(timestreamCatalogProduct({...current, query: search}), TIMESTREAM_CATALOG_PRODUCT, search);
  }
  for (const search of ['Timestream for InfluxDB', 'InfluxDB', 'Time', 'Timestream-Query + Timestream-Write', 'Timestream\nQuery',
    'Query', 'Databases', 'Query editor', 'SELECT *', 'Timestreaм', 'timestream-query/', null, 2]) {
    assert.equal(timestreamCatalogProduct({...current, query: search}), null, search);
  }
});

test('duplicate, missing or wrong model advertisements and handoffs fail closed', () => {
  const changes = [
    f => {caps(f).services.push(caps(f).services[0]);}, f => {caps(f).services.push(caps(f).services[1]);},
    f => {caps(f).services.pop();}, f => {caps(f).services.shift();},
    f => {caps(f).descriptors = '/_simulator/v1/catalog/other';}, f => {caps(f).services[0].serviceId = 'Timestream for InfluxDB';},
    f => {caps(f).services[0].operations = 1;}, f => {caps(f).services[1].operations = '15';},
    f => {caps(f).services[1].protocol = 'rest-json';}, f => {caps(f).services[1].title += ' definitions';},
    f => {f.capabilities.regions = [west];}, f => {delete f.capabilities.regions;}, f => {f.region = 'us-east-2';},
    f => {f.capabilities.regions.push('us-east-2'); f.region = 'us-east-2';},
    f => {f.capabilities.consoleScope = {region: east, parameterName: '/exercise'};}, f => {f.capabilities.consoleScope = {};},
  ];
  for (const change of changes) {
    const current = fixture();
    change(current);
    assert.equal(timestreamCatalogProduct(current), null, String(change));
    assert.equal(timestreamCatalogTableAvailable(current), false, String(change));
    assert.equal(timestreamCatalogTableHref(current), null, String(change));
  }
});

test('a checked named table route is same-Region and never usable during a write', () => {
  for (const region of [east, west, 'ap-northeast-1', 'eu-west-1']) {
    const current = fixture(region);
    assert.equal(timestreamCatalogTableAvailable(current), true);
    assert.equal(timestreamCatalogTableHref(current), tableHash(region));
    assert.equal(timestreamCatalogTableFromHash(timestreamCatalogTableHref(current)), 'table');
    assert.equal(timestreamCatalogTableHref({...current, writing: true}), null);
  }
  assert.equal(timestreamCatalogTableFromHash('#/catalog?service=timestream-write&resource=table&region=us-west-2'), 'table');
});

test('only the exact current native JSON 1.0 models prove the bridge', () => {
  const changes = [
    f => {f.descriptors = null;}, f => {f.descriptors.push(f.descriptors[0]);},
    f => {f.descriptors.push(f.descriptors[1]);}, f => {f.descriptors.pop();}, f => {f.descriptors.shift();},
    f => {f.descriptors[0].operations[1] = 'DescribeEndpoints';},
    f => {f.descriptors[0].operations[1] = 'PrepareQuery';},
    f => {f.descriptors[1].operations[14] = 'CreateBatchLoadTask';},
    f => {f.descriptors[0].operations.push('CancelQuery');},
    f => {f.descriptors[0].resources = [{kind: 'query'}];},
    f => {f.descriptors[0].signingName = 'timestream-query';},
    f => {f.descriptors[1].iamPrefix = 'timestream-write';},
    f => {f.descriptors[1].targetPrefix = 'Timestream_20181101_invalid';},
    f => {f.descriptors[1].jsonVersion = '1.1';}, f => {f.descriptors[1].apiVersion = '2026-11-29';},
    f => {f.descriptors[1].serviceId = 'Timestream Query';},
    f => {f.descriptors[0].account = '000000000013';}, f => {f.descriptors[0].global = true;},
    f => {f.descriptors[1].protocol = 'rest-json';},
  ];
  for (const change of changes) {
    const current = fixture();
    change(current);
    assert.equal(timestreamCatalogTableAvailable(current), false, String(change));
    assert.equal(timestreamCatalogTableHref(current), null, String(change));
  }
});

test('advertised names alone do not prove true database, table and exact parent read operations', () => {
  const changes = [
    r => {r.reverse();}, r => {r.push(r[1]);}, r => {r.push(r[0]);}, r => {r.pop();},
    ([db]) => {db.operations.list.itemName = 'Name';}, ([db]) => {db.operations.list.items = 'Items';},
    ([db]) => {db.operations.list.outputToken = 'Token';}, ([db]) => {db.operations.list.members[0].max = 100;},
    ([db]) => {db.operations.list.fixed = {MaxResults: 1};},
    ([db]) => {db.operations.list.members[1].required = true;},
    ([, t]) => {t.parent = 'project';}, ([, t]) => {delete t.operations.list.parent;},
    ([, t]) => {t.operations.list.members[0].name = 'TableName';}, ([, t]) => {t.operations.list.method = 'GET';},
    ([, t]) => {t.operations.list.uri = '/ListTables';}, ([, t]) => {t.operations.list.name = 'ListDatabases';},
    ([, t]) => {t.operations.read.parent = 'Name';}, ([, t]) => {t.operations.read.wrapper = 'TableDetails';},
    ([, t]) => {t.operations.read.lookupKey = 'arn';}, ([, t]) => {t.operations.read.lookup = 'DatabaseName';},
    ([, t]) => {t.operations.read.members[0].required = false;},
    ([, t]) => {t.operations.read.members[1].location = 'uri';},
    ([, t]) => {t.operations.read.members[1].name = 'DatabaseName';},
  ];
  for (const change of changes) {
    const current = fixture();
    change(current.descriptors[1].resources);
    assert.equal(timestreamCatalogTableAvailable(current), false, String(change));
    assert.equal(timestreamCatalogTableHref(current), null, String(change));
  }
});

test('plain historical named bookmarks keep their own model and deterministic Region, not a table subview', () => {
  for (const [hash, model, region] of [
    ['#/catalog?service=timestream-write', write, east],
    ['#/catalog?service=timestream-query', query, east],
    ['#/catalog?region=us-west-2&service=timestream-query', query, west],
    ['#/catalog?region=ap-northeast-1&service=timestream-write', write, 'ap-northeast-1'],
  ]) {
    assert.equal(timestreamCatalogTableFromHash(hash), undefined, hash);
    assert.equal(timestreamCatalogModelFromHash(hash), model, hash);
    assert.equal(timestreamCatalogRegionFromHash(hash), region, hash);
  }
  for (const hash of ['#/catalog', '#/catalog?service=ec2', '#/catalog?service=ecr&resource=images', '#/catalog?service=timestream-influxdb']) {
    assert.equal(timestreamCatalogTableFromHash(hash), undefined, hash);
    assert.equal(timestreamCatalogModelFromHash(hash), undefined, hash);
    assert.equal(timestreamCatalogRegionFromHash(hash), null, hash);
  }
  assert.equal(timestreamCatalogModelFromHash(tableHash(west)), write);
  assert.equal(timestreamCatalogRegionFromHash(tableHash(west)), west);
});

test('invalid or ambiguous table coordinates are distinguished from old bookmarks', () => {
  for (const hash of [tableHash('not-a-region'), tableHash('us-east-2'), tableHash(''), tableHash(east, query), tableHash(east, 'ecr'),
    tableHash(east) + '&resource=table', tableHash(east) + '&resource=other', tableHash(east) + '&%72esource=table',
    tableHash(east) + '&service=timestream-query', tableHash(east) + '&service=timestream-write',
    tableHash(east) + '&region=us-east-1', tableHash(east) + '&region=us-west-2',
    tableHash(east) + '&table=operator-pick',
    '#/catalog?service=timestream-write&resource=table', '#/catalog?region=us-east-1&resource=table',
    '#/catalog?region=us-east-1&service=timestream-write&resource=databases',
    '#/catalog?region=us-east-1&service=timestream-write&resource=',
    '#/catalog?region=us-east-1&service=timestream-write&resource=TABLE',
    '#/catalog?region=us-east-1&service=timestream-write&resource=table%0A',
    '#/catalog/tables?region=us-east-1&service=timestream-write&resource=table',
    '#/catalog?region=us-east-1&region=us-east-1&service=timestream-query',
    '#/catalog?region=bad&service=timestream-write', '#/catalog?service=timestream-query&service=timestream-write',
    '#/catalog?service=timestream-query&unknown=value', '#/catalog?service=Timestream-write',
    '#/catalog?service=timestream-write%0A', '#/catalog?service=timestream-query%2F', '#/catalog?service=%20timestream-query',
  ]) {
    assert.equal(timestreamCatalogTableFromHash(hash), null, hash);
    assert.equal(timestreamCatalogModelFromHash(hash), undefined, hash);
    assert.equal(timestreamCatalogRegionFromHash(hash), null, hash);
  }
});

test('named admission refuses before discovery for an invalid selector, misplaced resource or scoped handoff', () => {
  const current = fixture(west);
  assert.equal(timestreamCatalogAdmission(), 'generic');
  assert.equal(timestreamCatalogAdmission({...current, model: write}), 'named');
  assert.equal(timestreamCatalogAdmission({...current, model: query}), 'named');
  assert.equal(timestreamCatalogAdmission({...current, model: write, resource: 'table'}), 'named');
  for (const [model, resource] of [[undefined, null], [undefined, 'table'], [query, 'table'], [write, 'other'], ['appconfig', 'table']]) {
    assert.equal(timestreamCatalogAdmission({...current, model, resource}), 'invalid');
    assert.equal(timestreamCatalogInitialSelection({...current, model, resource}), null);
  }
  for (const capabilities of [undefined, {...current.capabilities, consoleScope: {region: west}},
    {...current.capabilities, regions: [east]}, {...current.capabilities, services: {catalog: {descriptors: '/elsewhere'}}}]) {
    for (const [model, resource] of [[write, 'table'], [write, undefined], [query, undefined]]) {
      assert.equal(timestreamCatalogAdmission({...current, capabilities, model, resource}), 'unavailable');
      assert.equal(timestreamCatalogInitialSelection({...current, capabilities, model, resource}), null);
    }
  }
});

test('only the checked descriptor selects the table; ordinary named Write and Query remain separate', () => {
  const active = fixture(west);
  assert.deepEqual(timestreamCatalogInitialSelection({...active, model: write, resource: 'table'}), {model: write, kind: 'table'});
  assert.deepEqual(timestreamCatalogInitialSelection({...active, model: write}), {model: write, kind: ''});
  assert.deepEqual(timestreamCatalogInitialSelection({...active, model: query}), {model: query, kind: ''});
  assert.equal(timestreamCatalogInitialSelection({...active, descriptors: undefined, model: write, resource: 'table'}), null);
  const missingTable = structuredClone(active);
  missingTable.descriptors[1].resources.pop();
  assert.equal(timestreamCatalogInitialSelection({...missingTable, model: write, resource: 'table'}), null);
  assert.deepEqual(timestreamCatalogInitialSelection({...missingTable, model: write}), {model: write, kind: ''});
  const justWrite = structuredClone(active);
  justWrite.descriptors.shift();
  caps(justWrite).services.shift();
  assert.deepEqual(timestreamCatalogInitialSelection({...justWrite, model: write}), {model: write, kind: ''});
  assert.equal(timestreamCatalogAdmission({...justWrite, model: write, resource: 'table'}), 'unavailable');
  const justQuery = structuredClone(active);
  justQuery.descriptors.pop();
  caps(justQuery).services.pop();
  assert.deepEqual(timestreamCatalogInitialSelection({...justQuery, model: query}), {model: query, kind: ''});
  assert.equal(timestreamCatalogTableHref(justQuery), null);
  const drift = structuredClone(active);
  drift.descriptors[0].resources = [{kind: 'table'}];
  assert.equal(timestreamCatalogInitialSelection({...drift, model: query}), null);
});

test('live regional navigation advertises one Timestream product and valid catalog URL', async () => {
  const {servicesForProvider, serviceFromHash} = await import('../src/console-navigation.mjs');
  const {capabilities} = fixture(west);
  const rows = servicesForProvider('aws',capabilities,'Timestream Query',west);
  assert.deepEqual(rows.map(({id,category,href})=>({id,category,href})),[
    {id:'timestream-liveanalytics', category:'database', href:'#/catalog?region=us-west-2&service=timestream-write'},
  ]);
  assert.equal(serviceFromHash(rows[0].href),'catalog');
  assert.equal(serviceFromHash('#/timestream-liveanalytics'),null);
  assert.deepEqual(servicesForProvider('gcp',capabilities,'Timestream',west),[]);
  const scoped = {...capabilities, consoleScope:{region:west, parameterName:'/synthetic'}};
  assert.deepEqual(servicesForProvider('aws',scoped,'Timestream',west),[]);
});

test('malformed named variants cannot fall through to generic service or carry a Region', () => {
  for (const hash of ['#/catalog?region=us-west-2&service=timestream-writee',
    '#/catalog?region=us-west-2&service=timestream-query-extra',
    '#/catalog?region=invalid&service=timestream-write']) {
    assert.equal(timestreamCatalogModelFromHash(hash),undefined);
    assert.equal(timestreamCatalogTableFromHash(hash),null);
    assert.equal(timestreamCatalogRegionFromHash(hash),null);
  }
  assert.equal(timestreamCatalogTableFromHash('#/catalog?service=timestream-influxdb'),undefined);
});
