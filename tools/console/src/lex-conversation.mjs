// Pure helpers and loaders of the Amazon Lex V2 panel. The panel sends the
// same REST JSON requests as the boto3 lexv2-models and lexv2-runtime clients
// and shows what the API returns.

const MAX_PAGES = 40;
export const PAGE_SIZE = 50;

export const panelOperations = ['ListBots', 'ListBotVersions', 'ListIntents', 'RecognizeText', 'GetSession', 'DeleteSession'];

const enc = encodeURIComponent;

export function headers(region) {
  return {'Content-Type': 'application/json', 'X-Simulator-Service': 'lex', 'X-Simulator-Region': region};
}

/** Parse a response body; an empty body (204) is an empty object. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected Amazon Lex response.');
  return value;
}

export function errorText(status, text) {
  try {
    const body = parseBody(text);
    if (body.message || body.Message) return body.message || body.Message;
  } catch { /* not JSON: the status says it */ }
  return 'HTTP ' + status;
}

async function call(request, region, method, path, input, signal) {
  const options = {method, signal, headers: headers(region)};
  if (input !== undefined) options.body = JSON.stringify(input);
  const response = await request(path, options);
  const text = await response.text();
  if (!response.ok) throw Error(errorText(response.status, text));
  return parseBody(text);
}

export const lists = {
  bots: () => ({path: '/bots/', member: 'botSummaries', row: b => ({id: b.botId, name: b.botName, status: b.botStatus})}),
  versions: bot => ({path: '/bots/' + enc(bot) + '/botversions/', member: 'botVersionSummaries',
    row: v => ({id: v.botVersion, name: v.botVersion, status: v.botStatus, description: v.description || ''})}),
  intents: (bot, locale) => ({path: '/bots/' + enc(bot) + '/botversions/DRAFT/botlocales/' + enc(locale) + '/intents/', member: 'intentSummaries',
    row: i => ({id: i.intentId, name: i.intentName, status: i.parentIntentSignature || '', description: i.description || ''})}),
};

/** Read every page of ListBots, following nextToken; a repeated token or too many pages end with an error. */
export async function allBots(request, region, signal) {
  const spec = lists.bots();
  const rows = [], seen = new Set();
  let token = '';
  for (let pages = 0; pages < MAX_PAGES; pages++) {
    const page = await call(request, region, 'POST', spec.path, token ? {maxResults: PAGE_SIZE, nextToken: token} : {maxResults: PAGE_SIZE}, signal);
    if (!Array.isArray(page[spec.member])) throw Error('Unexpected ListBots response.');
    rows.push(...page[spec.member].map(spec.row));
    token = page.nextToken || '';
    if (!token) return rows;
    if (seen.has(token)) throw Error('The page token repeated.');
    seen.add(token);
  }
  throw Error('The list has more than ' + MAX_PAGES + ' pages.');
}

/**
 * One section's loader with its own rows, error and pages. The first page is
 * tokenless; each returned nextToken is kept at the next page's index.
 * Starting a load aborts the previous one, and a response that arrives after
 * a newer load started, or after stop, is dropped.
 */
export function createPagedLoader(request, region, spec, publish) {
  let state = {rows: [], error: '', loading: false, page: 0, hasNext: false};
  let tokens = [''];
  let sequence = 0;
  let controller = null;
  const set = change => { state = {...state, ...change}; publish(state); };
  async function load(page) {
    if (page < 0 || page >= tokens.length) return;
    if (controller) controller.abort();
    controller = new AbortController();
    const mine = ++sequence;
    set({loading: true});
    try {
      const input = tokens[page] ? {maxResults: PAGE_SIZE, nextToken: tokens[page]} : {maxResults: PAGE_SIZE};
      const body = await call(request, region, 'POST', spec.path, input, controller.signal);
      if (mine !== sequence) return;
      if (!Array.isArray(body[spec.member])) throw Error('Unexpected list response.');
      tokens = tokens.slice(0, page + 1);
      if (body.nextToken) tokens[page + 1] = body.nextToken;
      set({rows: body[spec.member].map(spec.row), error: '', loading: false, page, hasNext: Boolean(body.nextToken)});
    } catch (error) {
      if (mine !== sequence) return;
      set({rows: [], error: error.message, loading: false, page, hasNext: false});
    }
  }
  return {
    state: () => state,
    refresh: () => { tokens = ['']; return load(0); },
    next: () => load(state.page + 1),
    previous: () => load(state.page - 1),
    stop: () => { sequence++; if (controller) controller.abort(); },
  };
}

export function sessionPath({bot, alias, locale, session}) {
  return '/bots/' + enc(bot) + '/botAliases/' + enc(alias) + '/botLocales/' + enc(locale) + '/sessions/' + enc(session);
}

/** The sessionId rule of the runtime model. */
export function validSession(value) {
  return /^[0-9a-zA-Z._:-]{2,100}$/.test(String(value || ''));
}

/** A readable summary of a runtime answer: messages, dialog action and slot values. */
export function turnView(body) {
  const state = body.sessionState || {};
  const intent = state.intent || {};
  const slots = Object.entries(intent.slots || {}).filter(([, slot]) => slot && slot.value)
    .map(([name, slot]) => ({name, value: slot.value.interpretedValue, original: slot.value.originalValue}));
  return {
    messages: (body.messages || []).map(m => m.content).filter(Boolean),
    action: state.dialogAction?.type || '',
    slotToElicit: state.dialogAction?.slotToElicit || '',
    intent: intent.name || '',
    state: intent.state || '',
    slots,
  };
}

export function recognize(request, region, target, text, signal) {
  return call(request, region, 'POST', sessionPath(target) + '/text', {text}, signal);
}

export function getSession(request, region, target, signal) {
  return call(request, region, 'GET', sessionPath(target), undefined, signal);
}

export function deleteSession(request, region, target, signal) {
  return call(request, region, 'DELETE', sessionPath(target), undefined, signal);
}
