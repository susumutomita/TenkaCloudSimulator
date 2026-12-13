import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import {canDeleteQueued, canReturn, hasNext, offeringOptions, pageRequest, parseBody, planRows, purchaseInput, statusType, storeNextToken} from '../src/savings-plans.mjs';

test('an empty success body is an empty object and a JSON body is parsed', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"savingsPlanId":"x"}'), {savingsPlanId: 'x'});
});

test('the first page is tokenless and each token is kept at the next page index through two Next steps', () => {
  let tokens = [];
  assert.deepEqual(pageRequest(tokens, 0, 5), {maxResults: 5});
  tokens = storeNextToken(tokens, 0, 'aaa');
  assert.equal(hasNext(tokens, 0), true);
  assert.deepEqual(pageRequest(tokens, 1, 5), {maxResults: 5, nextToken: 'aaa'});
  tokens = storeNextToken(tokens, 1, 'bbb');
  assert.deepEqual(pageRequest(tokens, 2, 5), {maxResults: 5, nextToken: 'bbb'});
  // Going back keeps the earlier tokens; the last page has no next token.
  assert.deepEqual(pageRequest(tokens, 1, 5), {maxResults: 5, nextToken: 'aaa'});
  tokens = storeNextToken(tokens, 2, undefined);
  assert.equal(hasNext(tokens, 2), false);
  assert.equal(hasNext(storeNextToken(tokens, 1, 'ccc'), 1), true);
  assert.deepEqual(storeNextToken(['', 'aaa', 'bbb'], 0, 'zzz'), ['', 'zzz']);
});

const all = {offeringId: '11111111-1111-4111-8111-111111111111', paymentOption: 'All Upfront'};
const partial = {offeringId: '22222222-2222-4222-8222-222222222222', paymentOption: 'Partial Upfront'};

test('a purchase needs an offering and a commitment of 0.001 to 1 million with at most five decimals', () => {
  assert.deepEqual(purchaseInput({offering: all, commitment: ' 1.5 '}), {input: {savingsPlanOfferingId: all.offeringId, commitment: '1.5'}});
  assert.equal(purchaseInput({commitment: '1'}).error, 'offering');
  for (const bad of ['', '0', '0.0009', '1000000.1', '1.000001', '1e3', '-1', 'x']) assert.equal(purchaseInput({offering: all, commitment: bad}).error, 'commitment', bad);
  assert.equal(purchaseInput({offering: all, commitment: '1000000'}).error, undefined);
  assert.equal(purchaseInput({offering: all, commitment: '0.001'}).error, undefined);
});

test('only Partial Upfront takes a whole-number upfront amount', () => {
  assert.equal(purchaseInput({offering: partial, commitment: '1'}).error, 'upfront');
  assert.equal(purchaseInput({offering: partial, commitment: '1', upfront: '5000.5'}).error, 'upfront');
  assert.equal(purchaseInput({offering: partial, commitment: '1', upfront: '5000'}).input.upfrontPaymentAmount, '5000');
  assert.equal(purchaseInput({offering: all, commitment: '1', upfront: '5000'}).error, 'upfront-unsupported');
});

test('a queued start time is a UTC timestamp sent as epoch seconds', () => {
  const stamp = Date.UTC(2026, 10, 8, 0, 0, 0) / 1000;
  assert.equal(purchaseInput({offering: all, commitment: '1', purchaseTime: '2026-11-08T00:00:00Z'}).input.purchaseTime, stamp);
  assert.equal(purchaseInput({offering: all, commitment: '1', purchaseTime: '2026-11-08T00:00:00.500Z'}).input.purchaseTime, stamp);
  for (const bad of ['tomorrow', '2026-11-08', '2026-11-08T00:00:00+09:00', '2026-13-40T00:00:00Z']) assert.equal(purchaseInput({offering: all, commitment: '1', purchaseTime: bad}).error, 'purchaseTime', bad);
});

test('only an active plan can be returned and only a queued purchase deleted', () => {
  assert.deepEqual(['queued', 'active', 'retired', 'returned', 'queued-deleted'].map(state => [canReturn({state}), canDeleteQueued({state})]),
    [[false, true], [true, false], [false, false], [false, false], [false, false]]);
  assert.deepEqual([canReturn(null), canDeleteQueued(undefined)], [false, false]);
  assert.deepEqual(['active', 'queued', 'returned', 'other'].map(statusType), ['success', 'pending', 'stopped', 'info']);
});

test('plan rows carry what the list shows and the allowed actions, and an empty response has none', () => {
  const rows = planRows({savingsPlans: [{savingsPlanId: 'a', savingsPlanArn: 'arn', state: 'queued', savingsPlanType: 'Compute', paymentOption: 'No Upfront', commitment: '1.0', currency: 'USD', start: 's', end: 'e', returnableUntil: 'r'}]});
  assert.deepEqual(rows, [{id: 'a', arn: 'arn', state: 'queued', type: 'Compute', payment: 'No Upfront', commitment: '1.0 USD/h', start: 's', end: 'e', returnableUntil: 'r', returnable: false, deletable: true}]);
  assert.deepEqual(planRows({}), []);
  assert.deepEqual(planRows(null), []);
});

test('offering options come from every page of the listing', () => {
  const page = id => ({searchResults: [{offeringId: id, description: 'Synthetic', paymentOption: 'No Upfront', durationSeconds: 94608000}]});
  assert.deepEqual(offeringOptions([page('a'), {}, page('b')]).map(o => [o.value, o.label]), [['a', 'Synthetic (No Upfront, 3y)'], ['b', 'Synthetic (No Upfront, 3y)']]);
});

// The panel is compiled from its JSX and driven through a small hooks stub that
// keeps state between renders, runs each effect once after the first render and
// turns elements into plain trees, so selections, input changes and clicks run
// the panel's own handlers. It is not a browser test.
async function panel(answers) {
  const sent = [];
  const request = async (path, init) => {
    const operation = path.slice(1);
    const input = JSON.parse(init.body);
    sent.push([operation, input]);
    const answer = answers[operation](input);
    return {ok: (answer.status ?? 200) < 400, status: answer.status ?? 200, text: async () => JSON.stringify(answer.body)};
  };
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const source = readFileSync(fileURLToPath(new URL('../src/savings-plans.jsx', import.meta.url)), 'utf8');
  const code = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/savings-plans.mjs');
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
    if (name === './savings-plans.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const render = () => { slot = 0; return module.exports.default({request, onPending: () => {}}); };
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
  const field = name => find(render(), node => node.type === 'form-field' && node.props.label === name)[0];
  render();
  effects.splice(0).forEach(effect => effect());
  await settle();
  return {
    sent,
    rows: () => find(render(), node => node.type === 'table')[0].props.items.map(row => row.id),
    alerts: () => find(render(), node => node.type === 'alert').map(node => ({type: node.props.type, message: label(node)})),
    field,
    async choose(offeringId) {
      const select = find(field('Offering'), node => node.type === 'select')[0];
      select.props.onChange({detail: {selectedOption: select.props.options.find(option => option.value === offeringId)}});
      await settle();
    },
    async type(name, value) {
      find(field(name), node => node.type === 'input')[0].props.onChange({detail: {value}});
      await settle();
    },
    async click(name) {
      const button = find(render(), node => node.type === 'button').find(node => label(node) === name);
      assert.ok(button && !button.props.disabled, name);
      button.props.onClick();
      await settle();
    },
  };
}

const offering = (id, paymentOption) => ({offeringId: id, description: 'Synthetic', paymentOption, durationSeconds: 31536000});
const plan = {savingsPlanId: 'p-1', state: 'active', savingsPlanType: 'Compute', paymentOption: 'All Upfront', commitment: '1.0', currency: 'USD'};

test('an upfront amount typed for Partial Upfront is not sent after another offering is chosen', async () => {
  const ui = await panel({
    DescribeSavingsPlansOfferings: () => ({body: {searchResults: [offering(partial.offeringId, 'Partial Upfront'), offering(all.offeringId, 'All Upfront')]}}),
    DescribeSavingsPlans: () => ({body: {savingsPlans: [plan]}}),
    CreateSavingsPlan: () => ({body: {savingsPlanId: 'p-2'}}),
  });
  ui.sent.splice(0);
  await ui.choose(partial.offeringId);
  await ui.type('Upfront payment', '5000');
  await ui.choose(all.offeringId);
  assert.equal(ui.field('Upfront payment'), undefined);
  await ui.type('Hourly commitment', '1');
  await ui.click('Record purchase');
  assert.deepEqual(ui.alerts(), [{type: 'success', message: 'Purchase recorded: p-2'}]);
  assert.deepEqual(ui.sent.map(([operation]) => operation), ['CreateSavingsPlan', 'DescribeSavingsPlans']);
  assert.deepEqual(ui.sent[0][1], {savingsPlanOfferingId: all.offeringId, commitment: '1'});
  // Back on Partial Upfront the amount is shown again and sent.
  ui.sent.splice(0);
  await ui.choose(partial.offeringId);
  await ui.click('Record purchase');
  assert.deepEqual(ui.sent[0][1], {savingsPlanOfferingId: partial.offeringId, commitment: '1', upfrontPaymentAmount: '5000'});
});

test('the plans are listed when the offerings cannot be loaded, and that failure is shown on the offering field', async () => {
  const ui = await panel({
    DescribeSavingsPlansOfferings: () => ({status: 500, body: {message: 'offerings file unreadable'}}),
    DescribeSavingsPlans: () => ({body: {savingsPlans: [plan]}}),
  });
  assert.deepEqual(ui.sent.map(([operation]) => operation), ['DescribeSavingsPlansOfferings', 'DescribeSavingsPlans']);
  assert.deepEqual(ui.rows(), ['p-1']);
  assert.deepEqual(ui.alerts(), []);
  assert.equal(ui.field('Offering').props.errorText, 'The offerings could not be loaded: offerings file unreadable');
  assert.equal(ui.field('Offering').props.description, undefined);
});

test('with offerings loaded and no plans the panel shows no error', async () => {
  const ui = await panel({
    DescribeSavingsPlansOfferings: () => ({body: {}}),
    DescribeSavingsPlans: () => ({body: {}}),
  });
  assert.deepEqual(ui.rows(), []);
  assert.deepEqual(ui.alerts(), []);
  assert.equal(ui.field('Offering').props.errorText, undefined);
  assert.equal(ui.field('Offering').props.description, 'The operator supplied no offerings, so no plan can be purchased.');
});
