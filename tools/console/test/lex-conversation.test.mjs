import assert from 'node:assert/strict';
import test from 'node:test';
import {allBots, createPagedLoader, deleteSession, errorText, getSession, headers, lists, panelOperations, parseBody, recognize, sessionPath, turnView,
  validSession, PAGE_SIZE} from '../src/lex-conversation.mjs';

const reply = (status, body) => ({ok: status < 400, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)});

test('the panel needs the list and runtime operations it calls', () => {
  assert.deepEqual(panelOperations, ['ListBots', 'ListBotVersions', 'ListIntents', 'RecognizeText', 'GetSession', 'DeleteSession']);
  assert.deepEqual(headers('ap-northeast-1'), {'Content-Type': 'application/json', 'X-Simulator-Service': 'lex', 'X-Simulator-Region': 'ap-northeast-1'});
  assert.equal(lists.intents('BOT1234567', 'en_US').path, '/bots/BOT1234567/botversions/DRAFT/botlocales/en_US/intents/');
  assert.equal(sessionPath({bot: 'B', alias: 'A', locale: 'en_US', session: 'a b'}), '/bots/B/botAliases/A/botLocales/en_US/sessions/a%20b');
});

test('bodies, errors and session identifiers', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('  '), {});
  assert.throws(() => parseBody('[]'), /Unexpected/);
  assert.equal(errorText(404, '{"message":"Alias x does not exist."}'), 'Alias x does not exist.');
  assert.equal(errorText(502, '<html>'), 'HTTP 502');
  assert.equal(errorText(500, ''), 'HTTP 500');
  for (const id of ['s1', 'a.b_c:d-e', 'x'.repeat(100)]) assert.ok(validSession(id), id);
  for (const id of ['', 's', 'has space', 'x'.repeat(101), 'a/b']) assert.ok(!validSession(id), id);
});

test('a runtime answer is summarized with its messages, action and filled slots only', () => {
  assert.deepEqual(turnView({messages: [{content: 'How many?', contentType: 'PlainText'}], sessionState: {dialogAction: {type: 'ElicitSlot', slotToElicit: 'Count'},
    intent: {name: 'OrderFlowers', state: 'InProgress', slots: {FlowerType: {value: {interpretedValue: 'roses', originalValue: 'red roses'}}, Count: null}}}}),
  {messages: ['How many?'], action: 'ElicitSlot', slotToElicit: 'Count', intent: 'OrderFlowers', state: 'InProgress', slots: [{name: 'FlowerType', value: 'roses', original: 'red roses'}]});
  assert.deepEqual(turnView({}), {messages: [], action: '', slotToElicit: '', intent: '', state: '', slots: []});
});

test('runtime calls send the target fixed by the caller and accept an empty body', async () => {
  const calls = [];
  const request = async (path, options) => { calls.push({path, options}); return reply(200, options.method === 'DELETE' ? '' : {sessionId: 's1'}); };
  const target = {bot: 'B', alias: 'A', locale: 'en_US', session: 's1'};
  assert.deepEqual(await recognize(request, 'us-east-1', target, 'hi'), {sessionId: 's1'});
  assert.deepEqual([calls[0].path, calls[0].options.method, calls[0].options.body], ['/bots/B/botAliases/A/botLocales/en_US/sessions/s1/text', 'POST', '{"text":"hi"}']);
  await getSession(request, 'us-east-1', target);
  assert.deepEqual([calls[1].options.method, calls[1].options.body], ['GET', undefined]);
  assert.deepEqual(await deleteSession(request, 'us-east-1', target), {});
  await assert.rejects(recognize(async () => reply(404, {message: 'Session s1 does not exist.'}), 'us-east-1', target, 'hi'), /Session s1 does not exist/);
});

test('every ListBots page is read, and a repeated token is an error', async () => {
  const pages = {'': [['B1', 'One'], 't1'], t1: [['B2', 'Two'], '']};
  const seen = [];
  const rows = await allBots(async (path, options) => {
    const token = JSON.parse(options.body).nextToken || '';
    seen.push(token);
    const [bot, next] = pages[token];
    return reply(200, {botSummaries: [{botId: bot[0], botName: bot[1], botStatus: 'Available'}], ...(next ? {nextToken: next} : {})});
  }, 'us-east-1');
  assert.deepEqual(rows.map(r => r.id), ['B1', 'B2']);
  assert.deepEqual(seen, ['', 't1']);
  await assert.rejects(allBots(async () => reply(200, {botSummaries: [], nextToken: 'same'}), 'us-east-1'), /repeated/);
  await assert.rejects(allBots(async () => reply(200, {}), 'us-east-1'), /Unexpected ListBots/);
});

function lab(spec, answer) {
  const calls = [];
  const loader = createPagedLoader((path, options) => { calls.push({path, input: JSON.parse(options.body), signal: options.signal}); return answer(calls.length, JSON.parse(options.body)); },
    'us-east-1', spec, () => {});
  return {loader, calls};
}

test('the first page is tokenless, each nextToken is kept for the next page, and Next works twice and back', async () => {
  const pages = {'': ['1', 'n1'], n1: ['2', 'n2'], n2: ['3', '']};
  const {loader, calls} = lab(lists.versions('B'), async (n, input) => {
    const [version, next] = pages[input.nextToken || ''];
    return reply(200, {botVersionSummaries: [{botVersion: version, botStatus: 'Available'}], ...(next ? {nextToken: next} : {})});
  });
  await loader.refresh();
  assert.deepEqual([calls[0].path, calls[0].input], ['/bots/B/botversions/', {maxResults: PAGE_SIZE}]);
  await loader.next();
  await loader.next();
  assert.deepEqual([loader.state().rows[0].id, loader.state().page, loader.state().hasNext, calls[2].input.nextToken], ['3', 2, false, 'n2']);
  await loader.next();
  assert.equal(calls.length, 3);
  await loader.previous();
  assert.deepEqual([loader.state().rows[0].id, calls[3].input.nextToken], ['2', 'n1']);
});

test('a failed page shows its error with no rows', async () => {
  const {loader} = lab(lists.intents('B', 'en_US'), async () => reply(400, {message: 'Locale en_US does not exist in bot B.'}));
  await loader.refresh();
  assert.deepEqual([loader.state().rows, loader.state().error], [[], 'Locale en_US does not exist in bot B.']);
  const odd = lab(lists.intents('B', 'en_US'), async () => reply(200, {}));
  await odd.loader.refresh();
  assert.match(odd.loader.state().error, /Unexpected list response/);
});

test('an older response that resolves last is dropped, and stop aborts the request in flight', async () => {
  let release;
  const {loader, calls} = lab(lists.versions('B'), (n) => n === 1
    ? new Promise(resolve => { release = () => resolve(reply(200, {botVersionSummaries: [{botVersion: 'old'}]})); })
    : reply(200, {botVersionSummaries: [{botVersion: 'new'}]}));
  const first = loader.refresh();
  await loader.refresh();
  release();
  await first;
  assert.equal(calls[0].signal.aborted, true);
  assert.deepEqual(loader.state().rows.map(r => r.id), ['new']);
  // A loader of a bot that is no longer selected ignores its late answer.
  let late;
  const stopped = lab(lists.versions('OLD'), () => new Promise(resolve => { late = () => resolve(reply(200, {botVersionSummaries: [{botVersion: '9'}]})); }));
  const pending = stopped.loader.refresh();
  stopped.loader.stop();
  late();
  await pending;
  assert.equal(stopped.calls[0].signal.aborted, true);
  assert.deepEqual(stopped.loader.state().rows, []);
});
