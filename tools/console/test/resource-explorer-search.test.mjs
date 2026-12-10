import assert from 'node:assert/strict';
import test from 'node:test';
import {countLabel, searchInput, searchPage, tagText} from '../src/resource-explorer-search.mjs';

const page = (overrides = {}) => ({ViewArn: 'arn:aws:resource-explorer-2:us-east-1:000000000000:view/all/1', Count: {TotalResources: 1, Complete: true},
  Resources: [{Arn: 'arn:aws:codeconnections:us-east-1:000000000000:connection/x', Region: 'us-east-1', ResourceType: 'codeconnections:connection', Service: 'codeconnections',
    Properties: [{Name: 'tags', Data: [{Key: 'team', Value: 'a'}, {Key: 'env', Value: 'prod'}]}]}], ...overrides});

test('search input leaves out empty optional members so the default view is used', () => {
  assert.deepEqual(searchInput({query: 'service:ec2'}), {QueryString: 'service:ec2', MaxResults: 25});
  assert.deepEqual(searchInput({viewArn: ' arn:v ', nextToken: 'tok'}), {QueryString: '', MaxResults: 25, ViewArn: 'arn:v', NextToken: 'tok'});
  assert.throws(() => searchInput({query: 'a'.repeat(1281)}), RangeError);
});

test('a page is shown only with the official shape', () => {
  const shown = searchPage(page());
  assert.equal(shown.rows[0].tags, 'env=prod, team=a');
  assert.equal(shown.rows[0].type, 'codeconnections:connection');
  assert.equal(shown.total, 1);
  assert.equal(shown.next, '');
  for (const bad of [null, [], page({Resources: {}}), page({Count: {TotalResources: '1', Complete: true}}), page({ViewArn: 1}),
    page({Resources: [{Arn: 'a'}]}), page({Resources: [null]})]) assert.throws(() => searchPage(bad), TypeError);
});

test('tags appear only from the tags property and the count shows a reached cap', () => {
  assert.equal(tagText({}), '');
  assert.equal(tagText({Properties: [{Name: 'other', Data: []}]}), '');
  assert.equal(tagText({Properties: [{Name: 'tags', Data: 'x'}]}), '');
  assert.equal(countLabel({total: 1000, complete: false}), '1000+');
  assert.equal(countLabel({total: 3, complete: true}), '3');
  assert.equal(searchPage(page({NextToken: 'n'})).next, 'n');
});
