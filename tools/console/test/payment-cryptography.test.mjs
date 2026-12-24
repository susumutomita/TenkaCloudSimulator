import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import {KEY_PRESETS, PAYMENT_OPERATIONS, aliasNameValid, call, createKeyInput, errorMessage, keyActions, keyRow, loadPage, newPager, readBody} from '../src/payment-cryptography.mjs';

const answer = (status, text) => ({ok: status >= 200 && status < 300, status, text: async () => text});

// A fake service holding five keys, listed two to a page like the real one.
function service(log) {
  const keys = [1, 2, 3, 4, 5].map(n => ({KeyArn: 'arn:aws:payment-cryptography:us-east-1:000000000000:key/' + String(n).repeat(16), KeyState: 'CREATE_COMPLETE', Enabled: true,
    KeyCheckValue: 'ABC00' + n, Exportable: false, KeyAttributes: {KeyUsage: 'TR31_M7_HMAC_KEY', KeyClass: 'SYMMETRIC_KEY', KeyAlgorithm: 'HMAC_SHA256', KeyModesOfUse: {Generate: true, Verify: true, Encrypt: false}}}));
  return async (path, options) => {
    const input = JSON.parse(options.body);
    log.push({path, target: options.headers['X-Amz-Target'], region: options.headers['X-Simulator-Region'], type: options.headers['Content-Type'], method: options.method, input});
    const start = input.NextToken ? Number(input.NextToken.slice(1)) : 0;
    const body = {Keys: keys.slice(start, start + 2)};
    if (start + 2 < keys.length) body.NextToken = 't' + (start + 2);
    return answer(200, JSON.stringify(body));
  };
}

test('the list is read from ListKeys page by page: the first page has no token and each NextToken opens the next page', async () => {
  const log = [];
  const request = service(log);
  let page = await loadPage(request, 'ap-northeast-1', 'ListKeys', 'Keys', newPager(), 0);
  assert.deepEqual(log[0], {path: '/', target: 'PaymentCryptographyControlPlane.ListKeys', region: 'ap-northeast-1', type: 'application/x-amz-json-1.0', method: 'POST', input: {}});
  assert.deepEqual(page.rows.map(k => keyRow(k).checkValue), ['ABC001', 'ABC002']);
  assert.deepEqual(page.pager, {tokens: [undefined, 't2'], index: 0, more: true});
  // Next, twice.
  page = await loadPage(request, 'ap-northeast-1', 'ListKeys', 'Keys', page.pager, 1);
  assert.deepEqual(log[1].input, {NextToken: 't2'});
  assert.deepEqual(page.rows.map(k => keyRow(k).checkValue), ['ABC003', 'ABC004']);
  assert.deepEqual(page.pager, {tokens: [undefined, 't2', 't4'], index: 1, more: true});
  page = await loadPage(request, 'ap-northeast-1', 'ListKeys', 'Keys', page.pager, 2);
  assert.deepEqual(log[2].input, {NextToken: 't4'});
  assert.deepEqual(page.rows.map(k => keyRow(k).checkValue), ['ABC005']);
  assert.deepEqual(page.pager, {tokens: [undefined, 't2', 't4'], index: 2, more: false});
  // Previous returns to a page already reached, and the first page stays tokenless.
  page = await loadPage(request, 'ap-northeast-1', 'ListKeys', 'Keys', page.pager, 0);
  assert.deepEqual(log[3].input, {});
  assert.deepEqual(page.pager, {tokens: [undefined, 't2'], index: 0, more: true});
  await assert.rejects(loadPage(request, 'ap-northeast-1', 'ListKeys', 'Keys', page.pager, 2), /not been reached/);
  await assert.rejects(loadPage(request, 'ap-northeast-1', 'ListKeys', 'Keys', page.pager, -1), /not been reached/);
});

test('a refusal, an unreadable answer and an answer without the list are errors, never an empty list', async () => {
  const denied = async () => answer(400, '{"__type":"AccessDeniedException","Message":"IAM evaluation: implicitDeny"}');
  await assert.rejects(loadPage(denied, 'us-east-1', 'ListKeys', 'Keys', newPager(), 0), /IAM evaluation: implicitDeny/);
  await assert.rejects(loadPage(async () => answer(502, '<html>Bad Gateway</html>'), 'us-east-1', 'ListKeys', 'Keys', newPager(), 0), /HTTP 502/);
  await assert.rejects(loadPage(async () => answer(200, '<html>'), 'us-east-1', 'ListKeys', 'Keys', newPager(), 0), /HTTP 200/);
  await assert.rejects(loadPage(async () => answer(200, '{}'), 'us-east-1', 'ListAliases', 'Aliases', newPager(), 0), /no Aliases list/);
  await assert.rejects(call(async () => answer(400, '{"__type":"ConflictException","Message":"The key is already scheduled for deletion."}'), 'us-east-1', 'DeleteKey', {KeyIdentifier: 'k'}), /already scheduled/);
  await assert.rejects(call(async () => { throw Error('network down'); }, 'us-east-1', 'ListKeys'), /network down/);
});

test('an empty answer body, as DeleteAlias and HTTP 204 give, is a success', async () => {
  assert.deepEqual(await call(async () => answer(200, '{}'), 'us-east-1', 'DeleteAlias', {AliasName: 'alias/a'}), {});
  assert.deepEqual(await call(async () => answer(204, ''), 'us-east-1', 'DeleteAlias', {AliasName: 'alias/a'}), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody(' \n'), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.deepEqual(readBody('"text"'), {unreadable: true});
  assert.equal(errorMessage(404, {message: 'lower'}), 'lower');
  assert.equal(errorMessage(500, {}), 'HTTP 500');
  assert.equal(errorMessage(500, {Message: 7}), 'HTTP 500');
});

test('the request carries the abort signal and the input as JSON', async () => {
  const controller = new AbortController();
  let seen;
  await call(async (path, options) => { seen = options; return answer(200, '{"Key":{}}'); }, 'us-east-1', 'StopKeyUsage', {KeyIdentifier: 'alias/a'}, controller.signal);
  assert.equal(seen.signal, controller.signal);
  assert.equal(seen.body, '{"KeyIdentifier":"alias/a"}');
});

test('every preset is a symmetric key with its documented modes', () => {
  assert.deepEqual(KEY_PRESETS.map(p => p.id), ['aes-data', 'tdes-data', 'cvk', 'cmac', 'hmac']);
  assert.deepEqual(createKeyInput(KEY_PRESETS[2]), {Exportable: false, KeyAttributes: {KeyUsage: 'TR31_C0_CARD_VERIFICATION_KEY', KeyClass: 'SYMMETRIC_KEY', KeyAlgorithm: 'TDES_2KEY', KeyModesOfUse: {Generate: true, Verify: true}}});
  for (const preset of KEY_PRESETS) assert.ok(preset.en && preset.ja && preset.modes.length > 0, preset.id);
  assert.equal(new Set(PAYMENT_OPERATIONS).size, 9);
});

test('alias names follow the official pattern and length', () => {
  for (const good of ['alias/a', 'alias/Team_1/pin-key', 'alias/' + 'a'.repeat(250)]) assert.equal(aliasNameValid(good), true, good);
  for (const bad of ['', 'alias/', 'pin', 'alias/has space', 'alias/k@x', 'Alias/a', 'alias/' + 'a'.repeat(251), undefined, ' alias/a']) assert.equal(aliasNameValid(bad), false, String(bad));
});

test('a key row shows the modes that are on and offers only the actions its state accepts', () => {
  const row = keyRow({KeyArn: 'arn:aws:payment-cryptography:us-east-1:000000000000:key/abcdefghijklmnop', KeyState: 'CREATE_COMPLETE', Enabled: true, KeyCheckValue: '08D7B4',
    KeyAttributes: {KeyUsage: 'TR31_C0_CARD_VERIFICATION_KEY', KeyAlgorithm: 'TDES_2KEY', KeyModesOfUse: {Verify: true, Generate: true, Encrypt: false}}});
  assert.deepEqual(row, {arn: 'arn:aws:payment-cryptography:us-east-1:000000000000:key/abcdefghijklmnop', id: 'abcdefghijklmnop', usage: 'TR31_C0_CARD_VERIFICATION_KEY', algorithm: 'TDES_2KEY',
    modes: 'Generate, Verify', state: 'CREATE_COMPLETE', enabled: true, checkValue: '08D7B4'});
  assert.deepEqual(keyActions(row), ['StopKeyUsage', 'DeleteKey']);
  assert.deepEqual(keyActions({...row, enabled: false}), ['StartKeyUsage', 'DeleteKey']);
  assert.deepEqual(keyActions({...row, state: 'DELETE_PENDING', enabled: false}), ['RestoreKey']);
  assert.deepEqual(keyActions({...row, state: 'DELETE_COMPLETE', enabled: false}), []);
  assert.deepEqual(keyActions(undefined), []);
  assert.deepEqual(keyRow(undefined), {arn: '', id: '', usage: '', algorithm: '', modes: '', state: '', enabled: false, checkValue: ''});
});

// The panel is compiled from its JSX and driven through a small hooks stub that
// keeps state between renders and runs each mount effect once. Elements become
// plain trees; Paging stays an element whose list prop is the list itself.
// Every request is held until the test answers it. It is not a browser test.
async function panel() {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    pending.push({operation: init.headers['X-Amz-Target'].split('.')[1], input: JSON.parse(init.body),
      answer(body) { resolve(answer(200, JSON.stringify(body))); }});
    init.signal?.addEventListener('abort', () => reject(Object.assign(Error('aborted'), {name: 'AbortError'})));
  });
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const source = readFileSync(fileURLToPath(new URL('../src/payment-cryptography.jsx', import.meta.url)), 'utf8');
  const code = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/payment-cryptography.mjs');
  const slots = [], effects = [];
  let slot = 0;
  const react = {
    createElement: (type, props, ...children) => ({type, props: {...props, children: children.flat()}}),
    Fragment: 'fragment',
    useState(initial) {
      const at = slot++;
      if (!(at in slots)) slots[at] = initial;
      return [slots[at], next => { slots[at] = typeof next === 'function' ? next(slots[at]) : next; }];
    },
    useRef(initial) {
      const at = slot++;
      if (!(at in slots)) slots[at] = {current: initial};
      return slots[at];
    },
    useEffect(effect) {
      const at = slot++;
      if (!(at in slots)) { slots[at] = true; effects.push(effect); }
    },
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', code)(name => {
    if (name === 'react') return react;
    if (name === './payment-cryptography.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    if (name === './selectable-table.jsx') return {__esModule: true, default: 'table'};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const render = () => { slot = 0; const tree = module.exports.default({region: 'us-east-1', request, onPending: () => {}}); effects.splice(0).forEach(effect => effect()); return tree; };
  const find = (node, match, out = []) => {
    if (Array.isArray(node)) node.forEach(item => find(item, match, out));
    else if (node && typeof node === 'object') {
      if (match(node)) out.push(node);
      for (const key of ['children', 'header', 'actions', 'secondaryControl']) find(node.props?.[key], match, out);
    }
    return out;
  };
  const label = node => node.props.children.filter(item => typeof item === 'string').join('');
  const settle = async () => { for (let i = 0; i < 10; i++) { await new Promise(resolve => setTimeout(resolve, 0)); render(); } };
  await settle();
  const take = operation => {
    const at = pending.findIndex(entry => entry.operation === operation);
    assert.notEqual(at, -1, 'no pending ' + operation);
    return pending.splice(at, 1)[0];
  };
  const lists = () => find(render(), node => typeof node.type === 'function' && node.type.name === 'Paging').map(node => node.props.list);
  return {
    pending, take, settle, lists,
    async answer(operation, body) { const entry = take(operation); entry.answer(body); await settle(); return entry; },
    async selectKey(arn) { find(render(), node => node.type === 'table' && node.props.rowName)[0].props.onSelectionChange({detail: {selectedItems: [{arn}]}}); await settle(); },
    async click(name) { const button = find(render(), node => node.type === 'button' && label(node) === name)[0]; assert.ok(button && !button.props.disabled, name); button.props.onClick(); await settle(); },
  };
}

test('a key change reloads the alias page shown when it completes, not the one shown when it was clicked', async () => {
  const ui = await panel();
  const key = {KeyArn: 'arn:aws:payment-cryptography:us-east-1:000000000000:key/1111111111111111', KeyState: 'CREATE_COMPLETE', Enabled: true, KeyAttributes: {}};
  await ui.answer('ListKeys', {Keys: [key]});
  await ui.answer('ListAliases', {Aliases: [{AliasName: 'alias/a'}], NextToken: 'page2'});
  await ui.selectKey(key.KeyArn);
  await ui.click('Stop key usage');
  // While the key write is in flight the user opens the second and the third
  // alias page; the pager of the click knows no token for the third.
  for (const [token, next] of [['page2', 'page3'], ['page3', undefined]]) {
    const aliases = ui.lists()[1];
    aliases.load(aliases.pager.index + 1);
    await ui.settle();
    assert.deepEqual((await ui.answer('ListAliases', {Aliases: [{AliasName: 'alias/' + token}], ...(next ? {NextToken: next} : {})})).input, {NextToken: token});
  }
  assert.equal(ui.lists()[1].pager.index, 2);
  await ui.answer('StopKeyUsage', {Key: {...key, Enabled: false}});
  await ui.answer('ListKeys', {Keys: [{...key, Enabled: false}]});
  assert.deepEqual(ui.take('ListAliases').input, {NextToken: 'page3'});
  assert.deepEqual(ui.pending, []);
});
