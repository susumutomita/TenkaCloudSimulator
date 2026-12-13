import test from 'node:test';
import assert from 'node:assert/strict';
import {MAX_PAGES, collectPages, domainRows, projectRows} from '../src/sagemaker-studio.mjs';

const list = {items: 'Domains', inputToken: 'NextToken', outputToken: 'NextToken'};

test('every page of a native list is followed through its NextToken', async () => {
  const pages = {'': {Domains: [{DomainId: 'd-a'}], NextToken: 't1'}, t1: {Domains: [{DomainId: 'd-b'}], NextToken: 't2'}, t2: {Domains: [{DomainId: 'd-c'}]}};
  const seen = [];
  const out = await collectPages(async input => {seen.push(input.NextToken || ''); return pages[input.NextToken || ''];}, list);
  assert.deepEqual(out.rows.map(r => r.DomainId), ['d-a', 'd-b', 'd-c']);
  assert.deepEqual(seen, ['', 't1', 't2']);
  assert.equal(out.complete, true);
});

test('an empty response body is an empty complete list', async () => {
  assert.deepEqual(await collectPages(async () => null, list), {rows: [], complete: true});
  assert.deepEqual(await collectPages(async () => ({}), list), {rows: [], complete: true});
});

test('a repeated token or an endless list stops and reports an incomplete walk', async () => {
  const repeated = await collectPages(async () => ({Domains: [{DomainId: 'd-a'}], NextToken: 'same'}), list);
  assert.equal(repeated.complete, false);
  assert.equal(repeated.rows.length, 2);
  let n = 0;
  const endless = await collectPages(async () => ({Domains: [], NextToken: 'n' + n++}), list);
  assert.equal(endless.complete, false);
  assert.equal(n, MAX_PAGES);
});

test('domain rows take connection metadata from the description and mark a failed description', () => {
  const rows = domainRows([{DomainId: 'd-a', DomainName: 'one', Status: 'InService'}, {DomainId: 'd-b', DomainName: 'two', Status: 'InService'}],
    {'d-a': {Status: 'InService', VpcId: 'vpc-1', SubnetIds: ['s-1', 's-2'], AppNetworkAccessType: 'VpcOnly'}});
  assert.deepEqual(rows[0], {id: 'd-a', name: 'one', status: 'InService', vpc: 'vpc-1', subnets: 's-1, s-2', access: 'VpcOnly', unavailable: false, error: ''});
  assert.equal(rows[1].unavailable, true);
  assert.equal(rows[1].error, '');
  assert.equal(domainRows([{DomainId: 'd-b'}], {}, {'d-b': 'Access denied'})[0].error, 'Access denied');
  assert.equal(rows[1].vpc, '');
});

test('project rows keep stored status and tolerate missing optional members', () => {
  assert.deepEqual(projectRows([{ProjectName: 'p', ProjectId: 'p-1', ProjectStatus: 'CreateCompleted'}]),
    [{id: 'p-1', name: 'p', status: 'CreateCompleted', description: ''}]);
});
