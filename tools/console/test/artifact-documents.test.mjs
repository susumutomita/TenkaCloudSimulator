import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
import {test} from 'node:test';
import {fileURLToPath} from 'node:url';
import {PAGE_SIZE, agreementRow, call, detailPairs, errorMessage, exactIntegers, hasNext, latest, listPath, loadPage, metadataPath, readBody, reportRow,
  requestOptions, storeNextToken} from '../src/artifact-documents.mjs';

const idA = 'report-AAAAAAAAAAAAAAAA', idB = 'report-BBBBBBBBBBBBBBBB';
const answer = (body, status = 200) => ({ok: status < 400, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)});

test('the first page is requested without a token and later pages with the stored one', () => {
  assert.equal(listPath('reports', [], 0), '/v1/report/list?maxResults=' + PAGE_SIZE);
  assert.equal(listPath('customerAgreements', [undefined, 'a b'], 1, 5), '/v1/customer-agreement/list?maxResults=5&nextToken=a+b');
  assert.throws(() => listPath('reports', [], 1), /no token/);
  assert.throws(() => listPath('agreements', [], 0), /Unknown/);
});

test('each returned token is stored at the index of the page it fetches', () => {
  let tokens = storeNextToken([], 0, 't1');
  assert.deepEqual([tokens.length, tokens[0], tokens[1]], [2, undefined, 't1']);
  assert.equal(hasNext(tokens, 0), true);
  tokens = storeNextToken(tokens, 1, 't2');
  assert.deepEqual([tokens.length, tokens[1], tokens[2]], [3, 't1', 't2']);
  tokens = storeNextToken(tokens, 2, undefined);
  assert.equal(hasNext(tokens, 2), false);
  // Going back to page 1 keeps its token and replaces what follows.
  assert.deepEqual(storeNextToken(tokens, 1, 't2b').slice(1), ['t1', 't2b']);
  assert.equal(hasNext([undefined, ''], 0), false);
});

test('a metadata path names the report and its version, and refuses another ID', () => {
  assert.equal(metadataPath(idA, 3), '/v1/report/getMetadata?reportId=' + idA + '&reportVersion=3');
  assert.equal(metadataPath(idA, null), '/v1/report/getMetadata?reportId=' + idA);
  assert.equal(metadataPath(idA, 0), '/v1/report/getMetadata?reportId=' + idA);
  for (const bad of ['report-AAAA', idA + 'A', 'x' + idA, 'report-AAAAAAAAAAAAAAA&', '']) assert.throws(() => metadataPath(bad, 1), /report-/);
});

test('requests are GETs addressed to the artifact service', () => {
  const signal = new AbortController().signal;
  assert.deepEqual(requestOptions(signal), {method: 'GET', signal, headers: {'X-Simulator-Service': 'artifact', 'X-Simulator-Region': 'us-east-1'}});
});

test('an empty body is an empty answer and a body that is not a JSON object is unreadable', () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody('  \n'), {});
  assert.deepEqual(readBody('{"reports":[]}'), {reports: []});
  for (const bad of ['<html>', '[]', '3', 'null']) assert.deepEqual(readBody(bad), {unreadable: true});
  assert.equal(errorMessage(403, {message: 'IAM evaluation: explicit-deny'}), 'IAM evaluation: explicit-deny');
  assert.equal(errorMessage(502, {unreadable: true, message: 'x'}), 'HTTP 502');
  assert.equal(errorMessage(500, {message: 7}), 'HTTP 500');
});

test('call returns the body, reports the service message and never trusts an unreadable success', async () => {
  assert.deepEqual(await call(async () => answer({reports: []}), '/p'), {reports: []});
  assert.deepEqual(await call(async () => answer('', 204), '/p'), {});
  await assert.rejects(call(async () => answer({message: 'denied'}, 403), '/p'), /^Error: denied$/);
  await assert.rejects(call(async () => answer('<html>', 200), '/p'), /^Error: HTTP 200$/);
  await assert.rejects(call(async () => answer('', 500), '/p'), /^Error: HTTP 500$/);
});

test('loadPage maps rows, keeps the next token and refuses an answer without the list', async () => {
  const sent = [];
  const request = async (path, options) => { sent.push([path, options.method]); return answer({reports: [{id: idA, name: 'A', version: 3, state: 'PUBLISHED', periodStart: 's'}], nextToken: 'n'}); };
  const page = await loadPage(request, 'reports', [undefined, 'tok'], 1);
  assert.deepEqual(sent, [['/v1/report/list?maxResults=' + PAGE_SIZE + '&nextToken=tok', 'GET']]);
  assert.deepEqual(page, {rows: [{id: idA, name: 'A', version: 3, state: 'PUBLISHED', category: '', series: '', periodStart: 's', periodEnd: '', arn: ''}], index: 1, tokens: [undefined, 'tok', 'n']});
  const agreements = await loadPage(async () => answer({customerAgreements: [{id: 'c', state: 'ACTIVE', arn: 'arn'}]}), 'customerAgreements', [], 0);
  assert.deepEqual(agreements.rows, [{id: 'c', name: '', state: 'ACTIVE', type: '', effectiveStart: '', arn: 'arn', agreementArn: ''}]);
  assert.equal(hasNext(agreements.tokens, 0), false);
  await assert.rejects(loadPage(async () => answer({}), 'reports', [], 0), /no reports member/);
  await assert.rejects(loadPage(async () => answer({customerAgreements: {}}), 'customerAgreements', [], 0), /no customerAgreements member/);
});

test('rows tolerate missing and mistyped members', () => {
  assert.deepEqual(reportRow({id: 7, version: '3'}), {id: '', name: '', version: null, state: '', category: '', series: '', periodStart: '', periodEnd: '', arn: ''});
  assert.deepEqual(agreementRow(null), {id: '', name: '', state: '', type: '', effectiveStart: '', arn: '', agreementArn: ''});
});

test('detail pairs list only the members the answer holds, in a fixed order', () => {
  assert.deepEqual(detailPairs({reportDetails: {version: 3, id: idA, termArn: 't', unknown: 'x', name: null}}),
    [{label: 'id', value: idA}, {label: 'version', value: '3'}, {label: 'termArn', value: 't'}]);
  assert.throws(() => detailPairs({}), /no reportDetails/);
  assert.throws(() => detailPairs({reportDetails: 'x'}), /no reportDetails/);
});

test('64-bit version and sequenceNumber survive the answer exactly', async () => {
  const wire = '{"reportDetails":{"id":"' + idA + '","version":9223372036854775807,"sequenceNumber": 9007199254740993,"description":"\\"version\\":9007199254740993,","name":"n"}}';
  const body = await call(async () => answer(wire), '/p');
  assert.deepEqual(detailPairs(body).map(pair => pair.label + '=' + pair.value), ['id=' + idA, 'name=n', 'version=9223372036854775807',
    'description="version":9007199254740993,', 'sequenceNumber=9007199254740993']);
  // Short integers stay numbers and text that only looks like a member is untouched.
  assert.equal(exactIntegers('{"version":3,"sequenceNumber":7}'), '{"version":3,"sequenceNumber":7}');
  assert.equal(exactIntegers('{"other":9007199254740993}'), '{"other":9007199254740993}');
  // A list row keeps a large version and sends it back unchanged.
  const page = await loadPage(async () => answer('{"reports":[{"id":"' + idA + '","version":9007199254740993}]}'), 'reports', [], 0);
  assert.equal(page.rows[0].version, '9007199254740993');
  assert.equal(metadataPath(idA, page.rows[0].version), '/v1/report/getMetadata?reportId=' + idA + '&reportVersion=9007199254740993');
});

test('a later turn aborts the earlier one and only the latest is current', () => {
  const turns = latest();
  const first = turns.begin();
  assert.equal(first.isCurrent(), true);
  const second = turns.begin();
  assert.equal(first.signal.aborted, true);
  assert.equal(first.isCurrent(), false);
  assert.equal(second.isCurrent(), true);
  turns.cancel();
  assert.equal(second.signal.aborted, true);
  assert.equal(second.isCurrent(), false);
  turns.cancel();
  assert.equal(turns.begin().isCurrent(), true);
});

// The panel is compiled from its JSX and driven through a small hooks stub that
// keeps state between renders, runs each effect once after the first render and
// turns elements into plain trees, so selections and clicks run the panel's own
// handlers. Each request is answered by the test, in the order it chooses. It
// is not a browser test.
async function panel() {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    const entry = {path, init, done: false,
      reply(body, status = 200) { entry.done = true; resolve(answer(body, status)); },
      fail(error) { entry.done = true; reject(error); }};
    pending.push(entry);
  });
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const source = readFileSync(fileURLToPath(new URL('../src/artifact-documents.jsx', import.meta.url)), 'utf8');
  const code = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/artifact-documents.mjs');
  const slots = [];
  const effects = [];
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
    if (name === './artifact-documents.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    if (name === './selectable-table.jsx') return {__esModule: true, default: 'table'};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const render = () => { slot = 0; return module.exports.default({request}); };
  const find = (node, match, out = []) => {
    if (Array.isArray(node)) node.forEach(item => find(item, match, out));
    else if (node && typeof node === 'object') {
      // A component without hooks (the pager) is expanded in place.
      if (typeof node.type === 'function') return find(node.type(node.props), match, out);
      if (match(node)) out.push(node);
      for (const key of ['children', 'header', 'footer', 'empty', 'actions']) find(node.props?.[key], match, out);
    }
    return out;
  };
  const words = node => (node.props.children || []).filter(item => typeof item === 'string' || typeof item === 'number').join('');
  const settle = async () => { for (let i = 0; i < 10; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
  const container = title => find(render(), node => node.type === 'container' && find(node.props.header, h => h.type === 'header' && words(h).startsWith(title)).length > 0)[0];
  const table = title => find(container(title), node => node.type === 'table')[0];
  render();
  const cleanups = effects.splice(0).map(effect => effect());
  await settle();
  return {
    pending, settle,
    waiting: () => pending.filter(entry => !entry.done),
    rows: title => table(title).props.items.map(row => row.id),
    loading: title => table(title).props.loading,
    selected: () => table('Reports').props.selectedItems.map(row => row.id),
    errors: title => find(container(title), node => node.type === 'alert' && node.props.type === 'error').map(node => words(node)),
    detail: () => find(container('Report metadata'), node => node.type === 'key-value-pairs').flatMap(node => node.props.items.map(item => item.label + '=' + words(item.value))),
    detailTitle: () => { const box = container('Report metadata'); return box ? words(find(box.props.header, h => h.type === 'header')[0]) : null; },
    async select(id) {
      const reports = table('Reports');
      reports.props.onSelectionChange({detail: {selectedItems: reports.props.items.filter(row => row.id === id)}});
      await settle();
    },
    async click(title, name) {
      const button = find(container(title).props.header, node => node.type === 'button').find(node => words(node) === name);
      assert.ok(button && !button.props.disabled, title + ' ' + name);
      button.props.onClick();
      await settle();
    },
    enabled: (title, name) => !find(container(title).props.header, node => node.type === 'button').find(node => words(node) === name).props.disabled,
    unmount: () => cleanups.forEach(cleanup => cleanup && cleanup()),
  };
}

const report = (id, version = 1) => ({id, version, name: 'Synthetic ' + id.slice(-1), state: 'PUBLISHED'});
const reply = async (ui, entry, body, status) => { entry.reply(body, status); await ui.settle(); };

test('the panel lists what ListReports and ListCustomerAgreements return and follows Next twice', async () => {
  const ui = await panel();
  assert.deepEqual(ui.waiting().map(entry => entry.path), ['/v1/report/list?maxResults=25', '/v1/customer-agreement/list?maxResults=25']);
  assert.equal(ui.loading('Reports'), true);
  await reply(ui, ui.pending[0], {reports: [report(idA, 3)], nextToken: 't1'});
  await reply(ui, ui.pending[1], {customerAgreements: [{id: 'customer-agreement-0000000000000001', state: 'ACTIVE'}]});
  assert.deepEqual(ui.rows('Reports'), [idA]);
  assert.deepEqual(ui.rows('Customer agreements'), ['customer-agreement-0000000000000001']);
  assert.equal(ui.enabled('Reports', 'Previous page'), false);
  assert.equal(ui.enabled('Customer agreements', 'Next page'), false);
  await ui.click('Reports', 'Next page');
  assert.equal(ui.pending[2].path, '/v1/report/list?maxResults=25&nextToken=t1');
  await reply(ui, ui.pending[2], {reports: [report(idB)], nextToken: 't2'});
  assert.deepEqual(ui.rows('Reports'), [idB]);
  await ui.click('Reports', 'Next page');
  assert.equal(ui.pending[3].path, '/v1/report/list?maxResults=25&nextToken=t2');
  await reply(ui, ui.pending[3], {reports: [report('report-CCCCCCCCCCCCCCCC')]});
  assert.deepEqual(ui.rows('Reports'), ['report-CCCCCCCCCCCCCCCC']);
  assert.equal(ui.enabled('Reports', 'Next page'), false);
  await ui.click('Reports', 'Previous page');
  assert.equal(ui.pending[4].path, '/v1/report/list?maxResults=25&nextToken=t1');
  await reply(ui, ui.pending[4], {reports: [report(idB)], nextToken: 't2'});
  await ui.click('Reports', 'Previous page');
  assert.equal(ui.pending[5].path, '/v1/report/list?maxResults=25');
  assert.equal(ui.pending[5].init.method, 'GET');
  assert.equal(ui.pending[5].init.headers['X-Simulator-Service'], 'artifact');
});

test('a failed report list keeps its error while the agreements load, and the reverse', async () => {
  const ui = await panel();
  await reply(ui, ui.pending[0], {message: 'IAM evaluation: explicit-deny'}, 403);
  assert.deepEqual(ui.errors('Reports'), ['IAM evaluation: explicit-deny']);
  await reply(ui, ui.pending[1], {customerAgreements: [{id: 'c1'}]});
  assert.deepEqual(ui.errors('Reports'), ['IAM evaluation: explicit-deny']);
  assert.deepEqual(ui.errors('Customer agreements'), []);
  assert.deepEqual(ui.rows('Customer agreements'), ['c1']);
  // Refreshing the agreements into a failure leaves the report error in place.
  await ui.click('Customer agreements', 'Refresh');
  await reply(ui, ui.pending[2], '', 500);
  assert.deepEqual(ui.errors('Customer agreements'), ['HTTP 500']);
  assert.deepEqual(ui.errors('Reports'), ['IAM evaluation: explicit-deny']);
  // A successful refresh of the reports clears only the report error.
  await ui.click('Reports', 'Refresh');
  await reply(ui, ui.pending[3], {reports: []});
  assert.deepEqual(ui.errors('Reports'), []);
  assert.deepEqual(ui.errors('Customer agreements'), ['HTTP 500']);
});

test('choosing another report aborts the earlier load, and its late answer is not shown', async () => {
  const ui = await panel();
  await reply(ui, ui.pending[0], {reports: [report(idA, 3), report(idB)]});
  await reply(ui, ui.pending[1], {customerAgreements: []});
  await ui.select(idA);
  const first = ui.pending[2];
  assert.equal(first.path, '/v1/report/getMetadata?reportId=' + idA + '&reportVersion=3');
  await ui.select(idB);
  const second = ui.pending[3];
  assert.equal(first.init.signal.aborted, true);
  assert.deepEqual(ui.selected(), [idB]);
  assert.deepEqual(ui.detail(), []);
  // The newer selection answers first, the older one last.
  await reply(ui, second, {reportDetails: {id: idB, version: 1}});
  await reply(ui, first, {reportDetails: {id: idA, version: 3}});
  assert.equal(ui.detailTitle(), 'Report metadata: ' + idB);
  assert.deepEqual(ui.detail(), ['id=' + idB, 'version=1']);
  // A late failure of the older selection is not shown either.
  await ui.select(idA);
  await ui.select(idB);
  await reply(ui, ui.pending[5], {reportDetails: {id: idB, version: 1}});
  ui.pending[4].fail(new Error('aborted'));
  await ui.settle();
  assert.deepEqual(ui.errors('Report metadata'), []);
  assert.deepEqual(ui.detail(), ['id=' + idB, 'version=1']);
});

test('a metadata failure is shown with the selection and does not touch the lists', async () => {
  const ui = await panel();
  await reply(ui, ui.pending[0], {reports: [report(idA, 3)], nextToken: 't1'});
  await reply(ui, ui.pending[1], {customerAgreements: [{id: 'c1'}]});
  await ui.select(idA);
  await reply(ui, ui.pending[2], {message: 'The simulator holds no report'}, 404);
  assert.deepEqual(ui.errors('Report metadata'), ['The simulator holds no report']);
  assert.deepEqual(ui.rows('Reports'), [idA]);
  assert.deepEqual(ui.rows('Customer agreements'), ['c1']);
  // Turning the page drops the selection, its detail and its error.
  await ui.click('Reports', 'Next page');
  assert.deepEqual(ui.selected(), []);
  assert.equal(ui.detailTitle(), null);
});

test('turning the page while metadata loads aborts that load and shows nothing of it', async () => {
  const ui = await panel();
  await reply(ui, ui.pending[0], {reports: [report(idA, 3)], nextToken: 't1'});
  await reply(ui, ui.pending[1], {customerAgreements: []});
  await ui.select(idA);
  await ui.click('Reports', 'Next page');
  assert.equal(ui.pending[2].init.signal.aborted, true);
  await reply(ui, ui.pending[2], {reportDetails: {id: idA, version: 3}});
  await reply(ui, ui.pending[3], {reports: [report(idB)]});
  assert.equal(ui.detailTitle(), null);
  assert.deepEqual(ui.rows('Reports'), [idB]);
});

test('a refresh started while a page loads wins over the earlier answer, and leaving aborts what is in flight', async () => {
  const ui = await panel();
  await reply(ui, ui.pending[1], {customerAgreements: []});
  // The first report list is still loading; the refresh button is disabled then.
  assert.equal(ui.enabled('Reports', 'Refresh'), false);
  await reply(ui, ui.pending[0], {reports: [report(idA)]});
  await ui.click('Reports', 'Refresh');
  ui.unmount();
  assert.equal(ui.pending[2].init.signal.aborted, true);
  await reply(ui, ui.pending[2], {reports: [report(idB)]});
  assert.deepEqual(ui.rows('Reports'), [idA]);
});
