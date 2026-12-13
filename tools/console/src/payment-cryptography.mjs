// Helpers of the AWS Payment Cryptography panel. The panel calls the same
// control-plane operations an SDK calls; nothing here computes a result.
export const PAYMENT_OPERATIONS = ['CreateKey', 'ListKeys', 'DeleteKey', 'RestoreKey', 'StartKeyUsage', 'StopKeyUsage', 'ListAliases', 'CreateAlias', 'DeleteAlias'];

// Key attribute presets the simulator creates. Each is a combination of the
// user guide page "Understanding key attributes".
export const KEY_PRESETS = [
  {id: 'aes-data', en: 'AES-256 data encryption key', ja: 'AES-256 データ暗号化キー', usage: 'TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY', algorithm: 'AES_256', modes: ['Encrypt', 'Decrypt', 'Wrap', 'Unwrap']},
  {id: 'tdes-data', en: 'TDES (three-key) data encryption key', ja: 'TDES（3 キー）データ暗号化キー', usage: 'TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY', algorithm: 'TDES_3KEY', modes: ['Encrypt', 'Decrypt', 'Wrap', 'Unwrap']},
  {id: 'cvk', en: 'TDES (two-key) card verification key', ja: 'TDES（2 キー）カード検証キー', usage: 'TR31_C0_CARD_VERIFICATION_KEY', algorithm: 'TDES_2KEY', modes: ['Generate', 'Verify']},
  {id: 'cmac', en: 'AES-128 CMAC key', ja: 'AES-128 CMAC キー', usage: 'TR31_M6_ISO_9797_5_CMAC_KEY', algorithm: 'AES_128', modes: ['Generate', 'Verify']},
  {id: 'hmac', en: 'HMAC-SHA256 key', ja: 'HMAC-SHA256 キー', usage: 'TR31_M7_HMAC_KEY', algorithm: 'HMAC_SHA256', modes: ['Generate', 'Verify']},
];

export function createKeyInput(preset) {
  return {Exportable: false, KeyAttributes: {KeyUsage: preset.usage, KeyClass: 'SYMMETRIC_KEY', KeyAlgorithm: preset.algorithm,
    KeyModesOfUse: Object.fromEntries(preset.modes.map(mode => [mode, true]))}};
}

const ALIAS_NAME = /^alias\/[a-zA-Z0-9/_-]+$/;
// The official AliasName constraints: the pattern and 7 to 256 characters.
export const aliasNameValid = name => typeof name === 'string' && name.length >= 7 && name.length <= 256 && ALIAS_NAME.test(name);

// An empty body (HTTP 204, or 200 without content) is an empty answer. A body
// that is not a JSON object is marked, so the caller reports the HTTP status.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body) {
  const message = body && !body.unreadable && (body.Message || body.message);
  return typeof message === 'string' && message ? message : 'HTTP ' + status;
}

// One control-plane call. A refusal or an unreadable answer is thrown with
// the service's message; it is never turned into an empty result.
export async function call(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal,
    headers: {'Content-Type': 'application/x-amz-json-1.0', 'X-Amz-Target': 'PaymentCryptographyControlPlane.' + operation, 'X-Simulator-Region': region},
    body: JSON.stringify(input || {})});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// A pager keeps the token that opens each page: the first page has none, and
// the NextToken of page n is stored at n+1.
export const newPager = () => ({tokens: [undefined], index: 0, more: false});

// Loads page `index` of a list operation and returns its rows and the pager
// that describes it. The page must already have a token (or be the first).
export async function loadPage(request, region, operation, member, pager, index, signal) {
  if (index < 0 || index >= pager.tokens.length) throw Error('That page has not been reached yet.');
  const token = pager.tokens[index];
  const body = await call(request, region, operation, token ? {NextToken: token} : {}, signal);
  if (!Array.isArray(body[member])) throw Error('The ' + operation + ' answer has no ' + member + ' list.');
  const tokens = pager.tokens.slice(0, index + 1);
  const more = typeof body.NextToken === 'string' && body.NextToken !== '';
  if (more) tokens[index + 1] = body.NextToken;
  return {rows: body[member], pager: {tokens, index, more}};
}

export function keyRow(key) {
  const attributes = key?.KeyAttributes || {};
  const modes = attributes.KeyModesOfUse || {};
  return {arn: key?.KeyArn || '', id: String(key?.KeyArn || '').split('/').pop(), usage: attributes.KeyUsage || '', algorithm: attributes.KeyAlgorithm || '',
    modes: Object.keys(modes).filter(mode => modes[mode] === true).sort().join(', '), state: key?.KeyState || '', enabled: key?.Enabled === true, checkValue: key?.KeyCheckValue || ''};
}

// The lifecycle actions the service accepts for a key in this state.
export function keyActions(row) {
  if (!row) return [];
  if (row.state === 'DELETE_PENDING') return ['RestoreKey'];
  if (row.state !== 'CREATE_COMPLETE') return [];
  return [row.enabled ? 'StopKeyUsage' : 'StartKeyUsage', 'DeleteKey'];
}
