import assert from 'node:assert/strict';
import {test} from 'node:test';
import {call, deviceRow, deviceStatistics, listDevicesPage, nextPages, parseBody, testDevice, wirelessDevicePanel, wirelessDeviceOperations} from '../src/iotwireless-devices.mjs';

const region = 'us-east-1';
const arn = id => 'arn:aws:iotwireless:us-east-1:000000000000:WirelessDevice/' + id;
const item = id => ({Id: id, Arn: arn(id), Name: 'n-' + id, Type: 'LoRaWAN', DestinationName: 'uplinks', LoRaWAN: {DevEui: '00000000000000' + id}});
const reply = (status, text) => ({ok: status < 300, status, text: async () => text});

test('the panel replaces the generic table only for wireless devices with the native operations bound', () => {
  const service = {model: 'iotwireless', operations: ['GetWirelessDevice', ...wirelessDeviceOperations]};
  assert.equal(wirelessDevicePanel(service, {kind: 'wirelessDevice'}), true);
  assert.equal(wirelessDevicePanel(service, {kind: 'wirelessGateway'}), false);
  assert.equal(wirelessDevicePanel({...service, operations: ['ListWirelessDevices']}, {kind: 'wirelessDevice'}), false);
  assert.equal(wirelessDevicePanel({...service, model: 'iot'}, {kind: 'wirelessDevice'}), false);
});

test('parseBody and call treat an empty body, such as a 204, as an empty object and report API errors', async () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('  '), {});
  const seen = [];
  const fake = (status, text) => async (path, options) => { seen.push({path, options}); return reply(status, text); };
  assert.deepEqual(await call(fake(204, ''), region, 'PATCH', '/wireless-devices/a'), {});
  assert.equal(seen[0].options.headers['X-Simulator-Service'], 'iotwireless');
  assert.equal(seen[0].options.headers['X-Simulator-Region'], region);
  await assert.rejects(call(fake(404, '{"Message":"The wireless device a does not exist."}'), region, 'GET', '/x'), /does not exist/);
  await assert.rejects(call(fake(500, ''), region, 'GET', '/x'), /HTTP 500/);
  await assert.rejects(call(fake(200, '[1]'), region, 'GET', '/x'), /Invalid AWS IoT Wireless response/);
  await assert.rejects(call(fake(200, '{'), region, 'GET', '/x'), /Invalid AWS IoT Wireless response/);
});

test('rows and pages are validated, and a repeated or non-string token is refused', async () => {
  assert.deepEqual(deviceRow({...item('1'), LastUplinkReceivedAt: '2026-12-13T09:30:15.123Z'}),
    {id: '1', arn: arn('1'), name: 'n-1', type: 'LoRaWAN', destination: 'uplinks', devEui: '000000000000001', lastUplink: '2026-12-13T09:30:15.123Z'});
  assert.throws(() => deviceRow({Arn: arn('1')}), /Invalid/);
  const once = body => async () => reply(200, JSON.stringify(body));
  assert.deepEqual((await listDevicesPage(once({WirelessDeviceList: [item('1')], NextToken: 't1'}), region, '')).next, 't1');
  assert.deepEqual((await listDevicesPage(once({WirelessDeviceList: []}), region, 't1')).next, '');
  await assert.rejects(listDevicesPage(once({WirelessDeviceList: [], NextToken: 't1'}), region, 't1'), /page token/);
  await assert.rejects(listDevicesPage(once({WirelessDeviceList: [], NextToken: 7}), region, ''), /page token/);
  await assert.rejects(listDevicesPage(once({}), region, ''), /device list/);
  assert.deepEqual(nextPages([''], 0, 't1'), ['', 't1']);
  assert.deepEqual(nextPages(['', 't1', 'old'], 1, 't2'), ['', 't1', 't2']);
  assert.deepEqual(nextPages(['', 't1', 't2'], 2, ''), ['', 't1', 't2']);
  assert.deepEqual(nextPages(['', 't1', 't2'], 1, ''), ['', 't1']);
  assert.deepEqual(await deviceStatistics(once({WirelessDeviceId: '1'}), region, '1'), {id: '1', lastUplink: ''});
  await assert.rejects(deviceStatistics(once({WirelessDeviceId: '2'}), region, '1'), /statistics/);
  assert.equal(await testDevice(once({Result: 'routed'}), region, '1'), 'routed');
});

// The panel is bundled from its JSX and driven through a small hook runtime;
// Cloudscape components become plain named elements.
async function mount(request) {
  const {build} = await import('esbuild');
  const {fileURLToPath} = await import('node:url');
  const {outputFiles} = await build({
    absWorkingDir: fileURLToPath(new URL('..', import.meta.url)), entryPoints: ['src/iotwireless-devices.jsx'],
    bundle: true, platform: 'node', format: 'cjs', write: false, loader: {'.css': 'empty'},
    external: ['react', 'react-dom', 'react/jsx-runtime', '@cloudscape-design/*'],
  });
  let slots = [], cursor = 0, effects = [];
  const same = (a, b) => a && b && a.length === b.length && a.every((x, i) => Object.is(x, b[i]));
  const react = {
    createElement: (type, props, ...children) => type?.name === 'SelectableTable' ? type(props) : ({type, props: {...props, children: children.flat(Infinity)}}),
    Fragment: 'fragment',
    useState(initial) { const i = cursor++; if (!slots[i]) slots[i] = {value: typeof initial === 'function' ? initial() : initial}; return [slots[i].value, v => { slots[i].value = typeof v === 'function' ? v(slots[i].value) : v; }]; },
    useRef(value) { const i = cursor++; return slots[i] || (slots[i] = {current: value}); },
    useEffect(fn, deps) { const i = cursor++; if (!slots[i] || !deps || !same(slots[i].deps, deps)) { const old = slots[i]; slots[i] = {deps, cleanup: old?.cleanup}; effects.push(() => { old?.cleanup?.(); slots[i].cleanup = fn(); }); } },
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', outputFiles[0].text)(id => id === 'react' ? react : id.startsWith('@cloudscape-design/components/') ? {__esModule: true, default: id.split('/').pop()} : {}, module, module.exports);
  const props = {region, request, t: en => en};
  let tree;
  const render = () => { for (let pass = 0; pass < 5; pass++) { cursor = 0; tree = module.exports.default(props); if (!effects.length) break; for (const effect of effects.splice(0)) effect(); } return tree; };
  const settle = async () => { for (let i = 0; i < 12; i++) { await new Promise(resolve => setImmediate(resolve)); render(); } };
  const walk = (node, out) => {
    if (Array.isArray(node)) node.forEach(n => walk(n, out));
    else if (node && typeof node === 'object' && 'props' in node) { out.push(node); for (const value of Object.values(node.props)) walk(value, out); }
    return out;
  };
  const nodes = () => walk(render(), []);
  const text = node => [node].flat(Infinity).map(n => typeof n === 'string' ? n : n && typeof n === 'object' && 'props' in n ? text(n.props.children) : '').join('');
  render(); await settle();
  return {
    nodes, text, settle,
    table: () => nodes().find(n => n.type === 'table'),
    alerts: () => nodes().filter(n => n.type === 'alert').map(n => n.props.type + ': ' + text(n.props.children)),
    values: () => nodes().find(n => n.type === 'key-value-pairs')?.props.items.map(i => i.value),
    async select(id) { const table = nodes().find(n => n.type === 'table'); table.props.onSelectionChange({detail: {selectedItems: table.props.items.filter(r => r.id === id)}}); await settle(); },
    async page(number) { nodes().find(n => n.type === 'pagination').props.onChange({detail: {currentPageIndex: number}}); await settle(); },
    async click(name) { const button = nodes().find(n => n.type === 'button' && text(n.props.children) === name); assert.ok(button && !button.props.disabled, name); button.props.onClick(); await settle(); },
  };
}

test('the panel keeps the first page tokenless and stores each NextToken at the following page', async () => {
  const pages = {'': {WirelessDeviceList: [item('1')], NextToken: 't1'}, t1: {WirelessDeviceList: [item('2')], NextToken: 't2'}, t2: {WirelessDeviceList: [item('3')]}};
  const sent = [];
  const request = async path => {
    sent.push(path);
    const token = new URLSearchParams(path.split('?')[1] ?? '').get('nextToken') ?? '';
    return reply(200, JSON.stringify(pages[token]));
  };
  const ui = await mount(request);
  assert.deepEqual(ui.table().props.items.map(r => r.id), ['1']);
  assert.equal(ui.nodes().find(n => n.type === 'pagination').props.pagesCount, 2);
  await ui.page(2);
  assert.deepEqual(ui.table().props.items.map(r => r.id), ['2']);
  await ui.page(3);
  assert.deepEqual(ui.table().props.items.map(r => r.id), ['3']);
  assert.equal(ui.nodes().find(n => n.type === 'pagination').props.pagesCount, 3);
  await ui.page(1);
  assert.deepEqual(sent, ['/wireless-devices', '/wireless-devices?nextToken=t1', '/wireless-devices?nextToken=t2', '/wireless-devices']);
});

test('a slower statistics answer for an earlier device never shows under the device selected after it', async () => {
  let release;
  const held = new Promise(resolve => { release = resolve; });
  const request = async path => {
    if (path === '/wireless-devices') return reply(200, JSON.stringify({WirelessDeviceList: [item('1'), item('2')]}));
    if (path === '/wireless-devices/1/statistics') {
      // The answer arrives even though the panel aborted the request.
      await held;
      return reply(200, JSON.stringify({WirelessDeviceId: '1', LastUplinkReceivedAt: '2026-01-01T00:00:00.000Z'}));
    }
    if (path === '/wireless-devices/2/statistics') return reply(200, JSON.stringify({WirelessDeviceId: '2'}));
    throw Error('unexpected ' + path);
  };
  const ui = await mount(request);
  await ui.select('1');
  await ui.select('2');
  assert.deepEqual(ui.values(), ['uplinks', 'None']);
  release(); await ui.settle();
  assert.deepEqual(ui.values(), ['uplinks', 'None']);
  assert.deepEqual(ui.alerts(), []);
});

test('a test uplink shows its result and refreshes the statistics; a failure stays in the detail section', async () => {
  let routed = false, fail = false;
  const request = async (path, options) => {
    if (path === '/wireless-devices') return reply(200, JSON.stringify({WirelessDeviceList: [item('1')]}));
    if (path === '/wireless-devices/1/test' && options.method === 'POST') {
      if (fail) return reply(404, JSON.stringify({Message: 'The wireless device 1 does not exist.'}));
      routed = true; return reply(200, JSON.stringify({Result: 'Uplink payload Hello was routed to destination uplinks.'}));
    }
    if (path === '/wireless-devices/1/statistics') return reply(200, JSON.stringify(routed ? {WirelessDeviceId: '1', LastUplinkReceivedAt: '2026-12-13T09:30:15.123Z'} : {WirelessDeviceId: '1'}));
    throw Error('unexpected ' + path);
  };
  const ui = await mount(request);
  await ui.select('1');
  assert.deepEqual(ui.values(), ['uplinks', 'None']);
  await ui.click('Send test uplink');
  assert.deepEqual(ui.alerts(), ['success: Uplink payload Hello was routed to destination uplinks.']);
  assert.deepEqual(ui.values(), ['uplinks', '2026-12-13T09:30:15.123Z']);
  fail = true;
  await ui.click('Send test uplink');
  assert.deepEqual(ui.alerts(), ['error: The wireless device 1 does not exist.']);
  assert.deepEqual(ui.table().props.items.map(r => r.id), ['1']);
});

test('a list failure is shown in the list section and clears the rows', async () => {
  const ui = await mount(async () => reply(403, JSON.stringify({Message: 'IAM evaluation: explicit-deny'})));
  assert.deepEqual(ui.alerts(), ['error: IAM evaluation: explicit-deny']);
  assert.deepEqual(ui.table().props.items, []);
});
