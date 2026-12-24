import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
import test from 'node:test';
import {fileURLToPath} from 'node:url';

const reply = (status, body) => ({ok: status >= 200 && status < 300, status, text: async () => body === undefined ? '' : JSON.stringify(body)});
const id = '0f1e2d3c-aaaa-bbbb-cccc-111122223333';
const arn = kind => 'arn:aws:workspaces-web:us-east-1:000000000000:' + kind + '/' + id;

// The panel is compiled from its JSX and driven through a small hooks stub that
// keeps state between renders and runs each effect once, so selections and
// clicks run the panel's own handlers. Requests are answered by respond(). It
// is not a browser test.
async function panel(respond) {
  const sent = [];
  const request = async (path, init) => { sent.push([init.method, path]); return respond(init.method, path); };
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const source = readFileSync(fileURLToPath(new URL('../src/secure-browser.jsx', import.meta.url)), 'utf8');
  const code = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/secure-browser.mjs');
  const slots = [], effects = [];
  let slot = 0;
  const react = {
    createElement: (type, props, ...children) => ({type, props: {...props, children: children.flat()}}),
    useState(initial) {
      const at = slot++;
      if (!(at in slots)) slots[at] = initial;
      return [slots[at], next => { slots[at] = typeof next === 'function' ? next(slots[at]) : next; }];
    },
    useRef(initial) { const at = slot++; if (!(at in slots)) slots[at] = {current: initial}; return slots[at]; },
    useEffect(effect) { const at = slot++; if (!(at in slots)) { slots[at] = true; effects.push(effect); } },
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', code)(name => {
    if (name === 'react') return react;
    if (name === './secure-browser.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    if (name === './selectable-table.jsx') return {__esModule: true, default: 'table'};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const render = () => { slot = 0; return module.exports.default({request, region: 'us-east-1'}); };
  const find = (node, match, out = []) => {
    if (Array.isArray(node)) node.forEach(item => find(item, match, out));
    else if (node && typeof node === 'object') {
      if (match(node)) out.push(node);
      for (const key of ['children', 'header', 'empty']) find(node.props?.[key], match, out);
    }
    return out;
  };
  const words = node => (node.props.children || []).filter(item => typeof item === 'string').join('');
  const settle = async () => { for (let i = 0; i < 20; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
  render();
  effects.splice(0).forEach(effect => effect());
  await settle();
  return {
    sent,
    errors: () => find(render(), node => node.type === 'alert' && node.props.type === 'error').map(node => (node.props.header || '') + '|' + words(node)),
    portals: () => find(render(), node => node.type === 'table')[0].props.items.map(p => p.arn),
    async selectPortal() {
      const table = find(render(), node => node.type === 'table')[0];
      table.props.onSelectionChange({detail: {selectedItems: table.props.items}});
      await settle();
    },
    async choose(settings) {
      find(render(), node => node.type === 'select')[0].props.onChange({detail: {selectedOption: {value: settings}}});
      await settle();
    },
    async click(name) {
      const button = find(render(), node => node.type === 'button' && words(node) === name)[0];
      assert.ok(button && !button.props.disabled, name);
      button.props.onClick();
      await settle();
    },
  };
}

const lists = {
  '/portals': {portals: [{portalArn: arn('portal'), displayName: 'Kiosk', portalStatus: 'Incomplete'}]},
  '/userSettings': {userSettings: [{userSettingsArn: arn('userSettings')}]},
  '/networkSettings': {networkSettings: []},
};

test('a refused associate keeps its message after the reread that follows it', async () => {
  const view = await panel((method, path) => method === 'PUT' ? reply(403, {message: 'IAM evaluation: explicit-deny'}) : reply(200, lists[path.split('?')[0]]));
  assert.deepEqual(view.errors(), []);
  await view.selectPortal();
  await view.choose(arn('userSettings'));
  await view.click('Associate');
  // The PUT was refused, then every list was read again.
  const put = view.sent.findIndex(([method]) => method === 'PUT');
  assert.ok(put >= 0 && view.sent.slice(put + 1).filter(([method]) => method === 'GET').length === 3, JSON.stringify(view.sent));
  assert.deepEqual(view.errors(), ['|Access denied (HTTP 403): IAM evaluation: explicit-deny']);
  assert.deepEqual(view.portals(), [arn('portal')]);
});

test('a list that is refused reports its own error and leaves the others shown', async () => {
  const view = await panel((method, path) => path.startsWith('/networkSettings') ? reply(403, {message: 'denied'}) : reply(200, lists[path.split('?')[0]]));
  assert.deepEqual(view.portals(), [arn('portal')]);
  assert.deepEqual(view.errors(), ['Network settings could not be listed|Access denied (HTTP 403): denied']);
});
