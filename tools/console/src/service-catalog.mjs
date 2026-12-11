// Pure helpers for the AWS Service Catalog products and provisioned products panel.
export const TARGET = 'AWS242ServiceCatalogService.';
export const PROVISIONED_NAME = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/;
export const PRINCIPAL_ARN = /^arn:aws:iam::[0-9]{12}:(user|role|group)\/[\x21-\x7e]+$/;

const text = value => String(value ?? '').trim();

// An empty body (for example a 204) is an empty object, never a crash.
export function parseBody(raw) {
  const value = String(raw ?? '').trim();
  return value ? JSON.parse(value) : {};
}

export async function call(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Amz-Target': TARGET + operation, 'X-Simulator-Service': 'servicecatalog', 'X-Simulator-Region': region}, body: JSON.stringify(input)});
  const body = parseBody(await response.text());
  if (!response.ok) throw Error(body.message || body.Message || 'HTTP ' + response.status);
  return body;
}

// A pager keeps the first page tokenless and stores each returned token at
// the index of the page it opens.
export const firstPager = () => ({tokens: [undefined], index: 0});
export function afterPage(pager, next) {
  const tokens = pager.tokens.slice(0, pager.index + 1);
  if (next) tokens[pager.index + 1] = next;
  return {tokens, index: pager.index};
}
export const hasNext = pager => pager.tokens.length > pager.index + 1;
export const move = (pager, step) => ({tokens: pager.tokens, index: Math.max(0, Math.min(pager.tokens.length - 1, pager.index + step))});
export function pageInput(pager, input = {}) {
  const token = pager.tokens[pager.index];
  return token ? {...input, PageToken: token} : {...input};
}

// "Key=Value" lines become ProvisioningParameters; a repeated or empty key is refused.
export function parameters(raw) {
  const out = [], seen = new Set();
  for (const line of String(raw ?? '').split('\n')) {
    if (!line.trim()) continue;
    const at = line.indexOf('=');
    const key = (at < 0 ? line : line.slice(0, at)).trim();
    if (at < 0 || !key) return {error: 'Write each parameter as Key=Value.'};
    if (seen.has(key)) return {error: 'The parameter ' + key + ' is repeated.'};
    seen.add(key);
    out.push({Key: key, Value: line.slice(at + 1)});
  }
  return {value: out};
}

// The SDKs fill the idempotency tokens; the console sends a fresh one per click.
export const TOKEN = /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$/;
export const newToken = () => globalThis.crypto.randomUUID();

// Returns {body} for ProvisionProduct, or {error} naming the first problem.
export function provisionBody(form, token = newToken()) {
  const name = text(form.name), product = text(form.product), version = text(form.version);
  if (!product) return {error: 'Choose a product.'};
  if (!version) return {error: 'Choose a version.'};
  if (!PROVISIONED_NAME.test(name)) return {error: 'Names start with a letter or digit and use up to 128 letters, digits, dots, hyphens or underscores.'};
  const parsed = parameters(form.parameters);
  if (parsed.error) return parsed;
  const body = {ProductId: product, ProvisioningArtifactId: version, ProvisionedProductName: name, ProvisioningParameters: parsed.value, ProvisionToken: token};
  if (text(form.path)) body.PathId = text(form.path);
  return {body};
}

export const terminateBody = (id, token = newToken()) => ({ProvisionedProductId: id, TerminateToken: token});

export function grantBody(portfolio, principal) {
  if (!text(portfolio)) return {error: 'Enter the portfolio ID.'};
  if (!PRINCIPAL_ARN.test(text(principal))) return {error: 'Enter an IAM user, role or group ARN.'};
  return {body: {PortfolioId: text(portfolio), PrincipalARN: text(principal), PrincipalType: 'IAM'}};
}

// The JSON protocol sends timestamps as epoch seconds.
export function when(seconds) {
  const n = Number(seconds);
  return Number.isFinite(n) && seconds !== undefined && seconds !== null ? new Date(n * 1000).toISOString().replace('.000Z', 'Z') : '';
}

export function productRow(detail) {
  const summary = detail?.ProductViewSummary || {};
  return {id: summary.ProductId || '', name: summary.Name || '', owner: summary.Owner || '', created: when(detail?.CreatedTime), arn: detail?.ProductARN || ''};
}

export function provisionedRow(item) {
  return {id: item.Id || '', name: item.Name || '', status: item.Status || '', message: item.StatusMessage || '', product: item.ProductId || '',
    version: item.ProvisioningArtifactId || '', created: when(item.CreatedTime), record: item.LastRecordId || ''};
}

export function recordSummary(detail) {
  const errors = (detail?.RecordErrors || []).map(e => (e.Code ? e.Code + ': ' : '') + (e.Description || ''));
  return {id: detail?.RecordId || '', status: detail?.Status || '', type: detail?.RecordType || '', errors};
}

// Runs every named list loader, each independent of the others, and returns
// each list's outcome as listOutcome records it: one denied list does not
// leave the others empty, and every table shows its own error.
export async function loadLists(loaders) {
  const names = Object.keys(loaders);
  const results = await Promise.allSettled(names.map(name => loaders[name]()));
  return results.reduce((errors, r, i) => listOutcome(errors, names[i], r.status === 'rejected' ? r.reason : null), {});
}

// listOutcome records the result of loading one list: its error message, or
// null after a successful load. The other lists keep theirs.
export function listOutcome(errors, list, error) {
  return {...errors, [list]: error ? (error.message || String(error)) : null};
}
