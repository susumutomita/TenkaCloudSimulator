import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import {failure, findingType, hasNext, pageRequest, parseBody, recommendationRows, statusType, storeNextToken, updatedText} from '../src/compute-optimizer.mjs';

test('an empty body is an empty object and a failure names the exception of __type', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"status":"Active"}'), {status: 'Active'});
  assert.deepEqual(failure(403, {__type: 'OptInRequiredException', message: 'not opted in'}), {code: 'OptInRequiredException', message: 'not opted in'});
  assert.deepEqual(failure(400, {__type: 'com.amazonaws#InvalidParameterValueException', Message: 'bad'}), {code: 'InvalidParameterValueException', message: 'bad'});
  assert.deepEqual(failure(500, {}), {code: 'HTTP 500', message: 'HTTP 500'});
});

test('the first page is tokenless and each token is kept at the next page index through two Next steps', () => {
  let tokens = [];
  assert.deepEqual(pageRequest(tokens, 0, 10), {maxResults: 10});
  tokens = storeNextToken(tokens, 0, 'aaa');
  assert.equal(hasNext(tokens, 0), true);
  assert.deepEqual(pageRequest(tokens, 1, 10), {maxResults: 10, nextToken: 'aaa'});
  tokens = storeNextToken(tokens, 1, 'bbb');
  assert.deepEqual(pageRequest(tokens, 2, 10), {maxResults: 10, nextToken: 'bbb'});
  assert.deepEqual(pageRequest(tokens, 1, 10), {maxResults: 10, nextToken: 'aaa'});
  tokens = storeNextToken(tokens, 2, undefined);
  assert.equal(hasNext(tokens, 2), false);
  assert.deepEqual(storeNextToken(['', 'aaa', 'bbb'], 0, 'zzz'), ['', 'zzz']);
});

test('the update time is epoch seconds shown as UTC, and absent for a Region that never opted in', () => {
  assert.equal(updatedText({lastUpdatedTimestamp: Date.UTC(2026, 10, 6, 12, 0, 0, 250) / 1000}), '2026-11-06T12:00:00.250Z');
  assert.equal(updatedText({status: 'Inactive'}), '');
  assert.equal(updatedText({lastUpdatedTimestamp: '2026-11-06T12:00:00Z'}), '');
  assert.equal(updatedText(null), '');
  assert.deepEqual(['Active', 'Inactive', 'Pending'].map(statusType), ['success', 'stopped', 'info']);
  assert.deepEqual(['Optimized', 'Overprovisioned', 'Underprovisioned', 'NotOptimized'].map(findingType), ['success', 'warning', 'error', 'info']);
});

const recommendation = (id, extra = {}) => ({
  instanceArn: 'arn:aws:ec2:us-east-1:000000000000:instance/' + id, currentInstanceType: 'm5.xlarge', finding: 'Overprovisioned',
  findingReasonCodes: ['CPUOverprovisioned', 'MemoryOverprovisioned'], lookBackPeriodInDays: 14,
  utilizationMetrics: [{name: 'Memory', statistic: 'Maximum', value: 61}, {name: 'Cpu', statistic: 'Maximum', value: 40.125}],
  recommendationOptions: [{instanceType: 'm6g.large', rank: 2, performanceRisk: 2}, {instanceType: 'm5.large', rank: 1, performanceRisk: 1.5}], ...extra});

test('a row shows the rank 1 option and the Maximum CPU, and missing optional members stay empty', () => {
  assert.deepEqual(recommendationRows({instanceRecommendations: [recommendation('i-01', {instanceName: 'web-1'})]}), [{
    arn: 'arn:aws:ec2:us-east-1:000000000000:instance/i-01', id: 'i-01', name: 'web-1', type: 'm5.xlarge', finding: 'Overprovisioned',
    reasons: 'CPUOverprovisioned, MemoryOverprovisioned', cpu: '40.125', lookBack: 14, recommended: 'm5.large', risk: '1.5'}]);
  const bare = recommendationRows({instanceRecommendations: [{instanceArn: 'arn:aws:ec2:us-east-1:000000000000:instance/i-02', finding: 'Optimized'}]})[0];
  assert.deepEqual([bare.name, bare.reasons, bare.cpu, bare.recommended, bare.risk], ['', '', '', '', '']);
  assert.deepEqual(recommendationRows({}), []);
  assert.deepEqual(recommendationRows(null), []);
});

// The panel is compiled from its JSX and driven through a small hooks stub that
// keeps state between renders, runs each effect once after the first render and
// turns elements into plain trees, so clicks run the panel's own handlers.
// Every request is held until the test releases it, so the order in which
// answers arrive is the test's choice. It is not a browser test.
async function panel() {
  const pending = [];
  const request = (path, init) => new Promise((resolve, reject) => {
    const entry = {operation: init.headers['X-Amz-Target'].split('.')[1], input: JSON.parse(init.body), headers: init.headers, signal: init.signal,
      answer(body, status = 200) { resolve({ok: status < 400, status, text: async () => (body === '' ? '' : JSON.stringify(body))}); },
      fail(error) { reject(error); }};
    init.signal.addEventListener('abort', () => reject(Object.assign(Error('aborted'), {name: 'AbortError'})));
    pending.push(entry);
  });
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const source = readFileSync(fileURLToPath(new URL('../src/compute-optimizer.jsx', import.meta.url)), 'utf8');
  const code = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/compute-optimizer.mjs');
  const slots = [];
  const effects = [];
  const cleanups = [];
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
    if (name === './compute-optimizer.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const render = () => { slot = 0; return module.exports.default({region: 'ap-northeast-1', request}); };
  const find = (node, match, out = []) => {
    if (Array.isArray(node)) node.forEach(item => find(item, match, out));
    else if (node && typeof node === 'object') {
      if (match(node)) out.push(node);
      for (const key of ['children', 'header', 'footer', 'empty', 'actions']) find(node.props?.[key], match, out);
    }
    return out;
  };
  const label = node => node.props.children.filter(item => typeof item === 'string').join('');
  const settle = async () => { for (let i = 0; i < 10; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
  render();
  effects.splice(0).forEach(effect => { const cleanup = effect(); if (cleanup) cleanups.push(cleanup); });
  await settle();
  const take = operation => {
    const at = pending.findIndex(entry => entry.operation === operation);
    assert.notEqual(at, -1, 'no pending ' + operation);
    return pending.splice(at, 1)[0];
  };
  return {
    pending, take, settle,
    async answer(operation, body, status) { const entry = take(operation); entry.answer(body, status); await settle(); return entry; },
    rows: () => find(render(), node => node.type === 'table')[0].props.items.map(row => row.id),
    counter: () => find(render(), node => node.type === 'header' && node.props.counter)[0].props.counter,
    loading: () => find(render(), node => node.type === 'table')[0].props.loading,
    alerts: () => find(render(), node => node.type === 'alert').map(node => [node.props.type, node.props.header || '', label(node)]),
    status: () => { const pairs = find(render(), node => node.type === 'key-value-pairs')[0]; return pairs ? [label(pairs.props.items[0].value), pairs.props.items[1].value] : null; },
    button: name => find(render(), node => node.type === 'button').find(node => label(node) === name),
    async click(name) {
      const button = this.button(name);
      assert.ok(button && !button.props.disabled, name);
      button.props.onClick();
      await settle();
    },
    unmount() { cleanups.forEach(cleanup => cleanup()); },
  };
}

const page = (ids, nextToken) => ({instanceRecommendations: ids.map(id => recommendation(id)), errors: [], ...(nextToken ? {nextToken} : {})});
const optIn = {__type: 'OptInRequiredException', message: 'The account is not opted in.'};

test('the panel sends JSON 1.0 requests for its Region and lists what the API lists', async () => {
  const ui = await panel();
  assert.deepEqual(ui.pending.map(entry => entry.operation), ['GetEnrollmentStatus', 'GetEC2InstanceRecommendations']);
  const status = await ui.answer('GetEnrollmentStatus', {status: 'Active', memberAccountsEnrolled: false, lastUpdatedTimestamp: Date.UTC(2026, 10, 6, 12) / 1000});
  assert.deepEqual(status.headers, {'Content-Type': 'application/x-amz-json-1.0', 'X-Amz-Target': 'ComputeOptimizerService.GetEnrollmentStatus',
    'X-Simulator-Service': 'compute-optimizer', 'X-Simulator-Region': 'ap-northeast-1'});
  assert.equal(ui.loading(), true);
  const list = await ui.answer('GetEC2InstanceRecommendations', page(['i-01', 'i-02']));
  assert.deepEqual(list.input, {maxResults: 10});
  assert.deepEqual(ui.rows(), ['i-01', 'i-02']);
  assert.equal(ui.counter(), '(2)');
  assert.deepEqual(ui.status(), ['Active', '2026-11-06T12:00:00.000Z']);
  assert.deepEqual(ui.alerts(), []);
  assert.equal(ui.button('Opt in').props.disabled, true);
  assert.equal(ui.button('Opt out').props.disabled, false);
});

test('Next twice and Previous send the token of each page, and the first page none', async () => {
  const ui = await panel();
  await ui.answer('GetEnrollmentStatus', {status: 'Active'});
  await ui.answer('GetEC2InstanceRecommendations', page(['i-01'], 'token-1'));
  assert.equal(ui.button('Previous').props.disabled, true);
  await ui.click('Next');
  assert.deepEqual((await ui.answer('GetEC2InstanceRecommendations', page(['i-02'], 'token-2'))).input, {maxResults: 10, nextToken: 'token-1'});
  await ui.click('Next');
  assert.deepEqual((await ui.answer('GetEC2InstanceRecommendations', page(['i-03']))).input, {maxResults: 10, nextToken: 'token-2'});
  assert.deepEqual(ui.rows(), ['i-03']);
  assert.equal(ui.button('Next').props.disabled, true);
  await ui.click('Previous');
  assert.deepEqual((await ui.answer('GetEC2InstanceRecommendations', page(['i-02'], 'token-2'))).input, {maxResults: 10, nextToken: 'token-1'});
  await ui.click('Previous');
  assert.deepEqual((await ui.answer('GetEC2InstanceRecommendations', page(['i-01'], 'token-1'))).input, {maxResults: 10});
  assert.deepEqual(ui.rows(), ['i-01']);
});

test('a Region that is not opted in shows the opt-in notice, not an error, and opting in lists the recommendations', async () => {
  const ui = await panel();
  await ui.answer('GetEnrollmentStatus', {status: 'Inactive', memberAccountsEnrolled: false});
  await ui.answer('GetEC2InstanceRecommendations', optIn, 403);
  assert.deepEqual(ui.alerts(), [['info', '', 'This Region is not opted in. Opt in to list its recommendations.']]);
  assert.deepEqual(ui.status(), ['Inactive', 'Never']);
  assert.deepEqual(ui.rows(), []);
  await ui.click('Opt in');
  // While the write is in flight both buttons are disabled and a second click sends nothing.
  assert.equal(ui.button('Opt in').props.disabled, true);
  assert.equal(ui.button('Opt out').props.disabled, true);
  assert.deepEqual(ui.pending.map(entry => entry.operation), ['UpdateEnrollmentStatus']);
  assert.deepEqual((await ui.answer('UpdateEnrollmentStatus', {status: 'Active'})).input, {status: 'Active'});
  await ui.answer('GetEnrollmentStatus', {status: 'Active', lastUpdatedTimestamp: 1});
  await ui.answer('GetEC2InstanceRecommendations', page(['i-01']));
  assert.deepEqual(ui.alerts(), []);
  assert.deepEqual(ui.rows(), ['i-01']);
  await ui.click('Opt out');
  assert.deepEqual((await ui.answer('UpdateEnrollmentStatus', {status: 'Inactive'})).input, {status: 'Inactive'});
});

test('each section keeps its own error: a list failure, a status failure and a refused write are all shown together', async () => {
  const ui = await panel();
  await ui.answer('GetEC2InstanceRecommendations', {__type: 'InternalServerException', message: 'list broke'}, 500);
  await ui.answer('GetEnrollmentStatus', {status: 'Active'});
  // A later success of the other section does not hide the list failure.
  assert.deepEqual(ui.alerts(), [['error', 'The recommendations could not be loaded', 'list broke']]);
  await ui.click('Opt out');
  await ui.answer('UpdateEnrollmentStatus', {__type: 'AccessDeniedException', message: 'IAM evaluation: explicit-deny'}, 403);
  // The stored status is read again after the refused write.
  await ui.answer('GetEnrollmentStatus', {__type: 'AccessDeniedException', message: 'status denied'}, 403);
  await ui.answer('GetEC2InstanceRecommendations', {__type: 'InternalServerException', message: 'list broke again'}, 500);
  assert.deepEqual(ui.alerts(), [
    ['error', 'The enrollment status could not be loaded', 'status denied'],
    ['error', 'The enrollment status was not changed', 'IAM evaluation: explicit-deny'],
    ['error', 'The recommendations could not be loaded', 'list broke again']]);
  assert.equal(ui.status(), null);
  // Without a loaded status neither write button can be used.
  assert.equal(ui.button('Opt in').props.disabled, true);
  assert.equal(ui.button('Opt out').props.disabled, true);
});

test('after a failed status read Reload reads the status and the list again, and the write buttons return', async () => {
  const ui = await panel();
  await ui.answer('GetEnrollmentStatus', {__type: 'InternalServerException', message: 'status broke'}, 500);
  await ui.answer('GetEC2InstanceRecommendations', {__type: 'InternalServerException', message: 'list broke'}, 500);
  assert.equal(ui.status(), null);
  assert.equal(ui.button('Opt in').props.disabled, true);
  assert.equal(ui.button('Opt out').props.disabled, true);
  await ui.click('Reload');
  assert.deepEqual(ui.pending.map(entry => entry.operation).sort(), ['GetEC2InstanceRecommendations', 'GetEnrollmentStatus']);
  await ui.answer('GetEnrollmentStatus', {status: 'Inactive'});
  assert.deepEqual((await ui.answer('GetEC2InstanceRecommendations', optIn, 403)).input, {maxResults: 10});
  assert.deepEqual(ui.status(), ['Inactive', 'Never']);
  assert.deepEqual(ui.alerts(), [['info', '', 'This Region is not opted in. Opt in to list its recommendations.']]);
  assert.equal(ui.button('Opt in').props.disabled, false);
  // While a write is in flight Reload is disabled too; the write reads both again itself.
  await ui.click('Opt in');
  assert.equal(ui.button('Reload').props.disabled, true);
  await ui.answer('UpdateEnrollmentStatus', {status: 'Active'});
  assert.equal(ui.button('Reload').props.disabled, false);
});

test('the answer of a replaced page request that resolves last is dropped', async () => {
  const ui = await panel();
  await ui.answer('GetEnrollmentStatus', {status: 'Active'});
  const first = ui.take('GetEC2InstanceRecommendations');
  // Opting out starts a new list request while the first one is still in flight.
  await ui.click('Opt out');
  await ui.answer('UpdateEnrollmentStatus', {status: 'Inactive'});
  await ui.answer('GetEnrollmentStatus', {status: 'Inactive'});
  assert.equal(first.signal.aborted, true);
  await ui.answer('GetEC2InstanceRecommendations', optIn, 403);
  first.answer(page(['i-stale']));
  await ui.settle();
  assert.deepEqual(ui.rows(), []);
  assert.deepEqual(ui.alerts(), [['info', '', 'This Region is not opted in. Opt in to list its recommendations.']]);
  assert.deepEqual(ui.status(), ['Inactive', 'Never']);
});

test('leaving the Region aborts what is in flight and late answers change nothing', async () => {
  const ui = await panel();
  const [status, list] = [ui.take('GetEnrollmentStatus'), ui.take('GetEC2InstanceRecommendations')];
  ui.unmount();
  assert.deepEqual([status.signal.aborted, list.signal.aborted], [true, true]);
  status.answer({status: 'Active'});
  list.answer(page(['i-late']));
  await ui.settle();
  assert.equal(ui.status(), null);
  assert.deepEqual(ui.rows(), []);
  assert.deepEqual(ui.alerts(), []);
});
