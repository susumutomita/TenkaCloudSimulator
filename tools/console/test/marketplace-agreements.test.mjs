import test from 'node:test';
import assert from 'node:assert/strict';
import {marketplaceClient} from '../src/marketplace-agreements.mjs';

const signal = new AbortController().signal;
const entity = 'prod-123456789abcd';
const code = 'a'.repeat(25);
const agreementRequestId = 'ar-abc';
const proposalSummary = {resources:[{id:entity, type:'SaaSProduct'}]};
const draft = {agreementRequestId, status:'DRAFT', approvalRequirement:'NOT_REQUIRED', createdAt:1234, proposalSummary};
const trial = {freeTrialPricingTerm:{id:'trial', duration:'P7D', grants:[{dimensionKey:'users', maxQuantity:1}]}};

test('the same product retry keeps its token across catalog ID and product code inputs', async () => {
  const writes = [];
  const client = marketplaceClient(async (path, {headers, body}) => {
    assert.equal(headers['X-Simulator-Region'], 'us-east-1');
    assert.equal(headers['X-Simulator-Service'], 'aws-marketplace');
    if (!body) {
      assert.equal(path, '/DescribeEntity?catalog=AWSMarketplace&entityId=' + entity);
      return Response.json({EntityIdentifier:entity + '@1', EntityType:'SaaSProduct@1.0',
        DetailsDocument:{Description:{ProductCode:code, Visibility:'Draft'}}});
    }
    assert.equal(path, '/');
    assert.equal(headers['X-Amz-Target'], 'AWSMPCommerceService_v20200301.CreateAgreementRequest');
    assert.equal(headers['Content-Type'], 'application/x-amz-json-1.0');
    writes.push(JSON.parse(body));
    if (writes.length === 1) throw Error('No response');
    return Response.json({agreementRequestId});
  });
  await assert.rejects(client.create(signal, entity), /No response/);
  assert.equal(await client.create(signal, code), agreementRequestId);
  assert.ok(writes[0].clientToken);
  assert.deepEqual(writes[1], writes[0]);
  assert.deepEqual(writes[0], {intent:'NEW', agreementProposalIdentifier:'ap-' + code,
    requestedTerms:[{id:'trial'}], clientToken:writes[0].clientToken});
  await assert.rejects(client.create(signal, entity + '&extra=1'));
  assert.equal(writes.length, 2);
});

test('review refuses to offer acceptance for different grants or incomplete trial terms', async () => {
  let page = {terms:[trial]};
  const client = marketplaceClient(async (_, {headers}) =>
    Response.json(headers['X-Amz-Target'].endsWith('.GetAgreementRequest') ? draft : page));
  assert.deepEqual(await client.review(signal, agreementRequestId), {...draft, term:trial.freeTrialPricingTerm});
  for (page of [{terms:[trial], nextToken:'more'}, {terms:[trial, {}]},
    {terms:[{...trial, recurringPaymentTerm:{}}]},
    {terms:[{freeTrialPricingTerm:{...trial.freeTrialPricingTerm, grants:[]}}]}]) {
    await assert.rejects(client.review(signal, agreementRequestId));
  }
});

test('a cancelled trial cannot show stale access or an entitlement for another product', async () => {
  const agreementId = 'ag-1';
  const pages = {
    DescribeAgreement:{agreementId, proposalSummary, status:'CANCELLED', endTime:3456},
    GetAgreementTerms:{acceptedTerms:[trial]},
    GetAgreementEntitlements:{agreementEntitlements:[{status:'PROVISIONED'}]},
    GetEntitlements:{Entitlements:[{ProductCode:'b'.repeat(25), Dimension:'users', Value:{IntegerValue:1}, ExpirationDate:3456}]},
  };
  const client = marketplaceClient(async (_, {headers, body}) => {
    const [service, op] = headers['X-Amz-Target'].split('.');
    if (op === 'GetEntitlements') {
      assert.equal(headers['Content-Type'], 'application/x-amz-json-1.1');
      assert.equal(service, 'AWSMPEntitlementService');
      assert.deepEqual(JSON.parse(body), {ProductCode:code});
    }
    return Response.json(pages[op]);
  });
  await assert.rejects(client.details(signal, agreementId), /Unexpected Marketplace/);
  await assert.rejects(client.seller(signal, code), /Unexpected Marketplace/);
  pages.GetAgreementEntitlements.agreementEntitlements[0].status = 'DEPROVISIONED';
  pages.GetEntitlements.Entitlements = [];
  assert.equal((await client.details(signal, agreementId)).entitlement.status, 'DEPROVISIONED');
  assert.equal((await client.seller(signal, code)).entitlement, undefined);
});
