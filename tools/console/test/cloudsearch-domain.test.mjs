import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import {actionBody, domainSummary, failureMessage, indexFieldRows, indexedFieldNames, parseXml, validDomainName, validFieldName} from '../src/cloudsearch-domain.mjs';

const wrap = (action, inner) => `<?xml version="1.0" encoding="UTF-8"?>\n<${action}Response xmlns="x"><${action}Result>${inner}</${action}Result></${action}Response>`;
const field = (name, ret, state, pending) => `<member><Options><IndexFieldName>${name}</IndexFieldName><IndexFieldType>text</IndexFieldType><TextOptions><ReturnEnabled>${ret}</ReturnEnabled></TextOptions></Options><Status><State>${state}</State><PendingDeletion>${pending}</PendingDeletion><UpdateVersion>2</UpdateVersion></Status></member>`;

test('index fields are read from DescribeIndexFields, including a field pending deletion', () => {
  const xml = wrap('DescribeIndexFields', `<IndexFields>${field('title', 'true', 'Active', 'false')}${field('plot', 'false', 'RequiresIndexDocuments', 'true')}</IndexFields>`);
  assert.deepEqual(indexFieldRows(xml), [
    {name: 'title', type: 'text', returnEnabled: true, state: 'Active', pendingDeletion: false, version: 2},
    {name: 'plot', type: 'text', returnEnabled: false, state: 'RequiresIndexDocuments', pendingDeletion: true, version: 2}]);
  assert.deepEqual(indexFieldRows(wrap('DescribeIndexFields', '<IndexFields/>')), []);
});

test('the domain summary reports pending changes and endpoints only when present', () => {
  const status = (inner, name = 'movies') => wrap('DescribeDomains', `<DomainStatusList><member><DomainName>${name}</DomainName>${inner}</member></DomainStatusList>`);
  assert.deepEqual(domainSummary(status('<RequiresIndexDocuments>true</RequiresIndexDocuments>'), 'movies'),
    {requiresIndexDocuments: true, docEndpoint: null, searchEndpoint: null});
  const deployed = status('<RequiresIndexDocuments>false</RequiresIndexDocuments><DocService><Endpoint>http://127.0.0.1:1/a?x=1&amp;y=2</Endpoint></DocService><SearchService><Endpoint>http://127.0.0.1:1/b</Endpoint></SearchService>');
  assert.deepEqual(domainSummary(deployed, 'movies'), {requiresIndexDocuments: false, docEndpoint: 'http://127.0.0.1:1/a?x=1&y=2', searchEndpoint: 'http://127.0.0.1:1/b'});
  assert.equal(domainSummary(deployed, 'other'), null);
});

test('IndexDocuments lists the deployed field names, and none when nothing changed', () => {
  assert.deepEqual(indexedFieldNames(wrap('IndexDocuments', '<FieldNames><member>plot</member><member>title</member></FieldNames>')), ['plot', 'title']);
  assert.deepEqual(indexedFieldNames(wrap('IndexDocuments', '<FieldNames></FieldNames>')), []);
});

test('failures show the service message, and an empty or malformed body shows the status', () => {
  assert.equal(failureMessage(409, '<ErrorResponse><Error><Type>Sender</Type><Code>ResourceNotFound</Code><Message>The search domain does not exist.</Message></Error></ErrorResponse>'),
    'ResourceNotFound: The search domain does not exist.');
  assert.equal(failureMessage(204, ''), 'HTTP 204');
  assert.equal(failureMessage(502, '<html>'), 'HTTP 502');
});

test('XML that is not exactly one element is refused', () => {
  for (const bad of ['', '<a></a><b></b>', '</a>', '<a>', '<1/>']) assert.throws(() => parseXml(bad), bad);
  assert.equal(parseXml('<a>x &lt; y</a>').text, 'x < y');
});

test('requests are form encoded and names are checked before sending', () => {
  assert.equal(actionBody('DefineIndexField', {DomainName: 'movies'}), 'Action=DefineIndexField&Version=2013-01-01&DomainName=movies');
  assert.equal(validDomainName('movies'), true);
  for (const bad of ['', 'ab', 'Movies', '1movies', 'a'.repeat(29)]) assert.equal(validDomainName(bad), false, bad);
  assert.equal(validFieldName('title_1'), true);
  for (const bad of ['', 'ti', 'Title', 'score', '_title', 'title*', 'a'.repeat(65)]) assert.equal(validFieldName(bad), false, bad);
});


// The panel is compiled from its JSX and driven through a small hooks stub that
// keeps state between renders and turns elements into plain trees, so clicks
// and input changes run the panel's own handlers. It is not a browser test.
async function panel(request) {
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const source = readFileSync(fileURLToPath(new URL('../src/cloudsearch-domain.jsx', import.meta.url)), 'utf8');
  const code = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/cloudsearch-domain.mjs');
  const slots = [];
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
    useEffect() {},
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', code)(name => {
    if (name === 'react') return react;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    if (name === './cloudsearch-domain.mjs') return helpers;
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const render = () => { slot = 0; return module.exports.default({region: 'us-east-1', request}); };
  const find = (node, match, out = []) => {
    if (Array.isArray(node)) node.forEach(item => find(item, match, out));
    else if (node && typeof node === 'object') {
      if (match(node)) out.push(node);
      for (const key of ['children', 'header', 'empty']) find(node.props?.[key], match, out);
    }
    return out;
  };
  const label = node => node.props.children.filter(item => typeof item === 'string').join('');
  const settle = async () => { for (let i = 0; i < 5; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
  return {
    text: () => JSON.stringify(render()),
    async type(index, value) {
      find(render(), node => node.type === 'input')[index].props.onChange({detail: {value}});
      await settle();
    },
    async click(name) {
      const tree = render();
      const cells = find(tree, node => node.type === 'table')
        .flatMap(table => table.props.items.map(item => table.props.columnDefinitions.find(column => column.id === 'remove').cell(item)));
      const button = [...find(tree, node => node.type === 'button'), ...cells].find(node => label(node) === name);
      assert.ok(button && !button.props.disabled, name);
      button.props.onClick();
      await settle();
    },
  };
}

test('after the domain name is edited, every change and reload still goes to the loaded domain', async () => {
  const sent = [];
  const request = async (_path, init) => {
    const form = new URLSearchParams(init.body);
    const action = form.get('Action'), name = form.get('DomainName') ?? form.get('DomainNames.member.1');
    sent.push(action + ' ' + name);
    const body = action === 'DescribeIndexFields' ? wrap(action, `<IndexFields>${field('title', 'true', 'Active', 'false')}</IndexFields>`)
      : action === 'DescribeDomains' ? wrap(action, `<DomainStatusList><member><DomainName>${name}</DomainName><RequiresIndexDocuments>false</RequiresIndexDocuments></member></DomainStatusList>`)
      : action === 'IndexDocuments' ? wrap(action, '<FieldNames><member>title</member></FieldNames>') : wrap(action, '');
    return {ok: true, status: 200, text: async () => body};
  };
  const ui = await panel(request);
  await ui.type(0, 'alpha');
  await ui.click('Load domain');
  assert.deepEqual(sent.splice(0), ['DescribeIndexFields alpha', 'DescribeDomains alpha']);
  await ui.type(0, 'beta');
  await ui.click('Delete');
  await ui.type(1, 'genre');
  await ui.click('Save field');
  await ui.click('Run IndexDocuments');
  const reload = ['DescribeIndexFields alpha', 'DescribeDomains alpha'];
  assert.deepEqual(sent.splice(0), ['DeleteIndexField alpha', ...reload, 'DefineIndexField alpha', ...reload, 'IndexDocuments alpha', ...reload]);
  assert.match(ui.text(), /Deployed fields: title/);
});
