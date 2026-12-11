import test from 'node:test';
import assert from 'node:assert/strict';
import {afterPage, call, loadLists, listOutcome, firstPager, grantBody, hasNext, move, pageInput, parameters, parseBody, productRow, provisionBody, provisionedRow, recordSummary, terminateBody, TOKEN, when} from '../src/service-catalog.mjs';

test('call sends the JSON 1.1 target and region, and handles empty and error bodies', async () => {
  const seen = [];
  const fake = (status, body) => async (path, options) => { seen.push({path, options}); return {ok: status < 300, status, text: async () => body}; };
  assert.deepEqual(await call(fake(200, '{"ProductViewDetails":[]}'), 'ap-northeast-1', 'SearchProductsAsAdmin', {}), {ProductViewDetails: []});
  assert.equal(seen[0].options.headers['X-Amz-Target'], 'AWS242ServiceCatalogService.SearchProductsAsAdmin');
  assert.equal(seen[0].options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(seen[0].options.headers['Content-Type'], 'application/x-amz-json-1.1');
  assert.deepEqual(await call(fake(204, ''), 'us-east-1', 'DisassociateProductFromPortfolio', {}), {});
  await assert.rejects(call(fake(400, '{"__type":"ResourceInUseException","message":"in use"}'), 'us-east-1', 'DeleteProduct', {}), /in use/);
  await assert.rejects(call(fake(501, ''), 'us-east-1', 'CreateConstraint', {}), /HTTP 501/);
  assert.deepEqual(parseBody('  '), {});
});

test('the pager keeps the first page tokenless and follows Next twice', () => {
  let pager = firstPager();
  assert.deepEqual(pageInput(pager, {PageSize: 20}), {PageSize: 20});
  pager = afterPage(pager, 'token-2');
  assert.ok(hasNext(pager));
  pager = move(pager, 1);
  assert.deepEqual(pageInput(pager), {PageToken: 'token-2'});
  pager = afterPage(pager, 'token-3');
  pager = move(pager, 1);
  assert.deepEqual(pageInput(pager), {PageToken: 'token-3'});
  pager = afterPage(pager, undefined);
  assert.equal(hasNext(pager), false);
  assert.deepEqual(pager.tokens, [undefined, 'token-2', 'token-3']);
  pager = move(pager, -2);
  assert.deepEqual(pageInput(pager), {});
  // A new first page discards tokens beyond it.
  assert.deepEqual(afterPage(pager, 'other').tokens, [undefined, 'other']);
});

test('parameters parse Key=Value lines and refuse repeated or keyless lines', () => {
  assert.deepEqual(parameters('Env=dev\n\nName = a=b'), {value: [{Key: 'Env', Value: 'dev'}, {Key: 'Name', Value: ' a=b'}]});
  assert.deepEqual(parameters(''), {value: []});
  assert.ok(parameters('Env').error);
  assert.ok(parameters('=x').error);
  assert.ok(parameters('A=1\nA=2').error);
});

test('provisionBody builds ProvisionProduct and refuses what the API refuses', () => {
  const form = {product: 'prod-1', version: 'pa-1', name: 'web', parameters: 'Env=dev', path: ''};
  assert.deepEqual(provisionBody(form, 'tok-1').body, {ProductId: 'prod-1', ProvisioningArtifactId: 'pa-1', ProvisionedProductName: 'web', ProvisioningParameters: [{Key: 'Env', Value: 'dev'}], ProvisionToken: 'tok-1'});
  // ProvisionToken and TerminateToken are required members; each request gets a fresh, valid one.
  const first = provisionBody(form).body.ProvisionToken, second = provisionBody(form).body.ProvisionToken;
  assert.ok(TOKEN.test(first) && TOKEN.test(second) && first !== second);
  assert.deepEqual(terminateBody('pp-1', 'tok-2'), {ProvisionedProductId: 'pp-1', TerminateToken: 'tok-2'});
  assert.ok(TOKEN.test(terminateBody('pp-1').TerminateToken));
  assert.equal(provisionBody({...form, path: 'lpv3-1'}).body.PathId, 'lpv3-1');
  for (const bad of [{product: ''}, {version: ''}, {name: ''}, {name: '-web'}, {name: 'a b'}, {name: 'x'.repeat(129)}, {parameters: 'oops'}]) {
    assert.ok(provisionBody({...form, ...bad}).error, JSON.stringify(bad));
  }
});

test('grantBody accepts IAM user, role and group ARNs only', () => {
  assert.deepEqual(grantBody(' port-1 ', 'arn:aws:iam::000000000000:role/builder').body, {PortfolioId: 'port-1', PrincipalARN: 'arn:aws:iam::000000000000:role/builder', PrincipalType: 'IAM'});
  assert.ok(grantBody('', 'arn:aws:iam::000000000000:role/a').error);
  for (const bad of ['arn:aws:iam:::role/a*', 'arn:aws:iam::000000000000:policy/a', 'role/a']) assert.ok(grantBody('port-1', bad).error, bad);
});

test('rows read epoch-second timestamps and tolerate missing members', () => {
  const created = Date.UTC(2026, 11, 1, 8, 0, 0) / 1000;
  assert.equal(when(created + 0.25), '2026-12-01T08:00:00.250Z');
  assert.equal(when(created), '2026-12-01T08:00:00Z');
  assert.equal(when(undefined), '');
  assert.deepEqual(productRow({ProductViewSummary: {ProductId: 'prod-1', Name: 'app', Owner: 'IT'}, CreatedTime: created, ProductARN: 'arn'}),
    {id: 'prod-1', name: 'app', owner: 'IT', created: '2026-12-01T08:00:00Z', arn: 'arn'});
  assert.equal(productRow({}).id, '');
  assert.deepEqual(provisionedRow({Id: 'pp-1', Name: 'web', Status: 'ERROR', StatusMessage: 'denied'}).message, 'denied');
  assert.deepEqual(recordSummary({RecordId: 'rec-1', Status: 'FAILED', RecordErrors: [{Code: 'AccessDenied', Description: 'no'}]}).errors, ['AccessDenied: no']);
  assert.deepEqual(recordSummary(undefined).errors, []);
});

test('loadLists runs every list and reports each failure without skipping the rest', async () => {
  const loaded = [];
  const failed = await loadLists({
    products: async () => { throw Error('AccessDeniedException: SearchProductsAsAdmin'); },
    provisioned: async () => { loaded.push('provisioned'); }});
  assert.equal(failed.products, 'AccessDeniedException: SearchProductsAsAdmin');
  assert.deepEqual(loaded, ['provisioned']);
  assert.deepEqual(await loadLists({a: async () => {}, b: async () => {}}), {a: null, b: null});
});

test('each list keeps its own load error, and a later load of one list clears only its own', async () => {
  let errors = await loadLists({
    products: async () => { throw Error('AccessDeniedException: SearchProductsAsAdmin'); },
    provisioned: async () => {}});
  assert.deepEqual(errors, {products: 'AccessDeniedException: SearchProductsAsAdmin', provisioned: null});
  errors = listOutcome(errors, 'provisioned', Error('ThrottlingException: ScanProvisionedProducts'));
  assert.deepEqual(errors, {products: 'AccessDeniedException: SearchProductsAsAdmin', provisioned: 'ThrottlingException: ScanProvisionedProducts'});
  errors = listOutcome(errors, 'provisioned', null);
  assert.deepEqual(errors, {products: 'AccessDeniedException: SearchProductsAsAdmin', provisioned: null});
  errors = listOutcome(errors, 'products', null);
  assert.deepEqual(errors, {products: null, provisioned: null});
});
