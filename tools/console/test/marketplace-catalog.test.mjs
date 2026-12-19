import test from 'node:test';
import assert from 'node:assert/strict';
import {CATALOG, REGION, cancelPath, cancellable, changeSetRows, collectPages, createInput, listChangeSetsInput, listEntitiesInput, parseBody, productRows, titleProblem} from '../src/marketplace-catalog.mjs';

test('the Catalog API is addressed in us-east-1 and the AWSMarketplace catalog', () => {
  assert.equal(REGION, 'us-east-1');
  assert.equal(CATALOG, 'AWSMarketplace');
});

test('an empty or 204 body is an empty object and other bodies are parsed', () => {
  assert.deepEqual([parseBody(''), parseBody(' \n'), parseBody(undefined), parseBody('{"ChangeSetId":"c"}')], [{}, {}, {}, {ChangeSetId: 'c'}]);
  assert.throws(() => parseBody('{'));
});

test('paging keeps the first request tokenless, sends each returned NextToken next and reports a long list as truncated', async () => {
  const seen = [];
  const pages = {undefined: {EntitySummaryList: [1, 2], NextToken: 'a'}, a: {EntitySummaryList: [3], NextToken: 'b'}, b: {EntitySummaryList: [4]}};
  const done = await collectPages(async token => { seen.push(token); return pages[token]; }, page => page.EntitySummaryList);
  assert.deepEqual(seen, [undefined, 'a', 'b']);
  assert.deepEqual(done, {items: [1, 2, 3, 4], truncated: false});
  let calls = 0;
  const endless = await collectPages(async () => { calls++; return {ChangeSetSummaryList: [calls], NextToken: 't' + calls}; }, page => page.ChangeSetSummaryList);
  assert.equal(endless.truncated, true);
  assert.equal(endless.items.length, 50);
  await assert.rejects(collectPages(async () => { throw Error('HTTP 403'); }, page => page.x), /HTTP 403/);
});

test('list requests name the catalog, the SaaS product type and the token only after the first page', () => {
  assert.deepEqual(listEntitiesInput(undefined), {Catalog: 'AWSMarketplace', EntityType: 'SaaSProduct', MaxResults: 50});
  assert.deepEqual(listEntitiesInput('t'), {Catalog: 'AWSMarketplace', EntityType: 'SaaSProduct', MaxResults: 50, NextToken: 't'});
  assert.deepEqual(listChangeSetsInput(''), {Catalog: 'AWSMarketplace', MaxResults: 20});
  assert.deepEqual(listChangeSetsInput('n'), {Catalog: 'AWSMarketplace', MaxResults: 20, NextToken: 'n'});
});

test('products and change sets become table rows', () => {
  assert.deepEqual(productRows([{EntityId: 'prod-1', Name: 'N', Visibility: 'Draft', LastModifiedDate: '2026-11-06T12:00:10Z', SaaSProductSummary: {ProductTitle: 'T', Visibility: 'Draft'}}, {EntityId: 'prod-2'}]),
    [{id: 'prod-1', title: 'T', visibility: 'Draft', modified: '2026-11-06T12:00:10Z'}, {id: 'prod-2', title: '', visibility: '', modified: ''}]);
  assert.deepEqual(changeSetRows([{ChangeSetId: 'c', ChangeSetName: 'n', Status: 'FAILED', StartTime: 's', EndTime: 'e', EntityIdList: ['a', 'b'], FailureCode: 'CLIENT_ERROR'}, {ChangeSetId: 'd', Status: 'PREPARING'}]),
    [{id: 'c', name: 'n', status: 'FAILED', started: 's', ended: 'e', entities: 'a, b', failure: 'CLIENT_ERROR'}, {id: 'd', name: '', status: 'PREPARING', started: '', ended: '', entities: '', failure: ''}]);
});

test('the product title is optional, at most 72 characters and free of control characters', () => {
  for (const good of ['', 'Title', 'x'.repeat(72), 'tab\there', '日本語'.repeat(24)]) assert.equal(titleProblem(good), '', good);
  assert.equal(titleProblem('x'.repeat(73)), 'length');
  assert.equal(titleProblem('a\u0001b'), 'control');
  assert.equal(titleProblem('a\u001fb'), 'control');
});

test('CreateProduct sends the title only when one is given', () => {
  assert.deepEqual(createInput('T').ChangeSet, [{ChangeType: 'CreateProduct', Entity: {Type: 'SaaSProduct@1.0'}, DetailsDocument: {ProductTitle: 'T'}}]);
  assert.deepEqual(createInput('').ChangeSet[0].DetailsDocument, {});
  assert.equal(createInput('').Catalog, 'AWSMarketplace');
});

test('only a PREPARING change set can be cancelled and its ID is escaped in the path', () => {
  assert.equal(cancellable({status: 'PREPARING'}), true);
  for (const status of ['SUCCEEDED', 'FAILED', 'CANCELLED', 'APPLYING']) assert.equal(cancellable({status}), false, status);
  assert.equal(cancellable(null), false);
  assert.equal(cancelPath('a b'), '/CancelChangeSet?catalog=AWSMarketplace&changeSetId=a%20b');
});
