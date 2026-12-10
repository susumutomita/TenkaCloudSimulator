// Pure helpers of the Savings Plans panel. The offerings it shows come only from
// the operator-supplied synthetic file; nothing here is an AWS price.

export const SERVICE = 'savingsplans';
// The service is global and served at us-east-1 only.
export const REGION = 'us-east-1';

// A success may carry an empty body (DeleteQueuedSavingsPlan, TagResource).
export function parseBody(text) {
  return text ? JSON.parse(text) : {};
}

// tokens[i] is the token that fetches page i; page 0 is fetched without one.
export function storeNextToken(tokens, index, next) {
  const out = tokens.slice(0, index + 1);
  if (next) out[index + 1] = next;
  return out;
}

export function pageRequest(tokens, index, maxResults) {
  const input = {maxResults};
  if (index > 0) input.nextToken = tokens[index];
  return input;
}

export function hasNext(tokens, index) {
  return typeof tokens[index + 1] === 'string' && tokens[index + 1] !== '';
}

const COMMITMENT = /^[0-9]{1,7}(\.[0-9]{1,5})?$/;
const WHOLE = /^[0-9]{1,12}$/;

// Build the CreateSavingsPlan input, or say why the form cannot be sent.
export function purchaseInput({offering, commitment, upfront, purchaseTime}) {
  if (!offering) return {error: 'offering'};
  const value = (commitment || '').trim();
  if (!COMMITMENT.test(value) || Number(value) < 0.001 || Number(value) > 1000000) return {error: 'commitment'};
  const input = {savingsPlanOfferingId: offering.offeringId, commitment: value};
  if (offering.paymentOption === 'Partial Upfront') {
    const amount = (upfront || '').trim();
    if (!WHOLE.test(amount)) return {error: 'upfront'};
    input.upfrontPaymentAmount = amount;
  } else if ((upfront || '').trim()) return {error: 'upfront-unsupported'};
  const when = (purchaseTime || '').trim();
  if (when) {
    const stamp = Date.parse(when);
    if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z$/.test(when) || Number.isNaN(stamp)) return {error: 'purchaseTime'};
    input.purchaseTime = Math.floor(stamp / 1000);
  }
  return {input};
}

export function canReturn(plan) {
  return plan?.state === 'active';
}

export function canDeleteQueued(plan) {
  return plan?.state === 'queued';
}

export function statusType(state) {
  return {active: 'success', queued: 'pending', returned: 'stopped', 'queued-deleted': 'stopped', retired: 'stopped'}[state] || 'info';
}

export function planRows(response) {
  return (response?.savingsPlans || []).map(plan => ({
    id: plan.savingsPlanId, arn: plan.savingsPlanArn, state: plan.state, type: plan.savingsPlanType,
    payment: plan.paymentOption, commitment: plan.commitment + ' ' + plan.currency + '/h',
    start: plan.start, end: plan.end, returnableUntil: plan.returnableUntil,
    returnable: canReturn(plan), deletable: canDeleteQueued(plan)
  }));
}

export function offeringOptions(responses) {
  return responses.flatMap(r => r?.searchResults || []).map(o => ({
    value: o.offeringId, label: o.description + ' (' + o.paymentOption + ', ' + Math.round(o.durationSeconds / 31536000) + 'y)', offering: o
  }));
}
