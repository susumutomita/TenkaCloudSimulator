import {CATALOG, REGION, SERVICE, parseBody} from './marketplace-catalog.mjs';

const codePattern = /^[a-z0-9]{25}$/;
const entityPattern = /^prod-[a-z0-9]{13}$/;
export const validProduct = value => codePattern.test(value) || entityPattern.test(value);
export const validRequest = value => /^ar-[A-Za-z0-9]{1,61}$/.test(value);

function check(valid) {
  if (!valid) throw Error('Unexpected Marketplace response.');
}

// The trial is the only supported term. Never offer to accept if the server
// sends different grants, an additional page, or a second pricing term.
function trial(terms, token) {
  const term = terms?.[0]?.freeTrialPricingTerm;
  const grant = term?.grants?.[0];
  check(!token && terms?.length === 1 && term?.id === 'trial' && Object.keys(terms[0]).length === 1
    && term.duration === 'P7D'
    && term.grants?.length === 1 && grant?.dimensionKey === 'users' && grant.maxQuantity === 1);
  return term;
}

function validSummary(result) {
  return result?.agreementId && Number.isFinite(result.endTime)
    && entityPattern.test(result.proposalSummary?.resources?.[0]?.id)
    && ['ACTIVE','EXPIRED','CANCELLED'].includes(result.status);
}

export function marketplaceClient(request) {
  async function call(signal, op, input) {
    signal.throwIfAborted();
    const headers = {'X-Simulator-Service':SERVICE, 'X-Simulator-Region':REGION};
    const init = {headers, signal, mode:'same-origin', redirect:'error', cache:'no-store'};
    let path = '/';
    if (op === 'DescribeEntity') {
      path = '/DescribeEntity?catalog=' + CATALOG + '&entityId=' + encodeURIComponent(input);
    } else {
      const seller = op === 'GetEntitlements';
      headers['Content-Type'] = seller ? 'application/x-amz-json-1.1' : 'application/x-amz-json-1.0';
      headers['X-Amz-Target'] = (seller ? 'AWSMPEntitlementService.' : 'AWSMPCommerceService_v20200301.') + op;
      init.method = 'POST';
      init.body = JSON.stringify(input);
    }
    const response = await request(path, init);
    if (!response.ok) throw Object.assign(Error(op), {status:response.status});
    const value = parseBody(await response.text());
    signal.throwIfAborted();
    return value;
  }

  async function code(signal, product) {
    if (codePattern.test(product)) return product;
    check(entityPattern.test(product));
    const item = await call(signal, 'DescribeEntity', product);
    const info = item.DetailsDocument?.Description;
    check(item.EntityIdentifier?.split('@')[0] === product && item.EntityType === 'SaaSProduct@1.0'
      && info?.Visibility === 'Draft' && codePattern.test(info.ProductCode));
    return info.ProductCode;
  }

  // A retry after a lost response must address the same draft.
  let pending;
  async function create(signal, product) {
    const id = await code(signal, product);
    if (pending?.id !== id) pending = {id, token:crypto.randomUUID()};
    const result = await call(signal, 'CreateAgreementRequest', {
      intent:'NEW', agreementProposalIdentifier:'ap-' + id, requestedTerms:[{id:'trial'}], clientToken:pending.token,
    });
    check(validRequest(result.agreementRequestId));
    pending = undefined;
    return result.agreementRequestId;
  }

  async function review(signal, agreementRequestId) {
    check(validRequest(agreementRequestId));
    const result = await call(signal, 'GetAgreementRequest', {agreementRequestId});
    check(result.agreementRequestId === agreementRequestId);
    if (result.status === 'ACCEPTED' && result.agreementId) return details(signal, result.agreementId);
    check(result.status === 'DRAFT' && result.approvalRequirement === 'NOT_REQUIRED'
      && entityPattern.test(result.proposalSummary?.resources?.[0]?.id) && Number.isFinite(result.createdAt));
    const page = await call(signal, 'GetAgreementRequestTerms', {agreementRequestId});
    return {...result, term:trial(page.terms, page.nextToken)};
  }

  async function details(signal, agreementId) {
    const input = {agreementId};
    const result = await call(signal, 'DescribeAgreement', input);
    check(result.agreementId === agreementId && validSummary(result));
    const terms = await call(signal, 'GetAgreementTerms', input);
    const page = await call(signal, 'GetAgreementEntitlements', input);
    const entitlement = page.agreementEntitlements?.[0];
    check(!page.nextToken && page.agreementEntitlements?.length === 1
      && entitlement?.status === (result.status === 'ACTIVE' ? 'PROVISIONED' : 'DEPROVISIONED'));
    return {...result, term:trial(terms.acceptedTerms, terms.nextToken), entitlement};
  }

  async function accept(signal, agreementRequestId) {
    check(validRequest(agreementRequestId));
    const result = await call(signal, 'AcceptAgreementRequest', {agreementRequestId});
    check(result.agreementId);
    return result.agreementId;
  }

  async function list(signal, nextToken) {
    const page = await call(signal, 'SearchAgreements', {
      catalog:CATALOG, sort:{sortBy:'EndTime', sortOrder:'DESCENDING'}, maxResults:10, nextToken,
    });
    check(Array.isArray(page.agreementViewSummaries) && page.agreementViewSummaries.every(validSummary));
    return page;
  }

  async function seller(signal, product) {
    const ProductCode = await code(signal, product);
    const page = await call(signal, 'GetEntitlements', {ProductCode});
    check(!page.NextToken && Array.isArray(page.Entitlements) && page.Entitlements.length <= 1
      && page.Entitlements.every(item => item.ProductCode === ProductCode && item.Dimension === 'users'
        && item.Value?.IntegerValue === 1 && Number.isFinite(item.ExpirationDate)));
    return {ProductCode, entitlement:page.Entitlements[0]};
  }

  return {create, review, accept, details, list, seller,
    cancel:(signal, agreementId) => call(signal, 'CancelAgreement', {agreementId})};
}
