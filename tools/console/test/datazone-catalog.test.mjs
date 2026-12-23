import assert from 'node:assert/strict';
import {test} from 'node:test';
import {assetInput, assetTypeInput, changeSetInput, collectPages, decisionInput, domainOptions, domainPath, dzRequest, errorText,
  latestGuard, listingRows, loadInto, newToken, parseBody, projectOptions, requestRows, statusType, subscriptionRequestInput,
  subscriptionRows} from '../src/datazone-catalog.mjs';

test('an empty or 204 body parses to an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.throws(() => parseBody('[]'));
  assert.throws(() => parseBody('null'));
});

test('a failure names the error type and message', () => {
  assert.equal(errorText(409, {message: 'already ACCEPTED'}, 'ConflictException:http://internal'), 'ConflictException: already ACCEPTED');
  assert.equal(errorText(403, {Message: 'denied'}, null), 'denied');
  assert.equal(errorText(500, {}, ''), 'HTTP 500');
});

test('a request carries the service, Region, query and JSON body', () => {
  const list = dzRequest('GET', domainPath('dzd_1') + '/subscriptions', 'ap-northeast-1', {query: {approverProjectId: 'p1', nextToken: undefined, status: ''}});
  assert.equal(list.path, '/v2/domains/dzd_1/subscriptions?approverProjectId=p1');
  assert.equal(list.options.headers['X-Simulator-Service'], 'datazone');
  assert.equal(list.options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(list.options.body, undefined);
  const search = dzRequest('POST', domainPath('dzd_1') + '/listings/search', 'us-east-1', {body: {searchText: 'sales'}});
  assert.equal(search.options.headers['Content-Type'], 'application/json');
  assert.equal(search.options.body, '{"searchText":"sales"}');
  assert.equal(domainPath('a/b'), '/v2/domains/a%2Fb');
});

test('pages are followed from a tokenless first request through each returned nextToken and stop at the bound', async () => {
  const sent = [];
  const pages = [{items: [{id: 'dzd_a', name: 'a'}], nextToken: 't1'}, {items: [{id: 'dzd_b', name: 'b'}], nextToken: 't2'}, {items: []}];
  const result = await collectPages(async token => {sent.push(token); return pages[sent.length - 1];});
  assert.deepEqual(sent, [undefined, 't1', 't2']);
  assert.equal(result.truncated, false);
  assert.deepEqual(domainOptions(result.pages), [{value: 'dzd_a', label: 'a (dzd_a)'}, {value: 'dzd_b', label: 'b (dzd_b)'}]);
  const bounded = [];
  const capped = await collectPages(async token => {bounded.push(token); return {items: [], nextToken: 'n' + bounded.length};}, 2);
  assert.deepEqual(bounded, [undefined, 'n1']);
  assert.equal(capped.truncated, true);
});

test('rows read the official members of projects, listings, requests and subscriptions', () => {
  assert.deepEqual(projectOptions([{items: [{id: 'p1', name: 'sales', createdBy: 'alice'}]}]), [{value: 'p1', label: 'sales (p1)', description: 'alice'}]);
  assert.deepEqual(listingRows([{items: [{assetListing: {listingId: 'l1', listingRevision: '2', name: 'Sales', entityId: 'a1', entityRevision: '3',
    entityType: 'Report', owningProjectId: 'p1'}}, {dataProductListing: {listingId: 'x'}}]}]),
  [{id: 'l1', revision: '2', name: 'Sales', description: '', asset: 'a1', assetRevision: '3', type: 'Report', owner: 'p1'}]);
  const request = {id: 'r1', status: 'PENDING', requestReason: 'why', createdBy: 'bob',
    subscribedListings: [{id: 'l1', name: 'Sales', revision: '2', ownerProjectId: 'p1', ownerProjectName: 'publisher'}],
    subscribedPrincipals: [{project: {id: 'p2', name: 'consumer'}}]};
  assert.deepEqual(requestRows([{items: [request, {...request, id: 'r2', status: 'REJECTED', decisionComment: 'no'}]}]), [
    {id: 'r1', status: 'PENDING', reason: 'why', listing: 'Sales', listingRevision: '2', publisher: 'publisher', subscriber: 'consumer', comment: '', requester: 'bob'},
    {id: 'r2', status: 'REJECTED', reason: 'why', listing: 'Sales', listingRevision: '2', publisher: 'publisher', subscriber: 'consumer', comment: 'no', requester: 'bob'}]);
  assert.deepEqual(subscriptionRows([{items: [{id: 's1', status: 'APPROVED', subscriptionRequestId: 'r1',
    subscribedListing: {id: 'l1', revision: '2', ownerProjectId: 'p1'}, subscribedPrincipal: {project: {id: 'p2'}}}]}]),
  [{id: 's1', status: 'APPROVED', listing: 'l1', listingRevision: '2', publisher: 'p1', subscriber: 'p2', request: 'r1'}]);
});

test('status indicators follow the documented states', () => {
  assert.equal(statusType('APPROVED'), 'success');
  assert.equal(statusType('ACCEPTED'), 'success');
  assert.equal(statusType('ACTIVE'), 'success');
  assert.equal(statusType('REVOKED'), 'stopped');
  assert.equal(statusType('REJECTED'), 'stopped');
  assert.equal(statusType('PENDING'), 'pending');
  assert.equal(statusType('INACTIVE'), 'info');
});

test('inputs carry exactly the members the API accepts', () => {
  assert.deepEqual(assetTypeInput('p1', 'Report', ''), {name: 'Report', owningProjectIdentifier: 'p1', formsInput: {}});
  assert.deepEqual(assetTypeInput('p1', 'Report', 'd'), {name: 'Report', owningProjectIdentifier: 'p1', formsInput: {}, description: 'd'});
  assert.deepEqual(assetInput('p1', 'Sales', 'Report', '', 'tok'), {name: 'Sales', owningProjectIdentifier: 'p1', typeIdentifier: 'Report', clientToken: 'tok'});
  assert.equal(assetInput('p1', 'Sales', 'Report', 'by quarter', 'tok').description, 'by quarter');
  assert.deepEqual(changeSetInput('UNPUBLISH', 'a1', 'tok'), {action: 'UNPUBLISH', entityType: 'ASSET', entityIdentifier: 'a1', clientToken: 'tok'});
  assert.deepEqual(subscriptionRequestInput('l1', 'p2', 'why', 'tok'), {requestReason: 'why', clientToken: 'tok',
    subscribedListings: [{identifier: 'l1'}], subscribedPrincipals: [{project: {identifier: 'p2'}}]});
  assert.deepEqual(decisionInput(''), {});
  assert.deepEqual(decisionInput('ok'), {decisionComment: 'ok'});
  assert.match(newToken(), /^console-[0-9a-z]+-[0-9a-z]+$/);
  assert.ok(newToken().length <= 128);
});

test('a load for an earlier selection that resolves last is dropped, and the newer one is shown', async () => {
  const guard = latestGuard();
  const state = {rows: null, error: null, loading: []};
  const sink = {rows: rows => {state.rows = rows;}, error: error => {state.error = error;}, loading: value => state.loading.push(value)};
  let releaseFirst;
  const first = guard.begin('domain-a/project-1');
  const firstLoad = loadInto(() => new Promise(resolve => {releaseFirst = () => resolve(['old project rows']);}), () => guard.current(first), sink);
  const second = guard.begin('domain-a/project-2');
  assert.equal(first.controller.signal.aborted, true);
  await loadInto(async () => ['new project rows'], () => guard.current(second), sink);
  releaseFirst();
  await firstLoad;
  assert.deepEqual(state.rows, ['new project rows']);
  assert.equal(guard.key(), 'domain-a/project-2');
  guard.clear();
  assert.equal(guard.current(second), false);
  assert.equal(guard.key(), null);
});

test('a failed list keeps its own error while another list still loads', async () => {
  const guard = latestGuard();
  const a = guard.begin('a');
  const errors = {listings: null, subscriptions: null};
  const rows = {listings: null, subscriptions: null};
  const sink = name => ({rows: value => {rows[name] = value;}, error: value => {errors[name] = value;}, loading: () => {}});
  await Promise.all([
    loadInto(async () => {throw Error('AccessDeniedException: not a member');}, () => guard.current(a), sink('listings')),
    loadInto(async () => ['s1'], () => guard.current(a), sink('subscriptions'))]);
  assert.equal(errors.listings, 'AccessDeniedException: not a member');
  assert.equal(rows.listings, null);
  assert.deepEqual(rows.subscriptions, ['s1']);
  assert.equal(errors.subscriptions, null);
  // A failure of a superseded load is not shown either.
  const b = guard.begin('b');
  const late = {error: null};
  await loadInto(async () => {throw Error('late');}, () => guard.current(a), {rows: () => {}, error: value => {late.error = value;}, loading: () => {}});
  assert.equal(late.error, null);
  assert.equal(guard.current(b), true);
});
