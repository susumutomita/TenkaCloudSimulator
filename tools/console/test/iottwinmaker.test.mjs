import assert from 'node:assert/strict';
import {test} from 'node:test';
import {collectPages, componentRows, componentTypesPath, entitiesPath, entityPath, errorText, latestOnly, pageBody, parseBody, propertyRows, serviceRequest, storePageToken, typeText, valueText} from '../src/iottwinmaker.mjs';

test('an empty or 204 body parses to an empty object and other shapes are refused', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"state":"DELETING"}'), {state: 'DELETING'});
  assert.throws(() => parseBody('[1]'));
  assert.throws(() => parseBody('null'));
});

test('a failure reports the service message or the status', () => {
  assert.equal(errorText(400, {message: 'bad'}), 'bad');
  assert.equal(errorText(404, {Message: 'gone'}), 'gone');
  assert.equal(errorText(403, {}), 'HTTP 403');
});

test('requests are routed to IoT TwinMaker in the chosen Region and list bodies are JSON', () => {
  const get = serviceRequest(entityPath('plant 1', 'p/1'), 'ap-northeast-1');
  assert.equal(get.path, '/workspaces/plant%201/entities/p%2F1');
  assert.deepEqual(get.options, {method: 'GET', headers: {'X-Simulator-Service': 'iottwinmaker', 'X-Simulator-Region': 'ap-northeast-1'}});
  const post = serviceRequest(entitiesPath('plant'), 'us-east-1', 'POST', pageBody(25, 'tok'));
  assert.equal(post.path, '/workspaces/plant/entities-list');
  assert.equal(post.options.headers['Content-Type'], 'application/json');
  assert.equal(post.options.body, '{"maxResults":25,"nextToken":"tok"}');
  assert.deepEqual(pageBody(25), {maxResults: 25});
  assert.equal(componentTypesPath('plant'), '/workspaces/plant/component-types-list');
});

test('every page is read from a tokenless first request until the service stops', async () => {
  const sent = [];
  const pages = [{workspaceSummaries: [{workspaceId: 'a'}], nextToken: 'n1'}, {workspaceSummaries: [{workspaceId: 'b'}], nextToken: 'n2'}, {workspaceSummaries: []}];
  const {pages: got, truncated} = await collectPages(async token => {sent.push(token); return pages[sent.length - 1];});
  assert.deepEqual(sent, [undefined, 'n1', 'n2']);
  assert.equal(got.length, 3);
  assert.equal(truncated, false);
  const bounded = await collectPages(async () => ({nextToken: 'again'}), 3);
  assert.equal(bounded.pages.length, 3);
  assert.equal(bounded.truncated, true);
});

test('page tokens keep the first page tokenless and store each token at the next index, also after Next twice', () => {
  let tokens = storePageToken([undefined], 0, 'p1');
  assert.deepEqual(tokens, [undefined, 'p1']);
  tokens = storePageToken(tokens, 1, 'p2');
  assert.deepEqual(tokens, [undefined, 'p1', 'p2']);
  tokens = storePageToken(tokens, 2, undefined);
  assert.deepEqual(tokens, [undefined, 'p1', 'p2']);
  assert.deepEqual(storePageToken(tokens, 0, 'q1'), [undefined, 'q1']);
  assert.deepEqual(storePageToken([], 0, 'p1'), [undefined, 'p1']);
});

test('values and data types are shown readably', () => {
  assert.equal(valueText({stringValue: 'SN-1'}), 'SN-1');
  assert.equal(valueText({integerValue: 0}), '0');
  assert.equal(valueText({longValue: 9007199254740993}), '9007199254740992');
  assert.equal(valueText({doubleValue: 1.5}), '1.5');
  assert.equal(valueText({booleanValue: false}), 'false');
  assert.equal(valueText({listValue: [{doubleValue: 1}, {doubleValue: 2.5}]}), '[1, 2.5]');
  assert.equal(valueText({mapValue: {b: {stringValue: 'y'}, a: {integerValue: 1}}}), '{a: 1, b: y}');
  assert.equal(valueText({relationshipValue: {targetEntityId: 'e1', targetComponentName: 'c'}}), '→ e1/c');
  assert.equal(valueText({relationshipValue: {targetEntityId: 'e1'}}), '→ e1');
  assert.equal(valueText(undefined), '');
  assert.equal(valueText({}), '');
  assert.equal(typeText({type: 'LIST', nestedType: {type: 'MAP', nestedType: {type: 'DOUBLE'}}}), 'LIST<MAP<DOUBLE>>');
  assert.equal(typeText(undefined), '');
});

test('property rows show the stored value, or the default marked as such, in name order', () => {
  const component = {properties: {
    rpm: {definition: {dataType: {type: 'INTEGER'}, defaultValue: {integerValue: 1200}, isInherited: true}},
    serial: {definition: {dataType: {type: 'STRING'}, isRequiredInEntity: true}, value: {stringValue: 'SN-1'}},
    feeds: {definition: {dataType: {type: 'RELATIONSHIP'}}}}};
  assert.deepEqual(propertyRows(component), [
    {name: 'feeds', type: 'RELATIONSHIP', required: false, inherited: false, value: '', fromDefault: false},
    {name: 'rpm', type: 'INTEGER', required: false, inherited: true, value: '1200', fromDefault: true},
    {name: 'serial', type: 'STRING', required: true, inherited: false, value: 'SN-1', fromDefault: false}]);
  assert.deepEqual(propertyRows(undefined), []);
  assert.deepEqual(componentRows({components: {b: {componentTypeId: 't2'}, a: {componentTypeId: 't1', description: 'd'}}}),
    [{name: 'a', componentTypeId: 't1', description: 'd'}, {name: 'b', componentTypeId: 't2', description: ''}]);
  assert.deepEqual(componentRows(null), []);
});

test('a later selection aborts the earlier load and the earlier answer, resolving last, is dropped', async () => {
  const loader = latestOnly();
  const first = loader.start();
  const second = loader.start();
  assert.equal(first.signal.aborted, true);
  assert.equal(first.live(), false);
  assert.equal(second.live(), true);
  const applied = [];
  const answer = (load, value, delay) => new Promise(resolve => setTimeout(() => {if (load.live()) applied.push(value); resolve();}, delay));
  await Promise.all([answer(first, 'entity-a', 20), answer(second, 'entity-b', 5)]);
  assert.deepEqual(applied, ['entity-b']);
  loader.stop();
  assert.equal(second.live(), false);
  assert.equal(loader.start().live(), true);
});
